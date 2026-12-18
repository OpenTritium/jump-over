package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/engine"
	"github.com/OpenTritium/jump-over/internal/jms"
	"github.com/OpenTritium/jump-over/internal/model"
	"github.com/OpenTritium/jump-over/internal/remote"
	"github.com/OpenTritium/jump-over/internal/rpc"
	"github.com/OpenTritium/jump-over/internal/store"
)

func Run(ctx context.Context, cfg config.Config) error {
	if err := cfg.Prepare(); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(cfg.RuntimeDir, "startup.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open daemon startup lock: %w", err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock daemon startup: %w", err)
	}
	locked := true
	defer func() {
		if locked {
			_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		}
	}()
	probeContext, cancelProbe := context.WithTimeout(ctx, time.Second)
	var health struct {
		Version string `json:"version"`
	}
	existing := rpc.NewClient(cfg).Call(probeContext, http.MethodGet, "/v1/health", nil, &health) == nil
	cancelProbe()
	if existing {
		if os.Getenv("JUMPOVER_READY_FD") != "" {
			return notifyReady()
		}
		return model.Errorf("DAEMON_ALREADY_RUNNING", "daemon is already running at %s", cfg.Socket)
	}
	database, err := store.Open(cfg)
	if err != nil {
		return err
	}
	defer func() {
		if err := database.Close(); err != nil {
			slog.Error("close state database", "error", err)
		}
	}()
	gateway, err := jms.New(cfg)
	if err != nil {
		return err
	}
	transports, err := remote.New(cfg, gateway)
	if err != nil {
		return err
	}
	lifetime, cancel := context.WithCancel(ctx)
	defer cancel()
	executor, err := engine.New(lifetime, cfg, database, gateway, transports)
	if err != nil {
		return err
	}
	defer func() {
		if err := executor.Close(); err != nil {
			slog.Error("close remote sessions", "error", err)
		}
	}()
	// The systemd socket unit owns the socket path when activated; the
	// daemon must not unlink it then.
	listener, activated, err := listen(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	if !activated {
		if err := os.Remove(cfg.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale daemon socket: %w", err)
		}
		if err := os.Chmod(cfg.Socket, 0o600); err != nil {
			return fmt.Errorf("protect daemon socket: %w", err)
		}
	}
	handler := &server{engine: executor, gateway: gateway}
	httpServer := &http.Server{Handler: handler.routes(), ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return lifetime }}
	serveResult := make(chan error, 1)
	go func() { serveResult <- httpServer.Serve(listener) }()
	maintenanceDone := make(chan struct{})
	go func() {
		defer close(maintenanceDone)
		gateway.Maintain(lifetime, func(profile string, failure *model.Error) {
			if err := executor.AuthRequired(profile, failure); err != nil {
				slog.Error("record authentication notification", "error", err)
			}
		})
	}()
	defer func() { cancel(); <-maintenanceDone }()
	if err := notifyReady(); err != nil {
		_ = httpServer.Close()
		return err
	}
	if err := sdNotify("READY=1"); err != nil {
		_ = httpServer.Close()
		return fmt.Errorf("notify service manager: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		_ = httpServer.Close()
		return fmt.Errorf("release daemon startup lock: %w", err)
	}
	locked = false
	slog.Info("daemon ready", "socket", cfg.Socket, "version", model.Version)
	select {
	case <-ctx.Done():
		cancel()
		// Cancel watch handlers before graceful shutdown; remote work is closed by
		// Engine.Close, not by individual HTTP request contexts.
		shutdownContext, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := httpServer.Shutdown(shutdownContext); err != nil {
			_ = httpServer.Close()
			return err
		}
		return nil
	case err := <-serveResult:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// notifyReady reports readiness over the auto-spawn readiness pipe when set.
func notifyReady() error {
	value := os.Getenv("JUMPOVER_READY_FD")
	if value == "" {
		return nil
	}
	fd, err := strconv.ParseUint(value, 10, 32)
	if err != nil || fd < 3 {
		return model.Errorf("INVALID_ARGUMENT", "invalid readiness file descriptor")
	}
	file := os.NewFile(uintptr(fd), "daemon-readiness")
	defer func() { _ = file.Close() }()
	_, err = io.WriteString(file, "ready\n")
	return err
}

// listen returns the socket-activated listener when the service manager
// passed one (LISTEN_FDS), otherwise binds the configured socket path.
func listen(ctx context.Context, cfg config.Config) (net.Listener, bool, error) {
	pid, err := strconv.ParseUint(os.Getenv("LISTEN_PID"), 10, 0)
	if err != nil || pid != uint64(os.Getpid()) {
		var listenConfig net.ListenConfig
		listener, err := listenConfig.Listen(ctx, "unix", cfg.Socket)
		if err != nil {
			return nil, false, fmt.Errorf("listen on daemon socket: %w", err)
		}
		return listener, false, nil
	}
	fds, err := strconv.ParseUint(os.Getenv("LISTEN_FDS"), 10, 0)
	if err != nil || fds < 1 {
		return nil, false, model.Errorf("INVALID_ARGUMENT", "socket activation without a listening descriptor")
	}
	// Consume the descriptors so children do not inherit them silently.
	file := os.NewFile(3, "daemon-activated-socket")
	listener, err := net.FileListener(file)
	if err != nil {
		return nil, false, fmt.Errorf("use activated daemon socket: %w", err)
	}
	_ = file.Close()
	for fd := 3; fd < int(fds)+3; fd++ {
		_ = syscall.Close(fd)
	}
	os.Unsetenv("LISTEN_PID")
	os.Unsetenv("LISTEN_FDS")
	os.Unsetenv("LISTEN_FDNAMES")
	return listener, true, nil
}

// sdNotify sends one state line to the service manager notify socket.
func sdNotify(state string) error {
	address := os.Getenv("NOTIFY_SOCKET")
	if address == "" {
		return nil
	}
	connection, dialErr := (&net.Dialer{}).DialContext(context.Background(), "unixgram", address)
	if dialErr != nil {
		return dialErr
	}
	defer func() { _ = connection.Close() }()
	_, writeErr := connection.Write([]byte(state))
	return writeErr
}
