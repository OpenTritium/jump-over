package mcpserve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestHTTPAccess(t *testing.T) {
	const (
		bound = "127.0.0.1:18765"
		token = "abcdefghij0123456789ABCDEFGHIJ0123456789"
		auth  = "Bearer " + token
	)
	handler := httpHandler(NewServer(nil, nil, DaemonLifetime), bound, []byte(token))
	for _, tc := range []struct {
		name, host, path string
		auth, origin     []string
		want             int
	}{
		{"native", bound, "/mcp", []string{auth}, nil, http.StatusOK},
		{"same origin", "localhost:18765", "/mcp", []string{auth}, []string{"http://localhost:18765"}, http.StatusOK},
		{"missing", bound, "/mcp", nil, nil, http.StatusUnauthorized},
		{"query token", bound, "/mcp?token=" + token, nil, nil, http.StatusUnauthorized},
		{"wrong scheme", bound, "/mcp", []string{"Basic " + token}, nil, http.StatusUnauthorized},
		{"wrong token", bound, "/mcp", []string{auth + "x"}, nil, http.StatusUnauthorized},
		{"duplicate token", bound, "/mcp", []string{auth, auth}, nil, http.StatusUnauthorized},
		{"other host", "malicious.example:18765", "/mcp", []string{auth}, nil, http.StatusForbidden},
		{"other port", "localhost:9000", "/mcp", []string{auth}, nil, http.StatusForbidden},
		{"foreign origin", bound, "/mcp", []string{auth}, []string{"http://malicious.example"}, http.StatusForbidden},
		{"null origin", bound, "/mcp", []string{auth}, []string{"null"}, http.StatusForbidden},
		{"wrong scheme origin", bound, "/mcp", []string{auth}, []string{"https://" + bound}, http.StatusForbidden},
		{"duplicate origin", bound, "/mcp", []string{auth}, []string{"http://" + bound, "http://malicious.example"}, http.StatusForbidden},
		{"no daemon routes", bound, "/v1/sessions", []string{auth}, nil, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, body)
			req.Host = tc.host
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header["Authorization"] = tc.auth
			req.Header["Origin"] = tc.origin
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			if res.Code != tc.want || strings.Contains(res.Body.String(), token) {
				t.Fatalf("got HTTP %d %s, want %d without credentials", res.Code, res.Body, tc.want)
			}
			if tc.want == http.StatusUnauthorized && !strings.HasPrefix(res.Header().Get("WWW-Authenticate"), "Bearer ") {
				t.Error("missing Bearer challenge")
			}
			if tc.want == http.StatusOK {
				var reply struct {
					Result struct{ Tools []struct{ Name string } }
				}
				if err := json.Unmarshal(res.Body.Bytes(), &reply); err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(reply.Result.Tools, func(tool struct{ Name string }) bool { return tool.Name == "session_list" }) {
					t.Fatalf("tools/list missing session_list: %s", res.Body)
				}
			}
		})
	}
}

func TestHTTPRejectsNonLoopback(t *testing.T) {
	for _, addr := range []string{":0", "0.0.0.0:0", "[::]:0", "192.0.2.1:0", "example.org:0"} {
		ln, err := httpListener(t.Context(), addr)
		if err == nil {
			_ = ln.Close()
			t.Errorf("accepted non-loopback address %s", addr)
		} else if !strings.Contains(err.Error(), "loopback") {
			t.Errorf("address %s reached the network: %v", addr, err)
		}
	}
}

func TestHTTPRejectsUnsafeTokenFiles(t *testing.T) {
	dir := t.TempDir()
	valid := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, content string
		mode          os.FileMode
	}{
		{"empty", "\n", 0o600},
		{"short", "secret", 0o600},
		{"multiple", valid + "\n" + valid, 0o600},
		{"shared", valid, 0o640},
		{"oversized", strings.Repeat("b", 4097), 0o600},
	} {
		path := filepath.Join(dir, tc.name)
		if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, tc.mode); err != nil {
			t.Fatal(err)
		}
		if _, err := readToken(path); err == nil {
			t.Errorf("accepted %s token file", tc.name)
		}
	}
}
