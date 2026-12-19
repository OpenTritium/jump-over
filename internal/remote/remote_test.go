package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
)

// stubGateway is a deterministic model.Gateway driving the transports without
// touching the network.
type stubGateway struct {
	mu          sync.Mutex
	connection  func(protocol, method string) (model.Connection, error)
	expireCalls []string
	failExpire  bool
}

func (s *stubGateway) Login(context.Context, model.LoginRequest) (model.AuthStatus, error) {
	return model.AuthStatus{}, nil
}

func (s *stubGateway) Status(_ context.Context, profile string) (model.AuthStatus, error) {
	return model.AuthStatus{Profile: profile}, nil
}

func (s *stubGateway) Logout(context.Context, string) error { return nil }

func (s *stubGateway) Assets(context.Context, string, string) ([]model.Asset, error) { return nil, nil }

func (s *stubGateway) Resolve(context.Context, model.OpenRequest) (model.Target, error) {
	return model.Target{}, nil
}

func (s *stubGateway) Connection(_ context.Context, _ model.Target, protocol, method string) (model.Connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connection == nil {
		return model.Connection{}, errors.New("no connection configured")
	}
	return s.connection(protocol, method)
}

func (s *stubGateway) Expire(_ context.Context, conn model.Connection) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failExpire {
		return errors.New("expire failed")
	}
	s.expireCalls = append(s.expireCalls, conn.TokenID)
	return nil
}

func (s *stubGateway) Maintain(context.Context, func(string, *model.Error)) {}

func testTarget() model.Target {
	return model.Target{
		Profile: "default",
		Asset:   model.Asset{ID: "asset-1", Name: "4090", Address: "192.0.2.10"},
		Account: model.Account{ID: "account-1", Name: "4090-ai", Username: "ai"},
	}
}

// startStubSSH runs an in-process SSH server authenticating exactly one
// username/password pair. echo=true serves a session that echoes stdin back.
func startStubSSH(t *testing.T, user, password string, echo bool, onShell ...func(ssh.Channel)) (string, int) {
	t.Helper()
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	serverConfig := &ssh.ServerConfig{
		PasswordCallback: func(conn ssh.ConnMetadata, candidate []byte) (*ssh.Permissions, error) {
			if conn.User() == user && string(candidate) == password {
				return nil, nil
			}
			return nil, fmt.Errorf("password rejected for %q", conn.User())
		},
	}
	serverConfig.AddHostKey(signer)
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveSSHSession(conn, serverConfig, echo, onShell)
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		<-acceptDone
	})
	host, portText, _ := net.SplitHostPort(listener.Addr().String())
	port := 0
	if _, err := fmt.Sscanf(portText, "%d", &port); err != nil {
		t.Fatal(err)
	}
	return host, port
}

// serveSSHSession accepts one channel, optionally echoing stdin.
func serveSSHSession(conn net.Conn, config *ssh.ServerConfig, echo bool, onShell []func(ssh.Channel)) {
	serverConn, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	defer serverConn.Close()
	go ssh.DiscardRequests(requests)
	for newChannel := range channels {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		channel, channelRequests, err := newChannel.Accept()
		if err != nil {
			return
		}
		go func() {
			for request := range channelRequests {
				switch request.Type {
				case "pty-req":
					_ = request.Reply(true, nil)
				case "shell", "exec":
					_ = request.Reply(true, nil)
					for _, behavior := range onShell {
						go behavior(channel)
					}
				case "window-change":
					_ = request.Reply(true, nil)
				default:
					if request.WantReply {
						_ = request.Reply(false, nil)
					}
				}
			}
		}()
		if echo {
			go func() {
				_, _ = io.Copy(channel, channel)
			}()
		}
	}
}

func TestCleanRemotePath(t *testing.T) {
	cases := []struct {
		raw    string
		want   string
		errTxt string
	}{
		{raw: "/tmp/jo.txt", want: "/tmp/jo.txt"},
		{raw: "/", want: "/"},
		{raw: "/tmp/../etc", errTxt: "'..'"},
		{raw: "/a//b///c", want: "/a/b/c"},
		{raw: "/a/../../etc", errTxt: "'..'"},
		{raw: "tmp/jo", errTxt: "absolute"},
		{raw: "", errTxt: "required"},
		{raw: "/a\x00b", errTxt: "NUL"},
	}
	for _, item := range cases {
		got, err := cleanRemotePath(item.raw)
		if item.errTxt != "" {
			if err == nil || !strings.Contains(err.Error(), item.errTxt) {
				t.Errorf("cleanRemotePath(%q) error = %v, want containing %q", item.raw, err, item.errTxt)
			}
			continue
		}
		if err != nil {
			t.Errorf("cleanRemotePath(%q) unexpected error: %v", item.raw, err)
			continue
		}
		if got != item.want {
			t.Errorf("cleanRemotePath(%q) = %q, want %q", item.raw, got, item.want)
		}
	}
}

func TestHostKeyTOFUAndMismatch(t *testing.T) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	keyPath := filepath.Join(t.TempDir(), "known_hosts")
	store := &hostKeyStore{path: keyPath}

	otherProcess := &hostKeyStore{path: keyPath}
	firstLookup, persistLater, err := otherProcess.verifier()
	if err != nil {
		t.Fatal(err)
	}
	runCallback := func() error {
		callback, persist, err := store.verifier()
		if err != nil {
			return err
		}
		addr := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 2222}
		if err := callback("192.0.2.7:2222", addr, signer.PublicKey()); err != nil {
			return err
		}
		return persist()
	}
	if err := runCallback(); err != nil {
		t.Fatalf("first handshake should trust on first use: %v", err)
	}
	data, err := os.ReadFile(keyPath)
	if err != nil || len(strings.TrimSpace(string(data))) == 0 {
		t.Fatalf("TOFU entry must be persisted, read err %v", err)
	}
	if err := runCallback(); err != nil {
		t.Fatalf("second handshake should verify against pin: %v", err)
	}

	// Any other key for the same host must be rejected.
	_, otherPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate other key: %v", err)
	}
	otherSigner, err := ssh.NewSignerFromKey(otherPrivate)
	if err != nil {
		t.Fatalf("other signer: %v", err)
	}
	callback, _, err := store.verifier()
	if err != nil {
		t.Fatalf("verifier: %v", err)
	}
	addr := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 2222}
	if err := firstLookup("192.0.2.7:2222", addr, otherSigner.PublicKey()); err != nil {
		t.Fatal(err)
	}
	if err := persistLater(); !errors.Is(err, errHostKeyMismatch) {
		t.Fatalf("a concurrent process accepted a conflicting first-use key: %v", err)
	}
	err = callback("192.0.2.7:2222", addr, otherSigner.PublicKey())
	if err == nil {
		t.Fatal("mismatched host key must be rejected")
	}
	var known *model.Error
	if !errors.As(err, &known) || known.Code != "HOST_KEY_MISMATCH" {
		t.Fatalf("mismatch error = %v, want HOST_KEY_MISMATCH", err)
	}
}

func TestDialSSHExpiresTokenOnFailure(t *testing.T) {
	gateway := &stubGateway{}
	tokenValue := "token-value-123456"
	gateway.connection = func(protocol, method string) (model.Connection, error) {
		return model.Connection{
			Host:       "127.0.0.1",
			Port:       1, // nothing listens here
			Username:   "JMS-token-id",
			Password:   tokenValue,
			TokenID:    "token-id",
			TokenValue: tokenValue,
		}, nil
	}
	factory, _ := newTestFactory(t, gateway)
	_, err := factory.dialSSH(context.Background(), testTarget(), "ssh", "ssh_client")
	if err == nil {
		t.Fatal("dial to dead port must fail")
	}
	if strings.Contains(err.Error(), tokenValue) {
		t.Fatalf("error must not leak token value: %v", err)
	}
	gateway.mu.Lock()
	calls := len(gateway.expireCalls)
	gateway.mu.Unlock()
	if calls != 1 {
		t.Fatalf("connection token must be expired after failed dial, got %d calls", calls)
	}
}

func TestDialSSHRequiresCredentials(t *testing.T) {
	gateway := &stubGateway{}
	gateway.connection = func(protocol, method string) (model.Connection, error) {
		return model.Connection{Host: "127.0.0.1", Port: 22}, nil
	}
	factory, _ := newTestFactory(t, gateway)
	_, err := factory.dialSSH(context.Background(), testTarget(), "ssh", "ssh_client")
	var known *model.Error
	if !errors.As(err, &known) || known.Code != "AUTH_REQUIRED" {
		t.Fatalf("missing credentials error = %v, want AUTH_REQUIRED", err)
	}
}

func TestNativeCredentialsComposition(t *testing.T) {
	cases := []struct {
		conn model.Connection
		user string
		pass string
	}{
		{conn: model.Connection{Username: "u", Password: "p"}, user: "u", pass: "p"},
		{conn: model.Connection{TokenID: "id", TokenValue: "value"}, user: "JMS-id", pass: "value"},
		{conn: model.Connection{Username: "u"}, user: "u", pass: ""},
	}
	for index, item := range cases {
		user, pass := nativeCredentials(item.conn)
		if user != item.user || pass != item.pass {
			t.Errorf("case %d: got %q/%q want %q/%q", index, user, pass, item.user, item.pass)
		}
	}
}

func TestCanFallbackClassification(t *testing.T) {
	no := []error{
		model.Errorf("AUTH_REQUIRED", "login needed"),
		model.Errorf("PERMISSION_DENIED", "denied"),
		model.Errorf("HOST_KEY_MISMATCH", "mismatch"),
		model.Errorf("INVALID_ARGUMENT", "bad"),
		context.Canceled,
		context.DeadlineExceeded,
	}
	for _, err := range no {
		if canFallback(err) {
			t.Errorf("canFallback(%v) = true, want false", err)
		}
	}
	yes := []error{
		model.Errorf("NATIVE_UNAVAILABLE", "gateway down"),
		errors.New("dial tcp: connection refused"),
	}
	for _, err := range yes {
		if !canFallback(err) {
			t.Errorf("canFallback(%v) = false, want true", err)
		}
	}
}

func TestNativeTerminalRoundTripAndClose(t *testing.T) {
	gateway := &stubGateway{}
	host, port := startStubSSH(t, "JMS-token-id", "tokenvalue", true)
	gateway.connection = func(protocol, method string) (model.Connection, error) {
		return model.Connection{Host: host, Port: port, TokenID: "token-id", TokenValue: "tokenvalue"}, nil
	}
	factory, _ := newTestFactory(t, gateway)
	terminal, err := factory.OpenTerminal(context.Background(), testTarget(), "native", 80, 24)
	if err != nil {
		t.Fatalf("OpenTerminal: %v", err)
	}
	if terminal.Transport() != "native" {
		t.Fatalf("Transport() = %q, want native", terminal.Transport())
	}
	message := []byte("jumpover-roundtrip")
	if _, err := terminal.Write(message); err != nil {
		t.Fatalf("Write: %v", err)
	}
	var collected []byte
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		buffer := make([]byte, 256)
		count, err := terminal.Read(buffer)
		if count > 0 {
			collected = append(collected, buffer[:count]...)
		}
		if err != nil {
			break
		}
		if strings.Contains(string(collected), string(message)) {
			break
		}
	}
	if !strings.Contains(string(collected), string(message)) {
		t.Fatalf("terminal output missing echo, got %q", collected)
	}
	if err := terminal.Resize(100, 40); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if err := terminal.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Terminal lifetime is independent: after Close a Read returns EOF.
	for range 100 {
		if _, err := terminal.Read(make([]byte, 1)); errors.Is(err, io.EOF) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := terminal.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("Read after Close = %v, want io.EOF", err)
	}
	gateway.mu.Lock()
	expired := len(gateway.expireCalls)
	gateway.mu.Unlock()
	if expired == 0 {
		t.Fatal("connection token must be expired on terminal close")
	}
}

func TestNativeTerminalKeepAliveKeepsAliveOnUnsupportedRequest(t *testing.T) {
	gateway := &stubGateway{}
	host, port := startStubSSH(t, "JMS-token-id", "tokenvalue", true)
	gateway.connection = func(string, string) (model.Connection, error) {
		return model.Connection{Host: host, Port: port, TokenID: "token-id", TokenValue: "tokenvalue"}, nil
	}
	factory, _ := newTestFactory(t, gateway)
	factory.keepAliveInterval, factory.keepAliveTimeout = 10*time.Millisecond, 100*time.Millisecond
	terminal, err := factory.OpenTerminal(t.Context(), testTarget(), "native", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = terminal.Close() })
	time.Sleep(60 * time.Millisecond)
	if _, err := terminal.Write([]byte("after-keepalive")); err != nil {
		t.Fatalf("terminal died after keepalive failure reply: %v", err)
	}
	buffer := make([]byte, 256)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		count, err := terminal.Read(buffer)
		if err != nil {
			t.Fatalf("terminal closed after keepalive: %v", err)
		}
		if strings.Contains(string(buffer[:count]), "after-keepalive") {
			return
		}
	}
	t.Fatal("echo output missing after keepalive interval")
}

func TestNativeTerminalRejectsBadDimensions(t *testing.T) {
	factory, _ := newTestFactory(t, &stubGateway{})
	if _, err := factory.OpenTerminal(context.Background(), testTarget(), "native", 0, 24); err == nil {
		t.Fatal("columns=0 must be rejected")
	}
	if _, err := factory.OpenTerminal(context.Background(), testTarget(), "native", 2000, 24); err == nil {
		t.Fatal("columns>1000 must be rejected")
	}
}

func TestFactoryRejectsInvalidTransport(t *testing.T) {
	factory, _ := newTestFactory(t, &stubGateway{})
	_, err := factory.OpenTerminal(context.Background(), testTarget(), "kermit", 80, 24)
	var known *model.Error
	if !errors.As(err, &known) || known.Code != "INVALID_ARGUMENT" {
		t.Fatalf("transport error = %v, want INVALID_ARGUMENT", err)
	}
	_, err = factory.OpenFiles(context.Background(), testTarget(), "kermit")
	if !errors.As(err, &known) || known.Code != "INVALID_ARGUMENT" {
		t.Fatalf("file transport error = %v, want INVALID_ARGUMENT", err)
	}
}

func TestFactoryRequiresGatewayAndKnownHosts(t *testing.T) {
	if _, err := New(config.Config{KnownHosts: "/tmp/x"}, nil); err == nil {
		t.Fatal("nil gateway must be rejected")
	}
	if _, err := New(config.Config{}, &stubGateway{}); err == nil {
		t.Fatal("empty known_hosts path must be rejected")
	}
}

func TestWebTerminalExpiresTokenOnFailedEstablishment(t *testing.T) {
	gateway := &stubGateway{}
	gateway.connection = func(protocol, method string) (model.Connection, error) {
		return model.Connection{Host: "127.0.0.1", Port: 1, TokenID: "id", TokenValue: "v"}, nil
	}
	factory, _ := newTestFactory(t, gateway)
	_, err := factory.OpenTerminal(context.Background(), testTarget(), "web", 80, 24)
	if err == nil {
		t.Fatal("web transport without a reachable KoKo must fail")
	}
	gateway.mu.Lock()
	calls := len(gateway.expireCalls)
	gateway.mu.Unlock()
	if calls == 0 {
		t.Fatal("web token must be expired on failed establishment")
	}
}

func newTestFactory(t *testing.T, gateway model.Gateway) (*Factory, string) {
	t.Helper()
	cfg := config.Config{Dir: t.TempDir(), KnownHosts: filepath.Join(t.TempDir(), "known_hosts")}
	factory, err := New(cfg, gateway)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return factory, cfg.KnownHosts
}

func TestNativeStderrAndRemoteClosure(t *testing.T) {
	const size = 3 << 20
	host, port := startStubSSH(t, "JMS-token-id", "tokenvalue", false, func(channel ssh.Channel) {
		_, _ = io.WriteString(channel.Stderr(), strings.Repeat("e", size))
		_, _ = io.WriteString(channel, "FINAL")
		_ = channel.Close()
	})
	gateway := &stubGateway{connection: func(string, string) (model.Connection, error) {
		return model.Connection{Host: host, Port: port, TokenID: "token-id", TokenValue: "tokenvalue"}, nil
	}}
	factory, _ := newTestFactory(t, gateway)
	terminal, err := factory.OpenTerminal(t.Context(), testTarget(), "native", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = terminal.Close() })
	type result struct {
		data []byte
		err  error
	}
	completed := make(chan result, 1)
	go func() { data, err := io.ReadAll(terminal); completed <- result{data, err} }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	select {
	case observed := <-completed:
		if observed.err != nil {
			t.Fatal(observed.err)
		}
		if len(observed.data) != size+len("FINAL") || !strings.Contains(string(observed.data), "FINAL") {
			t.Fatalf("merged terminal output was lost: %d bytes", len(observed.data))
		}
	case <-ctx.Done():
		t.Fatal("stderr blocked stdout or remote EOF was not surfaced")
	}
}
