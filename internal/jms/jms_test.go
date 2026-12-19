package jms

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
)

type memorySecrets struct {
	mu      sync.Mutex
	values  map[string]string
	failure error
}

func (s *memorySecrets) Get(service, user string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure != nil {
		return "", s.failure
	}
	value, ok := s.values[service+user]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return value, nil
}

func (s *memorySecrets) Set(service, user, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure != nil {
		return s.failure
	}
	s.values[service+user] = value
	return nil
}

func (s *memorySecrets) Delete(service, user string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, service+user)
	return nil
}

type loginFixture struct {
	server          *httptest.Server
	private         *rsa.PrivateKey
	password        string
	valid           atomic.Bool
	reject          atomic.Bool
	mfa             bool
	captcha         bool
	logins          atomic.Int32
	probes          atomic.Int32
	ambiguous       bool
	connectionError string
}

func newLoginFixture(t *testing.T, mfa bool) *loginFixture {
	t.Helper()
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &loginFixture{private: private, password: "fixture-password-only", mfa: mfa}
	fixture.server = httptest.NewServer(http.HandlerFunc(fixture.serve))
	t.Cleanup(fixture.server.Close)
	return fixture
}

func (f *loginFixture) decrypt(encoded string) (string, error) {
	wrapped, ciphertext, ok := strings.Cut(encoded, ":")
	if !ok {
		return "", errors.New("password was not encrypted")
	}
	keyCipher, err := base64.StdEncoding.DecodeString(wrapped)
	if err != nil {
		return "", err
	}
	key := make([]byte, aes.BlockSize)
	// Decode the server's PKCS#1 v1.5 wire format; SA1019 is scoped in .golangci.yml.
	err = rsa.DecryptPKCS1v15SessionKey(rand.Reader, f.private, keyCipher, key)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	data, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil || len(data)%aes.BlockSize != 0 {
		return "", errors.New("invalid encrypted password")
	}
	for offset := 0; offset < len(data); offset += aes.BlockSize {
		block.Decrypt(data[offset:offset+aes.BlockSize], data[offset:offset+aes.BlockSize])
	}
	return string(bytes.TrimRight(data, "\x00")), nil
}

func (f *loginFixture) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/captcha/image/":
		_, _ = w.Write([]byte("fixture image"))
	case loginPath:
		if r.Method == http.MethodGet {
			if cookie, err := r.Cookie("jms_sessionid"); err == nil && cookie.Value == "session-fixture" && f.valid.Load() {
				http.Redirect(w, r, "/luna/", http.StatusFound)
				return
			}
			der, _ := x509.MarshalPKIXPublicKey(&f.private.PublicKey)
			public := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
			http.SetCookie(w, &http.Cookie{Name: "jms_public_key", Value: public, Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "jms_csrftoken", Value: "csrf-fixture", Path: "/"})
			if f.captcha {
				_, _ = fmt.Fprint(w, `<img class="captcha" src="/captcha/image/"><input name="captcha_0" value="fixture-key"><input name="captcha_1">`)
			}
			_, _ = fmt.Fprint(w, `<form><input name="csrfmiddlewaretoken" value="csrf-fixture"></form>`)
			return
		}
		f.logins.Add(1)
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(400)
			return
		}
		if f.captcha && (r.Form.Get("captcha_0") != "fixture-key" || r.Form.Get("captcha_1") != "answer") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		password, err := f.decrypt(r.Form.Get("password"))
		if err != nil || password != f.password || r.Form.Get("username") != "alice" || r.Form.Get("csrfmiddlewaretoken") != "csrf-fixture" || f.reject.Load() {
			w.WriteHeader(200)
			_, _ = fmt.Fprint(w, "rejected")
			return
		}
		if f.mfa {
			http.Redirect(w, r, mfaPath, http.StatusFound)
		} else {
			http.Redirect(w, r, "/core/auth/login/guard/", http.StatusFound)
		}
	case mfaPath:
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprint(w, `<select><option value="otp">OTP</option></select>`)
			return
		}
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(400)
			return
		}
		if r.Form.Get("code") != "123456" {
			w.WriteHeader(200)
			return
		}
		http.Redirect(w, r, "/core/auth/login/guard/", http.StatusFound)
	case "/core/auth/login/guard/":
		f.valid.Store(true)
		http.SetCookie(w, &http.Cookie{Name: "jms_sessionid", Value: "session-fixture", Path: "/", Expires: time.Now().Add(24 * time.Hour), HttpOnly: true})
		http.Redirect(w, r, "/luna/", http.StatusFound)
	case sessionPath:
		f.probes.Add(1)
		cookie, err := r.Cookie("jms_sessionid")
		if err != nil || cookie.Value != "session-fixture" || !f.valid.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	case "/api/v1/perms/users/self/assets/":
		assets := []model.Asset{{ID: "one", Name: "server", Address: "127.0.0.1"}}
		if f.ambiguous {
			assets = []model.Asset{{ID: "one", Name: "same", Address: "1"}, {ID: "two", Name: "same", Address: "2"}}
		}
		search := strings.ToLower(r.URL.Query().Get("search"))
		matches := assets[:0]
		for _, asset := range assets {
			if strings.Contains(strings.ToLower(asset.Name), search) || strings.Contains(strings.ToLower(asset.Address), search) {
				matches = append(matches, asset)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"count": len(matches), "results": matches})
	case "/api/v1/perms/users/self/assets/one/":
		_, _ = fmt.Fprint(w, `{"id":"one","name":"server","address":"127.0.0.1","permed_accounts":[{"id":"acct-1","alias":"ops","name":"ops","username":"ops-user","actions":[{"value":"connect"},{"value":"download"}]},{"id":"acct-2","alias":"deploy","name":"deploy","username":"deploy-user","actions":[{"value":"connect"}]}],"permed_protocols":[{"name":"ssh","setting":{}},{"name":"sftp","setting":{"sftp_home":"/srv"}}]}`)
	case connectionTokenPath:
		if f.connectionError != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, f.connectionError)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func authManager(t *testing.T, fixture *loginFixture) (*Manager, *memorySecrets) {
	t.Helper()
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secrets := &memorySecrets{values: make(map[string]string)}
	manager, err := newManager(cfg, secrets)
	if err != nil {
		t.Fatal(err)
	}
	return manager, secrets
}

func fixtureLogin(t *testing.T, m *Manager, f *loginFixture, remember bool) model.AuthStatus {
	t.Helper()
	status, err := m.Login(t.Context(), model.LoginRequest{Profile: "default", BaseURL: f.server.URL + "/", Username: "alice", Password: f.password, Remember: remember})
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func TestCorruptProfileIsQuarantined(t *testing.T) {
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Prepare(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.Dir, "auth-broken.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	manager, err := newManager(cfg, &memorySecrets{values: map[string]string{}})
	if err != nil {
		t.Fatalf("corrupt profile bricked auth manager: %v", err)
	}
	if len(manager.profiles) != 0 {
		t.Fatalf("corrupt profile was loaded: %+v", manager.profiles)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt profile remained active: %v", err)
	}
	if _, err := os.Stat(path + ".corrupt"); err != nil {
		t.Fatalf("corrupt profile was not quarantined: %v", err)
	}
}

func TestPasswordLoginAndServerSideExpiryRecovery(t *testing.T) {
	fixture := newLoginFixture(t, false)
	manager, _ := authManager(t, fixture)
	status := fixtureLogin(t, manager, fixture, true)
	if !status.WebAuthenticated || !status.Remembered {
		t.Fatalf("login not verified: %+v", status)
	}
	data, err := os.ReadFile(filepath.Join(manager.cfg.Dir, "auth-default.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(fixture.password)) {
		t.Fatal("password persisted outside keyring")
	}
	p, _ := manager.get("default")
	p.mu.Lock()
	p.verified = time.Time{}
	p.mu.Unlock()
	fixture.valid.Store(false)
	status, err = manager.Status(t.Context(), "default")
	if err != nil {
		t.Fatal(err)
	}
	if !status.WebAuthenticated || fixture.logins.Load() != 2 {
		t.Fatalf("future cookie expiry hid server invalidation: %+v logins=%d", status, fixture.logins.Load())
	}
}

func TestRememberLoginWhileAuthenticatedUsesCleanAttempt(t *testing.T) {
	fixture := newLoginFixture(t, false)
	manager, secrets := authManager(t, fixture)
	initial := fixtureLogin(t, manager, fixture, false)
	if !initial.WebAuthenticated || initial.Remembered {
		t.Fatalf("initial login state wrong: %+v", initial)
	}
	status, err := manager.Login(t.Context(), model.LoginRequest{Profile: "default", Password: fixture.password, Remember: true})
	if err != nil {
		t.Fatalf("remember login while authenticated failed: %v", err)
	}
	if !status.WebAuthenticated || !status.Remembered || fixture.logins.Load() != 2 {
		t.Fatalf("remember login did not verify a fresh session: %+v logins=%d", status, fixture.logins.Load())
	}
	if len(secrets.values) != 1 {
		t.Fatalf("remembered password was not stored in keyring: %d entries", len(secrets.values))
	}
	if err := manager.verifyLocked(t.Context(), mustProfile(t, manager)); err != nil {
		t.Fatalf("replaced cookies do not verify: %v", err)
	}
}

func TestFailedRememberLoginPreservesExistingSession(t *testing.T) {
	fixture := newLoginFixture(t, false)
	manager, secrets := authManager(t, fixture)
	fixtureLogin(t, manager, fixture, false)
	_, err := manager.Login(t.Context(), model.LoginRequest{Profile: "default", Password: "wrong-password", Remember: true})
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != "INVALID_CREDENTIALS" {
		t.Fatalf("wrong password error = %v, want INVALID_CREDENTIALS", err)
	}
	status, err := manager.Status(t.Context(), "default")
	if err != nil || !status.WebAuthenticated || status.Remembered {
		t.Fatalf("failed re-login destroyed existing session: %+v, %v", status, err)
	}
	if len(secrets.values) != 0 {
		t.Fatalf("failed login stored a password: %d entries", len(secrets.values))
	}
}

func mustProfile(t *testing.T, m *Manager) *profile {
	t.Helper()
	p, err := m.get("default")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSpawnFollowsLocalLoginAndLogout(t *testing.T) {
	fixture := newLoginFixture(t, false)
	owner, _ := authManager(t, fixture)
	reader := NewReader(owner.cfg)
	check := func(want bool) {
		t.Helper()
		status, err := reader.Status(t.Context(), "default")
		if err != nil || status.WebAuthenticated != want {
			t.Fatalf("spawn authentication = %v, want %v: %v", status.State, want, err)
		}
	}
	check(false)
	fixtureLogin(t, owner, fixture, true)
	check(true)
	if err := owner.Logout(t.Context(), "default"); err != nil {
		t.Fatal(err)
	}
	check(false)
	fixtureLogin(t, owner, fixture, false)
	check(true)
	if _, err := reader.Assets(t.Context(), "../default", ""); err == nil {
		t.Fatal("spawn accepted a profile path outside its state directory")
	}
}

func TestConcurrentRenewalPerformsOneLogin(t *testing.T) {
	fixture := newLoginFixture(t, false)
	manager, _ := authManager(t, fixture)
	fixtureLogin(t, manager, fixture, true)
	p, _ := manager.get("default")
	p.mu.Lock()
	p.verified = time.Time{}
	p.mu.Unlock()
	fixture.valid.Store(false)
	var workers sync.WaitGroup
	failures := make(chan error, 16)
	for range 16 {
		workers.Go(func() { p.mu.Lock(); err := manager.ensureWebLocked(t.Context(), p); p.mu.Unlock(); failures <- err })
	}
	workers.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	if fixture.logins.Load() != 2 {
		t.Fatalf("concurrent callers caused repeated logins: %d", fixture.logins.Load())
	}
}

func TestRejectedSavedPasswordStopsAutomaticLogin(t *testing.T) {
	fixture := newLoginFixture(t, false)
	manager, _ := authManager(t, fixture)
	fixtureLogin(t, manager, fixture, true)
	p, _ := manager.get("default")
	p.mu.Lock()
	p.verified = time.Time{}
	p.mu.Unlock()
	fixture.valid.Store(false)
	fixture.reject.Store(true)
	for range 4 {
		p.mu.Lock()
		err := manager.ensureWebLocked(t.Context(), p)
		p.mu.Unlock()
		if err == nil {
			t.Fatal("rejected credentials reported success")
		}
	}
	if fixture.logins.Load() != 2 {
		t.Fatalf("bad password kept retrying: %d", fixture.logins.Load())
	}
}

func TestRejectedSessionHidesCookieExpiryUntilInteractiveRenewal(t *testing.T) {
	fixture := newLoginFixture(t, false)
	manager, _ := authManager(t, fixture)
	initial := fixtureLogin(t, manager, fixture, true)
	if initial.ExpiresAt == nil {
		t.Fatal("verified login lost its expiry")
	}
	p, _ := manager.get("default")
	p.verified = time.Time{}
	fixture.valid.Store(false)
	fixture.reject.Store(true)
	for range 2 {
		status, err := manager.Status(t.Context(), "default")
		if err != nil || status.State != "auth_required" || status.ExpiresAt != nil || !strings.Contains(status.Message, "paused") {
			t.Fatalf("rejected session reports a usable cookie: %+v, %v", status, err)
		}
	}
	fixture.reject.Store(false)
	if _, err := manager.Login(t.Context(), model.LoginRequest{}); err == nil || fixture.logins.Load() != 2 {
		t.Fatal("retried rejected credentials without fresh input")
	}
	status, err := manager.Login(t.Context(), model.LoginRequest{Password: fixture.password})
	if err != nil || !status.WebAuthenticated || status.ExpiresAt == nil || fixture.logins.Load() != 3 {
		t.Fatalf("local renewal failed: %+v, %v", status, err)
	}
}

func TestCaptchaResumesOnceAndRemovesImage(t *testing.T) {
	for _, action := range []string{"answer", "reject", "logout"} {
		t.Run(action, func(t *testing.T) {
			fixture := newLoginFixture(t, true)
			fixture.captcha = true
			manager, _ := authManager(t, fixture)
			challenge := fixtureLogin(t, manager, fixture, false)
			status, err := manager.Status(t.Context(), "default")
			if err != nil || status.NeedsInput != "captcha" || status.CaptchaPath != challenge.CaptchaPath || fixture.logins.Load() != 0 {
				t.Fatalf("lost pending captcha: %+v, %v", status, err)
			}
			if _, err := os.Stat(status.CaptchaPath); err != nil {
				t.Fatal(err)
			}
			if action == "logout" {
				if err := manager.Logout(t.Context(), "default"); err != nil {
					t.Fatal(err)
				}
			} else {
				next, err := manager.Login(t.Context(), model.LoginRequest{Captcha: action})
				if action == "answer" && (err != nil || next.NeedsInput != "mfa" || next.CaptchaPath != "") {
					t.Fatalf("wrong next challenge: %+v, %v", next, err)
				}
				if action == "reject" && (err == nil || model.PublicError(err).Code != "INVALID_CREDENTIALS") {
					t.Fatalf("incorrect answer accepted: %v", err)
				}
			}
			if _, err := os.Stat(challenge.CaptchaPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("spent captcha still on disk: %v", err)
			}
		})
	}
}

func TestMFAContinuesPendingLogin(t *testing.T) {
	fixture := newLoginFixture(t, true)
	manager, _ := authManager(t, fixture)
	status := fixtureLogin(t, manager, fixture, true)
	if status.State != "needs_input" || status.NeedsInput != "mfa" {
		t.Fatalf("MFA challenge lost: %+v", status)
	}
	status, err := manager.Status(t.Context(), "default")
	if err != nil || status.NeedsInput != "mfa" || status.ExpiresAt != nil || fixture.logins.Load() != 1 {
		t.Fatalf("status changed pending MFA: %+v, %v", status, err)
	}
	status, err = manager.Login(t.Context(), model.LoginRequest{Profile: "default", MFAType: "otp", MFACode: "123456"})
	if err != nil {
		t.Fatal(err)
	}
	if !status.WebAuthenticated || fixture.logins.Load() != 1 {
		t.Fatalf("MFA restarted password authentication: %+v", status)
	}
}

func TestKeyringFailureDoesNotWritePassword(t *testing.T) {
	fixture := newLoginFixture(t, false)
	manager, secrets := authManager(t, fixture)
	secrets.failure = errors.New("credential store locked")
	_, err := manager.Login(t.Context(), model.LoginRequest{BaseURL: fixture.server.URL, Username: "alice", Password: fixture.password, Remember: true})
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != "KEYRING_UNAVAILABLE" {
		t.Fatalf("keyring failure was hidden: %v", err)
	}
	data, readErr := os.ReadFile(filepath.Join(manager.cfg.Dir, "auth-default.json"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if bytes.Contains(data, []byte(fixture.password)) {
		t.Fatal("plaintext password fallback")
	}
}

func TestResolveAccountByIDOrName(t *testing.T) {
	fixture := newLoginFixture(t, false)
	manager, _ := authManager(t, fixture)
	fixtureLogin(t, manager, fixture, false)
	for _, selector := range []string{"acct-1", "ops", "ops-user"} {
		target, err := manager.Resolve(t.Context(), model.OpenRequest{Profile: "default", Asset: "server", Account: selector})
		if err != nil {
			t.Fatalf("select account %q: %v", selector, err)
		}
		if target.Account.ID != "acct-1" || target.Asset.ID != "one" || target.SFTPRoot != "/srv" {
			t.Fatalf("resolve %q = %+v", selector, target)
		}
		if strings.Join(target.Protocols, ",") != "ssh,sftp" || strings.Join(target.Account.Actions, ",") != "connect,download" {
			t.Fatalf("resolve %q lost permission metadata: protocols=%v actions=%v", selector, target.Protocols, target.Account.Actions)
		}
	}
	_, err := manager.Resolve(t.Context(), model.OpenRequest{Profile: "default", Asset: "server"})
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != "AMBIGUOUS_ACCOUNT" {
		t.Fatalf("ambiguous account was guessed: %v", err)
	}
	if !strings.Contains(failure.Message, "choose an account by id or name") {
		t.Fatalf("ambiguous account message lost guidance: %q", failure.Message)
	}
}

func TestAmbiguousAssetTargetIsNotGuessed(t *testing.T) {
	fixture := newLoginFixture(t, false)
	fixture.ambiguous = true
	manager, _ := authManager(t, fixture)
	status := fixtureLogin(t, manager, fixture, false)
	if !status.WebAuthenticated || status.State != "authenticated" {
		t.Fatalf("login status is inconsistent: %+v", status)
	}
	_, err := manager.Resolve(t.Context(), model.OpenRequest{Profile: "default", Asset: "same"})
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != "AMBIGUOUS_TARGET" {
		t.Fatalf("ambiguous target was guessed: %v", err)
	}
}

func TestAssetsSearchFiltersNamesAndAddresses(t *testing.T) {
	fixture := newLoginFixture(t, false)
	manager, _ := authManager(t, fixture)
	fixtureLogin(t, manager, fixture, false)
	for _, test := range []struct {
		name   string
		search string
		count  int
	}{
		{name: "all", count: 1},
		{name: "name", search: "serv", count: 1},
		{name: "address", search: "127.0", count: 1},
		{name: "case insensitive", search: "SERVER", count: 1},
		{name: "no match", search: "missing", count: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			assets, err := manager.Assets(t.Context(), "default", test.search)
			if err != nil {
				t.Fatal(err)
			}
			if len(assets) != test.count {
				t.Fatalf("search %q returned unrelated assets: %+v", test.search, assets)
			}
		})
	}
}

func TestConnectionApprovalErrorIncludesServerDetail(t *testing.T) {
	fixture := newLoginFixture(t, false)
	fixture.connectionError = `{"detail":"Asset access requires ticket approval"}`
	manager, _ := authManager(t, fixture)
	fixtureLogin(t, manager, fixture, false)
	target, err := manager.Resolve(t.Context(), model.OpenRequest{Profile: "default", Asset: "server", Account: "acct-1"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = manager.Connection(t.Context(), target, "sftp", "sftp_client")
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != "APPROVAL_REQUIRED" {
		t.Fatalf("connection approval error = %v, want APPROVAL_REQUIRED", err)
	}
	if !strings.Contains(failure.Message, "ticket approval") {
		t.Fatalf("connection error lost server detail: %q", failure.Message)
	}
}

func TestNetworkFailureDoesNotTriggerPasswordAttempts(t *testing.T) {
	fixture := newLoginFixture(t, false)
	manager, _ := authManager(t, fixture)
	fixtureLogin(t, manager, fixture, true)
	p, _ := manager.get("default")
	p.mu.Lock()
	p.verified = time.Time{}
	p.mu.Unlock()
	fixture.server.Close()
	p.mu.Lock()
	err := manager.ensureWebLocked(context.Background(), p)
	p.mu.Unlock()
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != "NETWORK_ERROR" || fixture.logins.Load() != 1 {
		t.Fatalf("network outage became a password failure: %v", err)
	}
}
