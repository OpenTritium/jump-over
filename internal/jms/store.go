package jms

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

type profileData struct {
	Name       string         `json:"name"`
	BaseURL    string         `json:"base_url"`
	Username   string         `json:"username,omitempty"`
	OrgID      string         `json:"org_id,omitempty"`
	Remembered bool           `json:"remembered"`
	Cookies    []*http.Cookie `json:"cookies,omitempty"`
	Blocked    bool           `json:"automatic_login_blocked,omitempty"`
}

var profileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

func (m *Manager) save(p *profile) error {
	p.pruneCookies(time.Now())
	data, err := json.MarshalIndent(p.data, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(m.cfg.Dir, ".auth-*")
	if err != nil {
		return fmt.Errorf("create private authentication state: %w", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("write authentication state: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync authentication state: %w", err)
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(m.cfg.Dir, "auth-"+p.data.Name+".json")); err != nil {
		return fmt.Errorf("publish authentication state: %w", err)
	}
	return nil
}

func (m *Manager) load() error {
	paths, err := filepath.Glob(filepath.Join(m.cfg.Dir, "auth-*.json"))
	if err != nil {
		return err
	}
	for _, path := range paths {
		p, err := m.readProfile(path)
		if err != nil {
			corrupt := path + ".corrupt"
			if renameErr := os.Rename(path, corrupt); renameErr != nil {
				slog.Error("quarantine invalid authentication profile", "path", path, "error", renameErr)
				continue
			}
			slog.Warn("quarantined invalid authentication profile", "path", path, "quarantined", corrupt, "error", err)
			continue
		}
		m.profiles[p.data.Name] = p
	}
	return nil
}

func (m *Manager) readProfile(path string) (*profile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var saved profileData
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, fmt.Errorf("decode authentication profile %s: %w", filepath.Base(path), err)
	}
	if !profileName.MatchString(saved.Name) || filepath.Base(path) != "auth-"+saved.Name+".json" {
		return nil, fmt.Errorf("invalid stored authentication profile name")
	}
	return m.makeProfile(saved)
}

// refresh runs under m.mu. save always publishes a new file by rename.
func (m *Manager) refresh(name string) error {
	if !profileName.MatchString(name) {
		return fmt.Errorf("invalid profile name")
	}
	path := filepath.Join(m.cfg.Dir, "auth-"+name+".json")
	info, err := os.Stat(path)
	old := m.profiles[name]
	if old != nil {
		if err == nil && os.SameFile(old.source, info) && info.ModTime().Equal(old.source.ModTime()) {
			return nil
		}
		old.client.CloseIdleConnections()
		delete(m.profiles, name)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	p, err := m.readProfile(path)
	if err != nil {
		return err
	}
	p.source = info
	m.profiles[name] = p
	return nil
}

func (m *Manager) removeProfile(name string) error {
	err := os.Remove(filepath.Join(m.cfg.Dir, "auth-"+name+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
