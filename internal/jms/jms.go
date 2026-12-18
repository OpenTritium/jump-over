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
	profilePath    = "/api/v1/users/profile/"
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
}

type profile struct {
	mu       sync.Mutex
	data     profileData
	base     *url.URL
	client   *http.Client
	verified time.Time
	pending  *loginChallenge
	notified string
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
}

func New(cfg config.Config) (*Manager, error) { return newManager(cfg, systemSecrets{}) }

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

func (m *Manager) get(name string) (*profile, error) {
	if name == "" {
		name = "default"
	}
	m.mu.Lock()
	p := m.profiles[name]
	m.mu.Unlock()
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
	p.data.Blocked = false
	if p.pending == nil {
		password := request.Password
		if password == "" && p.data.Remembered {
			password, _ = m.secrets.Get(keyringService, credentialName(p))
		}
		if password == "" {
			return model.AuthStatus{}, model.Errorf("AUTH_REQUIRED", "enter your password with jump login locally")
		}
		p.pending = &loginChallenge{password: password, remember: request.Remember || p.data.Remembered}
	}
	status, err := m.loginLocked(ctx, p, request)
	if err != nil {
		p.pending = nil
		var failure *model.Error
		if errors.As(err, &failure) && failure.Code == "INVALID_CREDENTIALS" {
			p.data.Blocked = true
			_ = m.save(p)
		}
	}
	return status, err
}

func (m *Manager) baseStatus(p *profile) model.AuthStatus {
	status := model.AuthStatus{Profile: p.data.Name, BaseURL: p.data.BaseURL, Username: p.data.Username, Remembered: p.data.Remembered, CheckedAt: time.Now().UTC(), State: "auth_required"}
	for _, cookie := range p.data.Cookies {
		if strings.Contains(cookie.Name, "sessionid") && !cookie.Expires.IsZero() {
			expiry := cookie.Expires
			status.ExpiresAt = &expiry
		}
	}
	if p.pending != nil && p.pending.stage != "" {
		status.State = "needs_input"
		status.NeedsInput = p.pending.stage
		status.MFATypes = p.pending.mfaTypes
		status.CaptchaPath = p.pending.captchaPath
	}
	return status
}

func (m *Manager) verifyLocked(ctx context.Context, p *profile) error {
	response, body, err := m.request(ctx, p, http.MethodGet, sessionPath, nil, "", false)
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
	return m.save(p)
}

func (m *Manager) ensureWebLocked(ctx context.Context, p *profile) error {
	if time.Since(p.verified) < 30*time.Second {
		return nil
	}
	err := m.verifyLocked(ctx, p)
	if err == nil {
		return nil
	}
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != "AUTH_REQUIRED" {
		return err
	}
	if p.pending != nil {
		return model.Errorf("AUTH_REQUIRED", "login requires local user input; run jump login")
	}
	if !p.data.Remembered || p.data.Blocked {
		return err
	}
	password, keyErr := m.secrets.Get(keyringService, credentialName(p))
	if keyErr != nil {
		return model.Errorf("KEYRING_UNAVAILABLE", "saved password cannot be read; unlock your credential store or run jump login locally")
	}
	p.pending = &loginChallenge{password: password, remember: true}
	status, loginErr := m.loginLocked(ctx, p, model.LoginRequest{})
	if loginErr != nil {
		p.pending = nil
		if errors.As(loginErr, &failure) && failure.Code == "INVALID_CREDENTIALS" {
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
		return model.AuthStatus{Profile: name, State: "auth_required", CheckedAt: time.Now().UTC()}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	webErr := m.ensureWebLocked(ctx, p)
	status := m.baseStatus(p)
	status.WebAuthenticated = webErr == nil
	if webErr != nil {
		status.Message = model.PublicError(webErr).Message
	}
	status.APIAuthenticated = status.WebAuthenticated
	if p.data.AccessKeyID != "" {
		response, _, apiErr := m.apiLocked(ctx, p, http.MethodGet, profilePath, nil)
		status.APIAuthenticated = apiErr == nil && response.StatusCode == http.StatusOK
	}
	if status.WebAuthenticated {
		status.State = "authenticated"
	} else if status.APIAuthenticated && status.State != "needs_input" {
		status.State = "api_only"
	}
	return status, nil
}

func (m *Manager) Logout(ctx context.Context, name string) error {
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
		profiles := make([]*profile, 0, len(m.profiles))
		for _, p := range m.profiles {
			profiles = append(profiles, p)
		}
		m.mu.Unlock()
		for _, p := range profiles {
			p.mu.Lock()
			err := m.ensureWebLocked(ctx, p)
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
			name := p.data.Name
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

func (m *Manager) request(ctx context.Context, p *profile, method, path string, input io.Reader, contentType string, signed bool) (*responseInfo, []byte, error) {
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
	if signed {
		signRequest(request, p.data.AccessKeyID, p.data.AccessKeySecret)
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
	body, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return metadata, nil, model.Errorf("NETWORK_ERROR", "cannot read the server response")
	}
	return metadata, body, nil
}

func statusError(response *responseInfo, path string) error {
	code := "SERVER_ERROR"
	switch response.StatusCode {
	case 401:
		code = "AUTH_REQUIRED"
	case 403:
		code = "PERMISSION_DENIED"
	case 404:
		code = "NOT_FOUND"
	}
	return model.Errorf(code, "server returned HTTP %d for %s", response.StatusCode, strings.SplitN(path, "?", 2)[0])
}

func (m *Manager) ImportLegacy(ctx context.Context, name, path string) (model.AuthStatus, error) {
	if name == "" {
		name = "default"
	}
	if !profileName.MatchString(name) {
		return model.AuthStatus{}, model.Errorf("INVALID_ARGUMENT", "invalid profile name")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return model.AuthStatus{}, fmt.Errorf("read legacy authentication state: %w", err)
	}
	var legacy struct {
		BaseURL         string            `json:"base_url"`
		Cookies         []legacyCookie    `json:"cookies"`
		AccessKeyID     string            `json:"access_key_id"`
		AccessKeySecret string            `json:"access_key_secret"`
		Headers         map[string]string `json:"headers"`
	}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return model.AuthStatus{}, model.Errorf("INVALID_ARGUMENT", "invalid legacy authentication file")
	}
	cookies := make([]*http.Cookie, 0, len(legacy.Cookies))
	for _, saved := range legacy.Cookies {
		cookie, err := saved.cookie()
		if err != nil {
			return model.AuthStatus{}, err
		}
		cookies = append(cookies, cookie)
	}
	p, err := m.makeProfile(profileData{Name: name, BaseURL: legacy.BaseURL, Cookies: cookies, AccessKeyID: legacy.AccessKeyID, AccessKeySecret: legacy.AccessKeySecret, OrgID: legacy.Headers["X-JMS-ORG"]})
	if err != nil {
		return model.AuthStatus{}, err
	}
	p.mu.Lock()
	response, body, err := m.apiLocked(ctx, p, http.MethodGet, profilePath, nil)
	if err == nil && response.StatusCode == http.StatusOK {
		var user struct {
			Username string `json:"username"`
		}
		if json.Unmarshal(body, &user) == nil {
			p.data.Username = user.Username
		}
	}
	p.mu.Unlock()
	if err != nil {
		return model.AuthStatus{}, err
	}
	m.mu.Lock()
	if existing := m.profiles[name]; existing != nil {
		m.mu.Unlock()
		return model.AuthStatus{}, model.Errorf("PROFILE_CONFLICT", "profile already exists; use another name or log out first")
	}
	if err := m.save(p); err != nil {
		m.mu.Unlock()
		return model.AuthStatus{}, err
	}
	m.profiles[name] = p
	m.mu.Unlock()
	return m.Status(ctx, name)
}
