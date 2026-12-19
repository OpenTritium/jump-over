package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/OpenTritium/jump-over/internal/model"
)

func (e *Engine) Files(ctx context.Context, sessionID string, request model.FileRequest) (model.FileResult, error) {
	if request.WaitMS < 0 || request.WaitMS > model.MaxWaitMS {
		return model.FileResult{}, model.Errorf("INVALID_ARGUMENT", "wait_ms must be between 0 and %d", model.MaxWaitMS)
	}
	managed, err := e.live(sessionID)
	if err != nil {
		return model.FileResult{}, err
	}
	managed.mu.Lock()
	target := managed.snapshot.Target
	transport := managed.snapshot.Transport
	managed.mu.Unlock()
	result := model.FileResult{SessionID: sessionID, Account: target.Account.Username, Root: target.SFTPRoot, Transport: transport, Notice: "File operations use the session login account and the file channel's root. Shell sudo/su and cd do not change this file identity or path scope."}
	if err := checkProtocol(target, "sftp"); err != nil {
		return result, err
	}
	if action := fileActionPermission(request.Action); action != "" {
		if err := checkAccountAction(target, action); err != nil {
			return result, err
		}
	}
	if request.Path == "" {
		return result, model.Errorf("INVALID_ARGUMENT", "remote path is required")
	}
	switch request.Action {
	case "get", "put":
		if request.LocalPath == "" || !filepath.IsAbs(request.LocalPath) {
			return result, model.Errorf("INVALID_ARGUMENT", "local_path must be an absolute local file path")
		}
		operation, err := e.transfer(managed, request)
		if err != nil {
			return result, err
		}
		operation, err = e.Wait(ctx, sessionID, operation.ID, time.Duration(request.WaitMS)*time.Millisecond)
		result.Operation = &operation
		return result, err
	case "ls", "stat", "mkdir", "mv", "rm":
	default:
		return result, model.Errorf("INVALID_ARGUMENT", "unknown file action %q", request.Action)
	}
	if request.Action == "mv" && request.Destination == "" {
		return result, model.Errorf("INVALID_ARGUMENT", "rename destination is required")
	}
	if request.Action == "rm" && !request.Confirm {
		return result, model.Errorf("CONFIRM_REQUIRED", "deletion requires confirm=true")
	}
	managed.filesMu.Lock()
	defer managed.filesMu.Unlock()
	execute := func(files model.Files) error {
		switch request.Action {
		case "ls":
			if request.Recursive {
				entries, listErr := listTree(ctx, files, request.Path, 0)
				result.Files = entries
				return listErr
			}
			entries, listErr := files.List(ctx, request.Path)
			result.Files = entries
			return listErr
		case "stat":
			info, statErr := files.Stat(ctx, request.Path)
			if statErr == nil {
				result.File = &info
			}
			return statErr
		case "mkdir":
			return files.Mkdir(ctx, request.Path)
		case "mv":
			return files.Rename(ctx, request.Path, request.Destination, request.Overwrite)
		case "rm":
			return files.Remove(ctx, request.Path, request.Recursive)
		}
		return nil
	}
	retryable := request.Action == "ls" || request.Action == "stat"
	var operationErr error
	for attempt := 0; attempt < 2; attempt++ {
		files, channelErr := e.fileChannel(ctx, managed)
		if channelErr != nil {
			return result, channelErr
		}
		result.Transport = files.Transport()
		operationErr = execute(files)
		if operationErr == nil || !isFileChannelLost(operationErr) {
			break
		}
		e.discardFileChannel(managed, files)
		if !retryable || attempt == 1 {
			break
		}
		result.Files = nil
		result.File = nil
	}
	return result, operationErr
}

func (e *Engine) discardFileChannel(managed *managedSession, stale model.Files) {
	if stale == nil || managed.files != stale {
		return
	}
	_ = stale.Close()
	managed.files = nil
}

func isFileChannelLost(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var known *model.Error
	if errors.As(err, &known) {
		return known.Code == "SESSION_CLOSED"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "connection lost")
}

const maxListDepth = 64

func listTree(ctx context.Context, files model.Files, dir string, depth int) ([]model.FileInfo, error) {
	if depth > maxListDepth {
		return nil, model.Errorf("INVALID_ARGUMENT", "recursive listing exceeded %d directory levels", maxListDepth)
	}
	entries, err := files.List(ctx, dir)
	if err != nil {
		return nil, err
	}
	result := make([]model.FileInfo, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result = append(result, entry)
		if entry.Directory && !entry.Symlink {
			childPath := entry.Path
			if childPath == "" {
				childPath = joinRemote(path.Clean(dir), entry.Name)
			}
			children, err := listTree(ctx, files, childPath, depth+1)
			if err != nil {
				return nil, err
			}
			result = append(result, children...)
		}
	}
	return result, nil
}

// The caller holds filesMu for the channel's whole operation so close and
// reconnect never race a transfer. Each file connection has its own identity.
func (e *Engine) fileChannel(ctx context.Context, managed *managedSession) (model.Files, error) {
	managed.mu.Lock()
	state := managed.snapshot.State
	target := managed.snapshot.Target
	transport := managed.snapshot.Transport
	managed.mu.Unlock()
	if state == "closed" {
		return nil, model.Errorf("SESSION_CLOSED", "the session is closed; open a new one")
	}
	if managed.files != nil {
		return managed.files, nil
	}
	files, err := e.remote.OpenFiles(ctx, target, transport)
	if err != nil {
		return nil, err
	}
	managed.files = files
	return files, nil
}

func (e *Engine) transfer(managed *managedSession, request model.FileRequest) (model.Operation, error) {
	managed.mu.Lock()
	defer managed.mu.Unlock()
	if managed.snapshot.State == "closed" {
		return model.Operation{}, model.Errorf("SESSION_CLOSED", "the session is closed; open a new shell")
	}
	operation := model.Operation{ID: "o_" + rand.Text(), SessionID: managed.snapshot.ID, Kind: request.Action, State: "running", StartedAt: time.Now().UTC(), Notice: "Transfer paths are absolute within the file channel root; shell cwd and switched user do not apply."}
	transferContext, cancel := context.WithCancel(e.ctx)
	running := &runningOperation{snapshot: operation, cancel: cancel}
	event := model.Event{SessionID: operation.SessionID, OperationID: operation.ID, Type: "operation.started", Operation: &operation}
	if err := e.commit(nil, &operation, &event, ""); err != nil {
		cancel()
		return model.Operation{}, err
	}
	e.mu.Lock()
	e.operations[operation.ID] = running
	e.mu.Unlock()
	e.workers.Go(func() {
		defer cancel()
		managed.filesMu.Lock()
		files, transferErr := e.fileChannel(transferContext, managed)
		if transferErr == nil {
			for attempt := 0; ; attempt++ {
				if request.Action == "put" {
					transferErr = e.upload(transferContext, files, running, request)
					if transferErr != nil && isFileChannelLost(transferErr) {
						e.discardFileChannel(managed, files)
					}
					break
				}
				transferErr = e.download(transferContext, files, running, request)
				if transferErr == nil || attempt == 1 || transferContext.Err() != nil || !isFileChannelLost(transferErr) {
					if transferErr != nil && isFileChannelLost(transferErr) {
						e.discardFileChannel(managed, files)
					}
					break
				}
				e.discardFileChannel(managed, files)
				running.mu.Lock()
				running.snapshot.Transferred = 0
				running.mu.Unlock()
				files, transferErr = e.fileChannel(transferContext, managed)
				if transferErr != nil {
					break
				}
			}
		}
		managed.filesMu.Unlock()
		running.mu.Lock()
		now := time.Now().UTC()
		running.snapshot.FinishedAt = &now
		running.snapshot.State = "completed"
		if transferErr != nil {
			running.snapshot.State = "failed"
			if errors.Is(transferErr, context.Canceled) {
				running.snapshot.State = "cancelled"
			}
			running.snapshot.Error = model.PublicError(transferErr)
		}
		completed := running.snapshot
		running.mu.Unlock()
		running.closeDone()
		event := model.Event{SessionID: completed.SessionID, OperationID: completed.ID, Type: "operation." + completed.State, Operation: &completed}
		if err := e.commit(nil, &completed, &event, ""); err != nil {
			slog.Error("persist transfer completion", "operation_id", completed.ID, "error", err)
		}
		e.mu.Lock()
		delete(e.operations, completed.ID)
		e.mu.Unlock()
	})
	return operation, nil
}

// upload copies the local path to the remote destination. A directory is
// accepted only with recursive=true and its contents mirror the destination.
func (e *Engine) upload(ctx context.Context, files model.Files, running *runningOperation, request model.FileRequest) error {
	info, err := os.Lstat(request.LocalPath)
	if err != nil {
		return fmt.Errorf("stat upload source: %w", err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return model.Errorf("INVALID_ARGUMENT", "upload source %s is a symbolic link; upload regular files or directories only", request.LocalPath)
	}
	if info.IsDir() {
		if !request.Recursive {
			return model.Errorf("INVALID_ARGUMENT", "upload source %s is a directory; set recursive=true to upload its contents", request.LocalPath)
		}
		return e.uploadDirectory(ctx, files, running, request)
	}
	if !info.Mode().IsRegular() {
		return model.Errorf("INVALID_ARGUMENT", "upload source must be a regular file")
	}
	running.mu.Lock()
	running.snapshot.Total = info.Size()
	running.mu.Unlock()
	return e.uploadFile(ctx, files, running, request.LocalPath, request.Path, request.Overwrite, 0, info.Size())
}

func (e *Engine) uploadFile(ctx context.Context, files model.Files, running *runningOperation, localPath, remotePath string, overwrite bool, base, size int64) error {
	source, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open upload source: %w", err)
	}
	defer func() { _ = source.Close() }()
	reader := &progressReader{ctx: ctx, source: source, update: func(count int64) { e.progress(running, base+count) }}
	_, err = files.Write(ctx, remotePath, reader, size, overwrite)
	return err
}

type uploadEntry struct {
	localPath  string
	remotePath string
	size       int64
	directory  bool
}

func (e *Engine) uploadDirectory(ctx context.Context, files model.Files, running *runningOperation, request model.FileRequest) error {
	// Validate the entire local tree before any remote directory is created.
	entries, total, err := collectUploadTree(request.LocalPath, path.Clean(request.Path))
	if err != nil {
		return err
	}
	root, created, err := prepareRemoteRoot(ctx, files, request.Path)
	if err != nil {
		return err
	}
	running.mu.Lock()
	running.snapshot.Total = total
	running.mu.Unlock()
	cleanup := func() {
		if created {
			_ = files.Remove(context.WithoutCancel(ctx), root, true)
		}
	}
	var base int64
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			cleanup()
			return err
		}
		if entry.directory {
			if err := ensureRemoteDirectory(ctx, files, entry.remotePath); err != nil {
				cleanup()
				return err
			}
			continue
		}
		if err := e.uploadFile(ctx, files, running, entry.localPath, entry.remotePath, request.Overwrite, base, entry.size); err != nil {
			cleanup()
			return err
		}
		base += entry.size
	}
	return nil
}

// collectUploadTree walks a local directory once so totals are known before
// transfer starts and symlinks or device files are rejected up front.
func collectUploadTree(localRoot, remoteRoot string) ([]uploadEntry, int64, error) {
	var entries []uploadEntry
	var total int64
	err := filepath.WalkDir(localRoot, func(current string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(localRoot, current)
		if err != nil {
			return err
		}
		remotePath := remoteRoot
		if rel != "." {
			remotePath = joinRemote(remoteRoot, filepath.ToSlash(rel))
		}
		if entry.IsDir() {
			entries = append(entries, uploadEntry{localPath: current, remotePath: remotePath, directory: true})
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return model.Errorf("INVALID_ARGUMENT", "upload source %s is not a regular file or directory", current)
		}
		entries = append(entries, uploadEntry{localPath: current, remotePath: remotePath, size: info.Size()})
		total += info.Size()
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return entries, total, nil
}

// statRemote distinguishes an absent path from other stat failures.
func statRemote(ctx context.Context, files model.Files, remotePath string) (model.FileInfo, bool, error) {
	info, err := files.Stat(ctx, remotePath)
	if err == nil {
		return info, true, nil
	}
	var known *model.Error
	if errors.As(err, &known) && known.Code == "NOT_FOUND" {
		return model.FileInfo{}, false, nil
	}
	return model.FileInfo{}, false, err
}

// prepareRemoteRoot validates the destination through the file transport and
// creates it when absent. It returns the cleaned absolute path and whether
// this call created the root.
func prepareRemoteRoot(ctx context.Context, files model.Files, raw string) (string, bool, error) {
	info, exists, err := statRemote(ctx, files, raw)
	switch {
	case err != nil:
		return "", false, err
	case exists && info.Symlink:
		return "", false, model.Errorf("INVALID_ARGUMENT", "remote path %s is a symbolic link; refusing to follow it", raw)
	case exists && !info.Directory:
		return "", false, model.Errorf("INVALID_ARGUMENT", "remote path %s exists and is not a directory", raw)
	case exists:
		return path.Clean(raw), false, nil
	default:
		if err := files.Mkdir(ctx, raw); err != nil {
			return "", false, err
		}
		return path.Clean(raw), true, nil
	}
}

func ensureRemoteDirectory(ctx context.Context, files model.Files, remotePath string) error {
	info, exists, err := statRemote(ctx, files, remotePath)
	switch {
	case err != nil:
		return err
	case exists && info.Symlink:
		return model.Errorf("INVALID_ARGUMENT", "remote path %s is a symbolic link; refusing to follow it", remotePath)
	case exists && info.Directory:
		return nil
	case exists:
		return model.Errorf("INVALID_ARGUMENT", "remote path %s exists and is not a directory", remotePath)
	default:
		return files.Mkdir(ctx, remotePath)
	}
}

func (e *Engine) download(ctx context.Context, files model.Files, running *runningOperation, request model.FileRequest) error {
	if !request.Overwrite {
		if _, err := os.Lstat(request.LocalPath); err == nil {
			return model.Errorf("ALREADY_EXISTS", "local destination exists; use overwrite explicitly")
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("check download destination: %w", err)
		}
	}
	info, err := files.Stat(ctx, request.Path)
	if err != nil {
		return err
	}
	if info.Symlink {
		return model.Errorf("INVALID_ARGUMENT", "download source %s is a symbolic link; refusing to follow it", request.Path)
	}
	if info.Directory {
		if !request.Recursive {
			return model.Errorf("INVALID_ARGUMENT", "download source %s is a directory; set recursive=true to download its contents", request.Path)
		}
		return e.downloadDirectory(ctx, files, running, request, info)
	}
	running.mu.Lock()
	running.snapshot.Total = info.Size
	running.mu.Unlock()
	return e.downloadFile(ctx, files, running, request.Path, request.LocalPath, request.Overwrite, 0, info)
}

func parsePermissions(raw string) (fs.FileMode, bool) {
	if raw == "" {
		return 0, false
	}
	parsed, err := strconv.ParseUint(raw, 8, 32)
	if err != nil {
		return 0, false
	}
	return fs.FileMode(parsed).Perm(), true
}

func applyDownloadMetadata(path string, info model.FileInfo) error {
	if mode, ok := parsePermissions(info.Permissions); ok {
		if err := os.Chmod(path, mode); err != nil {
			return fmt.Errorf("apply permissions to %s: %w", path, err)
		}
	}
	if !info.ModifiedAt.IsZero() {
		if err := os.Chtimes(path, info.ModifiedAt, info.ModifiedAt); err != nil {
			return fmt.Errorf("apply modification time to %s: %w", path, err)
		}
	}
	return nil
}

func (e *Engine) downloadFile(ctx context.Context, files model.Files, running *runningOperation, remotePath, localPath string, overwrite bool, base int64, info model.FileInfo) error {
	source, err := files.Read(ctx, remotePath)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	destination, err := os.CreateTemp(filepath.Dir(localPath), ".jumpover-download-*")
	if err != nil {
		return fmt.Errorf("create download staging file: %w", err)
	}
	staging := destination.Name()
	defer func() { _ = os.Remove(staging) }()
	reader := &progressReader{ctx: ctx, source: source, update: func(count int64) { e.progress(running, base+count) }}
	copied, copyErr := io.Copy(destination, reader)
	closeErr := destination.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return fmt.Errorf("download file: %w", err)
	}
	if copied != info.Size {
		return fmt.Errorf("download file: transferred %d of %d bytes: %w", copied, info.Size, io.ErrUnexpectedEOF)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := applyDownloadMetadata(staging, info); err != nil {
		return err
	}
	if overwrite {
		if err := os.Rename(staging, localPath); err != nil {
			return fmt.Errorf("finish download: %w", err)
		}
	} else {
		// Both files share a directory/filesystem. Link is an atomic no-replace
		// publication, so an external creator cannot defeat overwrite=false.
		if err := os.Link(staging, localPath); err != nil {
			if errors.Is(err, os.ErrExist) {
				return model.Errorf("ALREADY_EXISTS", "local destination was created during download")
			}
			return fmt.Errorf("publish download without replacement: %w", err)
		}
	}
	return nil
}

func (e *Engine) downloadDirectory(ctx context.Context, files model.Files, running *runningOperation, request model.FileRequest, rootInfo model.FileInfo) error {
	root := path.Clean(request.Path)
	tree, total, err := collectRemoteTree(ctx, files, root, "")
	if err != nil {
		return err
	}
	localRoot := request.LocalPath
	if info, err := os.Lstat(localRoot); err == nil {
		if !info.IsDir() {
			return model.Errorf("INVALID_ARGUMENT", "local destination %s exists and is not a directory", localRoot)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(localRoot, 0o755); err != nil {
			return fmt.Errorf("create download directory: %w", err)
		}
	} else {
		return fmt.Errorf("check download destination: %w", err)
	}
	running.mu.Lock()
	running.snapshot.Total = total
	running.mu.Unlock()
	for _, dir := range tree.directories {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(localRoot, filepath.FromSlash(dir.rel)), 0o755); err != nil {
			return fmt.Errorf("create local directory: %w", err)
		}
	}
	var base int64
	for _, file := range tree.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		target := filepath.Join(localRoot, filepath.FromSlash(file.rel))
		if err := e.downloadFile(ctx, files, running, file.remote, target, request.Overwrite, base, file.info); err != nil {
			return err
		}
		base += file.size
	}
	// Apply directory metadata deepest-first so writing children does not
	// overwrite remote mtimes and read-only modes do not block extraction.
	directories := make([]remoteDirectory, 0, len(tree.directories)+1)
	directories = append(directories, remoteDirectory{rel: ".", info: rootInfo})
	directories = append(directories, tree.directories...)
	for index := len(directories) - 1; index >= 0; index-- {
		dir := directories[index]
		if err := ctx.Err(); err != nil {
			return err
		}
		local := localRoot
		if dir.rel != "." {
			local = filepath.Join(localRoot, filepath.FromSlash(dir.rel))
		}
		if err := applyDownloadMetadata(local, dir.info); err != nil {
			return err
		}
	}
	return nil
}

type remoteDirectory struct {
	rel  string
	info model.FileInfo
}

type remoteFile struct {
	remote string
	rel    string
	size   int64
	info   model.FileInfo
}

type remoteTree struct {
	directories []remoteDirectory
	files       []remoteFile
}

// collectRemoteTree lists the whole remote subtree before any local file is
// touched, so a mid-listing failure leaves no partial local tree behind.
func collectRemoteTree(ctx context.Context, files model.Files, remoteDir, relDir string) (remoteTree, int64, error) {
	var tree remoteTree
	var total int64
	children, err := files.List(ctx, remoteDir)
	if err != nil {
		return tree, 0, err
	}
	for _, child := range children {
		if err := ctx.Err(); err != nil {
			return tree, 0, err
		}
		name := child.Name
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
			return tree, 0, model.Errorf("PROTOCOL_ERROR", "remote listing returned an unsafe entry name %q", name)
		}
		rel := name
		if relDir != "" {
			rel = relDir + "/" + name
		}
		remote := joinRemote(remoteDir, name)
		if child.Symlink {
			return tree, 0, model.Errorf("INVALID_ARGUMENT", "remote path %s is a symbolic link; refusing to follow it", remote)
		}
		if child.Directory {
			tree.directories = append(tree.directories, remoteDirectory{rel: rel, info: child})
			subtree, subTotal, err := collectRemoteTree(ctx, files, remote, rel)
			if err != nil {
				return tree, 0, err
			}
			tree.directories = append(tree.directories, subtree.directories...)
			tree.files = append(tree.files, subtree.files...)
			total += subTotal
			continue
		}
		tree.files = append(tree.files, remoteFile{remote: remote, rel: rel, size: child.Size, info: child})
		total += child.Size
	}
	return tree, total, nil
}

// joinRemote appends a path fragment to a cleaned absolute remote directory.
func joinRemote(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

func (e *Engine) progress(running *runningOperation, transferred int64) {
	running.mu.Lock()
	running.snapshot.Transferred = transferred
	operation := running.snapshot
	running.mu.Unlock()
	event := model.Event{SessionID: operation.SessionID, OperationID: operation.ID, Type: "operation.progress", Operation: &operation}
	if err := e.commit(nil, &operation, &event, ""); err != nil {
		slog.Error("persist transfer progress", "operation_id", operation.ID, "error", err)
	}
}

type progressReader struct {
	ctx      context.Context
	source   io.Reader
	update   func(int64)
	count    int64
	reported int64
}

func (r *progressReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	count, err := r.source.Read(buffer)
	r.count += int64(count)
	if r.count-r.reported >= 256<<10 || err != nil {
		r.update(r.count)
		r.reported = r.count
	}
	return count, err
}
