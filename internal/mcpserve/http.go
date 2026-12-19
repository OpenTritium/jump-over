package mcpserve

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Listen opens only the authenticated MCP endpoint. The CLI routes are
// registered on a separate Unix listener owned by the same process.
func Listen(ctx context.Context, server *mcp.Server, address, tokenFile, stateDir string) (net.Listener, http.Handler, error) {
	if tokenFile == "" {
		tokenFile = filepath.Join(stateDir, "mcp.token")
		if err := initToken(tokenFile); err != nil {
			return nil, nil, fmt.Errorf("create MCP token: %w", err)
		}
	}
	token, err := readToken(tokenFile)
	if err != nil {
		return nil, nil, fmt.Errorf("MCP bearer token %s: %w", tokenFile, err)
	}
	listener, err := httpListener(ctx, address)
	if err != nil {
		return nil, nil, fmt.Errorf("listen for MCP: %w", err)
	}
	return listener, httpHandler(server, listener.Addr().String(), token), nil
}

func initToken(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var secret [32]byte
	_, _ = rand.Read(secret[:])
	_, writeErr := file.WriteString(hex.EncodeToString(secret[:]) + "\n")
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func httpListener(ctx context.Context, address string) (net.Listener, error) {
	// Never let DNS resolution or an empty host widen the bind address.
	if port, ok := strings.CutPrefix(address, "localhost:"); ok {
		address = net.JoinHostPort("127.0.0.1", port)
	}
	addr, err := netip.ParseAddrPort(address)
	if err != nil || !addr.Addr().IsLoopback() {
		return nil, errors.New("--listen must be a loopback address and port, e.g. 127.0.0.1:18765 or [::1]:18765")
	}
	var lc net.ListenConfig
	return lc.Listen(ctx, "tcp", addr.String())
}

func readToken(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("use a private regular file (chmod 600)")
	}
	const maxSize = 4096
	data, err := io.ReadAll(io.LimitReader(file, maxSize+1))
	if err != nil {
		return nil, err
	}
	token := bytes.TrimSpace(data)
	if len(data) > maxSize || !regexp.MustCompile(`^[a-zA-Z0-9._~+/-]{32,}=*$`).Match(token) {
		return nil, errors.New("expected a single random bearer token of at least 32 characters (openssl rand -hex 32)")
	}
	return token, nil
}

func httpHandler(server *mcp.Server, bound string, token []byte) http.Handler {
	// Persistent shell and operation state lives in the daemon, not an HTTP session.
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		PropagateRequestCancellation: true,
	})
	ip, port, _ := net.SplitHostPort(bound)
	localhost := net.JoinHostPort("localhost", port)
	return http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		host := r.Host
		if port == "80" && (host == ip || host == "["+ip+"]" || host == "localhost") {
			host = net.JoinHostPort(strings.Trim(host, "[]"), port)
		}
		origins := r.Header.Values("Origin")
		if (host != bound && !strings.EqualFold(host, localhost)) ||
			(len(origins) != 0 && (len(origins) != 1 || !strings.EqualFold(origins[0], "http://"+r.Host))) {
			http.Error(w, "invalid MCP host or origin", http.StatusForbidden)
			return
		}
		scheme, credential, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if len(r.Header.Values("Authorization")) != 1 || !strings.EqualFold(scheme, "Bearer") ||
			subtle.ConstantTimeCompare([]byte(credential), token) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="jumpover"`)
			http.Error(w, "MCP bearer token required", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
}
