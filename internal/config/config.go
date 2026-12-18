package config

import (
	"fmt"
	"os"
	"path/filepath"
)

type Config struct {
	Dir            string
	Socket         string
	Database       string
	KnownHosts     string
	MaxSessions    int
	MaxEvents      int
	MaxOutputBytes int64
}

func New(dir string) (Config, error) {
	if dir == "" {
		dir = os.Getenv("JUMPOVER_STATE_DIR")
	}
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return Config{}, fmt.Errorf("application directory: %w", err)
		}
		dir = filepath.Join(base, "jumpover")
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return Config{}, fmt.Errorf("absolute application directory: %w", err)
	}
	return Config{Dir: absolute, Socket: filepath.Join(absolute, "daemon.sock"), Database: filepath.Join(absolute, "state.db"), KnownHosts: filepath.Join(absolute, "known_hosts"), MaxSessions: 8, MaxEvents: 8192, MaxOutputBytes: 64 << 20}, nil
}

func (c Config) Prepare() error {
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return fmt.Errorf("create application directory: %w", err)
	}
	if err := os.Chmod(c.Dir, 0o700); err != nil {
		return fmt.Errorf("protect application directory: %w", err)
	}
	return nil
}
