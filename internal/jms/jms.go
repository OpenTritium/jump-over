package jms

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zalando/go-keyring"
	"golang.org/x/net/publicsuffix"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
)

const (
	sessionPath    = "/api/v1/authentication/user-session/"
	loginPath      = "/core/auth/login/"
	mfaPath        = "/core/auth/login/mfa/"
	keyringService = "JumpOver"
)

type secretStore interface {
	Get(string, string) (string, error)
	Set(string, string, string) error
	Delete(string, string) error
}

type systemSecrets struct{}

func (systemSecrets) Get(service, user string) (string, error) { return keyring.Get(service, user) }
func (systemSecrets) Set(service, user, value string) error    { return keyring.Set(service, user, value) }

func (systemSecrets) Delete(service, user string) error { return keyring.Delete(service, user) }

type Manager struct {
	cfg      config.Config
	mu       sync.Mutex
	profiles map[string]*profile
	secrets  secretStore
	readOnly bool
}

type profile struct {
	mu       sync.Mutex
	data     profileData
	base     *url.URL
	client   *http.Client
	verified time.Time
	pending  *loginChallenge
	notified string
	source   os.FileInfo
}

type loginChallenge struct {
	password     string
	remember     bool
	form         map[string]string
	captchaField string
	captchaKey   string
	captchaPath  string
	mfaTypes     []string
	stage        string
	attempt      *profile
}

func New(cfg config.Config) (*Manager, error) { return newManager(cfg, systemSecrets{}) }

// NewReader follows atomic profile replacements from the local login owner.
// Spawned hosts do not race each other to renew credentials or prompt for MFA.
func NewReader(cfg config.Config) *Manager {
	return &Manager{cfg: cfg, profiles: make(map[string]*profile), readOnly: true}
}

// Close releases private challenges after the process has stopped serving.
func (m *Manager) Close() {
	for _, p := range m.profiles {
		p.client.CloseIdleConnections()
		if p.pending != nil {
			p.pending.discard()
			p.pending = nil
		}
	}
}

func newManager(cfg config.Config, secrets secretStore) (*Manager, error) {
	if err := cfg.Prepare(); err != nil {
		return nil, err
	}
	m := &Manager{cfg: cfg, profiles: make(map[string]*profile), secrets: secrets}
	if err := m.load(); err != nil {
		return nil, err
	}
	return m, nil
}

func normalizeBase(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, model.Errorf("INVALID_ARGUMENT", "base_url must be an HTTP(S) origin without credentials, query or fragment")
	}
	return parsed, nil
}

func (m *Manager) makeProfile(data profileData) (*profile, error) {
	base, err := normalizeBase(data.BaseURL)
	if err != nil {
		return nil, err
	}
	data.BaseURL = base.String()
	jar, err := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	if err != nil {
		return nil, err
	}
	jar.SetCookies(base, data.Cookies)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &http.Client{Jar: jar, Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &profile{data: data, base: base, client: client}, nil
}

// replaceCookies atomically swaps the profile onto the cookie set produced by
// a verified login attempt so stale cookies cannot survive in the jar.
func (p *profile) replaceCookies(cookies []*http.Cookie) error {
	jar, err := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	if err != nil {
		return err
	}
	jar.SetCookies(p.base, cookies)
	p.client.CloseIdleConnections()
	p.client.Jar = jar
	p.data.Cookies = slices.Clone(cookies)
	p.pruneCookies(time.Now())
	return nil
}

func (p *profile) pruneCookies(now time.Time) {
	kept := p.data.Cookies[:0]
	for _, cookie := range p.data.Cookies {
		if cookie == nil || cookie.MaxAge < 0 || (!cookie.Expires.IsZero() && !cookie.Expires.After(now)) {
			continue
		}
		kept = append(kept, cookie)
	}
	p.data.Cookies = kept
}

func (m *Manager) get(name string) (*profile, error) {
	if name == "" {
		name = "default"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.readOnly {
		if err := m.refresh(name); err != nil {
			return nil, err
		}
	}
	p := m.profiles[name]
	if p == nil {
		return nil, model.Errorf("AUTH_REQUIRED", "profile %q is not logged in; run jump login locally", name)
	}
	return p, nil
}

func credentialName(p *profile) string {
	digest := sha256.Sum256([]byte(p.data.Name + "\x00" + p.data.BaseURL + "\x00" + p.data.Username))
	return hex.EncodeToString(digest[:])
}

func (m *Manager) Login(ctx context.Context, request model.LoginRequest) (model.AuthStatus, error) {
	if m.readOnly {
		return model.AuthStatus{}, model.Errorf("AUTH_REQUIRED", "run jump login locally")
	}
	if request.Profile == "" {
		request.Profile = "default"
	}
	if !profileName.MatchString(request.Profile) {
		return model.AuthStatus{}, model.Errorf("INVALID_ARGUMENT", "invalid profile name")
	}
	m.mu.Lock()
	p := m.profiles[request.Profile]
	if p == nil {
		if request.BaseURL == "" || request.Username == "" {
			m.mu.Unlock()
			return model.AuthStatus{}, model.Errorf("INVALID_ARGUMENT", "base_url and username are required for a new profile")
		}
		var err error
		p, err = m.makeProfile(profileData{Name: request.Profile, BaseURL: request.BaseURL, Username: request.Username, OrgID: request.OrgID})
		if err != nil {
			m.mu.Unlock()
			return model.AuthStatus{}, err
		}
		m.profiles[request.Profile] = p
	}
	m.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if request.BaseURL != "" && strings.TrimRight(request.BaseURL, "/") != p.data.BaseURL {
		return model.AuthStatus{}, model.Errorf("PROFILE_CONFLICT", "profile already belongs to another server; choose a different profile name")
	}
	if request.Username != "" && request.Username != p.data.Username {
		return model.AuthStatus{}, model.Errorf("PROFILE_CONFLICT", "profile already belongs to another user; choose a different profile name")
	}
	if request.OrgID != "" {
		p.data.OrgID = request.OrgID
	}
	if request.Password != "" && p.pending != nil && request.Captcha == "" && request.MFAType == "" && request.MFACode == "" {
		p.pending.discard()
		p.pending = nil
	}
	if p.pending == nil {
		password := request.Password
		if password == "" && p.data.Remembered && !p.data.Blocked {
			password, _ = m.secrets.Get(keyringService, credentialName(p))
		}
		if password == "" {
			return model.AuthStatus{}, model.Errorf("AUTH_REQUIRED", "enter your password with jump login locally")
		}
		p.verified = time.Time{}
		challenge, err := m.newLoginChallenge(p, password, request.Remember || p.data.Remembered)
		if err != nil {
			return model.AuthStatus{}, err
		}
		p.pending = challenge
	}
	status, err := m.loginLocked(ctx, p, request)
	if err != nil {
		if p.pending != nil {
			p.pending.discard()
			p.pending = nil
		}
		if failure, ok := errors.AsType[*model.Error](err); ok && failure.Code == "INVALID_CREDENTIALS" {
			p.data.Blocked = true
			_ = m.save(p)
		}
	}
	return status, err
}

func (m *Manager) baseStatus(p *profile) model.AuthStatus {
	status := model.AuthStatus{Profile: p.data.Name, BaseURL: p.data.BaseURL, Username: p.data.Username, Remembered: p.data.Remembered, CheckedAt: time.Now().UTC(), State: "auth_required"}
	if p.pending != nil && p.pending.stage != "" {
		status.State = "needs_input"
		status.NeedsInput = p.pending.stage
		status.MFATypes = p.pending.mfaTypes
		status.CaptchaPath = p.pending.captchaPath
	}
	return status
}

// Anonymous sessions and login challenges also receive a session cookie.
// Only a verified session has an authentication expiry to report.
func (m *Manager) authenticatedStatus(p *profile) model.AuthStatus {
	status := m.baseStatus(p)
	status.State = "authenticated"
	status.WebAuthenticated = true
	for _, cookie := range p.data.Cookies {
		if strings.Contains(cookie.Name, "sessionid") && !cookie.Expires.IsZero() {
			expiry := cookie.Expires
			status.ExpiresAt = &expiry
		}
	}
	return status
}

func (m *Manager) verifySessionLocked(ctx context.Context, p *profile) error {
	response, body, err := m.request(ctx, p, http.MethodGet, sessionPath, nil, "")
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusUnauthorized || (response.StatusCode == http.StatusForbidden && len(bytes.TrimSpace(body)) == 0) {
		p.verified = time.Time{}
		return model.Errorf("AUTH_REQUIRED", "web login has expired; authentication must be renewed")
	}
	if response.StatusCode != http.StatusOK {
		return statusError(response, sessionPath)
	}
	var payload struct {
		OK *bool `json:"ok"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.OK == nil {
		return model.Errorf("PROTOCOL_ERROR", "web-session check returned an invalid response")
	}
	if !*payload.OK {
		p.verified = time.Time{}
		return model.Errorf("AUTH_REQUIRED", "server rejected the web login session")
	}
	p.verified = time.Now().UTC()
	return nil
}

func (m *Manager) verifyLocked(ctx context.Context, p *profile) error {
	if err := m.verifySessionLocked(ctx, p); err != nil {
		return err
	}
	if m.readOnly {
		return nil
	}
	return m.save(p)
}

func (m *Manager) ensureWebLocked(ctx context.Context, p *profile) error {
	if p.pending != nil {
		return model.Errorf("AUTH_REQUIRED", "login requires %s; run jump login locally", p.pending.stage)
	}
	if time.Since(p.verified) < 30*time.Second {
		return nil
	}
	err := m.verifyLocked(ctx, p)
	if err == nil {
		return nil
	}
	if failure, ok := errors.AsType[*model.Error](err); !ok || failure.Code != "AUTH_REQUIRED" {
		return err
	}
	if p.data.Blocked {
		return model.Errorf("AUTH_REQUIRED", "the previous login was rejected; automatic re-login is paused until jump login succeeds")
	}
	if m.readOnly || !p.data.Remembered {
		return err
	}
	password, keyErr := m.secrets.Get(keyringService, credentialName(p))
	if keyErr != nil {
		return model.Errorf("KEYRING_UNAVAILABLE", "saved password cannot be read; unlock your credential store or run jump login locally")
	}
	challenge, challengeErr := m.newLoginChallenge(p, password, true)
	if challengeErr != nil {
		return challengeErr
	}
	p.pending = challenge
	status, loginErr := m.loginLocked(ctx, p, model.LoginRequest{})
	if loginErr != nil {
		if p.pending != nil {
			p.pending.discard()
			p.pending = nil
		}
		if failure, ok := errors.AsType[*model.Error](loginErr); ok && failure.Code == "INVALID_CREDENTIALS" {
			p.data.Blocked = true
			_ = m.save(p)
		}
		return loginErr
	}
	if status.State == "needs_input" {
		return model.Errorf("AUTH_REQUIRED", "login requires %s; run jump login locally", status.NeedsInput)
	}
	return nil
}

func (m *Manager) Status(ctx context.Context, name string) (model.AuthStatus, error) {
	p, err := m.get(name)
	if err != nil {
		if failure, ok := errors.AsType[*model.Error](err); !ok || failure.Code != "AUTH_REQUIRED" {
			return model.AuthStatus{}, err
		}
		return model.AuthStatus{Profile: name, State: "auth_required", CheckedAt: time.Now().UTC()}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	webErr := m.ensureWebLocked(ctx, p)
	if webErr == nil {
		return m.authenticatedStatus(p), nil
	}
	status := m.baseStatus(p)
	status.Message = model.PublicError(webErr).Message
	return status, nil
}

func (m *Manager) Logout(ctx context.Context, name string) error {
	if m.readOnly {
		return model.Errorf("PERMISSION_DENIED", "run jump auth logout locally")
	}
	p, err := m.get(name)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.data.Remembered {
		if err := m.secrets.Delete(keyringService, credentialName(p)); err != nil && !errors.Is(err, keyring.ErrNotFound) {
			return model.Errorf("KEYRING_UNAVAILABLE", "could not remove the remembered password")
		}
	}
	p.client.CloseIdleConnections()
	if p.pending != nil {
		p.pending.discard()
	}
	p.pending = nil
	p.data.Cookies = nil
	if err := m.removeProfile(p.data.Name); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.profiles, p.data.Name)
	m.mu.Unlock()
	return nil
}

func (m *Manager) Maintain(ctx context.Context, notify func(string, *model.Error)) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		m.mu.Lock()
		profiles := make([]string, 0, len(m.profiles))
		for name := range m.profiles {
			profiles = append(profiles, name)
		}
		m.mu.Unlock()
		for _, name := range profiles {
			p, err := m.get(name)
			if err != nil {
				notify(name, model.PublicError(err))
				continue
			}
			p.mu.Lock()
			err = m.ensureWebLocked(ctx, p)
			failure := (*model.Error)(nil)
			if err != nil {
				failure = model.PublicError(err)
			}
			code := ""
			if failure != nil {
				code = failure.Code
			}
			changed := code != "" && code != p.notified
			p.notified = code
			p.mu.Unlock()
			if changed {
				notify(name, failure)
			}
		}
	}
}

type responseInfo struct {
	StatusCode int
	Header     http.Header
}

func (m *Manager) request(ctx context.Context, p *profile, method, path string, input io.Reader, contentType string) (*responseInfo, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, method, p.data.BaseURL+path, input)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Origin", p.base.Scheme+"://"+p.base.Host)
	request.Header.Set("Referer", p.data.BaseURL+loginPath)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if p.data.OrgID != "" {
		request.Header.Set("X-JMS-ORG", p.data.OrgID)
	}
	for _, cookie := range p.client.Jar.Cookies(p.base) {
		if cookie.Name == "jms_csrftoken" {
			request.Header.Set("X-CSRFToken", cookie.Value)
		}
	}
	response, err := p.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, &model.Error{Code: "NETWORK_ERROR", Message: method + " " + strings.SplitN(path, "?", 2)[0] + " could not reach the server", Retryable: true}
	}
	defer func() { _ = response.Body.Close() }()
	metadata := &responseInfo{StatusCode: response.StatusCode, Header: response.Header}
	for _, cookie := range response.Cookies() {
		found := -1
		for index, old := range p.data.Cookies {
			if old.Name == cookie.Name && old.Path == cookie.Path && old.Domain == cookie.Domain {
				found = index
				break
			}
		}
		if found >= 0 {
			p.data.Cookies = append(p.data.Cookies[:found], p.data.Cookies[found+1:]...)
		}
		if cookie.MaxAge >= 0 {
			p.data.Cookies = append(p.data.Cookies, cookie)
		}
	}
	p.pruneCookies(time.Now())
	body, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return metadata, nil, model.Errorf("NETWORK_ERROR", "cannot read the server response")
	}
	return metadata, body, nil
}

func statusError(response *responseInfo, path string, body ...[]byte) error {
	code := "SERVER_ERROR"
	switch response.StatusCode {
	case 401:
		code = "AUTH_REQUIRED"
	case 403:
		code = "PERMISSION_DENIED"
	case 404:
		code = "NOT_FOUND"
	}
	message := fmt.Sprintf("server returned HTTP %d for %s", response.StatusCode, strings.SplitN(path, "?", 2)[0])
	detail := ""
	if len(body) > 0 {
		detail = responseDetail(body[0])
		if detail != "" {
			message += ": " + detail
		}
	}
	lower := strings.ToLower(detail)
	if strings.Contains(lower, "ticket") || strings.Contains(lower, "approval") || strings.Contains(lower, "review") ||
		strings.Contains(detail, "工单") || strings.Contains(detail, "审批") || strings.Contains(detail, "复核") {
		code = "APPROVAL_REQUIRED"
	}
	return model.Errorf(code, "%s", message)
}

// responseDetail extracts a short human-readable JumpServer error message
// without echoing HTML login pages or unbounded response bodies.
func responseDetail(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || strings.HasPrefix(trimmed, "<") {
		return ""
	}
	var payload map[string]any
	if json.Unmarshal(body, &payload) == nil {
		for _, key := range []string{"detail", "message", "msg", "error", "non_field_errors"} {
			value, ok := payload[key]
			if !ok {
				continue
			}
			var parts []string
			switch typed := value.(type) {
			case string:
				if strings.TrimSpace(typed) != "" {
					parts = append(parts, strings.TrimSpace(typed))
				}
			case []any:
				for _, item := range typed {
					if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
						parts = append(parts, strings.TrimSpace(text))
					}
				}
			}
			if len(parts) > 0 {
				trimmed = strings.Join(parts, "; ")
				break
			}
		}
	}
	if len(trimmed) > 300 {
		trimmed = trimmed[:300]
	}
	return strings.TrimSpace(trimmed)
}
