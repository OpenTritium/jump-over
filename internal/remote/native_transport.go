package remote

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/OpenTritium/jump-over/internal/model"
)

// nativeTerminal adapts one SSH session channel with PTY to model.Terminal.
// The connection outlives OpenTerminal's caller context: after the handshake
// succeeds nothing references that context anymore.
type nativeTerminal struct {
	endpoint *sshEndpoint
	session  *ssh.Session
	stdin    io.WriteCloser
	output   *io.PipeReader
	sink     *io.PipeWriter
	once     sync.Once
	mu       sync.Mutex
	writeMu  sync.Mutex
	closed   bool
	closedCh chan struct{}
}

// openNativeTerminal dials the gateway and requests an interactive PTY shell.
func (f *Factory) openNativeTerminal(ctx context.Context, target model.Target, columns, rows int) (model.Terminal, error) {
	endpoint, err := f.dialSSH(ctx, target, "ssh", "ssh_client")
	if err != nil {
		return nil, err
	}
	session, err := endpoint.client.NewSession()
	if err != nil {
		endpoint.teardown()
		return nil, fmt.Errorf("open native shell session: %w", err)
	}
	stdin, err := session.StdinPipe()
	if err != nil {
		_ = session.Close()
		endpoint.teardown()
		return nil, fmt.Errorf("open native shell stdin: %w", err)
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		_ = session.Close()
		endpoint.teardown()
		return nil, fmt.Errorf("open native shell stdout: %w", err)
	}
	stderr, err := session.StderrPipe()
	if err != nil {
		_ = session.Close()
		endpoint.teardown()
		return nil, fmt.Errorf("open native shell stderr: %w", err)
	}
	if err := session.RequestPty("xterm-256color", rows, columns, ssh.TerminalModes{
		ssh.TTY_OP_ISPEED: 115200,
		ssh.TTY_OP_OSPEED: 115200,
	}); err != nil {
		_ = session.Close()
		endpoint.teardown()
		return nil, fmt.Errorf("request native PTY: %w", err)
	}
	output, sink := io.Pipe()
	terminal := &nativeTerminal{endpoint: endpoint, session: session, stdin: stdin, output: output, sink: sink, closedCh: make(chan struct{})}
	var pumps sync.WaitGroup
	for _, source := range [2]io.Reader{stdout, stderr} {
		pumps.Go(func() { _, _ = io.Copy(sink, source) })
	}
	go func() { pumps.Wait(); _ = sink.Close() }()
	if err := session.Shell(); err != nil {
		_ = terminal.Close()
		return nil, fmt.Errorf("start native shell: %w", err)
	}
	go terminal.keepAliveLoop(f.keepAliveInterval, f.keepAliveTimeout)
	return terminal, nil
}

// keepAliveLoop probes the JumpServer gateway with the OpenSSH keepalive
// global request. A dead TCP connection otherwise leaves the PTY silent until
// the next command is written; closing the client surfaces it as EOF promptly.
func (t *nativeTerminal) keepAliveLoop(interval, timeout time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-t.closedCh:
			return
		case <-ticker.C:
		}
		replied := make(chan error, 1)
		go func() {
			_, _, err := t.endpoint.client.SendRequest("keepalive@openssh.com", true, nil)
			replied <- err
		}()
		select {
		case <-t.closedCh:
			return
		case err := <-replied:
			if err != nil {
				_ = t.endpoint.client.Close()
				return
			}
		case <-time.After(timeout):
			_ = t.endpoint.client.Close()
			return
		}
	}
}

// Read drains both SSH output streams concurrently; producer writes apply
// backpressure, and a remotely closed channel produces EOF after queued bytes.
func (t *nativeTerminal) Read(data []byte) (int, error) {
	count, err := t.output.Read(data)
	if errors.Is(err, io.ErrClosedPipe) {
		err = io.EOF
	}
	return count, err
}

// Write sends bytes to the shell stdin without interleaving partial writes.
func (t *nativeTerminal) Write(p []byte) (int, error) {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return 0, errors.New("native terminal closed")
	}
	written := 0
	for written < len(p) {
		count, err := t.stdin.Write(p[written:])
		written += count
		if err != nil {
			return written, fmt.Errorf("write native shell stdin: %w", err)
		}
	}
	return written, nil
}

// Resize updates the PTY dimensions, then forwards SIGWINCH so the shell and
// running programs observe the new size.
func (t *nativeTerminal) Resize(columns, rows int) error {
	if err := model.ValidateDimensions(columns, rows); err != nil {
		return err
	}
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return errors.New("native terminal closed")
	}
	if err := t.session.WindowChange(rows, columns); err != nil {
		return fmt.Errorf("resize native terminal: %w", err)
	}
	return nil
}

// Transport identifies the channel for the session snapshot.
func (t *nativeTerminal) Transport() string { return transportLabelNative }

// Close stops the shell, drops the connection, and expires the connection
// token. 404 responses during expiry are success: the token was consumed.
func (t *nativeTerminal) Close() error {
	t.once.Do(func() {
		t.mu.Lock()
		t.closed = true
		t.mu.Unlock()
		close(t.closedCh)
		_ = t.output.Close()
		_ = t.sink.Close()
		_ = t.stdin.Close()
		_ = t.session.Close()
		_ = t.endpoint.client.Close()
		t.endpoint.expire(t.endpoint.conn)
	})
	return nil
}

func (n *nativeFiles) Close() error {
	var result error
	n.once.Do(func() {
		result = n.client.Close()
		_ = n.endpoint.client.Close()
		n.endpoint.expire(n.endpoint.conn)
	})
	return result
}

// nativeFiles implements model.Files over the native SFTP subsystem.
type nativeFiles struct {
	endpoint  *sshEndpoint
	client    *sftp.Client
	once      sync.Once
	transport string
}

// openNativeFiles starts the SFTP subsystem with its own connection token so
// file identity stays bound to the login account, not the shell user.
func (f *Factory) openNativeFiles(ctx context.Context, target model.Target) (model.Files, error) {
	endpoint, err := f.dialSSH(ctx, target, "sftp", "sftp_client")
	if err != nil {
		return nil, err
	}
	client, err := sftp.NewClient(endpoint.client)
	if err != nil {
		endpoint.teardown()
		return nil, fmt.Errorf("start native SFTP subsystem: %w", scrubError(err))
	}
	return &nativeFiles{endpoint: endpoint, client: client, transport: transportLabelNative}, nil
}

func (n *nativeFiles) Transport() string { return n.transport }

func symlinkNotAllowed(path string) error {
	return model.Errorf("INVALID_ARGUMENT", "remote path %s is a symbolic link; refusing to follow it", path)
}

// symlinkTarget detects a symlink with ReadLink and returns its target. Some
// SFTP servers (including JumpServer's gateway) report target metadata for
// Lstat and directory listings, but still return the link target from
// ReadLink.
func (n *nativeFiles) symlinkTarget(path string) (string, bool, error) {
	target, err := n.client.ReadLink(path)
	if err == nil {
		return target, true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if status, ok := errors.AsType[*sftp.StatusError](err); ok {
		switch status.FxCode() {
		case sftp.ErrSSHFxBadMessage, sftp.ErrSSHFxFailure, sftp.ErrSSHFxNoSuchFile, sftp.ErrSSHFxOpUnsupported:
			return "", false, nil
		default:
			return "", false, convertSFTPError("readlink", path, err)
		}
	}
	// A ReadLink failure on a non-link is expected on some servers; transport
	// failures without a status code are handled by the operation that follows.
	return "", false, nil
}

func (n *nativeFiles) symlinkAt(path string) (bool, error) {
	_, ok, err := n.symlinkTarget(path)
	return ok, err
}

func (n *nativeFiles) pathLinkTarget(path string, info os.FileInfo) (bool, string, error) {
	if info.Mode()&os.ModeSymlink != 0 {
		target, ok, err := n.symlinkTarget(path)
		if err != nil {
			return true, "", err
		}
		if ok {
			return true, target, nil
		}
		return true, "", nil
	}
	target, ok, err := n.symlinkTarget(path)
	return ok, target, err
}

func (n *nativeFiles) pathIsSymlink(path string, info os.FileInfo) (bool, error) {
	symlink, _, err := n.pathLinkTarget(path, info)
	return symlink, err
}

func symlinkFileInfo(entry model.FileInfo) model.FileInfo {
	if entry.Symlink {
		return entry
	}
	entry.Symlink = true
	entry.Directory = false
	if len(entry.Mode) > 0 && entry.Mode[0] != 'L' && entry.Mode[0] != 'l' {
		entry.Mode = "L" + entry.Mode[1:]
	}
	return entry
}

// checkNoSymlinkComponents rejects any symlink in the path prefix. Lstat and
// ReadLink are both checked because some servers follow links in Lstat.
func (n *nativeFiles) checkNoSymlinkComponents(cleaned string, includeFinal bool) error {
	if cleaned == "/" {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	var prefix strings.Builder
	for index, part := range parts {
		prefix.WriteByte('/')
		prefix.WriteString(part)
		current := prefix.String()
		if index == len(parts)-1 && !includeFinal {
			break
		}
		info, err := n.client.Lstat(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return convertSFTPError("stat", current, err)
		}
		symlink, err := n.pathIsSymlink(current, info)
		if err != nil {
			return err
		}
		if symlink {
			return symlinkNotAllowed(current)
		}
	}
	return nil
}

// List returns entries of a directory inside the SFTP virtual root.
func (n *nativeFiles) List(ctx context.Context, raw string) ([]model.FileInfo, error) {
	cleaned, err := cleanRemotePath(raw)
	if err != nil {
		return nil, err
	}
	if err := n.checkNoSymlinkComponents(cleaned, true); err != nil {
		return nil, err
	}
	entries, err := n.client.ReadDirContext(ctx, cleaned)
	if err != nil {
		return nil, convertSFTPError("list", cleaned, err)
	}
	files := make([]model.FileInfo, 0, len(entries))
	for _, entry := range entries {
		fullPath := remoteJoin(cleaned, entry.Name())
		info, statErr := n.client.Lstat(fullPath)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				info = entry
			} else {
				return nil, convertSFTPError("stat", fullPath, statErr)
			}
		}
		file := fileInfoFromEntry(entry.Name(), fullPath, info)
		symlink, target, linkErr := n.pathLinkTarget(fullPath, info)
		if linkErr != nil {
			return nil, linkErr
		}
		if symlink {
			file = symlinkFileInfo(file)
			file.LinkTarget = target
		}
		files = append(files, file)
	}
	return files, nil
}

// Stat resolves one path's metadata without following a final symlink.
func (n *nativeFiles) Stat(ctx context.Context, raw string) (model.FileInfo, error) {
	cleaned, err := cleanRemotePath(raw)
	if err != nil {
		return model.FileInfo{}, err
	}
	if err := n.checkNoSymlinkComponents(cleaned, false); err != nil {
		return model.FileInfo{}, err
	}
	var info os.FileInfo
	if cleaned == "/" {
		info, err = n.client.Stat(cleaned)
	} else {
		info, err = n.client.Lstat(cleaned)
	}
	if err != nil {
		return model.FileInfo{}, convertSFTPError("stat", cleaned, err)
	}
	file := fileInfoFromEntry(remoteBaseName(cleaned), cleaned, info)
	if cleaned != "/" {
		symlink, target, linkErr := n.pathLinkTarget(cleaned, info)
		if linkErr != nil {
			return model.FileInfo{}, linkErr
		}
		if symlink {
			file = symlinkFileInfo(file)
			file.LinkTarget = target
		}
	}
	return file, nil
}

// Read opens a remote file for streaming. Closing the reader releases the
// remote handle; the reader observes ctx cancellation by closing its handle.
func (n *nativeFiles) Read(ctx context.Context, raw string) (io.ReadCloser, error) {
	cleaned, err := cleanRemotePath(raw)
	if err != nil {
		return nil, err
	}
	if err := n.checkNoSymlinkComponents(cleaned, true); err != nil {
		return nil, err
	}
	info, err := n.client.Lstat(cleaned)
	if err != nil {
		return nil, convertSFTPError("stat", cleaned, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, symlinkNotAllowed(cleaned)
	}
	if info.IsDir() {
		return nil, model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; download a regular file", cleaned)
	}
	file, err := n.client.Open(cleaned)
	if err != nil {
		return nil, convertSFTPError("open", cleaned, err)
	}
	return &cancellableReadCloser{ctx: ctx, file: file}, nil
}

func stagingRemotePath(directory, suffix string) string {
	return remoteJoin(directory, "jumpover-"+rand.Text()+"-"+suffix)
}

// Write streams bytes into a remote file through a temporary sibling so a
// failed or cancelled upload cannot destroy an existing destination. With
// overwrite=true the old file is moved aside and restored if the swap fails;
// JumpServer's SFTP gateway does not expose posix-rename, so the standard
// SFTP rename path is used for the swap.
func (n *nativeFiles) Write(ctx context.Context, raw string, source io.Reader, size int64, overwrite bool) (model.FileInfo, error) {
	cleaned, err := cleanRemotePath(raw)
	if err != nil {
		return model.FileInfo{}, err
	}
	if cleaned == "/" {
		return model.FileInfo{}, model.Errorf("INVALID_ARGUMENT", "remote file path is required")
	}
	if err := n.checkNoSymlinkComponents(cleaned, false); err != nil {
		return model.FileInfo{}, err
	}
	// Check ReadLink before Lstat so a broken symlink cannot be mistaken for
	// a missing destination and followed by O_CREATE.
	symlink, linkErr := n.symlinkAt(cleaned)
	if linkErr != nil {
		return model.FileInfo{}, linkErr
	}
	if symlink {
		return model.FileInfo{}, symlinkNotAllowed(cleaned)
	}
	info, statErr := n.client.Lstat(cleaned)
	switch {
	case statErr == nil:
		symlink, linkErr := n.pathIsSymlink(cleaned, info)
		if linkErr != nil {
			return model.FileInfo{}, linkErr
		}
		if symlink {
			return model.FileInfo{}, symlinkNotAllowed(cleaned)
		}
		if info.IsDir() {
			return model.FileInfo{}, model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; choose a file path", cleaned)
		}
		if !overwrite {
			return model.FileInfo{}, model.Errorf("ALREADY_EXISTS", "remote path %s exists; set overwrite=true to replace it", cleaned)
		}
	case !errors.Is(statErr, os.ErrNotExist):
		return model.FileInfo{}, convertSFTPError("stat", cleaned, statErr)
	}
	directory := remoteDirName(cleaned)
	stage := stagingRemotePath(directory, "tmp")
	file, err := n.client.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return model.FileInfo{}, convertSFTPError("open", cleaned, err)
	}
	written, copyErr := copyWithContext(ctx, file, source)
	closeErr := file.Close()
	cleanupStage := func() { _ = n.client.Remove(stage) }
	if err := errors.Join(copyErr, closeErr); err != nil {
		cleanupStage()
		if errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, sftp.ErrSSHFxNoConnection) {
			return model.FileInfo{}, model.Errorf("SESSION_CLOSED", "the SFTP channel lost its connection during upload of %s", cleaned)
		}
		return model.FileInfo{}, fmt.Errorf("upload %s: %w", cleaned, err)
	}
	if written != size {
		cleanupStage()
		return model.FileInfo{}, fmt.Errorf("upload %s: transferred %d of %d bytes", cleaned, written, size)
	}
	if err := ctx.Err(); err != nil {
		cleanupStage()
		return model.FileInfo{}, err
	}
	current, recheckErr := n.client.Lstat(cleaned)
	if recheckErr != nil && !errors.Is(recheckErr, os.ErrNotExist) {
		cleanupStage()
		return model.FileInfo{}, convertSFTPError("stat", cleaned, recheckErr)
	}
	if recheckErr == nil {
		symlink, linkErr := n.pathIsSymlink(cleaned, current)
		if linkErr != nil {
			cleanupStage()
			return model.FileInfo{}, linkErr
		}
		if symlink {
			cleanupStage()
			return model.FileInfo{}, symlinkNotAllowed(cleaned)
		}
		if current.IsDir() {
			cleanupStage()
			return model.FileInfo{}, model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; choose a file path", cleaned)
		}
		if !overwrite {
			cleanupStage()
			return model.FileInfo{}, model.Errorf("ALREADY_EXISTS", "remote path %s exists; set overwrite=true to replace it", cleaned)
		}
	}
	if recheckErr == nil {
		backup := stagingRemotePath(directory, "bak")
		if err := n.client.Rename(cleaned, backup); err != nil {
			cleanupStage()
			return model.FileInfo{}, convertSFTPError("rename", cleaned, err)
		}
		if err := n.client.Rename(stage, cleaned); err != nil {
			restoreErr := n.client.Rename(backup, cleaned)
			cleanupStage()
			if restoreErr != nil {
				return model.FileInfo{}, model.Errorf("NATIVE_UNAVAILABLE", "upload %s failed and original file could not be restored from %s: %v", cleaned, backup, restoreErr)
			}
			return model.FileInfo{}, convertSFTPError("rename", cleaned, err)
		}
		if err := n.client.Remove(backup); err != nil {
			return model.FileInfo{}, model.Errorf("NATIVE_UNAVAILABLE", "upload %s succeeded but backup %s could not be removed: %v", cleaned, backup, err)
		}
	} else if err := n.client.Rename(stage, cleaned); err != nil {
		cleanupStage()
		return model.FileInfo{}, convertSFTPError("rename", cleaned, err)
	}
	info, err = n.client.Lstat(cleaned)
	if err != nil {
		return model.FileInfo{}, convertSFTPError("stat", cleaned, err)
	}
	return fileInfoFromEntry(remoteBaseName(cleaned), cleaned, info), nil
}

// Mkdir creates a directory; intermediate components must already exist.
func (n *nativeFiles) Mkdir(ctx context.Context, raw string) error {
	cleaned, err := cleanRemotePath(raw)
	if err != nil {
		return err
	}
	if cleaned == "/" {
		return model.Errorf("ALREADY_EXISTS", "remote root directory already exists")
	}
	if err := n.checkNoSymlinkComponents(cleaned, false); err != nil {
		return err
	}
	if symlink, linkErr := n.symlinkAt(cleaned); linkErr != nil {
		return linkErr
	} else if symlink {
		return model.Errorf("ALREADY_EXISTS", "remote path %s already exists", cleaned)
	}
	_, statErr := n.client.Lstat(cleaned)
	switch {
	case statErr == nil:
		return model.Errorf("ALREADY_EXISTS", "remote path %s already exists", cleaned)
	case !errors.Is(statErr, os.ErrNotExist):
		return convertSFTPError("stat", cleaned, statErr)
	}
	if err := n.client.Mkdir(cleaned); err != nil {
		return convertSFTPError("mkdir", cleaned, err)
	}
	return nil
}

// Rename moves one path. Without overwrite the destination must not exist;
// with overwrite the server's POSIX rename extension replaces atomically.
// Servers without that extension get an explicit error instead of a
// destructive remove-then-rename fallback.
func (n *nativeFiles) Rename(ctx context.Context, raw, destination string, overwrite bool) error {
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
	if source == target {
		return nil
	}
	if err := n.checkNoSymlinkComponents(source, false); err != nil {
		return err
	}
	sourceInfo, err := n.client.Lstat(source)
	if err != nil {
		return convertSFTPError("stat", source, err)
	}
	if symlink, linkErr := n.pathIsSymlink(source, sourceInfo); linkErr != nil {
		return linkErr
	} else if symlink {
		return symlinkNotAllowed(source)
	}
	if err := n.checkNoSymlinkComponents(target, false); err != nil {
		return err
	}
	targetInfo, statErr := n.client.Lstat(target)
	switch {
	case statErr == nil:
		if symlink, linkErr := n.pathIsSymlink(target, targetInfo); linkErr != nil {
			return linkErr
		} else if symlink {
			return symlinkNotAllowed(target)
		}
		if !overwrite {
			return model.Errorf("ALREADY_EXISTS", "rename destination %s exists; set overwrite=true to replace it", target)
		}
		if _, supported := n.client.HasExtension("posix-rename@openssh.com"); !supported {
			return model.Errorf("NATIVE_UNAVAILABLE", "SFTP server does not support atomic rename overwrite (posix-rename); remove destination explicitly first")
		}
		if err := n.client.PosixRename(source, target); err != nil {
			return model.Errorf("NATIVE_UNAVAILABLE", "rename destination %s exists and the SFTP server rejected atomic overwrite; remove it explicitly first", target)
		}
		return nil
	case !errors.Is(statErr, os.ErrNotExist):
		return convertSFTPError("stat", target, statErr)
	}
	if err := n.client.Rename(source, target); err != nil {
		return convertSFTPError("rename", source, err)
	}
	return nil
}

// Remove deletes a file or, with recursive=true, a directory subtree. It
// refuses to follow symlinks and validates the tree before deleting anything.
func (n *nativeFiles) Remove(ctx context.Context, raw string, recursive bool) error {
	cleaned, err := cleanRemotePath(raw)
	if err != nil {
		return err
	}
	if cleaned == "/" {
		return model.Errorf("INVALID_ARGUMENT", "the remote root cannot be deleted")
	}
	if err := n.checkNoSymlinkComponents(cleaned, false); err != nil {
		return err
	}
	if symlink, linkErr := n.symlinkAt(cleaned); linkErr != nil {
		return linkErr
	} else if symlink {
		return symlinkNotAllowed(cleaned)
	}
	info, err := n.client.Lstat(cleaned)
	if err != nil {
		return convertSFTPError("stat", cleaned, err)
	}
	if symlink, linkErr := n.pathIsSymlink(cleaned, info); linkErr != nil {
		return linkErr
	} else if symlink {
		return symlinkNotAllowed(cleaned)
	}
	if !info.IsDir() {
		if err := n.client.Remove(cleaned); err != nil {
			return convertSFTPError("remove", cleaned, err)
		}
		return nil
	}
	if !recursive {
		return model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; set recursive=true to delete it and its contents", cleaned)
	}
	if err := n.validateRemovableTree(ctx, cleaned); err != nil {
		return err
	}
	return n.removeTree(ctx, cleaned)
}

func (n *nativeFiles) validateRemovableTree(ctx context.Context, cleaned string) error {
	info, err := n.client.Lstat(cleaned)
	if err != nil {
		return convertSFTPError("stat", cleaned, err)
	}
	if symlink, linkErr := n.pathIsSymlink(cleaned, info); linkErr != nil {
		return linkErr
	} else if symlink {
		return symlinkNotAllowed(cleaned)
	}
	if !info.IsDir() {
		return nil
	}
	entries, err := n.client.ReadDirContext(ctx, cleaned)
	if err != nil {
		return convertSFTPError("list", cleaned, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
			return model.Errorf("PROTOCOL_ERROR", "remote listing returned an unsafe entry name %q", name)
		}
		if err := n.validateRemovableTree(ctx, remoteJoin(cleaned, name)); err != nil {
			return err
		}
	}
	return nil
}

func (n *nativeFiles) removeTree(ctx context.Context, cleaned string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := n.client.Lstat(cleaned)
	if err != nil {
		return convertSFTPError("stat", cleaned, err)
	}
	if symlink, linkErr := n.pathIsSymlink(cleaned, info); linkErr != nil {
		return linkErr
	} else if symlink {
		return symlinkNotAllowed(cleaned)
	}
	if !info.IsDir() {
		if err := n.client.Remove(cleaned); err != nil {
			return convertSFTPError("remove", cleaned, err)
		}
		return nil
	}
	entries, err := n.client.ReadDirContext(ctx, cleaned)
	if err != nil {
		return convertSFTPError("list", cleaned, err)
	}
	for _, entry := range entries {
		if err := n.removeTree(ctx, remoteJoin(cleaned, entry.Name())); err != nil {
			return err
		}
	}
	if err := n.client.RemoveDirectory(cleaned); err != nil {
		return convertSFTPError("remove", cleaned, err)
	}
	return nil
}

// cancellableReadCloser wraps an sftp.File so context cancellation and Close
// both end streaming promptly without tearing down the whole client.
type cancellableReadCloser struct {
	ctx  context.Context
	file *sftp.File
	once sync.Once
}

func (r *cancellableReadCloser) Read(p []byte) (int, error) {
	select {
	case <-r.ctx.Done():
		r.Close()
		return 0, r.ctx.Err()
	default:
	}
	count, err := r.file.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.Close()
	}
	return count, err
}

// Close releases the remote handle. Read observes ctx cancellation only
// between packets, so a cancelled transfer also closes the handle promptly.
func (r *cancellableReadCloser) Close() error {
	var result error
	r.once.Do(func() { result = r.file.Close() })
	return result
}

// copyWithContext streams source into writer, aborting promptly on ctx end.
func copyWithContext(ctx context.Context, writer io.Writer, source io.Reader) (int64, error) {
	buffer := make([]byte, copyChunkSize)
	var total int64
	for {
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		default:
		}
		readCount, readErr := source.Read(buffer)
		if readCount > 0 {
			written, writeErr := writer.Write(buffer[:readCount])
			total += int64(written)
			if writeErr != nil {
				return total, writeErr
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return total, nil
			}
			return total, readErr
		}
	}
}

// convertSFTPError maps transport failures onto structured errors.
func convertSFTPError(op, path string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return model.Errorf("NOT_FOUND", "remote path %s does not exist", path)
	}
	if errors.Is(err, os.ErrExist) {
		return model.Errorf("ALREADY_EXISTS", "remote path %s already exists", path)
	}
	if status, ok := errors.AsType[*sftp.StatusError](err); ok {
		switch status.FxCode() {
		case sftp.ErrSSHFxPermissionDenied:
			return model.Errorf("PERMISSION_DENIED", "remote %s of %s was denied", op, path)
		case sftp.ErrSSHFxNoSuchFile:
			return model.Errorf("NOT_FOUND", "remote path %s does not exist", path)
		case sftp.ErrSSHFxBadMessage:
			return model.Errorf("INVALID_ARGUMENT", "remote %s of %s failed: bad message", op, path)
		case sftp.ErrSSHFxNoConnection, sftp.ErrSSHFxConnectionLost:
			return model.Errorf("SESSION_CLOSED", "the SFTP channel lost its connection during %s", op)
		}
	}
	if errors.Is(err, sftp.ErrSSHFxConnectionLost) {
		return model.Errorf("SESSION_CLOSED", "the SFTP channel lost its connection during %s", op)
	}
	if errors.Is(err, sftp.ErrSSHFxOpUnsupported) {
		return model.Errorf("NATIVE_UNAVAILABLE", "remote server rejected %s of %s", op, path)
	}
	return fmt.Errorf("remote %s of %s: %w", op, path, err)
}

// fileInfoFromEntry converts an os.FileInfo to the wire representation.
func fileInfoFromEntry(name, fullPath string, info os.FileInfo) model.FileInfo {
	entry := model.FileInfo{
		Name:        name,
		Path:        fullPath,
		Size:        info.Size(),
		Mode:        info.Mode().String(),
		Permissions: fmt.Sprintf("%04o", info.Mode().Perm()),
		Directory:   info.IsDir(),
		Symlink:     info.Mode()&os.ModeSymlink != 0,
		ModifiedAt:  info.ModTime().UTC(),
	}
	return entry
}
