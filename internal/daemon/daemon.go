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
	lock, err := os.OpenFile(filepath.Join(cfg.Dir, "startup.lock"), os.O_CREATE|os.O_RDWR, 0o600)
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
	if err := os.Remove(cfg.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale daemon socket: %w", err)
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "unix", cfg.Socket)
	if err != nil {
		return fmt.Errorf("listen on daemon socket: %w", err)
	}
	defer func() { _ = listener.Close(); _ = os.Remove(cfg.Socket) }()
	if err := os.Chmod(cfg.Socket, 0o600); err != nil {
		return fmt.Errorf("protect daemon socket: %w", err)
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
