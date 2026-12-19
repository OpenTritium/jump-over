package remote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
)

type Factory struct {
	gateway           model.Gateway
	hosts             *hostKeyStore
	keepAliveInterval time.Duration
	keepAliveTimeout  time.Duration
}

// New returns a remote factory backed by gateway for ephemeral credentials.
func New(cfg config.Config, gateway model.Gateway) (*Factory, error) {
	if gateway == nil {
		return nil, errors.New("remote: gateway is required")
	}
	if strings.TrimSpace(cfg.KnownHosts) == "" {
		return nil, errors.New("remote: known hosts path is required")
	}
	factory := &Factory{gateway: gateway, hosts: &hostKeyStore{path: cfg.KnownHosts}, keepAliveInterval: 30 * time.Second, keepAliveTimeout: 10 * time.Second}
	return factory, nil
}

func (f *Factory) expireToken(conn model.Connection) {
	ctx, cancel := context.WithTimeout(context.Background(), expireTimeout)
	defer cancel()
	if err := f.gateway.Expire(ctx, conn); err != nil {
		slog.Warn("connection token cleanup failed", "profile", conn.Profile, "code", model.PublicError(err).Code)
	}
}

// OpenTerminal opens a persistent raw terminal. "auto" prefers native SSH and
// only falls back to KoKo when connection establishment fails for a reason
// other than authentication or host-key rejection.
func (f *Factory) OpenTerminal(ctx context.Context, target model.Target, transport string, columns, rows int) (model.Terminal, error) {
	if err := model.ValidateDimensions(columns, rows); err != nil {
		return nil, err
	}
	kind, err := model.NormalizeTransport(transport)
	if err != nil {
		return nil, err
	}
	return openTransport(kind, "terminal",
		func() (model.Terminal, error) { return f.openNativeTerminal(ctx, target, columns, rows) },
		func() (model.Terminal, error) { return f.openWebTerminal(ctx, target, columns, rows) },
	)
}

// OpenFiles opens an independent file channel bound to the login account.
func (f *Factory) OpenFiles(ctx context.Context, target model.Target, transport string) (model.Files, error) {
	kind, err := model.NormalizeTransport(transport)
	if err != nil {
		return nil, err
	}
	return openTransport(kind, "file transport",
		func() (model.Files, error) { return f.openNativeFiles(ctx, target) },
		func() (model.Files, error) { return f.openWebFiles(ctx, target) },
	)
}

// openTransport selects the requested channel and applies the auto fallback
// policy exactly once for terminals and files.
func openTransport[T any](kind, label string, native, web func() (T, error)) (T, error) {
	switch kind {
	case model.TransportNative:
		return native()
	case model.TransportWeb:
		return web()
	default:
		result, nativeErr := native()
		if nativeErr == nil {
			return result, nil
		}
		if !canFallback(nativeErr) {
			var zero T
			return zero, nativeErr
		}
		fallback, webErr := web()
		if webErr == nil {
			return fallback, nil
		}
		var zero T
		return zero, fmt.Errorf("native %s unavailable: %w; web %s unavailable: %w", label, nativeErr, label, webErr)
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
	if known, ok := errors.AsType[*model.Error](err); ok {
		switch known.Code {
		case "AUTH_REQUIRED", "MFA_REQUIRED", "PERMISSION_DENIED", "HOST_KEY_MISMATCH", "HOST_KEY_REVOKED",
			"APPROVAL_REQUIRED", "INVALID_ARGUMENT", "NOT_FOUND", "CONFIRM_REQUIRED", "SESSION_LIMIT":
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
	if slices.Contains(strings.Split(raw, "/"), "..") {
		return "", model.Errorf("INVALID_ARGUMENT", "remote path must not contain '..' components")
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

// validateUploadDestination applies the shared preflight and recheck rules for
// staged file publication across native and web transports.
func validateUploadDestination(path string, exists, symlink, directory, overwrite bool) error {
	switch {
	case symlink:
		return symlinkNotAllowed(path)
	case directory:
		return model.Errorf("INVALID_ARGUMENT", "remote path %s is a directory; choose a file path", path)
	case exists && !overwrite:
		return model.Errorf("ALREADY_EXISTS", "remote path %s exists; set overwrite=true to replace it", path)
	default:
		return nil
	}
}
