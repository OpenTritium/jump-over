package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
	"github.com/OpenTritium/jump-over/internal/store"
)

// localFiles is an in-test model.Files backed by a local directory so the
// engine's transfer logic is exercised without any network transport.
type localFiles struct {
	root string
}

func (l *localFiles) resolve(raw string) (string, error) {
	if raw == "" || !strings.HasPrefix(raw, "/") {
		return "", model.Errorf("INVALID_ARGUMENT", "remote path must be absolute")
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", model.Errorf("INVALID_ARGUMENT", "remote path must not contain '..' components")
		}
	}
	cleaned := path.Clean(raw)
	return filepath.Join(l.root, filepath.FromSlash(strings.TrimPrefix(cleaned, "/"))), nil
}

func localRemoteError(raw string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return model.Errorf("NOT_FOUND", "remote path %s does not exist", raw)
	}
	return err
}

func (l *localFiles) List(_ context.Context, raw string) ([]model.FileInfo, error) {
	cleaned := path.Clean(raw)
	local, err := l.resolve(cleaned)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(local)
	if err != nil {
		return nil, localRemoteError(raw, err)
	}
	files := make([]model.FileInfo, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		full := path.Join(cleaned, entry.Name())
		files = append(files, model.FileInfo{Name: entry.Name(), Path: full, Size: info.Size(), Mode: info.Mode().String(), Directory: info.IsDir(), ModifiedAt: info.ModTime().UTC()})
	}
	return files, nil
}

func (l *localFiles) Stat(_ context.Context, raw string) (model.FileInfo, error) {
	cleaned := path.Clean(raw)
	local, err := l.resolve(cleaned)
	if err != nil {
		return model.FileInfo{}, err
	}
	info, err := os.Stat(local)
	if err != nil {
		return model.FileInfo{}, localRemoteError(raw, err)
	}
	return model.FileInfo{Name: path.Base(cleaned), Path: cleaned, Size: info.Size(), Mode: info.Mode().String(), Directory: info.IsDir(), ModifiedAt: info.ModTime().UTC()}, nil
}

func (l *localFiles) Read(_ context.Context, raw string) (io.ReadCloser, error) {
	local, err := l.resolve(raw)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(local)
	if err != nil {
		return nil, localRemoteError(raw, err)
	}
	return file, nil
}

func (l *localFiles) Write(_ context.Context, raw string, source io.Reader, _ int64, overwrite bool) (model.FileInfo, error) {
	local, err := l.resolve(raw)
	if err != nil {
		return model.FileInfo{}, err
	}
	if info, statErr := os.Stat(local); statErr == nil {
		if info.IsDir() {
			return model.FileInfo{}, model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory", raw)
		}
		if !overwrite {
			return model.FileInfo{}, model.Errorf("ALREADY_EXISTS", "remote path %s exists; set overwrite=true to replace it", raw)
		}
	}
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return model.FileInfo{}, err
	}
	file, err := os.Create(local)
	if err != nil {
		return model.FileInfo{}, err
	}
	_, copyErr := io.Copy(file, source)
	closeErr := file.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return model.FileInfo{}, err
	}
	return l.Stat(context.Background(), raw)
}

func (l *localFiles) Mkdir(_ context.Context, raw string) error {
	local, err := l.resolve(raw)
	if err != nil {
		return err
	}
	return os.Mkdir(local, 0o755)
}

func (l *localFiles) Rename(_ context.Context, raw, destination string) error {
	local, err := l.resolve(raw)
	if err != nil {
		return err
	}
	target, err := l.resolve(destination)
	if err != nil {
		return err
	}
	return os.Rename(local, target)
}

func (l *localFiles) Remove(_ context.Context, raw string, recursive bool) error {
	local, err := l.resolve(raw)
	if err != nil {
		return err
	}
	info, err := os.Stat(local)
	if err != nil {
		return localRemoteError(raw, err)
	}
	if info.IsDir() {
		if !recursive {
			return model.Errorf("CONFIRM_REQUIRED", "remote path %s is a directory; set recursive=true", raw)
		}
		return os.RemoveAll(local)
	}
	return os.Remove(local)
}

func (l *localFiles) Close() error      { return nil }
func (l *localFiles) Transport() string { return "native" }

// localFilesRemote reuses the local shell terminal and plugs in localFiles.
type localFilesRemote struct {
	shellRemote
	files model.Files
}

func (r localFilesRemote) OpenFiles(context.Context, model.Target, string) (model.Files, error) {
	return r.files, nil
}

func filesTestEngine(t *testing.T) (*Engine, *localFiles) {
	t.Helper()
	files := &localFiles{root: t.TempDir()}
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	executor, err := New(t.Context(), cfg, database, shellGateway{}, localFilesRemote{files: files})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := executor.Close(); err != nil {
			t.Error(err)
		}
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	})
	return executor, files
}

func transferOperation(t *testing.T, e *Engine, session string, request model.FileRequest) model.Operation {
	t.Helper()
	result, err := e.Files(t.Context(), session, request)
	if err != nil {
		t.Fatalf("%s %s: %v", request.Action, request.Path, err)
	}
	if result.Operation == nil {
		t.Fatalf("%s %s returned no operation", request.Action, request.Path)
	}
	return *result.Operation
}

func requireTransferFailure(t *testing.T, operation model.Operation, code string) {
	t.Helper()
	if operation.State != "failed" || operation.Error == nil || operation.Error.Code != code {
		t.Fatalf("want failed %s, got state=%s error=%+v", code, operation.State, operation.Error)
	}
}

func writeFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRecursivePutAndGetMirrorDirectoryTree(t *testing.T) {
	e, _ := filesTestEngine(t)
	session := openTestShell(t, e, "")

	source := t.TempDir()
	writeFile(t, filepath.Join(source, "a.txt"), "alpha")
	writeFile(t, filepath.Join(source, "sub", "b.txt"), "bravo")
	writeFile(t, filepath.Join(source, "sub", "deep", "c.txt"), "charlie")
	if err := os.Mkdir(filepath.Join(source, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	put := transferOperation(t, e, session.ID, model.FileRequest{Action: "put", Path: "/dest", LocalPath: source, Recursive: true, WaitMS: 3000})
	if put.State != "completed" || put.Error != nil {
		t.Fatalf("recursive put failed: %+v", put)
	}
	if put.Total != int64(len("alpha")+len("bravo")+len("charlie")) || put.Transferred != put.Total {
		t.Fatalf("recursive put progress wrong: total=%d transferred=%d", put.Total, put.Transferred)
	}

	out := filepath.Join(t.TempDir(), "copy")
	get := transferOperation(t, e, session.ID, model.FileRequest{Action: "get", Path: "/dest", LocalPath: out, Recursive: true, WaitMS: 3000})
	if get.State != "completed" || get.Error != nil {
		t.Fatalf("recursive get failed: %+v", get)
	}
	if get.Total != put.Total || get.Transferred != get.Total {
		t.Fatalf("recursive get progress wrong: total=%d transferred=%d", get.Total, get.Transferred)
	}
	for name, want := range map[string]string{
		"a.txt":          "alpha",
		"sub/b.txt":      "bravo",
		"sub/deep/c.txt": "charlie",
	} {
		got, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(name)))
		if err != nil {
			t.Fatalf("downloaded %s: %v", name, err)
		}
		if string(got) != want {
			t.Fatalf("downloaded %s = %q, want %q", name, got, want)
		}
	}
	if info, err := os.Stat(filepath.Join(out, "empty")); err != nil || !info.IsDir() {
		t.Fatalf("empty directory was not recreated: info=%v err=%v", info, err)
	}
}

func TestDirectoryTransferGuards(t *testing.T) {
	e, _ := filesTestEngine(t)
	session := openTestShell(t, e, "")

	source := t.TempDir()
	writeFile(t, filepath.Join(source, "a.txt"), "alpha")

	// A directory source is refused without recursive.
	requireTransferFailure(t, transferOperation(t, e, session.ID, model.FileRequest{Action: "put", Path: "/dest", LocalPath: source, WaitMS: 3000}), "INVALID_ARGUMENT")

	first := transferOperation(t, e, session.ID, model.FileRequest{Action: "put", Path: "/dest", LocalPath: source, Recursive: true, WaitMS: 3000})
	if first.State != "completed" {
		t.Fatalf("first recursive put failed: %+v", first)
	}
	// Existing destination files are never replaced without overwrite.
	requireTransferFailure(t, transferOperation(t, e, session.ID, model.FileRequest{Action: "put", Path: "/dest", LocalPath: source, Recursive: true, WaitMS: 3000}), "ALREADY_EXISTS")

	writeFile(t, filepath.Join(source, "a.txt"), "replaced")
	replaced := transferOperation(t, e, session.ID, model.FileRequest{Action: "put", Path: "/dest", LocalPath: source, Recursive: true, Overwrite: true, WaitMS: 3000})
	if replaced.State != "completed" {
		t.Fatalf("overwrite recursive put failed: %+v", replaced)
	}

	// A directory remote source is refused without recursive.
	requireTransferFailure(t, transferOperation(t, e, session.ID, model.FileRequest{Action: "get", Path: "/dest", LocalPath: filepath.Join(t.TempDir(), "out"), WaitMS: 3000}), "INVALID_ARGUMENT")

	out := filepath.Join(t.TempDir(), "out")
	got := transferOperation(t, e, session.ID, model.FileRequest{Action: "get", Path: "/dest", LocalPath: out, Recursive: true, WaitMS: 3000})
	if got.State != "completed" {
		t.Fatalf("recursive get failed: %+v", got)
	}
	// Existing local destination directory is refused without overwrite.
	requireTransferFailure(t, transferOperation(t, e, session.ID, model.FileRequest{Action: "get", Path: "/dest", LocalPath: out, Recursive: true, WaitMS: 3000}), "ALREADY_EXISTS")

	data, err := os.ReadFile(filepath.Join(out, "a.txt"))
	if err != nil || string(data) != "replaced" {
		t.Fatalf("overwritten content not downloaded: %q err=%v", data, err)
	}
	merged := transferOperation(t, e, session.ID, model.FileRequest{Action: "get", Path: "/dest", LocalPath: out, Recursive: true, Overwrite: true, WaitMS: 3000})
	if merged.State != "completed" {
		t.Fatalf("overwrite recursive get failed: %+v", merged)
	}
}

func TestRecursiveDownloadRejectsUnsafeRemoteNames(t *testing.T) {
	e, files := filesTestEngine(t)
	session := openTestShell(t, e, "")
	dest := filepath.Join(files.root, "dest")
	writeFile(t, filepath.Join(dest, "a.txt"), "alpha")
	writeFile(t, filepath.Join(dest, "b.txt"), "bravo")

	// Shrink the source to one file and rename it so its entry name is ".."
	// via a real directory listing is impossible; corrupt List instead by
	// using a wrapper that sends an unsafe entry name.
	unsafe := unsafeNames{files: files}
	e.remote = localFilesRemote{files: &unsafe}
	operation := transferOperation(t, e, session.ID, model.FileRequest{Action: "get", Path: "/dest", LocalPath: filepath.Join(t.TempDir(), "out"), Recursive: true, WaitMS: 3000})
	requireTransferFailure(t, operation, "PROTOCOL_ERROR")
}

// unsafeNames rewrites the first entry name from a listing to an unsafe one.
type unsafeNames struct {
	files *localFiles
}

func (u *unsafeNames) List(ctx context.Context, raw string) ([]model.FileInfo, error) {
	entries, err := u.files.List(ctx, raw)
	if err != nil {
		return nil, err
	}
	if len(entries) > 0 {
		entries[0].Name = "../escape"
	}
	return entries, nil
}

func (u *unsafeNames) Stat(ctx context.Context, raw string) (model.FileInfo, error) {
	return u.files.Stat(ctx, raw)
}

func (u *unsafeNames) Read(ctx context.Context, raw string) (io.ReadCloser, error) {
	return u.files.Read(ctx, raw)
}

func (u *unsafeNames) Write(ctx context.Context, raw string, source io.Reader, size int64, overwrite bool) (model.FileInfo, error) {
	return u.files.Write(ctx, raw, source, size, overwrite)
}

func (u *unsafeNames) Mkdir(ctx context.Context, raw string) error { return u.files.Mkdir(ctx, raw) }

func (u *unsafeNames) Rename(ctx context.Context, raw, destination string) error {
	return u.files.Rename(ctx, raw, destination)
}

func (u *unsafeNames) Remove(ctx context.Context, raw string, recursive bool) error {
	return u.files.Remove(ctx, raw, recursive)
}

func (u *unsafeNames) Close() error      { return nil }
func (u *unsafeNames) Transport() string { return "native" }
