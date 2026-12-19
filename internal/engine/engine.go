package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
	"github.com/OpenTritium/jump-over/internal/store"
)

type Engine struct {
	cfg        config.Config
	store      *store.Store
	gateway    model.Gateway
	remote     model.Remote
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	sessions   map[string]*managedSession
	operations map[string]*runningOperation
	opening    int
	wake       chan struct{}
	workers    sync.WaitGroup
}

type managedSession struct {
	mu       sync.Mutex
	filesMu  sync.Mutex
	snapshot model.Session
	terminal model.Terminal
	files    model.Files
	active   *runningOperation
	rawMode  bool
	rawReady bool
	rawToken string
}

type runningOperation struct {
	mu            sync.Mutex
	snapshot      model.Operation
	token         string
	started       bool
	preview       outputPreview
	cancel        context.CancelFunc
	raw           bool
	command       string
	confirmReview bool
	policyState   string
	policyError   *model.Error
	policyTail    []byte
	cancelPolicy  bool
	begin         chan struct{}
	beginOnce     sync.Once
	done          chan struct{}
	doneOnce      sync.Once
}

func (r *runningOperation) signalBegin() {
	if r.begin != nil {
		r.beginOnce.Do(func() { close(r.begin) })
	}
}

func (r *runningOperation) closeDone() {
	r.doneOnce.Do(func() {
		if r.done != nil {
			close(r.done)
		}
	})
}

func New(ctx context.Context, cfg config.Config, database *store.Store, gateway model.Gateway, remote model.Remote) (*Engine, error) {
	if err := database.Recover(); err != nil {
		return nil, fmt.Errorf("recover interrupted sessions: %w", err)
	}
	lifetime, cancel := context.WithCancel(ctx)
	return &Engine{cfg: cfg, store: database, gateway: gateway, remote: remote, ctx: lifetime, cancel: cancel, sessions: make(map[string]*managedSession), operations: make(map[string]*runningOperation), wake: make(chan struct{})}, nil
}

func (e *Engine) Notifier() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.wake
}

func (e *Engine) notify() {
	e.mu.Lock()
	close(e.wake)
	e.wake = make(chan struct{})
	e.mu.Unlock()
}

func (e *Engine) commit(session *model.Session, operation *model.Operation, event *model.Event, hash string) error {
	if err := e.store.Commit(session, operation, event, hash); err != nil {
		return fmt.Errorf("persist session state: %w", err)
	}
	e.notify()
	return nil
}

func (e *Engine) Open(ctx context.Context, request model.OpenRequest) (model.Session, error) {
	if request.Profile == "" {
		request.Profile = "default"
	}
	if request.Transport == "" {
		request.Transport = "auto"
	}
	if request.Transport != "auto" && request.Transport != "native" && request.Transport != "web" {
		return model.Session{}, model.Errorf("INVALID_ARGUMENT", "transport must be auto, native, or web")
	}
	if request.Columns == 0 {
		request.Columns = 120
	}
	if request.Rows == 0 {
		request.Rows = 32
	}
	if err := model.ValidateDimensions(request.Columns, request.Rows); err != nil {
		return model.Session{}, err
	}
	if request.PreviousSessionID != "" {
		previous, err := e.store.Session(request.PreviousSessionID)
		if err != nil {
			return model.Session{}, err
		}
		if previous.State != "closed" {
			return model.Session{}, model.Errorf("SESSION_ACTIVE", "session %s is still active; reuse it or close it explicitly", previous.ID)
		}
	}
	e.mu.Lock()
	if len(e.sessions)+e.opening >= e.cfg.MaxSessions {
		e.mu.Unlock()
		return model.Session{}, model.Errorf("SESSION_LIMIT", "at most %d active sessions are allowed; close an unused session", e.cfg.MaxSessions)
	}
	e.opening++
	e.mu.Unlock()
	defer func() { e.mu.Lock(); e.opening--; e.mu.Unlock() }()
	target, err := e.gateway.Resolve(ctx, request)
	if err != nil {
		return model.Session{}, err
	}
	if err := checkProtocol(target, "ssh"); err != nil {
		return model.Session{}, err
	}
	if err := checkAccountAction(target, "connect"); err != nil {
		return model.Session{}, err
	}
	terminal, err := e.remote.OpenTerminal(ctx, target, request.Transport, request.Columns, request.Rows)
	if err != nil {
		return model.Session{}, err
	}
	session := model.Session{ID: "s_" + rand.Text(), Target: target, State: "opening", Transport: terminal.Transport(), ContextReset: true, PreviousSessionID: request.PreviousSessionID, CreatedAt: time.Now().UTC(), Notice: "New shell. Previous cd, exported variables, aliases, and user switching are not inherited. Verify the returned cwd and identity before continuing."}
	managed := &managedSession{snapshot: session, terminal: terminal, rawToken: rand.Text()}
	event := model.Event{SessionID: session.ID, Type: "session.opening", Session: &session}
	if err := e.commit(&session, nil, &event, ""); err != nil {
		_ = terminal.Close()
		return model.Session{}, err
	}
	e.mu.Lock()
	e.sessions[session.ID] = managed
	e.mu.Unlock()
	e.workers.Go(func() { e.readTerminal(managed) })
	// Echo is disabled before framing so command text is not confused with output.
	if _, err := terminal.Write([]byte("stty -echo\n")); err != nil {
		_, _ = e.closeSession(session.ID, "startup_write_failed")
		return model.Session{}, fmt.Errorf("initialize terminal: %w", err)
	}
	if _, err := terminal.Write([]byte(rawProbeScript + "\n")); err != nil {
		_, _ = e.closeSession(session.ID, "startup_write_failed")
		return model.Session{}, fmt.Errorf("probe shell framing: %w", err)
	}
	operation, err := e.submit(managed, model.RunRequest{Command: `printf %s "${__jo_raw:-0}"`}, "probe")
	if err != nil {
		_, _ = e.closeSession(session.ID, "startup_failed")
		return model.Session{}, err
	}
	probeContext, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()
	completed, err := e.Wait(probeContext, session.ID, operation.ID, 15*time.Second)
	if err != nil || !completed.Terminal() || completed.State != "completed" {
		_, _ = e.closeSession(session.ID, "shell_initialization_failed")
		if err != nil {
			return model.Session{}, err
		}
		return model.Session{}, model.Errorf("SHELL_INIT_FAILED", "remote shell did not return verifiable cwd and identity")
	}
	managed.mu.Lock()
	managed.rawMode = strings.TrimSpace(completed.Output) == "1"
	managed.mu.Unlock()
	opened, err := e.store.Session(session.ID)
	if err != nil {
		return model.Session{}, err
	}
	opened.ContextReset = true
	opened.Notice = session.Notice
	return opened, nil
}

// OnlyLiveSession resolves a shorthand against this process's open shells,
// without reading any retained history or picking an arbitrary target.
func (e *Engine) OnlyLiveSession() (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.sessions) > 1 {
		return "", model.Errorf("AMBIGUOUS_SESSION", "multiple live sessions. Specify a session ID")
	}
	for id := range e.sessions {
		return id, nil
	}
	return "", model.Errorf("NO_LIVE_SESSION", "no live session. Open a session first")
}

func (e *Engine) Sessions() ([]model.Session, error)       { return e.store.Sessions() }
func (e *Engine) Session(id string) (model.Session, error) { return e.store.Session(id) }
func (e *Engine) Events(id string, after uint64, limit int) (model.EventPage, error) {
	return e.store.Events(id, after, limit)
}

func (e *Engine) live(id string) (*managedSession, error) {
	e.mu.Lock()
	managed := e.sessions[id]
	e.mu.Unlock()
	if managed != nil {
		return managed, nil
	}
	session, err := e.store.Session(id)
	if err != nil {
		return nil, err
	}
	return nil, model.Errorf("SESSION_CLOSED", "session %s is closed (%s). Open a new session; previous cwd, environment and switched user are not restored. Inspect unfinished work before retrying", session.ID, session.CloseReason)
}

func (e *Engine) Run(ctx context.Context, sessionID string, request model.RunRequest) (model.Operation, error) {
	if strings.TrimSpace(request.Command) == "" || strings.ContainsRune(request.Command, 0) {
		return model.Operation{}, model.Errorf("INVALID_ARGUMENT", "command must be nonempty and contain no NUL bytes")
	}
	if request.WaitMS < 0 || request.WaitMS > model.MaxWaitMS {
		return model.Operation{}, model.Errorf("INVALID_ARGUMENT", "wait_ms must be between 0 and %d", model.MaxWaitMS)
	}
	managed, err := e.live(sessionID)
	if err != nil {
		return model.Operation{}, err
	}
	operation, err := e.submit(managed, request, "command")
	if err != nil {
		return model.Operation{}, err
	}
	return e.Wait(ctx, sessionID, operation.ID, time.Duration(request.WaitMS)*time.Millisecond)
}

func (e *Engine) submit(managed *managedSession, request model.RunRequest, kind string) (model.Operation, error) {
	managed.mu.Lock()
	if managed.snapshot.State == "closed" {
		managed.mu.Unlock()
		return model.Operation{}, model.Errorf("SESSION_CLOSED", "session %s is closed; open a new shell", managed.snapshot.ID)
	}
	digest := sha256.Sum256([]byte(kind + "\x00" + request.Command))
	hash := hex.EncodeToString(digest[:])
	previous, err := e.store.Request(managed.snapshot.ID, request.RequestID, hash)
	if err != nil {
		managed.mu.Unlock()
		return model.Operation{}, err
	}
	if previous != nil {
		managed.mu.Unlock()
		return *previous, nil
	}
	if managed.active != nil {
		managed.mu.Unlock()
		return model.Operation{}, model.Errorf("SESSION_BUSY", "session %s is running %s; wait, send interactive input, or interrupt it", managed.snapshot.ID, managed.snapshot.ActiveOperationID)
	}
	operation := model.Operation{ID: "o_" + rand.Text(), SessionID: managed.snapshot.ID, Kind: kind, State: "running", Command: request.Command, RequestID: request.RequestID, StartedAt: time.Now().UTC(), Context: managed.snapshot.Context}
	running := &runningOperation{
		snapshot:      operation,
		command:       request.Command,
		confirmReview: request.ConfirmReview,
		begin:         make(chan struct{}),
		done:          make(chan struct{}),
	}
	raw := managed.rawMode && kind == "command" && rawCommandEligible(request.Command)
	rawNeedsSetup := false
	if raw {
		running.raw = true
		running.token = managed.rawToken
		if managed.rawReady {
			running.started = true
		} else {
			rawNeedsSetup = true
		}
	} else {
		running.token = rand.Text()
	}
	managed.active = running
	managed.snapshot.State = "busy"
	managed.snapshot.ActiveOperationID = operation.ID
	event := model.Event{SessionID: operation.SessionID, OperationID: operation.ID, Type: "operation.started", Operation: &operation}
	if err := e.commit(&managed.snapshot, &operation, &event, hash); err != nil {
		managed.active = nil
		managed.snapshot.State = "open"
		managed.snapshot.ActiveOperationID = ""
		running.closeDone()
		managed.mu.Unlock()
		return model.Operation{}, err
	}
	e.mu.Lock()
	e.operations[operation.ID] = running
	e.mu.Unlock()
	terminal := managed.terminal
	managed.mu.Unlock()
	// Terminal writes can backpressure on a busy remote PTY. Never hold the
	// session state lock across the write: readTerminal needs the same lock to
	// drain output and release backpressure.
	if raw {
		if rawNeedsSetup {
			if _, err := io.WriteString(terminal, rawSetupScript(running.token)); err != nil {
				return e.dispatchUncertain(running, err)
			}
			e.workers.Go(func() { e.deliverRawCommand(terminal, running) })
			return operation, nil
		}
		if _, err := io.WriteString(terminal, request.Command+"\n"); err != nil {
			return e.dispatchUncertain(running, err)
		}
		return operation, nil
	}
	if _, err := io.WriteString(terminal, shellScript(request.Command, running.token)); err != nil {
		return e.dispatchUncertain(running, err)
	}
	return operation, nil
}

func (e *Engine) deliverRawCommand(terminal model.Terminal, running *runningOperation) {
	select {
	case <-running.begin:
	case <-running.done:
		return
	case <-e.ctx.Done():
		return
	}
	running.mu.Lock()
	finished := running.snapshot.Terminal()
	running.mu.Unlock()
	if finished {
		return
	}
	if _, err := io.WriteString(terminal, running.command+"\n"); err != nil {
		_, _ = e.dispatchUncertain(running, err)
	}
}

func (e *Engine) dispatchUncertain(running *runningOperation, writeErr error) (model.Operation, error) {
	running.mu.Lock()
	changed := !running.snapshot.Terminal()
	if changed {
		running.snapshot.State = "unknown"
		now := time.Now().UTC()
		running.snapshot.FinishedAt = &now
		running.snapshot.Error = model.Errorf("DISPATCH_UNCERTAIN", "terminal write failed; the remote command may have started. Inspect the machine before retrying")
	}
	operation := running.snapshot
	running.mu.Unlock()
	if !changed {
		return operation, nil
	}
	running.closeDone()
	event := model.Event{SessionID: operation.SessionID, OperationID: operation.ID, Type: "operation.unknown", Operation: &operation}
	if persistErr := e.commit(nil, &operation, &event, ""); persistErr != nil {
		return model.Operation{}, errors.Join(writeErr, persistErr)
	}
	e.workers.Go(func() { _, _ = e.closeSession(operation.SessionID, "dispatch_uncertain") })
	return operation, nil
}

func (e *Engine) readTerminal(managed *managedSession) {
	parser := framer{text: func(data []byte) { e.output(managed, data) }, control: func(token, kind string, payload []byte) bool { return e.control(managed, token, kind, payload) }}
	buffer := make([]byte, 32<<10)
	for {
		count, err := managed.terminal.Read(buffer)
		if count > 0 {
			parser.feed(buffer[:count])
		}
		if err != nil {
			parser.flush()
			reason := "remote_closed"
			if !errors.Is(err, io.EOF) {
				reason = "transport_lost"
			}
			if _, closeErr := e.closeSession(managed.snapshot.ID, reason); closeErr != nil {
				slog.Error("close disconnected session", "session_id", managed.snapshot.ID, "error", closeErr)
			}
			return
		}
	}
}

func (e *Engine) output(managed *managedSession, data []byte) {
	managed.mu.Lock()
	if managed.snapshot.State == "closed" || len(data) == 0 {
		managed.mu.Unlock()
		return
	}
	event := model.Event{SessionID: managed.snapshot.ID, Type: "terminal.output", Text: strings.ToValidUTF8(string(data), "�")}
	var active *runningOperation
	var action *policyAction
	if current := managed.active; current != nil {
		active = current
		current.mu.Lock()
		if current.started {
			current.preview.append(data)
			event.OperationID = current.snapshot.ID
			event.Type = "operation.output"
		}
		action = inspectPolicyOutput(current, managed.rawReady, data)
		current.mu.Unlock()
	}
	if err := e.commit(nil, nil, &event, ""); err != nil {
		slog.Error("persist terminal output", "session_id", managed.snapshot.ID, "error", err)
	}
	terminal := managed.terminal
	managed.mu.Unlock()
	if action != nil && active != nil {
		e.handlePolicyAction(managed, active, terminal, action)
	}
}

func (e *Engine) handlePolicyAction(managed *managedSession, running *runningOperation, terminal model.Terminal, action *policyAction) {
	e.workers.Go(func() {
		if len(action.reply) > 0 {
			if _, err := terminal.Write(action.reply); err != nil {
				_, _ = e.dispatchUncertain(running, err)
				return
			}
		}
		if !action.finishNow {
			return
		}
		running.mu.Lock()
		policyErr := running.policyError
		running.mu.Unlock()
		if policyErr != nil {
			e.completeStoppedOperation(managed, running, "failed", policyErr, nil)
		}
	})
}

func (e *Engine) completeStoppedOperation(managed *managedSession, running *runningOperation, state string, opErr *model.Error, exit *int) {
	managed.mu.Lock()
	defer managed.mu.Unlock()
	if managed.active != running || managed.snapshot.State == "closed" {
		return
	}
	running.mu.Lock()
	if running.snapshot.Terminal() {
		running.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	running.snapshot.State = state
	running.snapshot.Error = opErr
	running.snapshot.ExitCode = exit
	running.snapshot.Notice = ""
	running.snapshot.FinishedAt = &now
	running.snapshot.Output, running.snapshot.OutputTruncated = running.preview.snapshot()
	operation := running.snapshot
	running.mu.Unlock()
	managed.snapshot.State = "open"
	managed.snapshot.ActiveOperationID = ""
	managed.snapshot.Notice = ""
	event := model.Event{SessionID: operation.SessionID, OperationID: operation.ID, Type: "operation." + operation.State, Operation: &operation, Session: &managed.snapshot}
	if err := e.commit(&managed.snapshot, &operation, &event, ""); err != nil {
		slog.Error("persist stopped operation", "session_id", managed.snapshot.ID, "error", err)
	}
	managed.active = nil
	e.mu.Lock()
	delete(e.operations, operation.ID)
	e.mu.Unlock()
	running.closeDone()
}

func (e *Engine) control(managed *managedSession, token, kind string, payload []byte) bool {
	managed.mu.Lock()
	defer managed.mu.Unlock()
	active := managed.active
	if active == nil || active.token != token || managed.snapshot.State == "closed" {
		return token == managed.rawToken
	}
	active.mu.Lock()
	defer active.mu.Unlock()
	if kind == "BEGIN" {
		active.started = true
		if active.raw {
			managed.rawReady = true
			active.signalBegin()
		}
		return true
	}
	if kind != "END" {
		return false
	}
	exit, user, uid, cwd, valid := parseCompletion(payload)
	if !valid {
		return false
	}
	now := time.Now().UTC()
	verified := &model.ShellContext{CWD: cwd, User: user, UID: uid, VerifiedAt: now}
	if active.policyError != nil {
		active.snapshot.State = "failed"
		active.snapshot.Error = active.policyError
		active.snapshot.ExitCode = nil
	} else {
		active.snapshot.State = "completed"
		if exit != 0 {
			active.snapshot.State = "failed"
		}
		if active.snapshot.State == "failed" && exit == 130 {
			active.snapshot.State = "cancelled"
		}
		if active.cancelPolicy {
			active.snapshot.State = "cancelled"
			exit = 130
		}
		active.snapshot.ExitCode = &exit
	}
	active.snapshot.Notice = ""
	active.snapshot.FinishedAt = &now
	active.snapshot.Context = verified
	active.snapshot.Output, active.snapshot.OutputTruncated = active.preview.snapshot()
	managed.snapshot.Context = verified
	managed.snapshot.LastKnownContext = nil
	managed.snapshot.ContextReset = false
	managed.snapshot.Notice = ""
	managed.snapshot.State = "open"
	managed.snapshot.ActiveOperationID = ""
	operation := active.snapshot
	event := model.Event{SessionID: operation.SessionID, OperationID: operation.ID, Type: "operation." + operation.State, Operation: &operation, Session: &managed.snapshot}
	if err := e.commit(&managed.snapshot, &operation, &event, ""); err != nil {
		slog.Error("persist command completion", "session_id", managed.snapshot.ID, "error", err)
	}
	managed.active = nil
	e.mu.Lock()
	delete(e.operations, operation.ID)
	e.mu.Unlock()
	active.closeDone()
	return true
}

func (e *Engine) Operation(sessionID, operationID string) (model.Operation, error) {
	e.mu.Lock()
	active := e.operations[operationID]
	e.mu.Unlock()
	if active != nil {
		active.mu.Lock()
		defer active.mu.Unlock()
		if active.snapshot.SessionID != sessionID {
			return model.Operation{}, model.Errorf("NOT_FOUND", "operation does not belong to this session")
		}
		operation := active.snapshot
		operation.Output, operation.OutputTruncated = active.preview.snapshot()
		return operation, nil
	}
	return e.store.Operation(sessionID, operationID)
}

func (e *Engine) Wait(ctx context.Context, sessionID, operationID string, duration time.Duration) (model.Operation, error) {
	if duration < 0 {
		return model.Operation{}, model.Errorf("INVALID_ARGUMENT", "wait duration cannot be negative")
	}
	if operationID == "" {
		err := e.EventPages(ctx, sessionID, func(page model.EventPage) bool {
			if id := page.LatestOperationID(); id != "" {
				operationID = id
			}
			return true
		})
		if err != nil {
			return model.Operation{}, err
		}
		if operationID == "" {
			return model.Operation{}, model.Errorf("NOT_FOUND", "no operations recorded for session %s yet", sessionID)
		}
	}
	waitContext, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	for {
		wake := e.Notifier()
		operation, err := e.Operation(sessionID, operationID)
		if err != nil || operation.Terminal() {
			return operation, err
		}
		if duration == 0 {
			operation.Notice = "Operation continues in this session. Use wait, read or watch with this operation ID."
			return operation, nil
		}
		select {
		case <-wake:
		case <-waitContext.Done():
			if ctx.Err() != nil {
				return model.Operation{}, ctx.Err()
			}
			operation, err := e.Operation(sessionID, operationID)
			if err == nil && !operation.Terminal() {
				operation.Notice = "Wait budget elapsed; remote execution continues. Resume waiting or inspect output using this operation ID."
			}
			return operation, err
		}
	}
}

func (e *Engine) Input(sessionID string, request model.InputRequest) (model.Session, error) {
	managed, err := e.live(sessionID)
	if err != nil {
		return model.Session{}, err
	}
	managed.mu.Lock()
	defer managed.mu.Unlock()
	data := request.Data
	if request.Newline {
		data += "\n"
	}
	if _, err := io.WriteString(managed.terminal, data); err != nil {
		return model.Session{}, fmt.Errorf("write terminal input: %w", err)
	}
	managed.snapshot.LastKnownContext = managed.snapshot.Context
	managed.snapshot.Context = nil
	managed.snapshot.Notice = "Raw terminal input may change cwd or identity. Context is unverified until the next managed command completes."
	event := model.Event{SessionID: sessionID, Type: "session.context_unverified", Session: &managed.snapshot}
	if err := e.commit(&managed.snapshot, nil, &event, ""); err != nil {
		return model.Session{}, err
	}
	return managed.snapshot, nil
}

func (e *Engine) Resize(sessionID string, request model.ResizeRequest) (model.Session, error) {
	if err := model.ValidateDimensions(request.Columns, request.Rows); err != nil {
		return model.Session{}, err
	}
	managed, err := e.live(sessionID)
	if err != nil {
		return model.Session{}, err
	}
	managed.mu.Lock()
	defer managed.mu.Unlock()
	if err := managed.terminal.Resize(request.Columns, request.Rows); err != nil {
		return model.Session{}, err
	}
	return managed.snapshot, nil
}

func (e *Engine) Interrupt(sessionID string) (model.Session, error) {
	return e.Input(sessionID, model.InputRequest{Data: "\x03"})
}

func (e *Engine) Cancel(sessionID, operationID string) (model.Operation, error) {
	e.mu.Lock()
	active := e.operations[operationID]
	e.mu.Unlock()
	if active == nil {
		return e.store.Operation(sessionID, operationID)
	}
	active.mu.Lock()
	if active.snapshot.SessionID != sessionID {
		active.mu.Unlock()
		return model.Operation{}, model.Errorf("NOT_FOUND", "operation does not belong to this session")
	}
	cancel := active.cancel
	isCommand := active.snapshot.Kind == "command" || active.snapshot.Kind == "probe"
	reviewPending := active.policyState == "review-pending"
	if reviewPending {
		active.cancelPolicy = true
	}
	raw := active.raw
	active.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if isCommand {
		if _, err := e.Interrupt(sessionID); err != nil {
			return model.Operation{}, err
		}
		if reviewPending && !raw {
			if managed, err := e.live(sessionID); err == nil {
				exit := 130
				e.completeStoppedOperation(managed, active, "cancelled", nil, &exit)
			}
		}
	}
	operation, err := e.Operation(sessionID, operationID)
	if err == nil && !operation.Terminal() {
		operation.Notice = "Cancellation requested; the operation is still running. Wait with read/wait until it reaches a terminal state before reusing the session."
	}
	return operation, err
}

func (e *Engine) CloseSession(sessionID string) (model.Session, error) {
	return e.closeSession(sessionID, "explicit_close")
}

func (e *Engine) closeSession(sessionID, reason string) (model.Session, error) {
	e.mu.Lock()
	managed := e.sessions[sessionID]
	e.mu.Unlock()
	if managed == nil {
		return e.store.Session(sessionID)
	}
	managed.mu.Lock()
	if managed.snapshot.State == "closed" {
		result := managed.snapshot
		managed.mu.Unlock()
		return result, nil
	}
	now := time.Now().UTC()
	managed.snapshot.State = "closed"
	managed.snapshot.CloseReason = reason
	managed.snapshot.ClosedAt = &now
	managed.snapshot.LastKnownContext = managed.snapshot.Context
	managed.snapshot.Context = nil
	managed.snapshot.ActiveOperationID = ""
	managed.snapshot.Notice = "This shell is closed. Open a new session: cwd, environment and switched user will reset. Remote background processes may still exist; inspect before retrying unfinished work."
	if active := managed.active; active != nil {
		active.mu.Lock()
		if !active.snapshot.Terminal() {
			active.snapshot.State = "unknown"
			active.snapshot.FinishedAt = &now
			active.snapshot.Output, active.snapshot.OutputTruncated = active.preview.snapshot()
			active.snapshot.Notice = "Connection closed without a completion record. The remote outcome is unknown; do not replay automatically."
			operation := active.snapshot
			event := model.Event{SessionID: sessionID, OperationID: operation.ID, Type: "operation.unknown", Operation: &operation}
			if err := e.commit(nil, &operation, &event, ""); err != nil {
				slog.Error("persist interrupted operation", "session_id", sessionID, "error", err)
			}
		}
		active.mu.Unlock()
		e.mu.Lock()
		delete(e.operations, active.snapshot.ID)
		e.mu.Unlock()
		active.closeDone()
	}
	snapshot := managed.snapshot
	event := model.Event{SessionID: sessionID, Type: "session.closed", Session: &snapshot}
	persistErr := e.commit(&snapshot, nil, &event, "")
	managed.mu.Unlock()
	e.mu.Lock()
	delete(e.sessions, sessionID)
	operations := make([]*runningOperation, 0, len(e.operations))
	for _, operation := range e.operations {
		operations = append(operations, operation)
	}
	e.mu.Unlock()
	var cancellations []context.CancelFunc
	for _, operation := range operations {
		operation.mu.Lock()
		if operation.snapshot.SessionID == sessionID && operation.cancel != nil {
			cancellations = append(cancellations, operation.cancel)
		}
		operation.mu.Unlock()
	}
	for _, cancel := range cancellations {
		cancel()
	}
	terminalErr := managed.terminal.Close()
	managed.filesMu.Lock()
	var filesErr error
	if managed.files != nil {
		filesErr = managed.files.Close()
		managed.files = nil
	}
	managed.filesMu.Unlock()
	return snapshot, errors.Join(persistErr, terminalErr, filesErr)
}

func (e *Engine) Close() error {
	e.cancel()
	e.mu.Lock()
	ids := make([]string, 0, len(e.sessions))
	for id := range e.sessions {
		ids = append(ids, id)
	}
	e.mu.Unlock()
	var result error
	for _, id := range ids {
		_, err := e.closeSession(id, "daemon_shutdown")
		result = errors.Join(result, err)
	}
	e.workers.Wait()
	return result
}

func (e *Engine) AuthRequired(profile string, failure *model.Error) error {
	sessions, err := e.store.Sessions()
	if err != nil {
		return err
	}
	for _, session := range sessions {
		if session.State == "closed" || session.Target.Profile != profile {
			continue
		}
		event := model.Event{SessionID: session.ID, Type: "auth.required", Error: failure}
		if err := e.commit(nil, nil, &event, ""); err != nil {
			return err
		}
	}
	return nil
}
