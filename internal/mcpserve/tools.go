package mcpserve

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/OpenTritium/jump-over/internal/model"
)

// Tool input/output schemas. Passwords and secrets are absent by design:
// there is no tool that could carry them.

type authStatusIn struct {
	Profile string `json:"profile,omitempty" jsonschema:"Auth profile name (default 'default')."`
}

type authStatusOut struct {
	Status model.AuthStatus `json:"status"`
}

type assetsIn struct {
	Profile string `json:"profile,omitempty" jsonschema:"Auth profile name (default 'default')."`
	Search  string `json:"search,omitempty" jsonschema:"Show only assets whose name or address contains this text."`
}

type assetsOut struct {
	Assets []model.Asset `json:"assets"`
}

type openIn struct {
	Profile    string `json:"profile,omitempty" jsonschema:"Auth profile name (default 'default')."`
	Asset      string `json:"asset" jsonschema:"Asset UUID, or a name that matches exactly one permitted asset."`
	Account    string `json:"account,omitempty" jsonschema:"Account UUID or unique account name; required when multiple accounts are authorized."`
	Transport  string `json:"transport,omitempty" jsonschema:"Choose auto, native or web; default auto prefers native SSH."`
	PreviousID string `json:"previous_session,omitempty" jsonschema:"Closed session being replaced. The new shell has a new ID and resets cwd, environment and switched user."`
}

type openOut struct {
	Session model.Session `json:"session"`
}

type sessionsIn struct {
	State string `json:"state,omitempty" jsonschema:"Optionally filter to 'open' or 'closed'."`
}

type sessionsOut struct {
	Sessions []model.Session `json:"sessions"`
}

type runIn struct {
	sessionRef
	Command       string `json:"command" jsonschema:"Exact shell command; quoting is preserved verbatim."`
	RequestID     string `json:"request_id,omitempty" jsonschema:"Stable id so retries are idempotent."`
	WaitMS        int64  `json:"wait_ms,omitempty" jsonschema:"Bounded wait in ms; default 15000. Expiry returns a running handle, it does not stop execution."`
	ConfirmReview bool   `json:"confirm_review,omitempty" jsonschema:"Submit a command blocked by JumpServer command review to reviewers. Without it the command is cancelled with COMMAND_REVIEW_REQUIRED."`
}

type operationOut struct {
	Operation model.Operation `json:"operation"`
}

type inputIn struct {
	sessionRef
	Data    string `json:"data" jsonschema:"Bytes to write to the terminal."`
	Newline bool   `json:"newline,omitempty" jsonschema:"Append a newline after the data."`
}

type inputOut struct {
	Session model.Session `json:"session"`
}

type interruptOut struct {
	Session model.Session `json:"session"`
}

type readIn struct {
	sessionRef
	OperationID string `json:"operation_id,omitempty" jsonschema:"Operation id; defaults to the latest operation."`
	WaitMS      int64  `json:"wait_ms,omitempty" jsonschema:"Bounded wait in ms before returning (may return a running handle)."`
}

type waitIn struct {
	sessionRef
	OperationID string `json:"operation_id" jsonschema:"Operation id to wait for."`
	TimeoutMS   int64  `json:"timeout_ms,omitempty" jsonschema:"Bounded wait in ms; default 30000. Expiry returns a running handle."`
}

type cancelIn struct {
	sessionRef
	OperationID string `json:"operation_id" jsonschema:"Operation id to cancel (works for commands and transfers)."`
}

type filesIn struct {
	sessionRef
	Action      string `json:"action" jsonschema:"One of: ls, stat, get, put, mkdir, mv, rm."`
	Path        string `json:"path" jsonschema:"Absolute remote path (inside the asset's SFTP virtual root)."`
	Destination string `json:"destination,omitempty" jsonschema:"mv only: absolute remote destination path inside the asset's SFTP virtual root."`
	LocalPath   string `json:"local_path,omitempty" jsonschema:"get/put only: absolute path on the machine running JumpOver."`
	Overwrite   bool   `json:"overwrite,omitempty" jsonschema:"Explicitly allow replacing an existing file for put/get, or mv where the transport supports atomic replacement (never implicit)."`
	Recursive   bool   `json:"recursive,omitempty" jsonschema:"ls: include descendant entries without following symlinks. get/put: copy a directory tree by mirroring contents. rm: required to delete any directory, including an empty one, and its contents."`
	Confirm     bool   `json:"confirm,omitempty" jsonschema:"Required true for rm."`
	WaitMS      int64  `json:"wait_ms,omitempty" jsonschema:"Bounded wait for transfers in ms; default 5000."`
}

type filesOut struct {
	Result model.FileResult `json:"result"`
}

type watchIn struct {
	sessionRef
	After    uint64 `json:"after,omitempty" jsonschema:"Resume after this event sequence number. Defaults to 0, which replays retained history; pass a known cursor to follow only newer events."`
	Types    string `json:"types,omitempty" jsonschema:"Comma-separated event types to include. Filters event type only and does not restrict which operations are replayed."`
	UntilOp  string `json:"until_operation,omitempty" jsonschema:"Stop after this operation reaches a terminal state. Does not filter out events committed before it; prefer read/wait for one operation, or pass after to avoid old output."`
	MaxMS    int64  `json:"max_ms,omitempty" jsonschema:"Maximum stream duration in ms; default 30000."`
	MaxCount int64  `json:"max_count,omitempty" jsonschema:"Stop after emitting this many events."`
}

type watchOut struct {
	Events     []model.Event `json:"events"`
	LastCursor uint64        `json:"last_cursor,omitempty"`
	TimedOut   bool          `json:"timed_out,omitempty"`
}

// register declares every tool with typed narrow schemas.
func (s *serverAdapter) register(server *mcp.Server) {
	const (
		toolAuthStatus = "auth_status"
		toolAssets     = "assets"
		toolOpen       = "session_open"
		toolSessions   = "session_list"
		toolStatus     = "session_status"
		toolClose      = "session_close"
		toolRun        = "run"
		toolInput      = "input"
		toolInterrupt  = "interrupt"
		toolRead       = "read"
		toolWait       = "wait"
		toolCancel     = "cancel"
		toolFiles      = "files"
		toolWatch      = "watch"
	)

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolAuthStatus,
		Description: "Show authentication status of a profile. When it reports needs_input or invalid auth, tell the local user to run `jump login` in a terminal.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in authStatusIn) (*mcp.CallToolResult, authStatusOut, error) {
		profile := in.Profile
		if profile == "" {
			profile = "default"
		}
		st, err := s.gateway.Status(ctx, profile)
		if err != nil {
			return nil, authStatusOut{}, toolError(err)
		}
		return text(authStatusOut{Status: st})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolAssets,
		Description: "List JumpServer assets the authenticated profile may reach.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in assetsIn) (*mcp.CallToolResult, assetsOut, error) {
		profile := in.Profile
		if profile == "" {
			profile = "default"
		}
		assets, err := s.gateway.Assets(ctx, profile, in.Search)
		if err != nil {
			return nil, assetsOut{}, toolError(err)
		}
		return text(assetsOut{Assets: assets})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolOpen,
		Description: "Open a persistent shell on an asset. " + s.lifetime + " Use previous_session after a context reset.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in openIn) (*mcp.CallToolResult, openOut, error) {
		body := model.OpenRequest{
			Profile:           in.Profile,
			Asset:             in.Asset,
			Account:           in.Account,
			Transport:         in.Transport,
			PreviousSessionID: in.PreviousID,
			Columns:           120,
			Rows:              32,
		}
		if body.Asset == "" {
			return nil, openOut{}, fmt.Errorf("invalid arguments: asset is required")
		}
		sess, err := s.sessions.Open(ctx, body)
		if err != nil {
			return nil, openOut{}, toolError(err)
		}
		return text(openOut{Session: sess})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolSessions,
		Description: "List sessions. " + s.lifetime,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in sessionsIn) (*mcp.CallToolResult, sessionsOut, error) {
		sessions, err := s.sessions.Sessions()
		if err != nil {
			return nil, sessionsOut{}, toolError(err)
		}
		if in.State != "" {
			filtered := make([]model.Session, 0, len(sessions))
			for _, s := range sessions {
				if s.State == in.State {
					filtered = append(filtered, s)
				}
			}
			sessions = filtered
		}
		return text(sessionsOut{Sessions: sessions})
	})

	addSessionTool(server, s.sessions, &mcp.Tool{
		Name:        toolStatus,
		Description: "Show one session's detailed status including shell context and any reset notice.",
	}, func(ctx context.Context, id string, _ sessionRef) (*mcp.CallToolResult, sessionOut, error) {
		sess, err := s.sessions.Session(id)
		if err != nil {
			return nil, sessionOut{}, toolError(err)
		}
		return text(sessionOut{Session: sess})
	})

	addSessionTool(server, s.sessions, &mcp.Tool{
		Name:        toolClose,
		Description: "Close a session. Immutable history stays with the old id; open a new session for further work.",
	}, func(ctx context.Context, id string, _ sessionRef) (*mcp.CallToolResult, sessionOut, error) {
		sess, err := s.sessions.CloseSession(id)
		if err != nil {
			return nil, sessionOut{}, toolError(err)
		}
		return text(sessionOut{Session: sess})
	})

	addSessionTool(server, s.sessions, &mcp.Tool{
		Name:        toolRun,
		Description: "Run one shell command in a persistent shell. Inline Kitty, iTerm2 and Sixel graphics are returned as images. Non-zero remote exits are returned as normal tool results with state/exit_code; inspect those fields rather than relying on MCP isError. Use wait/read for unfinished operations. If the outcome is unknown, check read/wait instead of re-running.",
	}, func(ctx context.Context, id string, in runIn) (*mcp.CallToolResult, operationOut, error) {
		if in.Command == "" {
			return nil, operationOut{}, fmt.Errorf("invalid arguments: command is required")
		}
		body := model.RunRequest{Command: in.Command, RequestID: in.RequestID, WaitMS: orDefaultInt64(in.WaitMS, 15000), ConfirmReview: in.ConfirmReview}
		op, err := s.sessions.Run(ctx, id, body)
		if err != nil {
			return nil, operationOut{}, toolError(err)
		}
		return s.operationResult(ctx, op)
	})

	addSessionTool(server, s.sessions, &mcp.Tool{
		Name:        toolInput,
		Description: "Send raw bytes to a session terminal (interactive prompts, Ctrl sequences).",
	}, func(ctx context.Context, id string, in inputIn) (*mcp.CallToolResult, inputOut, error) {
		body := model.InputRequest{Data: in.Data, Newline: in.Newline}
		sess, err := s.sessions.Input(id, body)
		if err != nil {
			return nil, inputOut{}, toolError(err)
		}
		return text(inputOut{Session: sess})
	})

	addSessionTool(server, s.sessions, &mcp.Tool{
		Name:        toolInterrupt,
		Description: "Send interrupt intent (Ctrl-C) to a session's foreground work; observe the result with read/wait.",
	}, func(ctx context.Context, id string, _ sessionRef) (*mcp.CallToolResult, interruptOut, error) {
		sess, err := s.sessions.Interrupt(id)
		if err != nil {
			return nil, interruptOut{}, toolError(err)
		}
		return text(interruptOut{Session: sess})
	})

	addSessionTool(server, s.sessions, &mcp.Tool{
		Name:        toolRead,
		Description: "Read one operation's output, inline images, exit code and shell context; optional bounded wait. Non-zero remote exits are normal results with state/exit_code, not MCP errors. Prefer read/wait over watch when waiting for a single operation.",
	}, func(ctx context.Context, id string, in readIn) (*mcp.CallToolResult, operationOut, error) {
		return s.waitOperation(ctx, id, in.OperationID, in.WaitMS)
	})

	addSessionTool(server, s.sessions, &mcp.Tool{
		Name:        toolWait,
		Description: "Bounded wait for one operation to finish. Expiry returns the still-running handle: waiting longer is fine, do not assume failure. Non-zero remote exits are normal results with state/exit_code, not MCP errors.",
	}, func(ctx context.Context, id string, in waitIn) (*mcp.CallToolResult, operationOut, error) {
		if in.OperationID == "" {
			return nil, operationOut{}, model.Errorf("INVALID_ARGUMENT", "operation_id is required")
		}
		return s.waitOperation(ctx, id, in.OperationID, orDefaultInt64(in.TimeoutMS, 30000))
	})

	addSessionTool(server, s.sessions, &mcp.Tool{
		Name:        toolCancel,
		Description: "Request cancellation of a running operation, including file transfers. Cancellation is asynchronous: the returned operation may still be running and carries a notice. Wait with read/wait until it reaches a terminal state before reusing the session.",
	}, func(ctx context.Context, id string, in cancelIn) (*mcp.CallToolResult, operationOut, error) {
		op, err := s.sessions.Cancel(id, in.OperationID)
		if err != nil {
			return nil, operationOut{}, toolError(err)
		}
		return s.operationResult(ctx, op)
	})

	addSessionTool(server, s.sessions, &mcp.Tool{
		Name:        toolFiles,
		Description: "File operations on the asset via SFTP: ls, stat, get, put, mkdir, mv, rm. get/put transfer between the asset and the machine running JumpOver (local_path must be absolute there). ls with recursive=true lists descendants; directory get/put and deleting any directory require recursive=true; rm requires confirm=true; replacing an existing file requires overwrite=true and uses a staged swap so the original survives failures. Symbolic links are rejected rather than followed.",
	}, func(ctx context.Context, id string, in filesIn) (*mcp.CallToolResult, filesOut, error) {
		switch in.Action {
		case "ls", "stat", "get", "put", "mkdir", "mv", "rm":
		default:
			return nil, filesOut{}, fmt.Errorf("invalid arguments: action must be one of ls,stat,get,put,mkdir,mv,rm")
		}
		if in.Action == "rm" && !in.Confirm {
			return nil, filesOut{}, fmt.Errorf("invalid arguments: rm requires confirm=true")
		}
		if (in.Action == "get" || in.Action == "put") && in.LocalPath == "" {
			return nil, filesOut{}, fmt.Errorf("invalid arguments: %s requires local_path (absolute, on the JumpOver machine)", in.Action)
		}
		body := model.FileRequest{
			Action:      in.Action,
			Path:        in.Path,
			Destination: in.Destination,
			LocalPath:   in.LocalPath,
			Overwrite:   in.Overwrite,
			Recursive:   in.Recursive,
			Confirm:     in.Confirm,
			WaitMS:      orDefaultInt64(in.WaitMS, 5000),
		}
		res, err := s.sessions.Files(ctx, id, body)
		if err != nil {
			return nil, filesOut{}, toolError(err)
		}
		if err := transferFailure(res.Operation); err != nil {
			return nil, filesOut{}, err
		}
		return text(filesOut{Result: res})
	})

	addSessionTool(server, s.sessions, &mcp.Tool{
		Name:        toolWatch,
		Description: "Collect retained session events and follow new ones (bounded). Without after, replay starts at retained history cursor 0; until_operation only stops at that operation's terminal event and does not filter older events. Prefer read/wait to wait for a single operation; when following a background task, pass after to avoid replaying old output. A timeout with no terminal event is not an execution failure.",
	}, s.watch)
}

// transferFailure turns a terminal transfer failure into a tool error so the
// caller does not have to parse the operation envelope to notice it. A still
// running transfer handle stays a normal result.
func transferFailure(op *model.Operation) error {
	if op == nil {
		return nil
	}
	switch op.State {
	case "failed", "cancelled", "unknown":
	default:
		return nil
	}
	if op.Error != nil {
		return fmt.Errorf("transfer %s %s: %s: %s", op.ID, op.State, op.Error.Code, op.Error.Message)
	}
	if op.State == "unknown" {
		return fmt.Errorf("transfer %s outcome unknown; check read/wait before retrying", op.ID)
	}
	return fmt.Errorf("transfer %s %s", op.ID, op.State)
}

// sessionRef is the shared single-session input.
type sessionRef struct {
	Session string `json:"session" jsonschema:"Session id, or '-' for the only live session."`
}

func (r sessionRef) resolve(sessions sessionEngine) (string, error) {
	if r.Session == "-" {
		return sessions.OnlyLiveSession()
	}
	return r.Session, nil
}

// Resolve once per call so a concurrent close or open cannot retarget a wait.
func addSessionTool[In interface {
	resolve(sessionEngine) (string, error)
}, Out any](
	server *mcp.Server, sessions sessionEngine, tool *mcp.Tool,
	handle func(context.Context, string, In) (*mcp.CallToolResult, Out, error),
) {
	mcp.AddTool(server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		id, err := in.resolve(sessions)
		if err != nil {
			var zero Out
			return nil, zero, toolError(err)
		}
		return handle(ctx, id, in)
	})
}

// sessionOut is the shared single-session output.
type sessionOut struct {
	Session model.Session `json:"session"`
}

// waitOperation reads one operation with an optional bounded server-side wait.
func (s *serverAdapter) waitOperation(ctx context.Context, session, opID string, waitMS int64) (*mcp.CallToolResult, operationOut, error) {
	if waitMS < 0 || waitMS > model.MaxWaitMS {
		return nil, operationOut{}, model.Errorf("INVALID_ARGUMENT", "wait_ms must be between 0 and %d milliseconds", model.MaxWaitMS)
	}
	op, err := s.sessions.Wait(ctx, session, opID, time.Duration(waitMS)*time.Millisecond)
	if err != nil {
		return nil, operationOut{}, toolError(err)
	}
	return s.operationResult(ctx, op)
}

// watch streams events until until_operation goes terminal, the event budget
// is spent, or max_ms elapses.
func (s *serverAdapter) watch(ctx context.Context, id string, in watchIn) (*mcp.CallToolResult, watchOut, error) {
	out := watchOut{Events: []model.Event{}}
	budget := int64(30000)
	if in.MaxMS > 0 {
		budget = in.MaxMS
	}
	deadline, cancel := context.WithTimeout(ctx, time.Duration(budget)*time.Millisecond)
	defer cancel()
	var types map[string]bool
	if in.Types != "" {
		types = make(map[string]bool)
		for part := range strings.SplitSeq(in.Types, ",") {
			if part = strings.TrimSpace(part); part != "" {
				types[part] = true
			}
		}
	}
	err := s.sessions.Watch(deadline, id, in.After, func(ev model.Event) error {
		out.LastCursor = ev.Sequence
		if types == nil || types[ev.Type] {
			out.Events = append(out.Events, ev)
		}
		if in.UntilOp != "" && ev.OperationID == in.UntilOp && ev.OperationTerminal() {
			return errWatchDone
		}
		if in.MaxCount > 0 && int64(len(out.Events)) >= in.MaxCount {
			return errWatchDone
		}
		return nil
	})
	switch {
	case err == nil || errors.Is(err, errWatchDone):
	case deadline.Err() != nil:
		out.TimedOut = true
	default:
		return nil, watchOut{}, toolError(err)
	}
	return s.watchResult(ctx, out)
}

// errWatchDone stops the stream from inside the callback.
var errWatchDone = fmt.Errorf("watch: stop condition reached")

func orDefaultInt64(v, d int64) int64 {
	if v == 0 {
		return d
	}
	return v
}
