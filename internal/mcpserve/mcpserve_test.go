package mcpserve

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/engine"
	"github.com/OpenTritium/jump-over/internal/model"
	"github.com/OpenTritium/jump-over/internal/store"
)

func connectTestClient(t *testing.T, sessions sessionEngine) (*mcp.ClientSession, func()) {
	t.Helper()
	mcpServer := NewServer(sessions, unauthenticatedGateway{}, SpawnLifetime)
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())

	var wg sync.WaitGroup
	wg.Go(func() {
		_ = mcpServer.Run(ctx, serverTransport)
	})
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		cancel()
		t.Fatalf("connect: %v", err)
	}
	return session, func() {
		_ = session.Close()
		cancel()
		wg.Wait()
	}
}

type unauthenticatedGateway struct{ model.Gateway }

func (unauthenticatedGateway) Status(context.Context, string) (model.AuthStatus, error) {
	return model.AuthStatus{}, model.Errorf("AUTH_REQUIRED", "profile default is not authenticated")
}

type completedCommand struct{ *engine.Engine }

func (s completedCommand) Run(_ context.Context, id string, _ model.RunRequest) (model.Operation, error) {
	return s.Operation(id, "o1")
}

type transferResult struct {
	sessionEngine
	operation model.Operation
}

func (s transferResult) Files(_ context.Context, id string, _ model.FileRequest) (model.FileResult, error) {
	return model.FileResult{SessionID: id, Account: "deploy", Transport: "native", Operation: &s.operation}, nil
}

func retainedHistory(t *testing.T, op *model.Operation, events []model.Event) *engine.Engine {
	t.Helper()
	t.Setenv("JUMPOVER_RUNTIME_DIR", t.TempDir())
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Commit(store.Commit{Session: &model.Session{ID: "s1", State: "closed"}, Operation: op}); err != nil {
		t.Fatal(err)
	}
	for i := range events {
		events[i].SessionID = "s1"
		if err := db.Commit(store.Commit{Event: &events[i]}); err != nil {
			t.Fatal(err)
		}
	}
	executor, err := engine.New(t.Context(), cfg, db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = executor.Close() })
	return executor
}

func resultText(res *mcp.CallToolResult) string {
	var text strings.Builder
	for _, content := range res.Content {
		if tc, ok := content.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return text.String()
}

// TestToolSchemasHaveNoSecretFields ensures no MCP tool can carry a password,
// token or other credential input.
func TestToolSchemasHaveNoSecretFields(t *testing.T) {
	session, closeFn := connectTestClient(t, nil)
	defer closeFn()
	ctx := context.Background()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	want := []string{"auth_status", "assets", "session_open", "session_list", "session_status", "session_close", "run", "input", "interrupt", "cancel", "read", "wait", "files", "watch"}
	seen := make(map[string]bool)
	for _, tool := range list.Tools {
		seen[tool.Name] = true
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("schema %s: %v", tool.Name, err)
		}
		schema := strings.ToLower(string(raw))
		for _, forbidden := range []string{`"password"`, `"passwd"`, `"secret"`, `"token"`, `"cookie"`} {
			if strings.Contains(schema, forbidden) {
				t.Errorf("tool %s schema contains forbidden field %s: %s", tool.Name, forbidden, raw)
			}
		}
	}
	for _, name := range want {
		if !seen[name] {
			t.Errorf("missing MCP tool %q", name)
		}
	}
}

// TestAuthRequiredEnvelope pins the model-facing error text for auth failures:
// IsError set, no secrets, and an explicit instruction to login locally.
func TestAuthRequiredEnvelope(t *testing.T) {
	session, closeFn := connectTestClient(t, nil)
	defer closeFn()
	ctx := context.Background()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "auth_status", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("tools/call: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected IsError result, got %+v", res)
	}
	var text strings.Builder
	for _, content := range res.Content {
		if tc, ok := content.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	got := text.String()
	if !strings.Contains(got, "AUTH_REQUIRED") {
		t.Errorf("error text lacks code: %q", got)
	}
	if !strings.Contains(got, "jump login") {
		t.Errorf("error text must instruct local login: %q", got)
	}
	if strings.Contains(strings.ToLower(got), "password") {
		t.Errorf("error text must not discuss password input: %q", got)
	}
}

// TestFilesTransferFailureIsToolError pins the contract that a completed
// transfer which failed is an MCP error rather than a silently successful
// result, while a still-running transfer handle stays a normal result.
func TestFilesTransferFailureIsToolError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		state     string
		wantError bool
	}{
		{name: "failed", state: "failed", wantError: true},
		{name: "cancelled", state: "cancelled", wantError: true},
		{name: "unknown", state: "unknown", wantError: true},
		{name: "running", state: "running", wantError: false},
		{name: "completed", state: "completed", wantError: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operation := model.Operation{ID: "o_transfer", SessionID: "s1", Kind: "get", State: tc.state}
			if tc.state == "failed" {
				operation.Error = model.Errorf("NOT_FOUND", "remote path /missing does not exist")
			}
			session, closeFn := connectTestClient(t, transferResult{operation: operation})
			defer closeFn()
			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
				Name:      "files",
				Arguments: map[string]any{"session": "s1", "action": "get", "path": "/missing", "local_path": "/tmp/missing"},
			})
			if err != nil {
				t.Fatalf("tools/call: %v", err)
			}
			if res.IsError != tc.wantError {
				t.Fatalf("IsError = %v, want %v (text=%q)", res.IsError, tc.wantError, resultText(res))
			}
			if tc.wantError {
				got := resultText(res)
				wants := []string{"o_transfer", tc.state}
				if tc.state == "failed" {
					wants = append(wants, "NOT_FOUND", "/missing")
				}
				for _, want := range wants {
					if !strings.Contains(got, want) {
						t.Errorf("error text %q lacks %q", got, want)
					}
				}
			}
		})
	}
}
