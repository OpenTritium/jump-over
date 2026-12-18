package mcpserve

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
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
	Session   string `json:"session" jsonschema:"Session id (or '-' for the only live session)."`
	Command   string `json:"command" jsonschema:"Exact shell command; quoting is preserved verbatim."`
	RequestID string `json:"request_id,omitempty" jsonschema:"Stable id so retries are idempotent."`
	WaitMS    int64  `json:"wait_ms,omitempty" jsonschema:"Bounded wait in ms; default 15000. Expiry returns a running handle, it does not stop execution."`
}

type runOut struct {
	Operation model.Operation `json:"operation"`
}

type inputIn struct {
	Session string `json:"session" jsonschema:"Session id."`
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
	Session     string `json:"session" jsonschema:"Session id."`
	OperationID string `json:"operation_id,omitempty" jsonschema:"Operation id; defaults to the latest operation."`
	WaitMS      int64  `json:"wait_ms,omitempty" jsonschema:"Bounded wait in ms before returning (may return a running handle)."`
}

type readOut struct {
	Operation model.Operation `json:"operation"`
}

type waitIn struct {
	Session     string `json:"session" jsonschema:"Session id."`
	OperationID string `json:"operation_id" jsonschema:"Operation id to wait for."`
	TimeoutMS   int64  `json:"timeout_ms,omitempty" jsonschema:"Bounded wait in ms; default 30000. Expiry returns a running handle."`
}

type waitOut struct {
	Operation model.Operation `json:"operation"`
}

type cancelIn struct {
	Session     string `json:"session" jsonschema:"Session id."`
	OperationID string `json:"operation_id" jsonschema:"Operation id to cancel (works for commands and transfers)."`
}

type cancelOut struct {
	Operation model.Operation `json:"operation"`
}

type filesIn struct {
	Session     string `json:"session" jsonschema:"Session id (or '-' for the only live session)."`
	Action      string `json:"action" jsonschema:"One of: ls, stat, get, put, mkdir, mv, rm."`
	Path        string `json:"path" jsonschema:"Absolute remote path (inside the asset's SFTP virtual root)."`
	Destination string `json:"destination,omitempty" jsonschema:"mv only: absolute remote destination path inside the asset's SFTP virtual root."`
	LocalPath   string `json:"local_path,omitempty" jsonschema:"get/put only: absolute path on the machine running the daemon."`
	Overwrite   bool   `json:"overwrite,omitempty" jsonschema:"Explicitly allow replacing an existing file (never implicit)."`
	Recursive   bool   `json:"recursive,omitempty" jsonschema:"get/put: copy a directory tree by mirroring contents; rm: delete a non-empty directory."`
	Confirm     bool   `json:"confirm,omitempty" jsonschema:"Required true for rm."`
	WaitMS      int64  `json:"wait_ms,omitempty" jsonschema:"Bounded wait for transfers in ms; default 5000."`
}

type filesOut struct {
	Result model.FileResult `json:"result"`
}

type watchIn struct {
	Session  string `json:"session" jsonschema:"Session id (or '-' for the only live session)."`
	After    uint64 `json:"after,omitempty" jsonschema:"Resume after this event sequence number."`
	Types    string `json:"types,omitempty" jsonschema:"Comma-separated event types to include."`
	UntilOp  string `json:"until_operation,omitempty" jsonschema:"Stop after this operation reaches a terminal state."`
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
		var st model.AuthStatus
		if err := s.call(ctx, "GET", "/v1/auth/"+url.PathEscape(profile), nil, &st); err != nil {
			return nil, authStatusOut{}, err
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
		path := "/v1/assets?profile=" + url.QueryEscape(profile) + "&search=" + url.QueryEscape(in.Search)
		var assets []model.Asset
		if err := s.call(ctx, "GET", path, nil, &assets); err != nil {
			return nil, assetsOut{}, err
		}
		return text(assetsOut{Assets: assets})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolOpen,
		Description: "Open a persistent shell session on an asset. The session keeps cd/export/su across run calls. Use previous_session after a context reset.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in openIn) (*mcp.CallToolResult, openOut, error) {
		body := model.OpenRequest{
			Profile:           orDefault(in.Profile, "default"),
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
		var sess model.Session
		if err := s.call(ctx, "POST", "/v1/sessions", body, &sess); err != nil {
			return nil, openOut{}, err
		}
		return text(openOut{Session: sess})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolSessions,
		Description: "List sessions known to the daemon.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in sessionsIn) (*mcp.CallToolResult, sessionsOut, error) {
		var sessions []model.Session
		if err := s.call(ctx, "GET", "/v1/sessions", nil, &sessions); err != nil {
			return nil, sessionsOut{}, err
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

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolStatus,
		Description: "Show one session's detailed status including shell context and any reset notice.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in sessionRef) (*mcp.CallToolResult, sessionOut, error) {
		var sess model.Session
		if err := s.call(ctx, "GET", "/v1/sessions/"+url.PathEscape(in.Session), nil, &sess); err != nil {
			return nil, sessionOut{}, err
		}
		return text(sessionOut{Session: sess})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolClose,
		Description: "Close a session. Immutable history stays with the old id; open a new session for further work.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in sessionRef) (*mcp.CallToolResult, sessionOut, error) {
		var sess model.Session
		if err := s.call(ctx, "DELETE", "/v1/sessions/"+url.PathEscape(in.Session), nil, &sess); err != nil {
			return nil, sessionOut{}, err
		}
		return text(sessionOut{Session: sess})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolRun,
		Description: "Run one shell command in a session's persistent shell. Returns an operation; use wait/read for output and exit status. If the outcome is unknown, check read/wait instead of re-running.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in runIn) (*mcp.CallToolResult, runOut, error) {
		if in.Command == "" {
			return nil, runOut{}, fmt.Errorf("invalid arguments: command is required")
		}
		body := model.RunRequest{Command: in.Command, RequestID: in.RequestID, WaitMS: orDefaultInt64(in.WaitMS, 15000)}
		var op model.Operation
		if err := s.call(ctx, "POST", "/v1/sessions/"+url.PathEscape(in.Session)+"/run", body, &op); err != nil {
			return nil, runOut{}, err
		}
		return text(runOut{Operation: op})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolInput,
		Description: "Send raw bytes to a session terminal (interactive prompts, Ctrl sequences).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in inputIn) (*mcp.CallToolResult, inputOut, error) {
		body := model.InputRequest{Data: in.Data, Newline: in.Newline}
		var sess model.Session
		if err := s.call(ctx, "POST", "/v1/sessions/"+url.PathEscape(in.Session)+"/input", body, &sess); err != nil {
			return nil, inputOut{}, err
		}
		return text(inputOut{Session: sess})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolInterrupt,
		Description: "Send interrupt intent (Ctrl-C) to a session's foreground work; observe the result with read/wait.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in sessionRef) (*mcp.CallToolResult, interruptOut, error) {
		var sess model.Session
		if err := s.call(ctx, "POST", "/v1/sessions/"+url.PathEscape(in.Session)+"/interrupt", nil, &sess); err != nil {
			return nil, interruptOut{}, err
		}
		return text(interruptOut{Session: sess})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolRead,
		Description: "Read one operation's output, exit code and shell context; optional bounded wait.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, readOut, error) {
		opID := in.OperationID
		if opID == "" {
			latest, err := s.latestOperation(ctx, in.Session)
			if err != nil {
				return nil, readOut{}, err
			}
			opID = latest
		}
		op, err := s.waitOperation(ctx, in.Session, opID, in.WaitMS)
		if err != nil {
			return nil, readOut{}, err
		}
		return text(readOut{Operation: *op})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolWait,
		Description: "Bounded wait for one operation to finish. Expiry returns the still-running handle: waiting longer is fine, do not assume failure.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in waitIn) (*mcp.CallToolResult, waitOut, error) {
		op, err := s.waitOperation(ctx, in.Session, in.OperationID, orDefaultInt64(in.TimeoutMS, 30000))
		if err != nil {
			return nil, waitOut{}, err
		}
		return text(waitOut{Operation: *op})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolCancel,
		Description: "Cancel a running operation, including file transfers.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in cancelIn) (*mcp.CallToolResult, cancelOut, error) {
		var op model.Operation
		path := "/v1/sessions/" + url.PathEscape(in.Session) + "/operations/" + url.PathEscape(in.OperationID) + "/cancel"
		if err := s.call(ctx, "POST", path, nil, &op); err != nil {
			return nil, cancelOut{}, err
		}
		return text(cancelOut{Operation: op})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolFiles,
		Description: "File operations on the asset via SFTP: ls, stat, get, put, mkdir, mv, rm. get/put transfer between the asset and the machine running the daemon (local_path must be absolute there). Directories require recursive=true; rm requires confirm=true; overwrites require overwrite=true.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in filesIn) (*mcp.CallToolResult, filesOut, error) {
		switch in.Action {
		case "ls", "stat", "get", "put", "mkdir", "mv", "rm":
		default:
			return nil, filesOut{}, fmt.Errorf("invalid arguments: action must be one of ls,stat,get,put,mkdir,mv,rm")
		}
		if in.Action == "rm" && !in.Confirm {
			return nil, filesOut{}, fmt.Errorf("invalid arguments: rm requires confirm=true")
		}
		if (in.Action == "get" || in.Action == "put") && in.LocalPath == "" {
			return nil, filesOut{}, fmt.Errorf("invalid arguments: %s requires local_path (absolute, on the daemon machine)", in.Action)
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
		var res model.FileResult
		if err := s.call(ctx, "POST", "/v1/sessions/"+url.PathEscape(in.Session)+"/files", body, &res); err != nil {
			return nil, filesOut{}, err
		}
		if err := transferFailure(res.Operation); err != nil {
			return nil, filesOut{}, err
		}
		return text(filesOut{Result: res})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        toolWatch,
		Description: "Collect recent session events (bounded). Use until_operation to wait for a background task's terminal event; a timeout with no terminal event is not an execution failure.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in watchIn) (*mcp.CallToolResult, watchOut, error) {
		return s.watch(ctx, in)
	})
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

// sessionOut is the shared single-session output.
type sessionOut struct {
	Session model.Session `json:"session"`
}

// latestOperation finds the newest operation id from the event log.
func (s *serverAdapter) latestOperation(ctx context.Context, session string) (string, error) {
	var page model.EventPage
	path := "/v1/sessions/" + url.PathEscape(session) + "/events?after=0&limit=100"
	if err := s.call(ctx, "GET", path, nil, &page); err != nil {
		return "", err
	}
	for i := len(page.Events) - 1; i >= 0; i-- {
		if page.Events[i].OperationID != "" {
			return page.Events[i].OperationID, nil
		}
	}
	return "", fmt.Errorf("no operations recorded for session %s yet", session)
}

// waitOperation reads one operation with an optional bounded server-side wait.
func (s *serverAdapter) waitOperation(ctx context.Context, session, opID string, waitMS int64) (*model.Operation, error) {
	path := "/v1/sessions/" + url.PathEscape(session) + "/operations/" + url.PathEscape(opID)
	if waitMS > 0 {
		path += "?wait_ms=" + strconv.FormatInt(waitMS, 10)
	}
	var op model.Operation
	if err := s.call(ctx, "GET", path, nil, &op); err != nil {
		return nil, err
	}
	return &op, nil
}

// watch streams events until until_operation goes terminal, the event budget
// is spent, or max_ms elapses. It never ties the tool lifetime to the daemon
// stream beyond those bounds.
func (s *serverAdapter) watch(ctx context.Context, in watchIn) (*mcp.CallToolResult, watchOut, error) {
	out := watchOut{Events: []model.Event{}}
	budget := int64(30000)
	if in.MaxMS > 0 {
		budget = in.MaxMS
	}
	deadline, cancel := context.WithTimeout(ctx, msDuration(budget))
	defer cancel()
	err := s.client.Watch(deadline, in.Session, in.After, func(ev model.Event) error {
		if in.Types != "" && !typeAllowed(in.Types, ev.Type) {
			return nil
		}
		out.Events = append(out.Events, ev)
		out.LastCursor = ev.Sequence
		if in.UntilOp != "" && ev.OperationID == in.UntilOp && operationTerminal(ev) {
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
		return nil, watchOut{}, err
	}
	return text(out)
}

// typeAllowed checks a comma-separated allow-list against one event type.
func typeAllowed(list, t string) bool {
	for _, part := range splitComma(list) {
		if part == t {
			return true
		}
	}
	return false
}

func splitComma(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == ',' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	return out
}

// operationTerminal mirrors Operation.Terminal for event payloads that carry
// the state only in the type.
func operationTerminal(ev model.Event) bool {
	if ev.Operation != nil {
		return ev.Operation.Terminal()
	}
	for _, suffix := range []string{".completed", ".failed", ".cancelled", ".unknown"} {
		if len(ev.Type) >= len(suffix) && ev.Type[len(ev.Type)-len(suffix):] == suffix {
			return true
		}
	}
	return false
}

// errWatchDone stops the daemon stream from inside the callback.
var errWatchDone = fmt.Errorf("watch: stop condition reached")

// msDuration converts milliseconds to a duration.
func msDuration(ms int64) time.Duration { return time.Duration(ms) * time.Millisecond }

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func orDefaultInt64(v, d int64) int64 {
	if v == 0 {
		return d
	}
	return v
}
