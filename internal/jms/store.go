package jms

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
)

type profileData struct {
	Name            string         `json:"name"`
	BaseURL         string         `json:"base_url"`
	Username        string         `json:"username,omitempty"`
	OrgID           string         `json:"org_id,omitempty"`
	Remembered      bool           `json:"remembered"`
	Cookies         []*http.Cookie `json:"cookies,omitempty"`
	AccessKeyID     string         `json:"access_key_id,omitempty"`
	AccessKeySecret string         `json:"access_key_secret,omitempty"`
	Blocked         bool           `json:"automatic_login_blocked,omitempty"`
}

var profileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

func (m *Manager) save(p *profile) error {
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
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var saved profileData
		if err := json.Unmarshal(data, &saved); err != nil {
			return fmt.Errorf("decode authentication profile %s: %w", filepath.Base(path), err)
		}
		if !profileName.MatchString(saved.Name) {
			return fmt.Errorf("invalid stored authentication profile name")
		}
		p, err := m.makeProfile(saved)
		if err != nil {
			return err
		}
		m.profiles[saved.Name] = p
	}
	return nil
}

func (m *Manager) removeProfile(name string) error {
	err := os.Remove(filepath.Join(m.cfg.Dir, "auth-"+name+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
