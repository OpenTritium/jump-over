package remote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
)

const (
	transportAuto   = "auto"
	transportNative = "native"
	transportWeb    = "web"
)

type Factory struct {
	cfg     config.Config
	gateway model.Gateway
	hosts   *hostKeyStore
}

// New returns a remote factory backed by gateway for ephemeral credentials.
func New(cfg config.Config, gateway model.Gateway) (*Factory, error) {
	if gateway == nil {
		return nil, errors.New("remote: gateway is required")
	}
	if strings.TrimSpace(cfg.KnownHosts) == "" {
		return nil, errors.New("remote: known hosts path is required")
	}
	factory := &Factory{cfg: cfg, gateway: gateway, hosts: &hostKeyStore{path: cfg.KnownHosts}}
	return factory, nil
}

func (f *Factory) expireToken(conn model.Connection) {
	ctx, cancel := context.WithTimeout(context.Background(), expireTimeout)
	defer cancel()
	if err := f.gateway.Expire(ctx, conn); err != nil {
		slog.Warn("connection token cleanup failed", "profile", conn.Profile, "code", model.PublicError(err).Code)
	}
}

func normalizeTransport(transport string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(transport)) {
	case "", transportAuto:
		return transportAuto, nil
	case transportNative:
		return transportNative, nil
	case transportWeb:
		return transportWeb, nil
	default:
		return "", model.Errorf("INVALID_ARGUMENT", "transport must be auto, native, or web")
	}
}

// OpenTerminal opens a persistent raw terminal. "auto" prefers native SSH and
// only falls back to KoKo when connection establishment fails for a reason
// other than authentication or host-key rejection.
func (f *Factory) OpenTerminal(ctx context.Context, target model.Target, transport string, columns, rows int) (model.Terminal, error) {
	if columns < 1 || rows < 1 || columns > 1000 || rows > 1000 {
		return nil, model.Errorf("INVALID_ARGUMENT", "terminal dimensions must be between 1 and 1000")
	}
	kind, err := normalizeTransport(transport)
	if err != nil {
		return nil, err
	}
	switch kind {
	case transportNative:
		return f.openNativeTerminal(ctx, target, columns, rows)
	case transportWeb:
		return f.openWebTerminal(ctx, target, columns, rows)
	default:
		terminal, nativeErr := f.openNativeTerminal(ctx, target, columns, rows)
		if nativeErr == nil {
			return terminal, nil
		}
		if !canFallback(nativeErr) {
			return nil, nativeErr
		}
		web, webErr := f.openWebTerminal(ctx, target, columns, rows)
		if webErr == nil {
			return web, nil
		}
		return nil, fmt.Errorf("native terminal unavailable: %w; web terminal unavailable: %w", nativeErr, webErr)
	}
}

// OpenFiles opens an independent file channel bound to the login account.
func (f *Factory) OpenFiles(ctx context.Context, target model.Target, transport string) (model.Files, error) {
	kind, err := normalizeTransport(transport)
	if err != nil {
		return nil, err
	}
	switch kind {
	case transportNative:
		return f.openNativeFiles(ctx, target)
	case transportWeb:
		return f.openWebFiles(ctx, target)
	default:
		files, nativeErr := f.openNativeFiles(ctx, target)
		if nativeErr == nil {
			return files, nil
		}
		if !canFallback(nativeErr) {
			return nil, nativeErr
		}
		web, webErr := f.openWebFiles(ctx, target)
		if webErr == nil {
			return web, nil
		}
		return nil, fmt.Errorf("native file transport unavailable: %w; web file transport unavailable: %w", nativeErr, webErr)
	}
}

// canFallback reports whether a native connection failure may be retried over
// KoKo without masking authentication, permission, or host-key failures.
func canFallback(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var known *model.Error
	if errors.As(err, &known) {
		switch known.Code {
		case "AUTH_REQUIRED", "AUTH_FAILED", "MFA_REQUIRED", "CAPTCHA_REQUIRED",
			"PERMISSION_DENIED", "HOST_KEY_MISMATCH", "HOST_KEY_REVOKED",
			"INVALID_ARGUMENT", "NOT_FOUND", "CONFIRM_REQUIRED", "SESSION_LIMIT":
			return false
		}
		return known.Retryable || known.Code == "NATIVE_UNAVAILABLE" || known.Code == "INTERNAL_ERROR"
	}
	return true
}

// cleanRemotePath validates an absolute path inside the transport's virtual
// root and rejects traversal or NUL components before any remote request.
func cleanRemotePath(raw string) (string, error) {
	if raw == "" {
		return "", model.Errorf("INVALID_ARGUMENT", "remote path is required")
	}
	if strings.ContainsRune(raw, 0) {
		return "", model.Errorf("INVALID_ARGUMENT", "remote path must not contain NUL bytes")
	}
	if !strings.HasPrefix(raw, "/") {
		return "", model.Errorf("INVALID_ARGUMENT", "remote path must be absolute and start with '/'")
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", model.Errorf("INVALID_ARGUMENT", "remote path must not contain '..' components")
		}
	}
	cleaned := path.Clean(raw)
	if !strings.HasPrefix(cleaned, "/") {
		return "", model.Errorf("INVALID_ARGUMENT", "remote path must be absolute")
	}
	return cleaned, nil
}

func remoteBaseName(cleaned string) string {
	if cleaned == "/" {
		return "/"
	}
	return path.Base(cleaned)
}

func remoteDirName(cleaned string) string {
	dir := path.Dir(cleaned)
	if dir == "." {
		return "/"
	}
	return dir
}

func remoteJoin(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}
