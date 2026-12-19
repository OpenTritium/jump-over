package jms

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"

	"golang.org/x/net/html"

	"github.com/OpenTritium/jump-over/internal/model"
)

func formValues(body []byte) (map[string]string, []string, string) {
	values := make(map[string]string)
	var methods []string
	var image string
	root, err := html.Parse(strings.NewReader(string(body)))
	if err != nil {
		return values, nil, ""
	}
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode {
			attrs := make(map[string]string, len(node.Attr))
			for _, attr := range node.Attr {
				attrs[attr.Key] = attr.Val
			}
			switch node.Data {
			case "input":
				if attrs["name"] != "" {
					values[attrs["name"]] = attrs["value"]
				}
			case "option":
				if attrs["value"] != "" {
					methods = append(methods, attrs["value"])
				}
			case "img":
				if strings.Contains(attrs["class"], "captcha") || strings.Contains(attrs["src"], "captcha") {
					image = attrs["src"]
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return values, methods, image
}

func (pending *loginChallenge) clearCaptcha() {
	if pending.captchaPath != "" {
		_ = os.Remove(pending.captchaPath)
		pending.captchaPath = ""
	}
}

func (pending *loginChallenge) discard() {
	if pending == nil {
		return
	}
	pending.clearCaptcha()
	if pending.attempt != nil {
		pending.attempt.client.CloseIdleConnections()
		pending.attempt = nil
	}
}

func (m *Manager) newLoginChallenge(p *profile, password string, remember bool) (*loginChallenge, error) {
	// Run every login attempt on a clean cookie jar. Reusing a valid session
	// cookie makes JumpServer redirect GET /core/auth/login/ with 302, and a
	// failed re-authentication must not discard the existing session.
	attempt, err := m.makeProfile(profileData{
		Name:     p.data.Name,
		BaseURL:  p.data.BaseURL,
		Username: p.data.Username,
		OrgID:    p.data.OrgID,
	})
	if err != nil {
		return nil, err
	}
	return &loginChallenge{password: password, remember: remember, attempt: attempt}, nil
}

func (m *Manager) loginLocked(ctx context.Context, p *profile, request model.LoginRequest) (model.AuthStatus, error) {
	pending := p.pending
	if pending == nil {
		return model.AuthStatus{}, model.Errorf("INTERNAL_ERROR", "login challenge is missing")
	}
	attempt := pending.attempt
	if attempt == nil {
		attempt = p
	}
	if pending.form == nil {
		response, body, err := m.request(ctx, attempt, http.MethodGet, loginPath, nil, "")
		if err != nil {
			return model.AuthStatus{}, err
		}
		if response.StatusCode != http.StatusOK {
			return model.AuthStatus{}, statusError(response, loginPath)
		}
		var image string
		pending.form, _, image = formValues(body)
		if image != "" {
			for name, value := range pending.form {
				if strings.HasPrefix(name, "captcha_") && value != "" {
					pending.captchaField = name
					pending.captchaKey = value
					break
				}
			}
			if pending.captchaField != "" {
				imageURL, err := attempt.base.Parse(image)
				if err != nil || imageURL.Host != attempt.base.Host || imageURL.Scheme != attempt.base.Scheme {
					return model.AuthStatus{}, model.Errorf("LOGIN_PROTOCOL_ERROR", "captcha image must belong to the login server")
				}
				response, imageBody, err := m.request(ctx, attempt, http.MethodGet, imageURL.RequestURI(), nil, "")
				if err != nil {
					return model.AuthStatus{}, err
				}
				if response.StatusCode != http.StatusOK {
					return model.AuthStatus{}, statusError(response, imageURL.Path)
				}
				file, err := os.CreateTemp(m.cfg.Dir, "captcha-*.png")
				if err != nil {
					return model.AuthStatus{}, err
				}
				if _, err := file.Write(imageBody); err != nil {
					_ = file.Close()
					_ = os.Remove(file.Name())
					return model.AuthStatus{}, err
				}
				if err := file.Close(); err != nil {
					_ = os.Remove(file.Name())
					return model.AuthStatus{}, err
				}
				pending.captchaPath = file.Name()
			}
		}
	}
	if pending.captchaPath != "" && request.Captcha == "" {
		pending.stage = "captcha"
		status := m.baseStatus(p)
		status.Message = "Enter the answer for the captcha image in the local login command."
		return status, nil
	}
	var location string
	if pending.stage == "mfa" {
		if request.MFACode == "" {
			return m.baseStatus(p), nil
		}
		method := request.MFAType
		if method == "" && len(pending.mfaTypes) > 0 {
			method = pending.mfaTypes[0]
		}
		if method == "passkey" || method == "face" {
			return model.AuthStatus{}, model.Errorf("MFA_REQUIRED", "this MFA method requires the server's interactive browser flow")
		}
		form := url.Values{"csrfmiddlewaretoken": {csrfToken(attempt, pending)}, "mfa_type": {method}, "code": {request.MFACode}}
		response, _, err := m.request(ctx, attempt, http.MethodPost, mfaPath, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded")
		if err != nil {
			return model.AuthStatus{}, err
		}
		if response.StatusCode != http.StatusFound {
			return model.AuthStatus{}, model.Errorf("MFA_REJECTED", "MFA verification was rejected; retry local login")
		}
		location = response.Header.Get("Location")
		pending.stage = ""
	} else {
		pending.clearCaptcha()
		var publicKey string
		for _, cookie := range attempt.client.Jar.Cookies(attempt.base) {
			if cookie.Name == "jms_public_key" {
				publicKey = cookie.Value
			}
		}
		if publicKey == "" {
			return model.AuthStatus{}, model.Errorf("LOGIN_PROTOCOL_ERROR", "login page did not supply its public key cookie")
		}
		password, err := encryptPassword(pending.password, publicKey)
		if err != nil {
			return model.AuthStatus{}, err
		}
		form := url.Values{"csrfmiddlewaretoken": {csrfToken(attempt, pending)}, "username": {attempt.data.Username}, "password": {password}, "auto_login": {"on"}}
		if pending.captchaField != "" {
			form.Set(pending.captchaField, pending.captchaKey)
			answerField := strings.TrimSuffix(pending.captchaField, "_0") + "_1"
			form.Set(answerField, request.Captcha)
		}
		response, _, err := m.request(ctx, attempt, http.MethodPost, loginPath, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded")
		if err != nil {
			return model.AuthStatus{}, err
		}
		if response.StatusCode == http.StatusOK || response.StatusCode == http.StatusUnauthorized {
			return model.AuthStatus{}, model.Errorf("INVALID_CREDENTIALS", "login was rejected; check the account password or captcha. Automatic re-login is paused until local login succeeds")
		}
		if response.StatusCode != http.StatusFound {
			return model.AuthStatus{}, statusError(response, loginPath)
		}
		location = response.Header.Get("Location")
		pending.stage = ""
	}
	for range 8 {
		if location == "" {
			break
		}
		target, err := attempt.base.Parse(location)
		if err != nil || target.Host != attempt.base.Host || target.Scheme != attempt.base.Scheme {
			return model.AuthStatus{}, model.Errorf("LOGIN_PROTOCOL_ERROR", "login redirected outside the configured server")
		}
		if strings.HasPrefix(target.Path, mfaPath) {
			response, body, err := m.request(ctx, attempt, http.MethodGet, target.RequestURI(), nil, "")
			if err != nil {
				return model.AuthStatus{}, err
			}
			if response.StatusCode != http.StatusOK {
				return model.AuthStatus{}, statusError(response, mfaPath)
			}
			_, pending.mfaTypes, _ = formValues(body)
			if len(pending.mfaTypes) == 0 {
				return model.AuthStatus{}, model.Errorf("LOGIN_PROTOCOL_ERROR", "MFA page did not provide a supported method")
			}
			pending.stage = "mfa"
			method := request.MFAType
			if method == "" {
				method = pending.mfaTypes[0]
			}
			if method == "sms" || method == "email" {
				encoded, _ := json.Marshal(map[string]string{"type": method})
				response, _, err := m.request(ctx, attempt, http.MethodPost, "/api/v1/authentication/mfa/send-code/", strings.NewReader(string(encoded)), "application/json")
				if err != nil {
					return model.AuthStatus{}, err
				}
				if response.StatusCode < 200 || response.StatusCode >= 300 {
					return model.AuthStatus{}, statusError(response, "/api/v1/authentication/mfa/send-code/")
				}
			}
			status := m.baseStatus(p)
			status.Message = "Complete MFA in the local login command."
			return status, nil
		}
		if target.Path == loginPath {
			return model.AuthStatus{}, model.Errorf("INVALID_CREDENTIALS", "login guard rejected authentication")
		}
		if !strings.Contains(target.Path, "/auth/login/guard/") {
			break
		}
		response, _, err := m.request(ctx, attempt, http.MethodGet, target.RequestURI(), nil, "")
		if err != nil {
			return model.AuthStatus{}, err
		}
		if response.StatusCode == http.StatusOK {
			break
		}
		if response.StatusCode != http.StatusFound {
			return model.AuthStatus{}, statusError(response, target.Path)
		}
		location = response.Header.Get("Location")
	}
	if err := m.verifySessionLocked(ctx, attempt); err != nil {
		return model.AuthStatus{}, err
	}
	if err := p.replaceCookies(attempt.data.Cookies); err != nil {
		return model.AuthStatus{}, err
	}
	p.verified = attempt.verified
	p.pending = nil
	p.data.Blocked = false
	if pending.remember {
		if err := m.secrets.Set(keyringService, credentialName(p), pending.password); err != nil {
			_ = m.save(p)
			attempt.client.CloseIdleConnections()
			return model.AuthStatus{}, model.Errorf("KEYRING_UNAVAILABLE", "login succeeded but password could not be saved in the system credential store. Unlock it or log in without --remember")
		}
		p.data.Remembered = true
	}
	attempt.client.CloseIdleConnections()
	if err := m.save(p); err != nil {
		return model.AuthStatus{}, err
	}
	status := m.authenticatedStatus(p)
	status.Message = "Login verified. Local JumpOver processes can use this profile."
	return status, nil
}

func csrfToken(p *profile, pending *loginChallenge) string {
	for _, cookie := range p.client.Jar.Cookies(p.base) {
		if cookie.Name == "jms_csrftoken" {
			return cookie.Value
		}
	}
	if pending != nil {
		return pending.form["csrfmiddlewaretoken"]
	}
	return ""
}
