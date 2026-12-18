package daemon

import (
	"os"
	"strconv"
	"testing"

	"github.com/OpenTritium/jump-over/internal/config"
)

func testConfig(t *testing.T) config.Config {
	t.Helper()
	// Keep the runtime directory inside the test sandbox: the ambient
	// XDG_RUNTIME_DIR may not exist (CI) or may hold a live daemon socket.
	t.Setenv("JUMPOVER_RUNTIME_DIR", t.TempDir())
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Prepare(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestListenIgnoresForeignActivationEnvironment(t *testing.T) {
	t.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()+100000))
	t.Setenv("LISTEN_FDS", "1")

	listener, activated, err := listen(t.Context(), testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	if activated {
		t.Fatal("foreign LISTEN_PID claimed activation")
	}
}

func TestListenRejectsActivationWithoutDescriptor(t *testing.T) {
	t.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()))
	t.Setenv("LISTEN_FDS", "0")

	_, _, err := listen(t.Context(), testConfig(t))
	if err == nil {
		t.Fatal("activation without descriptors was accepted")
	}
}

func TestSDNotifyWithoutManagerIsNoop(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	if err := sdNotify("READY=1"); err != nil {
		t.Fatalf("missing manager reported failure: %v", err)
	}
}
