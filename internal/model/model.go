package model

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

const Version = "0.2.0"

// MaxWaitMS bounds bounded wait requests accepted by the daemon.
const MaxWaitMS = 120000

// PreviewPart is the head/tail size retained in an operation output preview.
const PreviewPart = 8 << 10

// PreviewOutput formats a bounded head/tail preview of operation output.
func PreviewOutput(output string) (string, bool) {
	if len(output) <= 2*PreviewPart {
		return output, false
	}
	preview := output[:PreviewPart] + "\n[preview truncated]\n" + output[len(output)-PreviewPart:]
	return strings.ToValidUTF8(preview, "�"), true
}

const (
	TransportAuto   = "auto"
	TransportNative = "native"
	TransportWeb    = "web"
)

// NormalizeTransport validates and canonicalizes a transport name.
func NormalizeTransport(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", TransportAuto:
		return TransportAuto, nil
	case TransportNative:
		return TransportNative, nil
	case TransportWeb:
		return TransportWeb, nil
	default:
		return "", Errorf("INVALID_ARGUMENT", "transport must be auto, native, or web")
	}
}

type Error struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func PublicError(err error) *Error {
	if known, ok := errors.AsType[*Error](err); ok {
		return known
	}
	return &Error{Code: "INTERNAL_ERROR", Message: err.Error()}
}

type LoginRequest struct {
	Profile  string `json:"profile"`
	BaseURL  string `json:"base_url"`
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
	Remember bool   `json:"remember"`
	MFAType  string `json:"mfa_type,omitempty"`
	MFACode  string `json:"mfa_code,omitempty"`
	Captcha  string `json:"captcha,omitempty"`
	OrgID    string `json:"org_id,omitempty"`
}

type AuthStatus struct {
	Profile          string     `json:"profile"`
	BaseURL          string     `json:"base_url,omitempty"`
	Username         string     `json:"username,omitempty"`
	State            string     `json:"state"`
	WebAuthenticated bool       `json:"web_authenticated"`
	Remembered       bool       `json:"remembered"`
	CheckedAt        time.Time  `json:"checked_at"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	NeedsInput       string     `json:"needs_input,omitempty"`
	MFATypes         []string   `json:"mfa_types,omitempty"`
	CaptchaPath      string     `json:"captcha_path,omitempty"`
	Message          string     `json:"message,omitempty"`
}

type Asset struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
}

type Account struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Username string   `json:"username"`
	Actions  []string `json:"actions,omitempty"`
}

type Target struct {
	Profile   string   `json:"profile"`
	Asset     Asset    `json:"asset"`
	Account   Account  `json:"account"`
	Protocols []string `json:"protocols"`
	SFTPRoot  string   `json:"sftp_root,omitempty"`
}

type OpenRequest struct {
	Profile           string `json:"profile,omitempty"`
	Asset             string `json:"asset"`
	Account           string `json:"account,omitempty"`
	Transport         string `json:"transport,omitempty"`
	PreviousSessionID string `json:"previous_session_id,omitempty"`
	Columns           int    `json:"columns,omitempty"`
	Rows              int    `json:"rows,omitempty"`
}

type ShellContext struct {
	CWD        string    `json:"cwd"`
	User       string    `json:"user"`
	UID        string    `json:"uid"`
	VerifiedAt time.Time `json:"verified_at"`
}

type Session struct {
	ID                string        `json:"session_id"`
	Target            Target        `json:"target"`
	State             string        `json:"state"`
	Transport         string        `json:"transport"`
	Context           *ShellContext `json:"context,omitempty"`
	LastKnownContext  *ShellContext `json:"last_known_context,omitempty"`
	ContextReset      bool          `json:"context_reset"`
	PreviousSessionID string        `json:"previous_session_id,omitempty"`
	ActiveOperationID string        `json:"active_operation_id,omitempty"`
	CreatedAt         time.Time     `json:"created_at"`
	ClosedAt          *time.Time    `json:"closed_at,omitempty"`
	CloseReason       string        `json:"close_reason,omitempty"`
	Notice            string        `json:"notice,omitempty"`
}

// FilterSessions returns sessions matching state, or all sessions when state is empty.
func FilterSessions(sessions []Session, state string) []Session {
	if state == "" {
		return sessions
	}
	filtered := make([]Session, 0, len(sessions))
	for _, session := range sessions {
		if session.State == state {
			filtered = append(filtered, session)
		}
	}
	return filtered
}

type RunRequest struct {
	Command       string `json:"command"`
	RequestID     string `json:"request_id,omitempty"`
	WaitMS        int64  `json:"wait_ms,omitempty"`
	ConfirmReview bool   `json:"confirm_review,omitempty"`
}

type InputRequest struct {
	Data    string `json:"data"`
	Newline bool   `json:"newline,omitempty"`
}

type ResizeRequest struct {
	Columns int `json:"columns"`
	Rows    int `json:"rows"`
}

type Operation struct {
	ID              string        `json:"operation_id"`
	SessionID       string        `json:"session_id"`
	Kind            string        `json:"kind"`
	State           string        `json:"state"`
	Command         string        `json:"command,omitempty"`
	RequestID       string        `json:"request_id,omitempty"`
	ExitCode        *int          `json:"exit_code,omitempty"`
	StartedAt       time.Time     `json:"started_at"`
	FinishedAt      *time.Time    `json:"finished_at,omitempty"`
	Transferred     int64         `json:"transferred,omitempty"`
	Total           int64         `json:"total,omitempty"`
	Error           *Error        `json:"error,omitempty"`
	Context         *ShellContext `json:"context,omitempty"`
	Output          string        `json:"output,omitempty"`
	OutputTruncated bool          `json:"output_truncated,omitempty"`
	Notice          string        `json:"notice,omitempty"`
}

func (o Operation) Terminal() bool {
	return o.State == "completed" || o.State == "failed" || o.State == "cancelled" || o.State == "unknown"
}

// ValidateDimensions checks terminal sizes accepted by every layer.
func ValidateDimensions(columns, rows int) error {
	if columns < 1 || rows < 1 || columns > 1000 || rows > 1000 {
		return Errorf("INVALID_ARGUMENT", "terminal dimensions must be between 1 and 1000")
	}
	return nil
}

type Event struct {
	Sequence    uint64     `json:"sequence"`
	SessionID   string     `json:"session_id"`
	OperationID string     `json:"operation_id,omitempty"`
	Type        string     `json:"type"`
	At          time.Time  `json:"at"`
	Text        string     `json:"text,omitempty"`
	Session     *Session   `json:"session,omitempty"`
	Operation   *Operation `json:"operation,omitempty"`
	Error       *Error     `json:"error,omitempty"`
}

// OperationTerminal reports whether the event marks an operation terminal,
// including events that carry the state only in their type.
func (e Event) OperationTerminal() bool {
	if e.Operation != nil {
		return e.Operation.Terminal()
	}
	kind := strings.ToLower(e.Type)
	for _, suffix := range []string{".completed", ".failed", ".cancelled", ".unknown"} {
		if strings.HasSuffix(kind, suffix) {
			return true
		}
	}
	return false
}

type EventPage struct {
	Events       []Event `json:"events"`
	NextCursor   uint64  `json:"next_cursor"`
	OldestCursor uint64  `json:"oldest_cursor"`
	Gap          bool    `json:"gap"`
}

// LatestOperationID returns the newest operation id in the page.
func (p EventPage) LatestOperationID() string {
	for _, event := range slices.Backward(p.Events) {
		if event.OperationID != "" {
			return event.OperationID
		}
	}
	return ""
}

type FileInfo struct {
	Name        string    `json:"name"`
	Path        string    `json:"path"`
	Size        int64     `json:"size"`
	Mode        string    `json:"mode"`
	Permissions string    `json:"permissions,omitempty"`
	Directory   bool      `json:"directory"`
	Symlink     bool      `json:"symlink,omitempty"`
	LinkTarget  string    `json:"link_target,omitempty"`
	ModifiedAt  time.Time `json:"modified_at"`
}

type FileRequest struct {
	Action      string `json:"action"`
	Path        string `json:"path"`
	Destination string `json:"destination,omitempty"`
	LocalPath   string `json:"local_path,omitempty"`
	Overwrite   bool   `json:"overwrite,omitempty"`
	Recursive   bool   `json:"recursive,omitempty"`
	Confirm     bool   `json:"confirm,omitempty"`
	WaitMS      int64  `json:"wait_ms,omitempty"`
}

type FileResult struct {
	SessionID string     `json:"session_id"`
	Files     []FileInfo `json:"files,omitempty"`
	File      *FileInfo  `json:"file,omitempty"`
	Operation *Operation `json:"operation,omitempty"`
	Account   string     `json:"account"`
	Root      string     `json:"root,omitempty"`
	Transport string     `json:"transport"`
	Notice    string     `json:"notice,omitempty"`
}

// Connection credentials stay inside the process that owns the session.
type Connection struct {
	BaseURL  string
	Host     string
	Port     int
	Username string
	Password string         `json:"-"`
	TokenID  string         `json:"-"`
	Cookies  []*http.Cookie `json:"-"`
	Profile  string
}

type Gateway interface {
	Login(context.Context, LoginRequest) (AuthStatus, error)
	Status(context.Context, string) (AuthStatus, error)
	Logout(context.Context, string) error
	Assets(context.Context, string, string) ([]Asset, error)
	Resolve(context.Context, OpenRequest) (Target, error)
	Connection(context.Context, Target, string, string) (Connection, error)
	Expire(context.Context, Connection) error
	Maintain(context.Context, func(string, *Error))
}

type Terminal interface {
	io.ReadWriteCloser
	Resize(columns, rows int) error
	Transport() string
}

type Files interface {
	List(context.Context, string) ([]FileInfo, error)
	Stat(context.Context, string) (FileInfo, error)
	Read(context.Context, string) (io.ReadCloser, error)
	Write(context.Context, string, io.Reader, int64, bool) (FileInfo, error)
	Mkdir(context.Context, string) error
	Rename(context.Context, string, string, bool) error
	Remove(context.Context, string, bool) error
	Close() error
	Transport() string
}

type Remote interface {
	OpenTerminal(context.Context, Target, string, int, int) (Terminal, error)
	OpenFiles(context.Context, Target, string) (Files, error)
}
