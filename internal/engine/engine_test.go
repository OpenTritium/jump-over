package engine

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
	"github.com/OpenTritium/jump-over/internal/store"
)

type shellGateway struct{}

func (shellGateway) Login(context.Context, model.LoginRequest) (model.AuthStatus, error) {
	return model.AuthStatus{}, nil
}

func (shellGateway) Status(context.Context, string) (model.AuthStatus, error) {
	return model.AuthStatus{}, nil
}
func (shellGateway) Logout(context.Context, string) error                          { return nil }
func (shellGateway) Assets(context.Context, string, string) ([]model.Asset, error) { return nil, nil }

func (shellGateway) Resolve(_ context.Context, r model.OpenRequest) (model.Target, error) {
	return model.Target{
		Profile:   r.Profile,
		Asset:     model.Asset{ID: r.Asset},
		Account:   model.Account{Username: "local", Actions: []string{"connect", "download", "upload", "delete"}},
		Protocols: []string{"ssh", "sftp"},
	}, nil
}

func (shellGateway) Connection(context.Context, model.Target, string, string) (model.Connection, error) {
	return model.Connection{}, nil
}
func (shellGateway) Expire(context.Context, model.Connection) error             { return nil }
func (shellGateway) Maintain(ctx context.Context, _ func(string, *model.Error)) { <-ctx.Done() }

type shellRemote struct{}

func (shellRemote) OpenTerminal(ctx context.Context, _ model.Target, _ string, _, _ int) (model.Terminal, error) {
	command := exec.CommandContext(context.WithoutCancel(ctx), "sh")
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

func (shellRemote) OpenFiles(context.Context, model.Target, string) (model.Files, error) {
	return nil, errors.New("files not used in shell tests")
}

type processTerminal struct {
	command *exec.Cmd
	input   io.WriteCloser
	output  io.ReadCloser
	once    sync.Once
}

func (p *processTerminal) Read(data []byte) (int, error) { return p.output.Read(data) }
func (p *processTerminal) Write(data []byte) (int, error) {
	if string(data) == "\x03" {
		return len(data), syscall.Kill(-p.command.Process.Pid, syscall.SIGINT)
	}
	return p.input.Write(data)
}
func (p *processTerminal) Resize(int, int) error { return nil }
func (p *processTerminal) Transport() string     { return "native" }
func (p *processTerminal) Close() error {
	p.once.Do(func() {
		_ = p.input.Close()
		_ = syscall.Kill(-p.command.Process.Pid, syscall.SIGKILL)
		_ = p.command.Wait()
		_ = p.output.Close()
	})
	return nil
}

func testEngine(t *testing.T) *Engine {
	t.Helper()
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	executor, err := New(t.Context(), cfg, database, shellGateway{}, shellRemote{})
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

func openTestShell(t *testing.T, e *Engine, previous string) model.Session {
	t.Helper()
	session, err := e.Open(t.Context(), model.OpenRequest{Asset: "local", PreviousSessionID: previous})
	if err != nil {
		t.Fatal(err)
	}
	if session.Context == nil || session.Context.CWD == "" || session.Context.UID == "" {
		t.Fatalf("shell identity not verified: %+v", session)
	}
	return session
}

func runTestCommand(t *testing.T, e *Engine, sessionID, command string) model.Operation {
	t.Helper()
	operation, err := e.Run(t.Context(), sessionID, model.RunRequest{Command: command, WaitMS: 3000})
	if err != nil {
		t.Fatal(err)
	}
	if operation.State != "completed" || operation.ExitCode == nil || *operation.ExitCode != 0 {
		t.Fatalf("command did not complete: %+v", operation)
	}
	return operation
}

func waitForText(t *testing.T, e *Engine, id, text string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		wake := e.Notifier()
		page, err := e.Events(id, 0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range page.Events {
			if strings.Contains(event.Text, text) {
				return
			}
		}
		select {
		case <-wake:
		case <-ctx.Done():
			t.Fatalf("did not observe %q", text)
		}
	}
}

func TestOnlyLiveSessionExcludesHistoryAndRejectsAmbiguity(t *testing.T) {
	e := testEngine(t)
	first := openTestShell(t, e, "")
	second := openTestShell(t, e, "")
	var failure *model.Error
	if _, err := e.OnlyLiveSession(); !errors.As(err, &failure) || failure.Code != "AMBIGUOUS_SESSION" {
		t.Fatalf("should require an explicit target with two open shells: %v", err)
	}
	if _, err := e.CloseSession(first.ID); err != nil {
		t.Fatal(err)
	}
	if id, err := e.OnlyLiveSession(); err != nil || id != second.ID {
		t.Fatalf("the remaining shell was not selected: %q, %v", id, err)
	}
	if _, err := e.CloseSession(second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OnlyLiveSession(); !errors.As(err, &failure) || failure.Code != "NO_LIVE_SESSION" {
		t.Fatalf("closed shells must not be selected: %v", err)
	}
}

func TestPersistentContextAndExplicitReset(t *testing.T) {
	e := testEngine(t)
	first := openTestShell(t, e, "")
	work := t.TempDir()
	quoted := "'" + strings.ReplaceAll(work, "'", "'\"'\"'") + "'"
	changed := runTestCommand(t, e, first.ID, "cd "+quoted+"; export JUMPOVER_TEST_VALUE=preserved")
	if changed.Context.CWD != work {
		t.Fatalf("cwd not retained: %+v", changed.Context)
	}
	second := runTestCommand(t, e, first.ID, "printf '%s' \"$JUMPOVER_TEST_VALUE\"")
	if second.Output != "preserved" || second.Context.CWD != work {
		t.Fatalf("shell state did not persist: %+v", second)
	}
	closed, err := e.CloseSession(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if closed.Context != nil || closed.LastKnownContext == nil || closed.LastKnownContext.CWD != work {
		t.Fatalf("closed context still looked current: %+v", closed)
	}
	_, err = e.Run(t.Context(), first.ID, model.RunRequest{Command: "pwd"})
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != "SESSION_CLOSED" {
		t.Fatalf("closed ID was reused: %v", err)
	}
	replacement := openTestShell(t, e, first.ID)
	if replacement.ID == first.ID || !replacement.ContextReset || replacement.PreviousSessionID != first.ID || replacement.Context.CWD == work {
		t.Fatalf("new shell reset not explicit: %+v", replacement)
	}
	reset := runTestCommand(t, e, replacement.ID, "printf '%s' \"${JUMPOVER_TEST_VALUE-unset}\"")
	if reset.Output != "unset" {
		t.Fatalf("new shell inherited old exports: %+v", reset)
	}
	if reset.Context.UID != first.Context.UID || reset.Context.User != first.Context.User {
		t.Fatalf("fresh identity not reverified: %+v", reset.Context)
	}
}

func TestQuietCommandOutlivesWaitAndDeduplicates(t *testing.T) {
	e := testEngine(t)
	session := openTestShell(t, e, "")
	request := model.RunRequest{Command: "printf ready_for_input; read JUMPOVER_ANSWER; printf '%s' \"$JUMPOVER_ANSWER\"", RequestID: "once"}
	operation, err := e.Run(t.Context(), session.ID, request)
	if err != nil {
		t.Fatal(err)
	}
	waitForText(t, e, session.ID, "ready_for_input")
	waiting, err := e.Wait(t.Context(), session.ID, operation.ID, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if waiting.State != "running" {
		t.Fatalf("quiet command was treated as finished: %+v", waiting)
	}
	duplicate, err := e.Run(t.Context(), session.ID, request)
	if err != nil {
		t.Fatal(err)
	}
	if duplicate.ID != operation.ID {
		t.Fatalf("request was dispatched twice: %s vs %s", duplicate.ID, operation.ID)
	}
	request.Command = "printf duplicate"
	_, err = e.Run(t.Context(), session.ID, request)
	var conflict *model.Error
	if !errors.As(err, &conflict) || conflict.Code != "REQUEST_CONFLICT" {
		t.Fatalf("changed request was accepted: %v", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := e.Wait(cancelled, session.ID, operation.ID, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation was ignored: %v", err)
	}
	if _, err := e.Input(session.ID, model.InputRequest{Data: "still_alive", Newline: true}); err != nil {
		t.Fatal(err)
	}
	completed, err := e.Wait(t.Context(), session.ID, operation.ID, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if completed.State != "completed" || !strings.Contains(completed.Output, "still_alive") {
		t.Fatalf("caller timeout killed work: %+v", completed)
	}
}

func TestDisconnectLeavesUnknownOutcome(t *testing.T) {
	e := testEngine(t)
	session := openTestShell(t, e, "")
	operation, err := e.Run(t.Context(), session.ID, model.RunRequest{Command: "printf blocking; read JUMPOVER_BLOCK"})
	if err != nil {
		t.Fatal(err)
	}
	waitForText(t, e, session.ID, "blocking")
	e.mu.Lock()
	terminal := e.sessions[session.ID].terminal
	e.mu.Unlock()
	if err := terminal.Close(); err != nil {
		t.Fatal(err)
	}
	waitForTextEvent(t, e, session.ID, "session.closed")
	unknown, err := e.Operation(session.ID, operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if unknown.State != "unknown" || unknown.ExitCode != nil {
		t.Fatalf("disconnected command got a fabricated result: %+v", unknown)
	}
}

func TestInterruptReturnsShellToUsableState(t *testing.T) {
	e := testEngine(t)
	session := openTestShell(t, e, "")
	operation, err := e.Run(t.Context(), session.ID, model.RunRequest{Command: "printf cancellable; read JUMPOVER_CANCEL"})
	if err != nil {
		t.Fatal(err)
	}
	waitForText(t, e, session.ID, "cancellable")
	cancelReturned, err := e.Cancel(session.ID, operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !cancelReturned.Terminal() && !strings.Contains(cancelReturned.Notice, "read/wait") {
		t.Fatalf("running cancel result lacks async guidance: %+v", cancelReturned)
	}
	cancelled, err := e.Wait(t.Context(), session.ID, operation.ID, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.State != "cancelled" || cancelled.ExitCode == nil || *cancelled.ExitCode != 130 {
		t.Fatalf("interruption did not complete: %+v", cancelled)
	}
	runTestCommand(t, e, session.ID, "printf reusable")
}

type blockingWriteTerminal struct {
	started   chan struct{}
	release   chan struct{}
	closed    chan struct{}
	startOnce sync.Once
	closeOnce sync.Once
}

func (b *blockingWriteTerminal) Write(p []byte) (int, error) {
	b.startOnce.Do(func() { close(b.started) })
	select {
	case <-b.release:
		return len(p), nil
	case <-b.closed:
		return 0, io.ErrClosedPipe
	}
}

func (b *blockingWriteTerminal) Read([]byte) (int, error) {
	<-b.closed
	return 0, io.EOF
}

func (b *blockingWriteTerminal) Resize(int, int) error { return nil }
func (b *blockingWriteTerminal) Transport() string     { return "native" }
func (b *blockingWriteTerminal) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}

func TestSubmitReleasesSessionLockDuringTerminalWrite(t *testing.T) {
	e := testEngine(t)
	session := model.Session{ID: "s_blocked_write", State: "open"}
	if err := e.store.Commit(store.Commit{Session: &session}); err != nil {
		t.Fatal(err)
	}
	terminal := &blockingWriteTerminal{
		started: make(chan struct{}),
		release: make(chan struct{}),
		closed:  make(chan struct{}),
	}
	managed := &managedSession{snapshot: session, terminal: terminal}
	e.mu.Lock()
	e.sessions[session.ID] = managed
	e.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := e.submit(managed, model.RunRequest{Command: "printf blocked"}, "command")
		done <- err
	}()
	select {
	case <-terminal.started:
	case <-time.After(time.Second):
		t.Fatal("terminal write did not start")
	}
	if !managed.mu.TryLock() {
		t.Fatal("submit held the session state lock while terminal.Write was blocked")
	}
	managed.mu.Unlock()
	close(terminal.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("submit did not finish after terminal write was released")
	}
}

func TestShellCommandQuotesAndUnicode(t *testing.T) {
	e := testEngine(t)
	session := openTestShell(t, e, "")
	result := runTestCommand(t, e, session.ID, "printf '%s' \"中文 'single' \\\"double\\\"\"")
	if !strings.Contains(result.Output, "中文 'single'") {
		t.Fatalf("shell quoting changed: %q", result.Output)
	}
	if !filepath.IsAbs(result.Context.CWD) {
		t.Fatalf("unverified cwd: %q", result.Context.CWD)
	}
}

func waitForTextEvent(t *testing.T, e *Engine, id, eventType string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		wake := e.Notifier()
		page, err := e.Events(id, 0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range page.Events {
			if event.Type == eventType {
				return
			}
		}
		select {
		case <-wake:
		case <-ctx.Done():
			t.Fatalf("did not observe event %s", eventType)
		}
	}
}
