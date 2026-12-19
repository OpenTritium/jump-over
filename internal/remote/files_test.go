package remote

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/OpenTritium/jump-over/internal/model"
)

// startStubSFTP runs an in-process SSH server exposing the host filesystem
// through the SFTP subsystem so native file semantics are tested end-to-end.
func startStubSFTP(t *testing.T) (string, int) {
	t.Helper()
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	serverConfig := &ssh.ServerConfig{
		PasswordCallback: func(conn ssh.ConnMetadata, candidate []byte) (*ssh.Permissions, error) {
			if conn.User() == "JMS-token-id" && string(candidate) == "tokenvalue" {
				return nil, nil
			}
			return nil, fmt.Errorf("password rejected for %q", conn.User())
		},
	}
	serverConfig.AddHostKey(signer)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveStubSFTP(conn, serverConfig)
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	host, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port := 0
	if _, err := fmt.Sscanf(portText, "%d", &port); err != nil {
		t.Fatal(err)
	}
	return host, port
}

func serveStubSFTP(conn net.Conn, serverConfig *ssh.ServerConfig) {
	serverConn, channels, requests, err := ssh.NewServerConn(conn, serverConfig)
	if err != nil {
		_ = conn.Close()
		return
	}
	defer serverConn.Close()
	go ssh.DiscardRequests(requests)
	for newChannel := range channels {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		channel, channelRequests, err := newChannel.Accept()
		if err != nil {
			return
		}
		go func() {
			for request := range channelRequests {
				if request.Type == "subsystem" {
					var payload struct{ Name string }
					if err := ssh.Unmarshal(request.Payload, &payload); err == nil && payload.Name == "sftp" {
						_ = request.Reply(true, nil)
						server, err := sftp.NewServer(channel)
						if err == nil {
							_ = server.Serve()
							_ = server.Close()
						}
						_ = channel.Close()
						return
					}
				}
				if request.WantReply {
					_ = request.Reply(false, nil)
				}
			}
			_ = channel.Close()
		}()
	}
}

func openStubSFTPFiles(t *testing.T) model.Files {
	t.Helper()
	host, port := startStubSFTP(t)
	gateway := &stubGateway{connection: func(string, string) (model.Connection, error) {
		return model.Connection{Host: host, Port: port, Username: "JMS-token-id", Password: "tokenvalue", TokenID: "token-id"}, nil
	}}
	factory, _ := newTestFactory(t, gateway)
	files, err := factory.OpenFiles(t.Context(), testTarget(), "native")
	if err != nil {
		t.Fatalf("open native SFTP: %v", err)
	}
	t.Cleanup(func() { _ = files.Close() })
	return files
}

func requireErrorCode(t *testing.T, err error, code string, fragments ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("got nil error, want %s", code)
	}
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
	for _, fragment := range fragments {
		if !strings.Contains(failure.Message, fragment) {
			t.Fatalf("error %q does not contain %q", failure.Message, fragment)
		}
	}
}

func TestNativeFilesRejectsSymlinkTraversal(t *testing.T) {
	files := openStubSFTPFiles(t)
	ctx := t.Context()
	root := t.TempDir()
	writeLocal := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(root, "target.txt")
	writeLocal(target, "original")
	link := filepath.Join(root, "link.txt")
	if err := os.Symlink("target.txt", link); err != nil {
		t.Fatal(err)
	}
	targetDir := filepath.Join(root, "targetdir")
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(targetDir, "marker")
	writeLocal(marker, "keep")
	dirLink := filepath.Join(root, "linkdir")
	if err := os.Symlink("targetdir", dirLink); err != nil {
		t.Fatal(err)
	}

	entries, err := files.List(ctx, root)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	found := false
	for _, entry := range entries {
		if entry.Name == "link.txt" {
			found = true
			if !entry.Symlink || entry.Directory || !strings.Contains(strings.ToLower(entry.Mode), "l") || entry.LinkTarget != "target.txt" {
				t.Fatalf("symlink listing lost link metadata: %+v", entry)
			}
		}
	}
	if !found {
		t.Fatal("symlink missing from listing")
	}
	info, err := files.Stat(ctx, link)
	if err != nil || !info.Symlink || info.Directory || info.LinkTarget != "target.txt" {
		t.Fatalf("symlink stat = %+v, err=%v", info, err)
	}

	requireErrorCode(t, func() error { _, err := files.Read(ctx, link); return err }(), "INVALID_ARGUMENT")
	requireErrorCode(t, func() error {
		_, err := files.Write(ctx, link, strings.NewReader("PAYLOAD"), int64(len("PAYLOAD")), true)
		return err
	}(), "INVALID_ARGUMENT")
	if data, err := os.ReadFile(target); err != nil || string(data) != "original" {
		t.Fatalf("write through symlink changed target: %q err=%v", data, err)
	}
	requireErrorCode(t, func() error {
		_, err := files.Write(ctx, filepath.Join(dirLink, "new.txt"), strings.NewReader("x"), 1, false)
		return err
	}(), "INVALID_ARGUMENT")
	if _, err := os.Stat(filepath.Join(targetDir, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("write through directory symlink created target: %v", err)
	}
	requireErrorCode(t, files.Remove(ctx, link, false), "INVALID_ARGUMENT")
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("removing symlink removed target: %v", err)
	}
	requireErrorCode(t, files.Remove(ctx, dirLink, true), "INVALID_ARGUMENT")
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("recursive remove followed directory symlink: %q err=%v", data, err)
	}
	broken := filepath.Join(root, "broken.txt")
	if err := os.Symlink("missing.txt", broken); err != nil {
		t.Fatal(err)
	}
	requireErrorCode(t, func() error {
		_, err := files.Write(ctx, broken, strings.NewReader("PAYLOAD"), int64(len("PAYLOAD")), true)
		return err
	}(), "INVALID_ARGUMENT")
	if _, err := os.Lstat(filepath.Join(root, "missing.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("write through broken symlink created target: %v", err)
	}
}

func TestNativeFilesAtomicOverwriteKeepsOriginalUntilPublish(t *testing.T) {
	files := openStubSFTPFiles(t)
	ctx := t.Context()
	root := t.TempDir()
	target := filepath.Join(root, "target.txt")
	if err := os.WriteFile(target, []byte("original"), 0o640); err != nil {
		t.Fatal(err)
	}

	// A short body with a larger advertised size fails after the temp file is
	// written; the existing destination must remain untouched.
	_, err := files.Write(ctx, target, strings.NewReader("partial"), 100, true)
	if err == nil {
		t.Fatal("short upload unexpectedly succeeded")
	}
	if data, readErr := os.ReadFile(target); readErr != nil || string(data) != "original" {
		t.Fatalf("failed overwrite damaged original: %q err=%v", data, readErr)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "target.txt" {
		t.Fatalf("failed overwrite left staging files: %+v", entries)
	}

	_, err = files.Write(ctx, target, strings.NewReader("replacement"), int64(len("replacement")), true)
	if err != nil {
		t.Fatalf("overwrite upload: %v", err)
	}
	if data, readErr := os.ReadFile(target); readErr != nil || string(data) != "replacement" {
		t.Fatalf("overwritten content = %q err=%v", data, readErr)
	}
	entries, err = os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "target.txt" {
		t.Fatalf("successful overwrite left temp/backup files: %+v", entries)
	}

	_, err = files.Write(ctx, target, strings.NewReader("nope"), int64(len("nope")), false)
	requireErrorCode(t, err, "ALREADY_EXISTS", "overwrite=true")
	if data, readErr := os.ReadFile(target); readErr != nil || string(data) != "replacement" {
		t.Fatalf("no-overwrite upload changed target: %q err=%v", data, readErr)
	}
}

func TestNativeFilesNewUploadAndPermissions(t *testing.T) {
	files := openStubSFTPFiles(t)
	ctx := t.Context()
	root := t.TempDir()
	target := filepath.Join(root, "new.txt")
	info, err := files.Write(ctx, target, strings.NewReader("new"), int64(len("new")), false)
	if err != nil {
		t.Fatalf("new upload: %v", err)
	}
	if info.Name != "new.txt" || info.Size != 3 || info.Permissions == "" {
		t.Fatalf("new upload metadata = %+v", info)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "new" {
		t.Fatalf("new upload content = %q err=%v", data, err)
	}
}

func TestConvertSFTPConnectionLossIsStructured(t *testing.T) {
	err := convertSFTPError("stat", "/x", sftp.ErrSSHFxConnectionLost)
	requireErrorCode(t, err, "SESSION_CLOSED")
}

func TestNativeFilesDirectoryAndRenameSemantics(t *testing.T) {
	files := openStubSFTPFiles(t)
	ctx := t.Context()
	root := t.TempDir()

	dir := filepath.Join(root, "empty")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	requireErrorCode(t, files.Remove(ctx, dir, false), "INVALID_ARGUMENT", "recursive=true")

	created := filepath.Join(root, "created")
	if err := files.Mkdir(ctx, created); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	requireErrorCode(t, files.Mkdir(ctx, created), "ALREADY_EXISTS")

	source := filepath.Join(root, "source.txt")
	target := filepath.Join(root, "target.txt")
	if err := os.WriteFile(source, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	requireErrorCode(t, files.Rename(ctx, source, target, false), "ALREADY_EXISTS", "overwrite=true")
	if err := files.Rename(ctx, source, target, true); err != nil {
		t.Fatalf("overwrite rename: %v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "new" {
		t.Fatalf("renamed content = %q err=%v", data, err)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rename source remains: %v", err)
	}

	if err := files.Remove(ctx, dir, true); err != nil {
		t.Fatalf("recursive remove: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed directory remains: %v", err)
	}
}

func TestNativeFilesRejectsNestedSymlinkOnRecursiveRemove(t *testing.T) {
	files := openStubSFTPFiles(t)
	ctx := t.Context()
	root := t.TempDir()
	keep := filepath.Join(root, "keep.txt")
	if err := os.WriteFile(keep, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "dir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "first.txt"), []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(keep, filepath.Join(dir, "leak")); err != nil {
		t.Fatal(err)
	}
	requireErrorCode(t, files.Remove(ctx, dir, true), "INVALID_ARGUMENT")
	if _, err := os.Stat(filepath.Join(dir, "first.txt")); err != nil {
		t.Fatalf("validation failure deleted entries before rejecting: %v", err)
	}
	if data, err := os.ReadFile(keep); err != nil || string(data) != "keep" {
		t.Fatalf("nested symlink target changed: %q err=%v", data, err)
	}
}
