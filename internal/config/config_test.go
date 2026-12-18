package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNewResolvesStateAndRuntimeDirectories(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, "xdg-state")
	runtime := filepath.Join(home, "run")
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv("JUMPOVER_STATE_DIR", "")
	t.Setenv("JUMPOVER_RUNTIME_DIR", "")

	cfg, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Dir != filepath.Join(state, "jumpover") {
		t.Fatalf("state default ignored XDG_STATE_HOME: %s", cfg.Dir)
	}
	if cfg.RuntimeDir != filepath.Join(runtime, "jumpover") {
		t.Fatalf("runtime default ignored XDG_RUNTIME_DIR: %s", cfg.RuntimeDir)
	}
	if cfg.Socket != filepath.Join(runtime, "jumpover", "daemon.sock") {
		t.Fatalf("socket not under runtime directory: %s", cfg.Socket)
	}
	if cfg.Database != filepath.Join(state, "jumpover", "state.db") {
		t.Fatalf("database not under state directory: %s", cfg.Database)
	}
}

func TestNewOverridesPrecedeDefaults(t *testing.T) {
	state := t.TempDir()
	runtime := t.TempDir()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("JUMPOVER_STATE_DIR", state)
	t.Setenv("JUMPOVER_RUNTIME_DIR", runtime)

	cfg, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Dir != state || cfg.RuntimeDir != filepath.Join(runtime, "jumpover") {
		t.Fatalf("environment overrides were ignored: %+v", cfg)
	}

	explicit, err := New(filepath.Join(state, "profile"))
	if err != nil {
		t.Fatal(err)
	}
	if explicit.Dir != filepath.Join(state, "profile") {
		t.Fatalf("explicit argument was ignored: %+v", explicit)
	}
	if explicit.RuntimeDir != filepath.Join(runtime, "jumpover") {
		t.Fatalf("explicit state argument changed runtime resolution: %+v", explicit)
	}
}

func TestNewFallsBackToProtectedRunDirectory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("JUMPOVER_RUNTIME_DIR", "")

	cfg, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RuntimeDir != filepath.Join(cfg.Dir, "run") || cfg.Socket != filepath.Join(cfg.Dir, "run", "daemon.sock") {
		t.Fatalf("missing runtime directory did not fall back: %+v", cfg)
	}
	if err := cfg.Prepare(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{cfg.Dir, cfg.RuntimeDir} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("directory %s is not a 0700 directory: %o", dir, info.Mode().Perm())
		}
	}
}
