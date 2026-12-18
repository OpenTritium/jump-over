package mcpserve

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
)

// connectTestClient starts an in-memory MCP session against a server whose
// daemon socket is served by a tiny HTTP stub on a unix socket.
func connectTestClient(t *testing.T, handler http.Handler) (*mcp.ClientSession, func()) {
	t.Helper()
	dir := t.TempDir()
	socket := filepath.Join(dir, "daemon.sock")
	var listenConfig net.ListenConfig
	ln, err := listenConfig.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()

	cfg := config.Config{Socket: socket}
	mcpServer := NewServer(cfg)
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
		_ = srv.Close()
		t.Fatalf("connect: %v", err)
	}
	return session, func() {
		_ = session.Close()
		cancel()
		_ = srv.Close()
		wg.Wait()
	}
}

func authRequiredHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": model.Error{Code: "AUTH_REQUIRED", Message: "profile default is not authenticated"},
		})
	})
	return mux
}

// TestToolSchemasHaveNoSecretFields ensures no MCP tool can carry a password,
// token or other credential input.
func TestToolSchemasHaveNoSecretFields(t *testing.T) {
	session, closeFn := connectTestClient(t, authRequiredHandler())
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
	session, closeFn := connectTestClient(t, authRequiredHandler())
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
