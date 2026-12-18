package jms

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/OpenTritium/jump-over/internal/model"
)

const connectionTokenPath = "/api" + "/v1" + "/authentication/" + "connection-token/"

func signRequest(request *http.Request, id, secret string) {
	date := time.Now().UTC().Format(http.TimeFormat)
	request.Header.Set("Date", date)
	message := "(request-target): " + strings.ToLower(request.Method) + " " + request.URL.RequestURI() + "\ndate: " + date
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(message))
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	request.Header.Set("Authorization", fmt.Sprintf(`Signature keyId="%s",algorithm="hmac-sha256",headers="(request-target) date",signature="%s"`, id, signature))
}

func (m *Manager) apiLocked(ctx context.Context, p *profile, method, path string, body any) (*responseInfo, []byte, error) {
	signed := p.data.AccessKeyID != "" && p.data.AccessKeySecret != ""
	if !signed {
		if err := m.ensureWebLocked(ctx, p); err != nil {
			return nil, nil, err
		}
	}
	var encoded []byte
	var err error
	if body != nil {
		encoded, err = json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
	}
	response, data, err := m.request(ctx, p, method, path, bytes.NewReader(encoded), "application/json", signed)
	if err != nil {
		return response, nil, err
	}
	if response.StatusCode == http.StatusUnauthorized && !signed {
		p.verified = time.Time{}
		if err := m.ensureWebLocked(ctx, p); err != nil {
			return response, nil, err
		}
		response, data, err = m.request(ctx, p, method, path, bytes.NewReader(encoded), "application/json", false)
		if err != nil {
			return response, nil, err
		}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return response, nil, statusError(response, path)
	}
	return response, data, nil
}

func (m *Manager) Assets(ctx context.Context, name, search string) ([]model.Asset, error) {
	p, err := m.get(name)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	assets := make([]model.Asset, 0)
	for offset := 0; ; {
		query := url.Values{"limit": {"100"}, "offset": {fmt.Sprint(offset)}}
		if search != "" {
			query.Set("search", search)
		}
		_, body, err := m.apiLocked(ctx, p, http.MethodGet, "/api/v1/perms/users/self/assets/?"+query.Encode(), nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Count   int           `json:"count"`
			Results []model.Asset `json:"results"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, model.Errorf("PROTOCOL_ERROR", "invalid authorized asset list")
		}
		assets = append(assets, page.Results...)
		offset += len(page.Results)
		if len(page.Results) == 0 || offset >= page.Count {
			return assets, nil
		}
	}
}

type assetDetail struct {
	model.Asset
	Accounts []struct {
		ID       string `json:"id"`
		Alias    string `json:"alias"`
		Name     string `json:"name"`
		Username string `json:"username"`
		Actions  []struct {
			Value string `json:"value"`
		} `json:"actions"`
	} `json:"permed_accounts"`
	Protocols []struct {
		Name    string `json:"name"`
		Setting struct {
			Root string `json:"sftp_home"`
		} `json:"setting"`
	} `json:"permed_protocols"`
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func (m *Manager) Resolve(ctx context.Context, request model.OpenRequest) (model.Target, error) {
	if request.Asset == "" {
		return model.Target{}, model.Errorf("INVALID_ARGUMENT", "asset is required")
	}
	if request.Profile == "" {
		request.Profile = "default"
	}
	assetID := request.Asset
	if !uuidPattern.MatchString(assetID) {
		assets, err := m.Assets(ctx, request.Profile, request.Asset)
		if err != nil {
			return model.Target{}, err
		}
		var exact []model.Asset
		for _, asset := range assets {
			if asset.ID == request.Asset || strings.EqualFold(asset.Name, request.Asset) || asset.Address == request.Asset {
				exact = append(exact, asset)
			}
		}
		if len(exact) > 0 {
			assets = exact
		}
		if len(assets) == 0 {
			return model.Target{}, model.Errorf("NOT_FOUND", "no authorized asset matches %q", request.Asset)
		}
		if len(assets) != 1 {
			candidates := make([]string, 0, len(assets))
			for _, asset := range assets {
				candidates = append(candidates, asset.Name+" ("+asset.ID+")")
			}
			return model.Target{}, model.Errorf("AMBIGUOUS_TARGET", "choose an exact asset ID: %s", strings.Join(candidates, ", "))
		}
		assetID = assets[0].ID
	}
	p, err := m.get(request.Profile)
	if err != nil {
		return model.Target{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, body, err := m.apiLocked(ctx, p, http.MethodGet, "/api/v1/perms/users/self/assets/"+url.PathEscape(assetID)+"/", nil)
	if err != nil {
		return model.Target{}, err
	}
	var detail assetDetail
	if err := json.Unmarshal(body, &detail); err != nil {
		return model.Target{}, model.Errorf("PROTOCOL_ERROR", "invalid asset permissions")
	}
	var accounts []model.Account
	for _, account := range detail.Accounts {
		if request.Account != "" && request.Account != account.ID && request.Account != account.Alias && request.Account != account.Name && request.Account != account.Username {
			continue
		}
		resolved := model.Account{ID: account.ID, Name: account.Name, Username: account.Username}
		allowed := false
		for _, action := range account.Actions {
			resolved.Actions = append(resolved.Actions, action.Value)
			if action.Value == "connect" {
				allowed = true
			}
		}
		if allowed {
			accounts = append(accounts, resolved)
		}
	}
	if len(accounts) == 0 {
		return model.Target{}, model.Errorf("PERMISSION_DENIED", "no authorized account matches %q on %s", request.Account, detail.Name)
	}
	if len(accounts) > 1 {
		candidates := make([]string, 0, len(accounts))
		for _, account := range accounts {
			candidates = append(candidates, account.Name+" / "+account.Username+" ("+account.ID+")")
		}
		return model.Target{}, model.Errorf("AMBIGUOUS_ACCOUNT", "choose an account: %s", strings.Join(candidates, ", "))
	}
	target := model.Target{Profile: request.Profile, Asset: detail.Asset, Account: accounts[0]}
	for _, protocol := range detail.Protocols {
		if protocol.Name == "sftp" || protocol.Name == "ssh" {
			if protocol.Setting.Root != "" {
				target.SFTPRoot = protocol.Setting.Root
			}
		}
	}
	return target, nil
}

func (m *Manager) Connection(ctx context.Context, target model.Target, protocol, method string) (model.Connection, error) {
	p, err := m.get(target.Profile)
	if err != nil {
		return model.Connection{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	web := method == "web_cli" || method == "web_sftp"
	if web {
		if err := m.ensureWebLocked(ctx, p); err != nil {
			return model.Connection{}, err
		}
	}
	request := map[string]any{"asset": target.Asset.ID, "account": target.Account.ID, "protocol": protocol, "connect_method": method, "connect_options": map[string]bool{"reusable": false}}
	_, body, err := m.apiLocked(ctx, p, http.MethodPost, connectionTokenPath, request)
	if err != nil {
		return model.Connection{}, err
	}
	var token struct {
		ID    string `json:"id"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(body, &token); err != nil || token.ID == "" {
		return model.Connection{}, model.Errorf("PROTOCOL_ERROR", "server did not return a connection token")
	}
	connection := model.Connection{BaseURL: p.data.BaseURL, TokenID: token.ID, TokenValue: token.Value, Profile: p.data.Name, Target: target, Method: method}
	if web {
		for _, cookie := range p.client.Jar.Cookies(p.base) {
			copy := *cookie
			connection.Cookies = append(connection.Cookies, &copy)
		}
		return connection, nil
	}
	_, body, err = m.apiLocked(ctx, p, http.MethodGet, connectionTokenPath+url.PathEscape(token.ID)+"/client-url/", nil)
	if err != nil {
		_ = m.expireLocked(ctx, p, token.ID)
		return model.Connection{}, err
	}
	var result struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		_ = m.expireLocked(ctx, p, token.ID)
		return model.Connection{}, model.Errorf("PROTOCOL_ERROR", "invalid native client URL response")
	}
	client, err := decodeClientURL(result.URL)
	if err != nil {
		_ = m.expireLocked(ctx, p, token.ID)
		return model.Connection{}, err
	}
	if client.Token.ID != "" {
		connection.TokenID = client.Token.ID
	}
	if client.Token.Value != "" {
		connection.TokenValue = client.Token.Value
	} else if connection.TokenValue == "" {
		connection.TokenValue = client.Value
	}
	connection.Host = client.Endpoint.Host
	connection.Port = client.Endpoint.Port
	connection.Username = "JMS-" + connection.TokenID
	connection.Password = connection.TokenValue
	if connection.Host == "" || connection.Port < 1 || connection.TokenValue == "" {
		_ = m.expireLocked(ctx, p, token.ID)
		return model.Connection{}, model.Errorf("PROTOCOL_ERROR", "native endpoint or credentials are incomplete")
	}
	return connection, nil
}

func (m *Manager) expireLocked(ctx context.Context, p *profile, id string) error {
	response, _, err := m.apiLocked(ctx, p, http.MethodPatch, connectionTokenPath+url.PathEscape(id)+"/expire/", map[string]any{})
	if response != nil && response.StatusCode == http.StatusNotFound {
		return nil
	}
	return err
}

func (m *Manager) Expire(ctx context.Context, connection model.Connection) error {
	if connection.TokenID == "" {
		return nil
	}
	p, err := m.get(connection.Profile)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return m.expireLocked(ctx, p, connection.TokenID)
}
