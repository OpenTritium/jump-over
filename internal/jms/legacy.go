package jms

import (
	"bytes"
	"encoding/json"
	"net/http"
	"time"

	"github.com/OpenTritium/jump-over/internal/model"
)

type legacyCookie struct {
	Name     string          `json:"name"`
	Value    string          `json:"value"`
	Domain   string          `json:"domain"`
	Path     string          `json:"path"`
	Secure   bool            `json:"secure"`
	HTTPOnly bool            `json:"http_only"`
	Expires  json.RawMessage `json:"expires"`
}

func (saved legacyCookie) cookie() (*http.Cookie, error) {
	cookie := &http.Cookie{Name: saved.Name, Value: saved.Value, Domain: saved.Domain, Path: saved.Path, Secure: saved.Secure, HttpOnly: saved.HTTPOnly}
	if len(saved.Expires) == 0 || bytes.Equal(saved.Expires, []byte("null")) {
		return cookie, nil
	}
	if saved.Expires[0] == '"' {
		if err := json.Unmarshal(saved.Expires, &cookie.Expires); err != nil {
			return nil, model.Errorf("INVALID_ARGUMENT", "invalid legacy cookie expiry")
		}
	} else {
		var timestamp float64
		if err := json.Unmarshal(saved.Expires, &timestamp); err != nil {
			return nil, model.Errorf("INVALID_ARGUMENT", "invalid legacy cookie timestamp")
		}
		if timestamp > 0 {
			cookie.Expires = time.Unix(int64(timestamp), 0).UTC()
		}
	}
	return cookie, nil
}
