package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
	"github.com/OpenTritium/jump-over/internal/store"
)

func testEngineWith(t *testing.T, gateway model.Gateway, remote model.Remote) *Engine {
	t.Helper()
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	executor, err := New(t.Context(), cfg, database, gateway, remote)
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
	return executor
}

type staticGateway struct {
	shellGateway
	target model.Target
}

func (g staticGateway) Resolve(context.Context, model.OpenRequest) (model.Target, error) {
	return g.target, nil
}

type countingRemote struct {
	shellRemote
	terminalOpens int
	fileOpens     int
	files         model.Files
}

func (r *countingRemote) OpenTerminal(ctx context.Context, target model.Target, transport string, columns, rows int) (model.Terminal, error) {
	r.terminalOpens++
	return r.shellRemote.OpenTerminal(ctx, target, transport, columns, rows)
}

func (r *countingRemote) OpenFiles(ctx context.Context, target model.Target, transport string) (model.Files, error) {
	r.fileOpens++
	if r.files != nil {
		return r.files, nil
	}
	return r.shellRemote.OpenFiles(ctx, target, transport)
}

func permissionTarget(protocols, actions []string) model.Target {
	return model.Target{
		Profile:   "default",
		Asset:     model.Asset{ID: "asset-1", Name: "4090"},
		Account:   model.Account{ID: "acct-1", Name: "ops", Username: "ops-user", Actions: actions},
		Protocols: protocols,
	}
}

func TestProtocolAndActionPrechecks(t *testing.T) {
	remote := &countingRemote{}
	e := testEngineWith(t, staticGateway{target: permissionTarget([]string{"sftp"}, []string{"connect"})}, remote)
	_, err := e.Open(t.Context(), model.OpenRequest{Asset: "asset-1"})
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != "PERMISSION_DENIED" || !strings.Contains(failure.Message, "ssh") {
		t.Fatalf("ssh protocol check = %v, want PERMISSION_DENIED naming ssh", err)
	}
	if remote.terminalOpens != 0 {
		t.Fatalf("terminal opened despite missing ssh protocol: %d", remote.terminalOpens)
	}

	remote = &countingRemote{}
	e = testEngineWith(t, staticGateway{target: permissionTarget([]string{"ssh", "sftp"}, []string{"upload"})}, remote)
	_, err = e.Open(t.Context(), model.OpenRequest{Asset: "asset-1"})
	if !errors.As(err, &failure) || failure.Code != "PERMISSION_DENIED" || !strings.Contains(failure.Message, "connect") {
		t.Fatalf("connect action check = %v, want PERMISSION_DENIED naming connect", err)
	}
	if remote.terminalOpens != 0 {
		t.Fatalf("terminal opened without connect action: %d", remote.terminalOpens)
	}

	remote = &countingRemote{}
	e = testEngineWith(t, staticGateway{target: permissionTarget(nil, nil)}, remote)
	_, err = e.Open(t.Context(), model.OpenRequest{Asset: "asset-1"})
	if !errors.As(err, &failure) || failure.Code != "PERMISSION_DENIED" || !strings.Contains(failure.Message, "ssh") {
		t.Fatalf("missing permission metadata = %v, want PERMISSION_DENIED naming ssh", err)
	}
	if remote.terminalOpens != 0 {
		t.Fatalf("terminal opened without permission metadata: %d", remote.terminalOpens)
	}

	remote = &countingRemote{}
	target := permissionTarget([]string{"ssh", "sftp"}, []string{"connect"})
	e = testEngineWith(t, staticGateway{target: target}, remote)
	session := openTestShell(t, e, "")
	for _, tc := range []struct {
		request model.FileRequest
		action  string
	}{
		{request: model.FileRequest{Action: "put", Path: "/x", LocalPath: "/tmp/x"}, action: "upload"},
		{request: model.FileRequest{Action: "get", Path: "/x", LocalPath: "/tmp/x"}, action: "download"},
		{request: model.FileRequest{Action: "rm", Path: "/x", Confirm: true}, action: "delete"},
	} {
		_, err := e.Files(t.Context(), session.ID, tc.request)
		var denied *model.Error
		if !errors.As(err, &denied) || denied.Code != "PERMISSION_DENIED" || !strings.Contains(denied.Message, tc.action) {
			t.Fatalf("%s action check = %v, want PERMISSION_DENIED naming %s", tc.request.Action, err, tc.action)
		}
	}
	if remote.fileOpens != 0 {
		t.Fatalf("file channel opened despite missing action permissions: %d", remote.fileOpens)
	}

	remote = &countingRemote{}
	e = testEngineWith(t, staticGateway{target: permissionTarget([]string{"ssh"}, []string{"connect"})}, remote)
	session = openTestShell(t, e, "")
	_, err = e.Files(t.Context(), session.ID, model.FileRequest{Action: "ls", Path: "/"})
	if !errors.As(err, &failure) || failure.Code != "PERMISSION_DENIED" || !strings.Contains(failure.Message, "sftp") {
		t.Fatalf("sftp protocol check = %v, want PERMISSION_DENIED naming sftp", err)
	}
	if remote.fileOpens != 0 {
		t.Fatalf("file channel opened without sftp protocol: %d", remote.fileOpens)
	}
}

type flakyFiles struct {
	*localFiles
	failLists  int
	listCalls  int
	writeCalls int
}

func (f *flakyFiles) List(ctx context.Context, raw string) ([]model.FileInfo, error) {
	f.listCalls++
	if f.failLists > 0 {
		f.failLists--
		return nil, model.Errorf("SESSION_CLOSED", "the SFTP channel lost its connection during list")
	}
	return f.localFiles.List(ctx, raw)
}

func (f *flakyFiles) Write(ctx context.Context, raw string, source io.Reader, size int64, overwrite bool) (model.FileInfo, error) {
	f.writeCalls++
	return model.FileInfo{}, model.Errorf("SESSION_CLOSED", "the SFTP channel lost its connection during open")
}

type flakyRemote struct {
	shellRemote
	files model.Files
	opens int
}

func (r *flakyRemote) OpenFiles(context.Context, model.Target, string) (model.Files, error) {
	r.opens++
	return r.files, nil
}

func TestSFTPChannelReopensForIdempotentReadsOnly(t *testing.T) {
	local := &localFiles{root: t.TempDir()}
	writeFile(t, filepath.Join(local.root, "hello.txt"), "hello")
	flaky := &flakyFiles{localFiles: local, failLists: 1}
	remote := &flakyRemote{files: flaky}
	e := testEngineWith(t, shellGateway{}, remote)
	session := openTestShell(t, e, "")

	result, err := e.Files(t.Context(), session.ID, model.FileRequest{Action: "ls", Path: "/"})
	if err != nil {
		t.Fatalf("ls after channel loss: %v", err)
	}
	if remote.opens != 2 || flaky.listCalls != 2 || len(result.Files) != 1 {
		t.Fatalf("ls retry state wrong: opens=%d calls=%d files=%+v", remote.opens, flaky.listCalls, result.Files)
	}

	source := filepath.Join(t.TempDir(), "upload.txt")
	writeFile(t, source, "payload")
	put := transferOperation(t, e, session.ID, model.FileRequest{Action: "put", Path: "/upload.txt", LocalPath: source, WaitMS: 3000})
	requireTransferFailure(t, put, "SESSION_CLOSED")
	if flaky.writeCalls != 1 || remote.opens != 2 {
		t.Fatalf("put was retried or reopened unexpectedly: writes=%d opens=%d", flaky.writeCalls, remote.opens)
	}
}

func TestDownloadPreservesPermissionsAndTimes(t *testing.T) {
	e, files := filesTestEngine(t)
	session := openTestShell(t, e, "")

	script := filepath.Join(files.root, "script.sh")
	writeFile(t, script, "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(script, 0o751); err != nil {
		t.Fatal(err)
	}
	fileTime := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	if err := os.Chtimes(script, fileTime, fileTime); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "script.sh")
	get := transferOperation(t, e, session.ID, model.FileRequest{Action: "get", Path: "/script.sh", LocalPath: dest, WaitMS: 3000})
	if get.State != "completed" {
		t.Fatalf("download failed: %+v", get)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o751 || !info.ModTime().Equal(fileTime) {
		t.Fatalf("downloaded metadata = %v %v, want 0751 %v", info.Mode().Perm(), info.ModTime(), fileTime)
	}

	tree := filepath.Join(files.root, "tree")
	writeFile(t, filepath.Join(tree, "nested", "file.txt"), "nested")
	if err := os.Chmod(filepath.Join(tree, "nested", "file.txt"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(tree, "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	dirTime := time.Date(2024, 6, 7, 8, 9, 10, 0, time.UTC)
	if err := os.Chtimes(tree, dirTime, dirTime); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "copy")
	get = transferOperation(t, e, session.ID, model.FileRequest{Action: "get", Path: "/tree", LocalPath: output, Recursive: true, WaitMS: 3000})
	if get.State != "completed" {
		t.Fatalf("recursive download failed: %+v", get)
	}
	dirInfo, err := os.Stat(output)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o755 || !dirInfo.ModTime().Equal(dirTime) {
		t.Fatalf("root directory metadata = %v %v, want 0755 %v", dirInfo.Mode().Perm(), dirInfo.ModTime(), dirTime)
	}
	nestedInfo, err := os.Stat(filepath.Join(output, "nested"))
	if err != nil {
		t.Fatal(err)
	}
	if nestedInfo.Mode().Perm() != 0o750 {
		t.Fatalf("nested directory mode = %v, want 0750", nestedInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(filepath.Join(output, "nested", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o640 {
		t.Fatalf("nested file mode = %v, want 0640", fileInfo.Mode().Perm())
	}
}

func TestRecursiveListIncludesDescendantsAndLinkTargets(t *testing.T) {
	e, files := filesTestEngine(t)
	session := openTestShell(t, e, "")
	writeFile(t, filepath.Join(files.root, "walk", "a.txt"), "a")
	writeFile(t, filepath.Join(files.root, "walk", "sub", "b.txt"), "b")
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.txt"), "secret")
	if err := os.Symlink(outside, filepath.Join(files.root, "walk", "escape")); err != nil {
		t.Fatal(err)
	}
	result, err := e.Files(t.Context(), session.ID, model.FileRequest{Action: "ls", Path: "/walk", Recursive: true})
	if err != nil {
		t.Fatalf("recursive ls: %v", err)
	}
	paths := make(map[string]model.FileInfo)
	for _, entry := range result.Files {
		paths[entry.Path] = entry
	}
	for _, want := range []string{"/walk/a.txt", "/walk/sub", "/walk/sub/b.txt", "/walk/escape"} {
		if _, ok := paths[want]; !ok {
			t.Fatalf("recursive listing missing %s: %+v", want, paths)
		}
	}
	if _, ok := paths["/walk/escape/secret.txt"]; ok {
		t.Fatal("recursive listing followed a directory symlink")
	}
	if link := paths["/walk/escape"]; !link.Symlink || link.LinkTarget != outside {
		t.Fatalf("symlink target not reported: %+v", link)
	}
}

func TestCommandPolicyDetection(t *testing.T) {
	review := "\r\nThe command 'rm -rf /tmp/x' requires review. Continue or not [Y/n]?"
	active := &runningOperation{raw: true, snapshot: model.Operation{ID: "o1", State: "running"}}
	action := inspectPolicyOutput(active, true, []byte(review))
	if action == nil || string(action.reply) != "n" || action.finishNow {
		t.Fatalf("review cancel action = %+v", action)
	}
	if active.policyError == nil || active.policyError.Code != "COMMAND_REVIEW_REQUIRED" {
		t.Fatalf("review cancel error = %+v", active.policyError)
	}

	active = &runningOperation{raw: true, confirmReview: true, snapshot: model.Operation{ID: "o2", State: "running"}}
	action = inspectPolicyOutput(active, true, []byte(review))
	if action == nil || string(action.reply) != "y" || active.policyError != nil || active.policyState != "review-pending" {
		t.Fatalf("review submit action = %+v state=%s err=%v", action, active.policyState, active.policyError)
	}
	inspectPolicyOutput(active, true, []byte("\r\n\x1b[32malice approved\x1b[0m"))
	if active.policyState != "review-approved" || active.policyError != nil {
		t.Fatalf("approval was not recognized: state=%s err=%v", active.policyState, active.policyError)
	}

	active = &runningOperation{raw: true, confirmReview: true, snapshot: model.Operation{ID: "o3", State: "running"}}
	inspectPolicyOutput(active, true, []byte(review))
	inspectPolicyOutput(active, true, []byte("\r\nPlease waiting for the reviewers to confirm command `echo approved`, cancel by CTRL+C or CTRL+D."))
	if active.policyState != "review-pending" {
		t.Fatalf("waiting text falsely changed review state to %s", active.policyState)
	}
	inspectPolicyOutput(active, true, []byte("\r\n\x1b[31malice rejected\x1b[0m"))
	if active.policyError == nil || active.policyError.Code != "COMMAND_REVIEW_REJECTED" {
		t.Fatalf("review rejection error = %+v", active.policyError)
	}

	active = &runningOperation{raw: false, snapshot: model.Operation{ID: "o4", State: "running"}}
	action = inspectPolicyOutput(active, false, []byte("\r\n您执行的命令存在风险，告警通知将发送给管理员。是否继续？[Y/N]"))
	if action == nil || string(action.reply) != "n" || !action.finishNow || active.policyError == nil || active.policyError.Code != "COMMAND_CONFIRMATION_REQUIRED" {
		t.Fatalf("warning action=%+v err=%+v", action, active.policyError)
	}

	active = &runningOperation{raw: false, snapshot: model.Operation{ID: "o5", State: "running"}}
	action = inspectPolicyOutput(active, false, []byte("\r\n\x1b[31mCommand `reboot` is forbidden\x1b[0m"))
	if action == nil || len(action.reply) != 0 || !action.finishNow || active.policyError == nil || active.policyError.Code != "COMMAND_FORBIDDEN" {
		t.Fatalf("forbidden action=%+v err=%+v", action, active.policyError)
	}

	active = &runningOperation{raw: true, snapshot: model.Operation{ID: "o6", State: "running"}}
	action = inspectPolicyOutput(active, true, []byte("\r\n命令 `shutdown` 是被禁止的 ..."))
	if action == nil || action.finishNow || active.policyError == nil || active.policyError.Code != "COMMAND_FORBIDDEN" {
		t.Fatalf("zh forbidden action=%+v err=%+v", action, active.policyError)
	}
}

type bashRemote struct{}

func (bashRemote) OpenTerminal(ctx context.Context, _ model.Target, _ string, _, _ int) (model.Terminal, error) {
	command := exec.CommandContext(context.WithoutCancel(ctx), "bash", "--noprofile", "--norc", "-i")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	input, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	output, err := command.StdoutPipe()
	if err != nil {
		_ = input.Close()
		return nil, err
	}
	command.Stderr = command.Stdout
	if err := command.Start(); err != nil {
		_ = input.Close()
		_ = output.Close()
		return nil, err
	}
	return &processTerminal{command: command, input: input, output: output}, nil
}

func (bashRemote) OpenFiles(context.Context, model.Target, string) (model.Files, error) {
	return nil, errors.New("files not used in raw-shell tests")
}

func TestRawModePreservesShellStateAndExitStatus(t *testing.T) {
	e := testEngineWith(t, shellGateway{}, bashRemote{})
	session := openTestShell(t, e, "")
	managed := e.sessions[session.ID]
	managed.mu.Lock()
	rawMode := managed.rawMode
	managed.mu.Unlock()
	if !rawMode {
		t.Fatal("interactive bash did not enable raw command framing")
	}

	output := runTestCommand(t, e, session.ID, `printf '%s' "中文 'ok'"`)
	if !strings.HasSuffix(strings.TrimSpace(output.Output), "中文 'ok'") || strings.Contains(output.Output, "JOV1:") {
		t.Fatalf("raw command output = %q, want clean command result", output.Output)
	}
	work := t.TempDir()
	quoted := "'" + strings.ReplaceAll(work, "'", "'\"'\"'") + "'"
	runTestCommand(t, e, session.ID, "cd "+quoted)
	output = runTestCommand(t, e, session.ID, "pwd -P")
	if strings.TrimSpace(output.Output) != work && !strings.HasSuffix(strings.TrimSpace(output.Output), work) {
		t.Fatalf("cwd did not persist in raw mode: %q", output.Output)
	}

	failed, err := e.Run(t.Context(), session.ID, model.RunRequest{Command: "false", WaitMS: 3000})
	if err != nil {
		t.Fatal(err)
	}
	if failed.State != "failed" || failed.ExitCode == nil || *failed.ExitCode != 1 {
		t.Fatalf("false exit status not preserved: %+v", failed)
	}

	multi := runTestCommand(t, e, session.ID, "printf one\nprintf two")
	if multi.Output != "onetwo" {
		t.Fatalf("multi-line fallback output = %q", multi.Output)
	}
}
