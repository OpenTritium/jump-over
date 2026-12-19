package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/engine"
	"github.com/OpenTritium/jump-over/internal/jms"
	"github.com/OpenTritium/jump-over/internal/mcpserve"
	"github.com/OpenTritium/jump-over/internal/model"
	"github.com/OpenTritium/jump-over/internal/remote"
	"github.com/OpenTritium/jump-over/internal/store"
)

// Spawn owns one host's shell connections until the stdio connection ends.
func Spawn(ctx context.Context, cfg config.Config) error {
	cfg.Database = filepath.Join(cfg.RuntimeDir, "spawn-"+rand.Text()+".db")
	database, err := store.Open(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()
	// The open database remains usable on Unix, even if the host kills us
	// without giving the process an opportunity to clean up.
	if err := os.Remove(cfg.Database); err != nil {
		return fmt.Errorf("unlink private spawn database: %w", err)
	}
	return serve(ctx, cfg, database, jms.NewReader(cfg), func(ctx context.Context, s *server) error {
		return mcpserve.NewServer(s.engine, s.gateway, mcpserve.SpawnLifetime).Run(ctx, &mcp.StdioTransport{})
	})
}

// Run holds the persistent state and serves both clients directly.
func Run(ctx context.Context, cfg config.Config, address, tokenFile string) error {
	if err := cfg.Prepare(); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(cfg.RuntimeDir, "startup.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open daemon lock: %w", err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return model.Errorf("DAEMON_ALREADY_RUNNING", "daemon is already running at %s", cfg.Socket)
		}
		return fmt.Errorf("lock daemon: %w", err)
	}
	database, err := store.Open(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()
	gateway, err := jms.New(cfg)
	if err != nil {
		return err
	}
	return serve(ctx, cfg, database, gateway, func(ctx context.Context, s *server) error {
		mcpServer := mcpserve.NewServer(s.engine, s.gateway, mcpserve.DaemonLifetime)
		network, handler, err := mcpserve.Listen(ctx, mcpServer, address, tokenFile, cfg.Dir)
		if err != nil {
			return err
		}
		defer func() { _ = network.Close() }()
		local, err := listen(ctx, cfg)
		if err != nil {
			return err
		}
		defer func() { _ = local.Close() }()
		return s.serveHTTP(ctx, local, network, handler)
	})
}

// serve keeps the engine alive for the entire transport lifetime. All session
// workers must finish before the caller closes the database.
func serve(ctx context.Context, cfg config.Config, database *store.Store, gateway *jms.Manager, run func(context.Context, *server) error) error {
	defer gateway.Close()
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
	maintenanceDone := make(chan struct{})
	go func() {
		defer close(maintenanceDone)
		gateway.Maintain(lifetime, func(profile string, failure *model.Error) {
			if err := executor.AuthRequired(profile, failure); err != nil {
				slog.Error("record authentication notification", "error", err)
			}
		})
	}()
	err = run(lifetime, &server{engine: executor, gateway: gateway})
	cancel()
	<-maintenanceDone
	return errors.Join(err, executor.Close())
}

func listen(ctx context.Context, cfg config.Config) (net.Listener, error) {
	// The process lock excludes another daemon while replacing a stale socket.
	if err := os.Remove(cfg.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale daemon socket: %w", err)
	}
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "unix", cfg.Socket)
	if err != nil {
		return nil, fmt.Errorf("listen on daemon socket: %w", err)
	}
	if err := os.Chmod(cfg.Socket, 0o600); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("protect daemon socket: %w", err)
	}
	return listener, nil
}

func (s *server) serveHTTP(ctx context.Context, local, network net.Listener, handler http.Handler) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	base := func(net.Listener) context.Context { return ctx }
	cli := &http.Server{Handler: s.routes(), ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10, BaseContext: base}
	mcpHTTP := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10, BaseContext: base}
	result := make(chan error, 2)
	go func() { result <- cli.Serve(local) }()
	go func() { result <- mcpHTTP.Serve(network) }()
	err := sdNotify("READY=1")
	if err == nil {
		slog.Info("daemon ready", "socket", local.Addr(), "mcp", "http://"+network.Addr().String()+"/mcp", "version", model.Version)
		select {
		case <-ctx.Done():
		case err = <-result:
		}
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	for _, srv := range []*http.Server{mcpHTTP, cli} {
		if shutdownErr := srv.Shutdown(shutdown); shutdownErr != nil {
			_ = srv.Close()
			err = errors.Join(err, shutdownErr)
		}
	}
	return err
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
