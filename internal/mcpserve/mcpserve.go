package mcpserve

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
	"github.com/OpenTritium/jump-over/internal/rpc"
)

// Run starts the MCP stdio server and blocks until the context is cancelled
// or the client disconnects. stateDirOverride supports `jump mcp serve
// --state-dir`.
func Run(ctx context.Context, cfg config.Config, stateDirOverride string) error {
	if stateDirOverride != "" {
		overridden, err := config.New(stateDirOverride)
		if err != nil {
			return fmt.Errorf("invalid state directory: %w", err)
		}
		cfg = overridden
	}
	return NewServer(cfg).Run(ctx, &mcp.StdioTransport{})
}

// NewServer builds the MCP server with all tools registered.
func NewServer(cfg config.Config) *mcp.Server {
	impl := &mcp.Implementation{
		Name:    "jumpover",
		Title:   "JumpOver — JumpServer sessions, commands and files",
		Version: model.Version,
	}
	server := mcp.NewServer(impl, &mcp.ServerOptions{
		Instructions: strings.Join([]string{
			"JumpOver runs commands and file operations on JumpServer assets through a local daemon.",
			"Sessions are persistent shells: cd/export/su survive across run calls; verify cwd and user before acting.",
			"run returns quickly with an operation handle; use wait/read for output. A wait expiry is not an execution expiry.",
			"If an outcome is unknown (operation state unknown, connection reset), check with read/wait — never blindly re-run.",
			"Session context resets are permanent for that session id; re-open with previous_session and re-verify context.",
			"File get/put transfer between the asset and the machine running the daemon, not the model client.",
			"When a tool returns AUTH_REQUIRED, ask the local user to run `jump login` in their terminal; this server never handles passwords.",
		}, " "),
	})
	s := &serverAdapter{cfg: cfg, client: rpc.NewClient(cfg)}
	s.register(server)
	return server
}

// serverAdapter binds MCP tool calls to daemon RPC calls.
type serverAdapter struct {
	cfg    config.Config
	client *rpc.Client
}

// call executes one RPC and rewrites AUTH_REQUIRED into guidance the model
// can act on (login is a local terminal flow; passwords never cross MCP).
func (s *serverAdapter) call(ctx context.Context, method, path string, body, out any) error {
	err := s.client.Call(ctx, method, path, body, out)
	if err == nil {
		return nil
	}
	var merr *model.Error
	if errors.As(err, &merr) && merr.Code == "AUTH_REQUIRED" {
		return fmt.Errorf("AUTH_REQUIRED: %s. Authentication is local: ask the user to run `jump login` in a terminal, then retry", merr.Message)
	}
	return err
}

// text passes the typed output through; the SDK fills structured content and
// JSON text content from the returned value.
func text[T any](v T) (*mcp.CallToolResult, T, error) {
	return nil, v, nil
}
