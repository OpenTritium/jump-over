package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/OpenTritium/jump-over/internal/model"
)

func (e *Engine) Files(ctx context.Context, sessionID string, request model.FileRequest) (model.FileResult, error) {
	if request.WaitMS < 0 || request.WaitMS > 120000 {
		return model.FileResult{}, model.Errorf("INVALID_ARGUMENT", "wait_ms must be between 0 and 120000")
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
	managed.filesMu.Lock()
	defer managed.filesMu.Unlock()
	files, err := e.fileChannel(ctx, managed)
	if err != nil {
		return result, err
	}
	result.Transport = files.Transport()
	switch request.Action {
	case "ls":
		result.Files, err = files.List(ctx, request.Path)
	case "stat":
		var info model.FileInfo
		info, err = files.Stat(ctx, request.Path)
		if err == nil {
			result.File = &info
		}
	case "mkdir":
		err = files.Mkdir(ctx, request.Path)
	case "mv":
		if request.Destination == "" {
			return result, model.Errorf("INVALID_ARGUMENT", "rename destination is required")
		}
		err = files.Rename(ctx, request.Path, request.Destination)
	case "rm":
		if !request.Confirm {
			return result, model.Errorf("CONFIRM_REQUIRED", "deletion requires confirm=true")
		}
		err = files.Remove(ctx, request.Path, request.Recursive)
	}
	return result, err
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
	canonical := request
	canonical.WaitMS = 0
	canonical.RequestID = ""
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return model.Operation{}, err
	}
	digest := sha256.Sum256(encoded)
	hash := hex.EncodeToString(digest[:])
	previous, err := e.store.Request(managed.snapshot.ID, request.RequestID, hash)
	if err != nil {
		return model.Operation{}, err
	}
	if previous != nil {
		return *previous, nil
	}
	operation := model.Operation{ID: "o_" + rand.Text(), SessionID: managed.snapshot.ID, Kind: request.Action, State: "running", RequestID: request.RequestID, StartedAt: time.Now().UTC(), Notice: "Transfer paths are absolute within the file channel root; shell cwd and switched user do not apply."}
	transferContext, cancel := context.WithCancel(e.ctx)
	running := &runningOperation{snapshot: operation, cancel: cancel}
	event := model.Event{SessionID: operation.SessionID, OperationID: operation.ID, Type: "operation.started", Operation: &operation}
	if err := e.commit(nil, &operation, &event, hash); err != nil {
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
			if request.Action == "put" {
				transferErr = e.upload(transferContext, files, running, request)
			} else {
				transferErr = e.download(transferContext, files, running, request)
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

func (e *Engine) upload(ctx context.Context, files model.Files, running *runningOperation, request model.FileRequest) error {
	source, err := os.Open(request.LocalPath)
	if err != nil {
		return fmt.Errorf("open upload source: %w", err)
	}
	defer func() { _ = source.Close() }()
	info, err := source.Stat()
	if err != nil {
		return fmt.Errorf("stat upload source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return model.Errorf("INVALID_ARGUMENT", "upload source must be a regular file")
	}
	running.mu.Lock()
	running.snapshot.Total = info.Size()
	running.mu.Unlock()
	reader := &progressReader{ctx: ctx, source: source, update: func(count int64) { e.progress(running, count) }}
	_, err = files.Write(ctx, request.Path, reader, info.Size(), request.Overwrite)
	return err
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
	if info.Directory {
		return model.Errorf("INVALID_ARGUMENT", "download source must be a regular file")
	}
	running.mu.Lock()
	running.snapshot.Total = info.Size
	running.mu.Unlock()
	source, err := files.Read(ctx, request.Path)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	destination, err := os.CreateTemp(filepath.Dir(request.LocalPath), ".jumpover-download-*")
	if err != nil {
		return fmt.Errorf("create download staging file: %w", err)
	}
	staging := destination.Name()
	defer func() { _ = os.Remove(staging) }()
	reader := &progressReader{ctx: ctx, source: source, update: func(count int64) { e.progress(running, count) }}
	_, copyErr := io.Copy(destination, reader)
	closeErr := destination.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return fmt.Errorf("download file: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if request.Overwrite {
		if err := os.Rename(staging, request.LocalPath); err != nil {
			return fmt.Errorf("finish download: %w", err)
		}
	} else {
		// Both files share a directory/filesystem. Link is an atomic no-replace
		// publication, so an external creator cannot defeat overwrite=false.
		if err := os.Link(staging, request.LocalPath); err != nil {
			if errors.Is(err, os.ErrExist) {
				return model.Errorf("ALREADY_EXISTS", "local destination was created during download")
			}
			return fmt.Errorf("publish download without replacement: %w", err)
		}
	}
	return nil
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
