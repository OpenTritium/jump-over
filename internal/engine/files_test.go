package engine

import (
	"context"
	"errors"
	"fmt"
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
		full := path.Join(cleaned, entry.Name())
		fullLocal := filepath.Join(local, entry.Name())
		info, err := os.Lstat(fullLocal)
		if err != nil {
			return nil, localRemoteError(full, err)
		}
		file := fileInfoFromLocal(entry.Name(), full, info)
		if file.Symlink {
			if target, readErr := os.Readlink(fullLocal); readErr == nil {
				file.LinkTarget = target
			}
		}
		files = append(files, file)
	}
	return files, nil
}

func fileInfoFromLocal(name, full string, info os.FileInfo) model.FileInfo {
	return model.FileInfo{
		Name:        name,
		Path:        full,
		Size:        info.Size(),
		Mode:        info.Mode().String(),
		Permissions: fmt.Sprintf("%04o", info.Mode().Perm()),
		Directory:   info.IsDir(),
		Symlink:     info.Mode()&os.ModeSymlink != 0,
		ModifiedAt:  info.ModTime().UTC(),
	}
}

func (l *localFiles) Stat(_ context.Context, raw string) (model.FileInfo, error) {
	cleaned := path.Clean(raw)
	local, err := l.resolve(cleaned)
	if err != nil {
		return model.FileInfo{}, err
	}
	info, err := os.Lstat(local)
	if err != nil {
		return model.FileInfo{}, localRemoteError(raw, err)
	}
	file := fileInfoFromLocal(path.Base(cleaned), cleaned, info)
	if file.Symlink {
		if target, readErr := os.Readlink(local); readErr == nil {
			file.LinkTarget = target
		}
	}
	return file, nil
}

func (l *localFiles) Read(_ context.Context, raw string) (io.ReadCloser, error) {
	local, err := l.resolve(raw)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(local)
	if err != nil {
		return nil, localRemoteError(raw, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, model.Errorf("INVALID_ARGUMENT", "remote path %s is a symbolic link; refusing to follow it", raw)
	}
	if info.IsDir() {
		return nil, model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; download a regular file", raw)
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
	if info, statErr := os.Lstat(local); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return model.FileInfo{}, model.Errorf("INVALID_ARGUMENT", "remote path %s is a symbolic link; refusing to follow it", raw)
		}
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
	if err := os.Mkdir(local, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return model.Errorf("ALREADY_EXISTS", "remote path %s already exists", raw)
		}
		return err
	}
	return nil
}

func (l *localFiles) Rename(_ context.Context, raw, destination string, overwrite bool) error {
	local, err := l.resolve(raw)
	if err != nil {
		return err
	}
	target, err := l.resolve(destination)
	if err != nil {
		return err
	}
	sourceInfo, err := os.Lstat(local)
	if err != nil {
		return localRemoteError(raw, err)
	}
	if sourceInfo.Mode()&os.ModeSymlink != 0 {
		return model.Errorf("INVALID_ARGUMENT", "remote path %s is a symbolic link; refusing to follow it", raw)
	}
	if targetInfo, statErr := os.Lstat(target); statErr == nil {
		if targetInfo.Mode()&os.ModeSymlink != 0 {
			return model.Errorf("INVALID_ARGUMENT", "remote path %s is a symbolic link; refusing to follow it", destination)
		}
		if !overwrite {
			return model.Errorf("ALREADY_EXISTS", "rename destination %s exists; set overwrite=true to replace it", destination)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if err := os.Rename(local, target); err != nil {
		return err
	}
	return nil
}

func (l *localFiles) Remove(_ context.Context, raw string, recursive bool) error {
	local, err := l.resolve(raw)
	if err != nil {
		return err
	}
	info, err := os.Lstat(local)
	if err != nil {
		return localRemoteError(raw, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return model.Errorf("INVALID_ARGUMENT", "remote path %s is a symbolic link; refusing to follow it", raw)
	}
	if info.IsDir() {
		if !recursive {
			return model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; set recursive=true to delete it and its contents", raw)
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

func TestUploadRejectsLocalSymlinksBeforeCreatingRemoteState(t *testing.T) {
	e, files := filesTestEngine(t)
	session := openTestShell(t, e, "")

	source := t.TempDir()
	writeFile(t, filepath.Join(source, "real.txt"), "real")
	if err := os.Symlink("real.txt", filepath.Join(source, "leak")); err != nil {
		t.Fatal(err)
	}
	operation := transferOperation(t, e, session.ID, model.FileRequest{Action: "put", Path: "/tree", LocalPath: source, Recursive: true, WaitMS: 3000})
	requireTransferFailure(t, operation, "INVALID_ARGUMENT")
	if _, err := files.Stat(t.Context(), "/tree"); err == nil || model.PublicError(err).Code != "NOT_FOUND" {
		t.Fatalf("rejected recursive upload created remote state: %v", err)
	}

	singleDir := t.TempDir()
	writeFile(t, filepath.Join(singleDir, "target.txt"), "target")
	link := filepath.Join(singleDir, "link.txt")
	if err := os.Symlink("target.txt", link); err != nil {
		t.Fatal(err)
	}
	operation = transferOperation(t, e, session.ID, model.FileRequest{Action: "put", Path: "/single", LocalPath: link, WaitMS: 3000})
	requireTransferFailure(t, operation, "INVALID_ARGUMENT")
	if _, err := files.Stat(t.Context(), "/single"); err == nil || model.PublicError(err).Code != "NOT_FOUND" {
		t.Fatalf("rejected single upload created remote state: %v", err)
	}
}

func TestRemoteSymlinksAreRejectedForGet(t *testing.T) {
	e, files := filesTestEngine(t)
	session := openTestShell(t, e, "")
	dest := filepath.Join(files.root, "dest")
	writeFile(t, filepath.Join(dest, "a.txt"), "alpha")
	if err := os.Symlink("a.txt", filepath.Join(dest, "leak")); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "out")
	operation := transferOperation(t, e, session.ID, model.FileRequest{Action: "get", Path: "/dest", LocalPath: out, Recursive: true, WaitMS: 3000})
	requireTransferFailure(t, operation, "INVALID_ARGUMENT")
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected recursive download created local state: %v", err)
	}
	single := filepath.Join(t.TempDir(), "leak")
	operation = transferOperation(t, e, session.ID, model.FileRequest{Action: "get", Path: "/dest/leak", LocalPath: single, WaitMS: 3000})
	requireTransferFailure(t, operation, "INVALID_ARGUMENT")
	if _, err := os.Lstat(single); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected single symlink download created local file: %v", err)
	}
}

func TestMoveOverwriteHonorsFlagAndMessage(t *testing.T) {
	e, files := filesTestEngine(t)
	session := openTestShell(t, e, "")
	writeFile(t, filepath.Join(files.root, "source.txt"), "new")
	writeFile(t, filepath.Join(files.root, "target.txt"), "old")

	_, err := e.Files(t.Context(), session.ID, model.FileRequest{Action: "mv", Path: "/source.txt", Destination: "/target.txt"})
	if err == nil || model.PublicError(err).Code != "ALREADY_EXISTS" || !strings.Contains(model.PublicError(err).Message, "overwrite=true") {
		t.Fatalf("rename collision error = %v, want ALREADY_EXISTS with overwrite guidance", err)
	}
	if _, err := e.Files(t.Context(), session.ID, model.FileRequest{Action: "mv", Path: "/source.txt", Destination: "/target.txt", Overwrite: true}); err != nil {
		t.Fatalf("overwrite rename failed: %v", err)
	}
	reader, err := files.Read(t.Context(), "/target.txt")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || string(data) != "new" {
		t.Fatalf("renamed content = %q, err=%v", data, err)
	}
	if _, err := files.Stat(t.Context(), "/source.txt"); err == nil || model.PublicError(err).Code != "NOT_FOUND" {
		t.Fatalf("source survived rename: %v", err)
	}
}

func TestDirectoryRemoveAndMkdirErrorSemantics(t *testing.T) {
	e, files := filesTestEngine(t)
	session := openTestShell(t, e, "")
	if _, err := e.Files(t.Context(), session.ID, model.FileRequest{Action: "mkdir", Path: "/dir"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Files(t.Context(), session.ID, model.FileRequest{Action: "mkdir", Path: "/dir"}); err == nil || model.PublicError(err).Code != "ALREADY_EXISTS" {
		t.Fatalf("duplicate mkdir error = %v, want ALREADY_EXISTS", err)
	}
	_, err := e.Files(t.Context(), session.ID, model.FileRequest{Action: "rm", Path: "/dir", Confirm: true})
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != "INVALID_ARGUMENT" || !strings.Contains(failure.Message, "recursive=true") {
		t.Fatalf("directory rm without recursive error = %v, want INVALID_ARGUMENT with recursive guidance", err)
	}
	if _, err := e.Files(t.Context(), session.ID, model.FileRequest{Action: "rm", Path: "/dir", Confirm: true, Recursive: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := files.Stat(t.Context(), "/dir"); err == nil || model.PublicError(err).Code != "NOT_FOUND" {
		t.Fatalf("directory survived recursive delete: %v", err)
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

func (u *unsafeNames) Rename(ctx context.Context, raw, destination string, overwrite bool) error {
	return u.files.Rename(ctx, raw, destination, overwrite)
}

func (u *unsafeNames) Remove(ctx context.Context, raw string, recursive bool) error {
	return u.files.Remove(ctx, raw, recursive)
}

func (u *unsafeNames) Close() error      { return nil }
func (u *unsafeNames) Transport() string { return "native" }
