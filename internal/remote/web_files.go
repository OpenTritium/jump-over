package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/OpenTritium/jump-over/internal/model"
)

const (
	elfinderConnectorPath = "/koko/elfinder/connector/"
	elfinderMimeDirectory = "directory"
	elfinderRequestLimit  = 90 * time.Second
)

// elfinderEntry is one elFinder hash entry as returned by KoKo.
type elfinderEntry struct {
	Name   string `json:"name"`
	Hash   string `json:"hash"`
	Phash  string `json:"phash"`
	Mime   string `json:"mime"`
	Size   int64  `json:"size"`
	Ts     int64  `json:"ts"`
	Read   bool   `json:"read"`
	Write  bool   `json:"write"`
	Locked bool   `json:"locked"`
}

// elfinderResponse is the subset of elFinder replies this transport uses.
type elfinderResponse struct {
	CWD     *elfinderEntry  `json:"cwd"`
	Files   []elfinderEntry `json:"files"`
	Added   []elfinderEntry `json:"added"`
	Removed []string        `json:"removed"`
	Error   json.RawMessage `json:"error"`
}

// webFiles implements model.Files over the KoKo elFinder web channel.
type webFiles struct {
	connection *koKoConnection
	assetID    string
	sid        string
	root       elfinderEntry
	client     *webClient
	transport  string
	once       sync.Once
}

// openWebFiles establishes the elFinder websocket session and its HTTP
// connector; the handshake is the only phase that observes ctx.
func (f *Factory) openWebFiles(ctx context.Context, target model.Target) (model.Files, error) {
	conn, err := f.gateway.Connection(ctx, target, "sftp", "web_sftp")
	if err != nil {
		return nil, err
	}
	if conn.TokenID == "" {
		f.expireToken(conn)
		return nil, model.Errorf("AUTH_REQUIRED", "gateway returned no KoKo SFTP token")
	}
	if conn.BaseURL == "" {
		f.expireToken(conn)
		return nil, model.Errorf("INVALID_ARGUMENT", "gateway returned no base URL for KoKo")
	}
	rawURL, err := kokoWebSocketURL(conn.BaseURL, fmt.Sprintf("/koko/ws/elfinder/?type=elfinder&target_id=%s&token=%s", url.QueryEscape(target.Asset.ID), url.QueryEscape(conn.TokenID)))
	if err != nil {
		f.expireToken(conn)
		return nil, err
	}
	ws, err := dialKoKo(ctx, conn, rawURL)
	if err != nil {
		f.expireToken(conn)
		return nil, err
	}
	done, cancel := context.WithCancel(context.Background())
	connection := &koKoConnection{ws: ws, conn: conn, tokenID: conn.TokenID, closed: make(chan struct{}), done: done, cancel: cancel, expireToken: f.expireToken}
	frame, err := readKoKoFrame(ctx, ws, kokoConnectTimeout)
	if err != nil {
		connection.expire()
		return nil, fmt.Errorf("await KoKo elFinder CONNECT: %w", err)
	}
	if frame.Type != "CONNECT" || frame.ID == "" {
		connection.expire()
		return nil, model.Errorf("NATIVE_UNAVAILABLE", "KoKo elFinder CONNECT frame invalid")
	}
	client := newWebClient(conn, conn.BaseURL, frame.ID)
	session := &webFiles{connection: connection, assetID: target.Asset.ID, sid: frame.ID, client: client, transport: transportLabelWeb}
	root, err := session.openRoot(ctx)
	if err != nil {
		session.Close()
		return nil, err
	}
	session.root = root
	return session, nil
}

// openRoot requests the elFinder volume root, which defines the virtual root.
func (s *webFiles) openRoot(ctx context.Context) (elfinderEntry, error) {
	payload, err := s.client.command(ctx, s.assetID, "open", url.Values{"init": {"1"}, "tree": {"1"}})
	if err != nil {
		return elfinderEntry{}, err
	}
	if payload.CWD == nil || payload.CWD.Hash == "" {
		return elfinderEntry{}, model.Errorf("NATIVE_UNAVAILABLE", "KoKo elFinder returned no root directory")
	}
	return *payload.CWD, nil
}

// request sends one elFinder command; sid and JMS-KoKo-Request-ID are added by
// the web client, and errors surface without masking.
func (s *webFiles) request(ctx context.Context, command string, params url.Values) (*elfinderResponse, error) {
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	return s.client.command(ctx, s.assetID, command, params)
}

func (s *webFiles) ensureOpen() error {
	select {
	case <-s.connection.closed:
		return model.Errorf("SESSION_CLOSED", "KoKo file session is closed; open a new channel")
	default:
		return nil
	}
}

func (s *webFiles) Transport() string { return s.transport }

// openDirectory lists one directory entry's children.
func (s *webFiles) openDirectory(ctx context.Context, entry elfinderEntry) (elfinderEntry, []elfinderEntry, error) {
	if entry.Mime != elfinderMimeDirectory {
		return elfinderEntry{}, nil, model.Errorf("INVALID_ARGUMENT", "remote path %s is not a directory", entry.Name)
	}
	payload, err := s.request(ctx, "open", url.Values{"target": {entry.Hash}})
	if err != nil {
		return elfinderEntry{}, nil, err
	}
	if payload.CWD == nil {
		return elfinderEntry{}, nil, model.Errorf("NATIVE_UNAVAILABLE", "KoKo elFinder returned no directory metadata")
	}
	children := make([]elfinderEntry, 0, len(payload.Files))
	for _, candidate := range payload.Files {
		if candidate.Hash == payload.CWD.Hash {
			continue
		}
		children = append(children, candidate)
	}
	return *payload.CWD, children, nil
}

// resolve walks every component from the virtual root; paths never leave it.
func (s *webFiles) resolve(ctx context.Context, cleaned string) (elfinderEntry, error) {
	current := s.root
	if cleaned == "/" {
		return current, nil
	}
	for _, component := range strings.Split(strings.TrimPrefix(cleaned, "/"), "/") {
		_, children, err := s.openDirectory(ctx, current)
		if err != nil {
			return elfinderEntry{}, err
		}
		found := false
		for _, candidate := range children {
			if candidate.Name == component {
				current = candidate
				found = true
				break
			}
		}
		if !found {
			return elfinderEntry{}, model.Errorf("NOT_FOUND", "remote path %s does not exist", cleaned)
		}
	}
	return current, nil
}

// findChild returns the child entry with the given name, if any.
func (s *webFiles) findChild(ctx context.Context, parent elfinderEntry, name string) (elfinderEntry, bool, error) {
	_, children, err := s.openDirectory(ctx, parent)
	if err != nil {
		return elfinderEntry{}, false, err
	}
	for _, candidate := range children {
		if candidate.Name == name {
			return candidate, true, nil
		}
	}
	return elfinderEntry{}, false, nil
}

func (s *webFiles) toFileInfo(entry elfinderEntry, fullPath string) model.FileInfo {
	return model.FileInfo{
		Name:       entry.Name,
		Path:       fullPath,
		Size:       entry.Size,
		Mode:       elfinderMode(entry),
		Directory:  entry.Mime == elfinderMimeDirectory,
		ModifiedAt: time.Unix(entry.Ts, 0).UTC(),
	}
}

// elfinderMode renders permissions from elFinder's boolean capability flags;
// the transport does not invent numeric modes the protocol does not provide.
func elfinderMode(entry elfinderEntry) string {
	var builder strings.Builder
	if entry.Mime == elfinderMimeDirectory {
		builder.WriteByte('d')
	} else {
		builder.WriteByte('-')
	}
	write := func(condition bool, letter byte) {
		if condition {
			builder.WriteByte(letter)
		} else {
			builder.WriteByte('-')
		}
	}
	write(entry.Read, 'r')
	write(entry.Write, 'w')
	builder.WriteString("-")
	return builder.String()
}

// List returns the children of a directory.
func (s *webFiles) List(ctx context.Context, raw string) ([]model.FileInfo, error) {
	cleaned, err := cleanRemotePath(raw)
	if err != nil {
		return nil, err
	}
	entry, err := s.resolve(ctx, cleaned)
	if err != nil {
		return nil, err
	}
	_, children, err := s.openDirectory(ctx, entry)
	if err != nil {
		return nil, err
	}
	files := make([]model.FileInfo, 0, len(children))
	for _, child := range children {
		files = append(files, s.toFileInfo(child, remoteJoin(cleaned, child.Name)))
	}
	return files, nil
}

// Stat resolves one path's metadata.
func (s *webFiles) Stat(ctx context.Context, raw string) (model.FileInfo, error) {
	cleaned, err := cleanRemotePath(raw)
	if err != nil {
		return model.FileInfo{}, err
	}
	entry, err := s.resolve(ctx, cleaned)
	if err != nil {
		return model.FileInfo{}, err
	}
	info := s.toFileInfo(entry, cleaned)
	if cleaned == "/" {
		info.Name = "/"
	}
	return info, nil
}

// Read streams a remote file via the elFinder "file" command.
func (s *webFiles) Read(ctx context.Context, raw string) (io.ReadCloser, error) {
	cleaned, err := cleanRemotePath(raw)
	if err != nil {
		return nil, err
	}
	entry, err := s.resolve(ctx, cleaned)
	if err != nil {
		return nil, err
	}
	if entry.Mime == elfinderMimeDirectory {
		return nil, model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; download a regular file", cleaned)
	}
	return s.client.download(ctx, s.assetID, entry.Hash)
}

// Write uploads bytes to a remote file with explicit overwrite semantics.
func (s *webFiles) Write(ctx context.Context, raw string, source io.Reader, size int64, overwrite bool) (model.FileInfo, error) {
	cleaned, err := cleanRemotePath(raw)
	if err != nil {
		return model.FileInfo{}, err
	}
	if cleaned == "/" {
		return model.FileInfo{}, model.Errorf("INVALID_ARGUMENT", "remote file path is required")
	}
	parentPath := remoteDirName(cleaned)
	name := remoteBaseName(cleaned)
	parent, err := s.resolve(ctx, parentPath)
	if err != nil {
		return model.FileInfo{}, err
	}
	existing, exists, err := s.findChild(ctx, parent, name)
	if err != nil {
		return model.FileInfo{}, err
	}
	if exists && existing.Mime == elfinderMimeDirectory {
		return model.FileInfo{}, model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; choose a file path", cleaned)
	}
	if exists && !overwrite {
		return model.FileInfo{}, model.Errorf("ALREADY_EXISTS", "remote path %s exists; set overwrite=true to replace it", cleaned)
	}
	info, hash, err := s.client.upload(ctx, s.client.connectorURL(s.assetID), parent.Hash, name, source, size, cleaned)
	if err != nil {
		return model.FileInfo{}, err
	}
	if size > 0 && info.Size != size {
		// The connector stored fewer bytes than the source advertised. The
		// partial file is removed so nothing masquerades as complete.
		_, _ = s.request(context.WithoutCancel(ctx), "rm", url.Values{"targets[]": {hash}})
		return model.FileInfo{}, fmt.Errorf("upload %s: connector stored %d of %d bytes", cleaned, info.Size, size)
	}
	return info, nil
}

// Mkdir creates one directory; parents must already exist.
func (s *webFiles) Mkdir(ctx context.Context, raw string) error {
	cleaned, err := cleanRemotePath(raw)
	if err != nil {
		return err
	}
	if cleaned == "/" {
		return model.Errorf("INVALID_ARGUMENT", "remote root directory already exists")
	}
	parent, err := s.resolve(ctx, remoteDirName(cleaned))
	if err != nil {
		return err
	}
	if _, err := s.request(ctx, "mkdir", url.Values{"target": {parent.Hash}, "name": {remoteBaseName(cleaned)}}); err != nil {
		return err
	}
	return nil
}

// Rename moves a path within the virtual root; the destination must not exist.
func (s *webFiles) Rename(ctx context.Context, raw, destination string) error {
	source, err := cleanRemotePath(raw)
	if err != nil {
		return err
	}
	target, err := cleanRemotePath(destination)
	if err != nil {
		return err
	}
	if source == "/" || target == "/" {
		return model.Errorf("INVALID_ARGUMENT", "the remote root cannot be renamed")
	}
	entry, err := s.resolve(ctx, source)
	if err != nil {
		return err
	}
	parent, err := s.resolve(ctx, remoteDirName(target))
	if err != nil {
		return err
	}
	if _, exists, err := s.findChild(ctx, parent, remoteBaseName(target)); err != nil {
		return err
	} else if exists {
		return model.Errorf("ALREADY_EXISTS", "rename destination %s exists", target)
	}
	_, err = s.request(ctx, "rename", url.Values{"target": {entry.Hash}, "name": {remoteBaseName(target)}})
	return err
}

// Remove deletes a file, or a directory subtree when recursive is set.
func (s *webFiles) Remove(ctx context.Context, raw string, recursive bool) error {
	cleaned, err := cleanRemotePath(raw)
	if err != nil {
		return err
	}
	if cleaned == "/" {
		return model.Errorf("INVALID_ARGUMENT", "the remote root cannot be deleted")
	}
	entry, err := s.resolve(ctx, cleaned)
	if err != nil {
		return err
	}
	if entry.Mime == elfinderMimeDirectory && !recursive {
		return model.Errorf("CONFIRM_REQUIRED", "remote path %s is a directory; set recursive=true to delete its contents", cleaned)
	}
	payload, err := s.request(ctx, "rm", url.Values{"targets[]": {entry.Hash}})
	if err != nil {
		return err
	}
	for _, removed := range payload.Removed {
		if removed == entry.Hash {
			return nil
		}
	}
	return model.Errorf("NATIVE_UNAVAILABLE", "KoKo elFinder did not confirm deletion of %s", cleaned)
}

// Close shuts down the websocket and expires the connection token.
func (s *webFiles) Close() error {
	var result error
	s.once.Do(func() {
		s.connection.expire()
	})
	return result
}

// download opens the raw file stream for one entry hash.
func (c *webClient) download(ctx context.Context, assetID, hash string) (io.ReadCloser, error) {
	params := url.Values{}
	params.Set("sid", c.sid)
	params.Set("cmd", "file")
	params.Set("target", hash)
	params.Set("download", "1")
	return c.stream(ctx, c.connectorURL(assetID), params)
}

// upload posts one multipart body to the elFinder connector and returns the
// stored entry plus its hash so callers can verify or clean up.
func (c *webClient) upload(ctx context.Context, target, parentHash, name string, source io.Reader, size int64, remotePath string) (model.FileInfo, string, error) {
	params := url.Values{}
	params.Set("sid", c.sid)
	params.Set("cmd", "upload")
	params.Set("target", parentHash)
	contentType, body := multipartBody(params, name, source, size)
	payload, err := c.post(ctx, target, contentType, body)
	if err != nil {
		return model.FileInfo{}, "", err
	}
	if len(payload.Added) == 0 {
		return model.FileInfo{}, "", model.Errorf("NATIVE_UNAVAILABLE", "KoKo elFinder upload of %s returned no entry", remotePath)
	}
	added := payload.Added[0]
	info := model.FileInfo{
		Name:       added.Name,
		Path:       remotePath,
		Size:       added.Size,
		Mode:       elfinderMode(added),
		Directory:  added.Mime == elfinderMimeDirectory,
		ModifiedAt: time.Unix(added.Ts, 0).UTC(),
	}
	return info, added.Hash, nil
}

// multipartBody builds the upload multipart body without buffering the file.
func multipartBody(params url.Values, filename string, source io.Reader, size int64) (string, io.Reader) {
	boundary := "jumpover" + strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000000"), ".", "")
	var header strings.Builder
	for key, values := range params {
		for _, value := range values {
			fmt.Fprintf(&header, "--%s\r\nContent-Disposition: form-data; name=\"%s\"\r\n\r\n%s\r\n", boundary, key, value)
		}
	}
	fmt.Fprintf(&header, "--%s\r\nContent-Disposition: form-data; name=\"upload[]\"; filename=\"%s\"\r\nContent-Type: application/octet-stream\r\n\r\n", boundary, escapeMultipartName(filename))
	trailer := "\r\n--" + boundary + "--\r\n"
	contentType := "multipart/form-data; boundary=" + boundary
	reader := io.MultiReader(strings.NewReader(header.String()), io.LimitReader(source, size), strings.NewReader(trailer))
	return contentType, reader
}

// escapeMultipartName keeps quotes out of the multipart filename field.
func escapeMultipartName(name string) string {
	return strings.ReplaceAll(strings.ReplaceAll(name, "\\", "\\\\"), "\"", "\\\"")
}

// decodeResponse parses one elFinder JSON reply.
func decodeResponse(payload []byte) (*elfinderResponse, error) {
	var response elfinderResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return nil, model.Errorf("NATIVE_UNAVAILABLE", "KoKo elFinder returned a non-JSON response")
	}
	if len(response.Error) > 0 {
		rendered := compactJSON(response.Error)
		if len(rendered) > 300 {
			rendered = rendered[:300]
		}
		return nil, model.Errorf("PERMISSION_DENIED", "KoKo elFinder command failed: %s", rendered)
	}
	return &response, nil
}

// compactJSON renders raw JSON without whitespace for error surfaces.
func compactJSON(raw json.RawMessage) string {
	var buffer bytes.Buffer
	if err := json.Compact(&buffer, raw); err != nil {
		return "<unprintable>"
	}
	return buffer.String()
}

// Compile-time interface checks for both files transports.
var (
	_ model.Files    = (*webFiles)(nil)
	_ model.Files    = (*nativeFiles)(nil)
	_ model.Terminal = (*nativeTerminal)(nil)
	_ model.Terminal = (*webTerminal)(nil)
	_ model.Remote   = (*Factory)(nil)
)
