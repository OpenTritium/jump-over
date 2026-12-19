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

const (
	SpawnLifetime  = "Spawn mode uses stdio. This host owns private sessions. When the host disconnects or exits, JumpOver closes these remote connections and discards their history."
	DaemonLifetime = "Daemon mode uses local HTTP. CLI and MCP clients share sessions. Client disconnects do not close them. Stopping the daemon closes remote connections but retains history."
)

type sessionEngine interface {
	Open(context.Context, model.OpenRequest) (model.Session, error)
	Sessions() ([]model.Session, error)
	OnlyLiveSession() (string, error)
	Session(string) (model.Session, error)
	CloseSession(string) (model.Session, error)
	Run(context.Context, string, model.RunRequest) (model.Operation, error)
	Input(string, model.InputRequest) (model.Session, error)
	Interrupt(string) (model.Session, error)
	Wait(context.Context, string, string, time.Duration) (model.Operation, error)
	Cancel(string, string) (model.Operation, error)
	Files(context.Context, string, model.FileRequest) (model.FileResult, error)
	Watch(context.Context, string, uint64, func(model.Event) error) error
	EventPages(context.Context, string, func(model.EventPage) bool) error
	ReplayOutput(context.Context, string, string, int) (string, bool, error)
}

type serverAdapter struct {
	sessions sessionEngine
	gateway  model.Gateway
	lifetime string
}

// NewServer registers the same tools on the engine owned by either process.
func NewServer(sessions sessionEngine, gateway model.Gateway, lifetime string) *mcp.Server {
	impl := &mcp.Implementation{
		Name:    "jumpover",
		Title:   "JumpOver — JumpServer sessions, commands and files",
		Version: model.Version,
	}
	server := mcp.NewServer(impl, &mcp.ServerOptions{
		Instructions: strings.Join([]string{
			"JumpOver runs commands and file operations on JumpServer assets.",
			lifetime,
			"Sessions are persistent shells: cd/export/su survive across run calls; verify cwd and user before acting.",
			"run returns quickly with an operation handle; use wait/read for output. A wait expiry is not an execution expiry.",
			"If an outcome is unknown (operation state unknown, connection reset), check with read/wait — never blindly re-run.",
			"Session context resets are permanent for that session id; re-open with previous_session and re-verify context.",
			"File get/put transfer between the asset and the machine running JumpOver.",
			"When a tool returns AUTH_REQUIRED, ask the local user to run `jump login` in their terminal; this server never handles passwords.",
		}, " "),
	})
	s := &serverAdapter{sessions: sessions, gateway: gateway, lifetime: lifetime}
	s.register(server)
	return server
}

func toolError(err error) error {
	if merr, ok := errors.AsType[*model.Error](err); ok && merr.Code == "AUTH_REQUIRED" {
		return fmt.Errorf("AUTH_REQUIRED: %s. Authentication is local: ask the user to run `jump login` in a terminal, then retry", merr.Message)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return model.Errorf("WAIT_INTERRUPTED", "The caller stopped waiting. Already accepted remote work may continue; query its operation ID.")
	}
	return err
}

// text passes the typed output through; the SDK fills structured content and
// JSON text content from the returned value.
func text[T any](v T) (*mcp.CallToolResult, T, error) {
	return nil, v, nil
}
