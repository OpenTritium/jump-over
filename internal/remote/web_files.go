package remote

import (
	"bytes"
	"context"
	"crypto/rand"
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

// elfinderFlag accepts both boolean and numeric (0/1) elFinder permission
// flags. KoKo serializes FileDir.Read/Write as bytes, while some elFinder
// versions emit JSON booleans.
type elfinderFlag bool

func (f *elfinderFlag) UnmarshalJSON(data []byte) error {
	value := strings.Trim(strings.TrimSpace(string(data)), `"`)
	switch strings.ToLower(value) {
	case "", "null", "false", "0":
		*f = false
	case "true", "1":
		*f = true
	default:
		return fmt.Errorf("invalid elFinder flag %q", value)
	}
	return nil
}

// elfinderEntry is one elFinder hash entry as returned by KoKo.
type elfinderEntry struct {
	Name  string       `json:"name"`
	Hash  string       `json:"hash"`
	Mime  string       `json:"mime"`
	Size  int64        `json:"size"`
	Ts    int64        `json:"ts"`
	Read  elfinderFlag `json:"read"`
	Write elfinderFlag `json:"write"`
	Alias string       `json:"alias"`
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
	connection, sid, err := f.openKoKoSession(ctx, target, "sftp", "web_sftp", "gateway returned no KoKo SFTP token", func(conn model.Connection) string {
		return fmt.Sprintf("/koko/ws/elfinder/?type=elfinder&target_id=%s&token=%s", url.QueryEscape(target.Asset.ID), url.QueryEscape(conn.TokenID))
	})
	if err != nil {
		return nil, err
	}
	client := newWebClient(connection.conn, connection.conn.BaseURL, sid)
	session := &webFiles{connection: connection, assetID: target.Asset.ID, sid: sid, client: client, transport: transportLabelWeb}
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
	select {
	case <-s.connection.closed:
		return nil, model.Errorf("SESSION_CLOSED", "KoKo file session is closed; open a new channel")
	default:
	}
	return s.client.command(ctx, s.assetID, command, params)
}

func (s *webFiles) Transport() string { return s.transport }

func elfinderSymlink(entry elfinderEntry) bool {
	return strings.Contains(strings.ToLower(entry.Mime), "symlink")
}

func webSymlinkNotAllowed(path string) error {
	return model.Errorf("INVALID_ARGUMENT", "remote path %s is a symbolic link; refusing to follow it", path)
}

// openDirectory lists one directory entry's children.
func (s *webFiles) openDirectory(ctx context.Context, entry elfinderEntry) (elfinderEntry, []elfinderEntry, error) {
	if elfinderSymlink(entry) || entry.Mime != elfinderMimeDirectory {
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
	symlink := elfinderSymlink(entry)
	return model.FileInfo{
		Name:       entry.Name,
		Path:       fullPath,
		Size:       entry.Size,
		Mode:       elfinderMode(entry),
		Directory:  !symlink && entry.Mime == elfinderMimeDirectory,
		Symlink:    symlink,
		LinkTarget: entry.Alias,
		ModifiedAt: time.Unix(entry.Ts, 0).UTC(),
	}
}

// elfinderMode renders permissions from elFinder's boolean capability flags;
// the transport does not invent numeric modes the protocol does not provide.
func elfinderMode(entry elfinderEntry) string {
	var builder strings.Builder
	switch {
	case elfinderSymlink(entry):
		builder.WriteByte('l')
	case entry.Mime == elfinderMimeDirectory:
		builder.WriteByte('d')
	default:
		builder.WriteByte('-')
	}
	write := func(condition bool, letter byte) {
		if condition {
			builder.WriteByte(letter)
		} else {
			builder.WriteByte('-')
		}
	}
	write(bool(entry.Read), 'r')
	write(bool(entry.Write), 'w')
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
	if elfinderSymlink(entry) {
		return nil, webSymlinkNotAllowed(cleaned)
	}
	if entry.Mime == elfinderMimeDirectory {
		return nil, model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; download a regular file", cleaned)
	}
	return s.client.download(ctx, s.assetID, entry.Hash)
}

func (s *webFiles) renameEntry(ctx context.Context, hash, name string) error {
	_, err := s.request(ctx, "rename", url.Values{"target": {hash}, "name": {name}})
	return err
}

func (s *webFiles) removeEntry(ctx context.Context, hash string) error {
	payload, err := s.request(ctx, "rm", url.Values{"targets[]": {hash}})
	if err != nil {
		return err
	}
	for _, removed := range payload.Removed {
		if removed == hash {
			return nil
		}
	}
	return model.Errorf("NATIVE_UNAVAILABLE", "KoKo elFinder did not confirm deletion")
}

// Write uploads bytes to a remote file. Uploads go to a temporary sibling
// first, then swap into place; overwrite=true keeps a backup until the new
// file is published and restores it if the swap fails.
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
	if exists && elfinderSymlink(existing) {
		return model.FileInfo{}, webSymlinkNotAllowed(cleaned)
	}
	if exists && existing.Mime == elfinderMimeDirectory {
		return model.FileInfo{}, model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; choose a file path", cleaned)
	}
	if exists && !overwrite {
		return model.FileInfo{}, model.Errorf("ALREADY_EXISTS", "remote path %s exists; set overwrite=true to replace it", cleaned)
	}
	tempName := "jumpover-" + rand.Text() + "-tmp"
	tempPath := remoteJoin(parentPath, tempName)
	info, hash, err := s.client.upload(ctx, s.client.connectorURL(s.assetID), parent.Hash, tempName, source, size, tempPath)
	if err != nil {
		return model.FileInfo{}, err
	}
	cleanupTemp := func() {
		_, _ = s.request(context.WithoutCancel(ctx), "rm", url.Values{"targets[]": {hash}})
	}
	if info.Name != tempName {
		cleanupTemp()
		return model.FileInfo{}, model.Errorf("NATIVE_UNAVAILABLE", "KoKo elFinder stored upload as %q instead of %q", info.Name, tempName)
	}
	if info.Size != size {
		cleanupTemp()
		return model.FileInfo{}, fmt.Errorf("upload %s: connector stored %d of %d bytes", cleaned, info.Size, size)
	}
	if err := ctx.Err(); err != nil {
		cleanupTemp()
		return model.FileInfo{}, err
	}
	existing, exists, err = s.findChild(ctx, parent, name)
	if err != nil {
		cleanupTemp()
		return model.FileInfo{}, err
	}
	if exists {
		if elfinderSymlink(existing) {
			cleanupTemp()
			return model.FileInfo{}, webSymlinkNotAllowed(cleaned)
		}
		if existing.Mime == elfinderMimeDirectory {
			cleanupTemp()
			return model.FileInfo{}, model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; choose a file path", cleaned)
		}
		if !overwrite {
			cleanupTemp()
			return model.FileInfo{}, model.Errorf("ALREADY_EXISTS", "remote path %s exists; set overwrite=true to replace it", cleaned)
		}
	}
	if exists {
		backupName := "jumpover-" + rand.Text() + "-bak"
		if err := s.renameEntry(ctx, existing.Hash, backupName); err != nil {
			cleanupTemp()
			return model.FileInfo{}, err
		}
		backup, found, err := s.findChild(ctx, parent, backupName)
		if err != nil {
			cleanupTemp()
			return model.FileInfo{}, err
		}
		if !found {
			cleanupTemp()
			return model.FileInfo{}, model.Errorf("NATIVE_UNAVAILABLE", "KoKo elFinder lost backup %s during upload swap", backupName)
		}
		if err := s.renameEntry(ctx, hash, name); err != nil {
			restoreErr := s.renameEntry(ctx, backup.Hash, name)
			cleanupTemp()
			if restoreErr != nil {
				return model.FileInfo{}, model.Errorf("NATIVE_UNAVAILABLE", "upload %s failed and backup %s could not be restored: %v", cleaned, backupName, restoreErr)
			}
			return model.FileInfo{}, err
		}
		if err := s.removeEntry(ctx, backup.Hash); err != nil {
			return model.FileInfo{}, model.Errorf("NATIVE_UNAVAILABLE", "upload %s succeeded but backup %s could not be removed: %v", cleaned, backupName, err)
		}
	} else if err := s.renameEntry(ctx, hash, name); err != nil {
		cleanupTemp()
		return model.FileInfo{}, err
	}
	final, err := s.resolve(ctx, cleaned)
	if err != nil {
		return model.FileInfo{}, err
	}
	return s.toFileInfo(final, cleaned), nil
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
	if _, exists, err := s.findChild(ctx, parent, remoteBaseName(cleaned)); err != nil {
		return err
	} else if exists {
		return model.Errorf("ALREADY_EXISTS", "remote path %s already exists", cleaned)
	}
	if _, err := s.request(ctx, "mkdir", url.Values{"target": {parent.Hash}, "name": {remoteBaseName(cleaned)}}); err != nil {
		return err
	}
	return nil
}

// Rename moves a path within the virtual root. Web rename cannot atomically
// replace an existing destination, so overwrite=true is rejected explicitly.
func (s *webFiles) Rename(ctx context.Context, raw, destination string, overwrite bool) error {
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
	if elfinderSymlink(entry) {
		return webSymlinkNotAllowed(source)
	}
	parent, err := s.resolve(ctx, remoteDirName(target))
	if err != nil {
		return err
	}
	if existing, exists, err := s.findChild(ctx, parent, remoteBaseName(target)); err != nil {
		return err
	} else if exists {
		if elfinderSymlink(existing) && overwrite {
			return webSymlinkNotAllowed(target)
		}
		if overwrite {
			return model.Errorf("NATIVE_UNAVAILABLE", "web transport cannot atomically overwrite rename destination %s; remove it explicitly first", target)
		}
		return model.Errorf("ALREADY_EXISTS", "rename destination %s exists; web transport does not support overwrite", target)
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
	if elfinderSymlink(entry) {
		return webSymlinkNotAllowed(cleaned)
	}
	if entry.Mime == elfinderMimeDirectory {
		if !recursive {
			return model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; set recursive=true to delete it and its contents", cleaned)
		}
		if err := s.validateRemovableTree(ctx, entry, cleaned); err != nil {
			return err
		}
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

func (s *webFiles) validateRemovableTree(ctx context.Context, entry elfinderEntry, fullPath string) error {
	if elfinderSymlink(entry) {
		return webSymlinkNotAllowed(fullPath)
	}
	if entry.Mime != elfinderMimeDirectory {
		return nil
	}
	_, children, err := s.openDirectory(ctx, entry)
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := s.validateRemovableTree(ctx, child, remoteJoin(fullPath, child.Name)); err != nil {
			return err
		}
	}
	return nil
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
	name := strings.ReplaceAll(strings.ReplaceAll(filename, "\\", "\\\\"), "\"", "\\\"")
	fmt.Fprintf(&header, "--%s\r\nContent-Disposition: form-data; name=\"upload[]\"; filename=\"%s\"\r\nContent-Type: application/octet-stream\r\n\r\n", boundary, name)
	trailer := "\r\n--" + boundary + "--\r\n"
	contentType := "multipart/form-data; boundary=" + boundary
	reader := io.MultiReader(strings.NewReader(header.String()), io.LimitReader(source, size), strings.NewReader(trailer))
	return contentType, reader
}

// decodeResponse parses one elFinder JSON reply.
func decodeResponse(payload []byte) (*elfinderResponse, error) {
	var response elfinderResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return nil, fmt.Errorf("decode KoKo elFinder JSON: %w", err)
	}
	if len(response.Error) > 0 {
		var buffer bytes.Buffer
		rendered := "<unprintable>"
		if err := json.Compact(&buffer, response.Error); err == nil {
			rendered = buffer.String()
		}
		if len(rendered) > 300 {
			rendered = rendered[:300]
		}
		return nil, model.Errorf("PERMISSION_DENIED", "KoKo elFinder command failed: %s", rendered)
	}
	return &response, nil
}

// Compile-time interface checks for both files transports.
var (
	_ model.Files    = (*webFiles)(nil)
	_ model.Files    = (*nativeFiles)(nil)
	_ model.Terminal = (*nativeTerminal)(nil)
	_ model.Terminal = (*webTerminal)(nil)
	_ model.Remote   = (*Factory)(nil)
)
