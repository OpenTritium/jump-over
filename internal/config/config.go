package config

import (
	"fmt"
	"os"
	"path/filepath"
)

// Config splits on-disk layout along the XDG base directory spec: Dir holds
// persistent state (database, credentials, known hosts)
// under the state directory; RuntimeDir holds machine-local runtime files
// (control socket, process lock and temporary spawn data) under the user runtime directory.
type Config struct {
	Dir        string
	RuntimeDir string
	Socket     string
	Database   string
	KnownHosts string
	// MaxSessions bounds concurrent remote sessions.
	MaxSessions int
	// MaxEvents bounds retained events per session.
	MaxEvents int
	// MaxOutputBytes bounds retained terminal output per session.
	MaxOutputBytes int64
}

// New resolves paths for dir; an empty dir falls back to
// JUMPOVER_STATE_DIR, then to the XDG state directory. The runtime
// directory falls back to JUMPOVER_RUNTIME_DIR, then XDG_RUNTIME_DIR,
// then a protected directory under the state directory.
func New(dir string) (Config, error) {
	if dir == "" {
		dir = os.Getenv("JUMPOVER_STATE_DIR")
	}
	if dir == "" {
		base, err := xdgStateHome()
		if err != nil {
			return Config{}, err
		}
		dir = filepath.Join(base, "jumpover")
	}
	stateDir, err := filepath.Abs(dir)
	if err != nil {
		return Config{}, fmt.Errorf("absolute state directory: %w", err)
	}
	runtimeDir := os.Getenv("JUMPOVER_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = os.Getenv("XDG_RUNTIME_DIR")
	}
	if runtimeDir != "" {
		runtimeDir = filepath.Join(runtimeDir, "jumpover")
	} else {
		runtimeDir = filepath.Join(stateDir, "run")
	}
	return Config{
		Dir:            stateDir,
		RuntimeDir:     runtimeDir,
		Socket:         filepath.Join(runtimeDir, "daemon.sock"),
		Database:       filepath.Join(stateDir, "state.db"),
		KnownHosts:     filepath.Join(stateDir, "known_hosts"),
		MaxSessions:    8,
		MaxEvents:      8192,
		MaxOutputBytes: 64 << 20,
	}, nil
}

// Prepare creates and protects both directories.
func (c Config) Prepare() error {
	for _, dir := range []string{c.Dir, c.RuntimeDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create application directory: %w", err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("protect application directory: %w", err)
		}
	}
	return nil
}

func xdgStateHome() (string, error) {
	if base := os.Getenv("XDG_STATE_HOME"); base != "" {
		return base, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("state directory: %w", err)
	}
	return filepath.Join(home, ".local", "state"), nil
}
