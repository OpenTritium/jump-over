package remote

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/OpenTritium/jump-over/internal/model"
)

// webClient performs cookie-authenticated HTTP against the KoKo connector.
type webClient struct {
	base    string
	sid     string
	cookies []*http.Cookie
	client  *http.Client
}

// newWebClient wires the connector URL and request identity header. The base
// URL was already validated while building the websocket endpoint.
func newWebClient(conn model.Connection, baseURL, sid string) *webClient {
	return &webClient{
		base:    strings.TrimSuffix(baseURL, "/"),
		sid:     sid,
		cookies: conn.Cookies,
		client:  &http.Client{Timeout: elfinderRequestLimit},
	}
}

// cookieHeader serializes session cookies for HTTP and websocket handshakes.
func cookieHeader(cookies []*http.Cookie) string {
	var builder strings.Builder
	for _, cookie := range cookies {
		if cookie == nil || cookie.Value == "" {
			continue
		}
		if builder.Len() > 0 {
			builder.WriteString("; ")
		}
		builder.WriteString(cookie.Name)
		builder.WriteString("=")
		builder.WriteString(cookie.Value)
	}
	return builder.String()
}

// kokoWebSocketURL joins the HTTP base URL with a KoKo endpoint path and query.
func kokoWebSocketURL(baseURL, endpoint string) (string, error) {
	parsed, err := url.Parse(strings.TrimSuffix(baseURL, "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", model.Errorf("INVALID_ARGUMENT", "gateway returned an invalid base URL")
	}
	ref, err := url.Parse(endpoint)
	if err != nil || ref.IsAbs() || ref.Host != "" || !strings.HasPrefix(ref.Path, "/") {
		return "", model.Errorf("INVALID_ARGUMENT", "KoKo endpoint must be an absolute path")
	}
	scheme := "ws"
	if parsed.Scheme == "https" {
		scheme = "wss"
	}
	parsed.Scheme = scheme
	parsed.Path = strings.TrimSuffix(parsed.Path, "/") + ref.Path
	parsed.RawQuery = ref.RawQuery
	parsed.Fragment = ""
	return parsed.String(), nil
}

// connectorURL renders the asset-specific connector endpoint.
func (c *webClient) connectorURL(assetID string) string {
	return fmt.Sprintf("%s/koko/elfinder/connector/%s/", c.base, assetID)
}

// command issues one elFinder GET command and decodes its reply.
func (c *webClient) command(ctx context.Context, assetID, command string, params url.Values) (*elfinderResponse, error) {
	full := url.Values{}
	for key, values := range params {
		for _, value := range values {
			full.Add(key, value)
		}
	}
	full.Set("sid", c.sid)
	full.Set("cmd", command)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.connectorURL(assetID), nil)
	if err != nil {
		return nil, fmt.Errorf("build elFinder request: %w", err)
	}
	request.URL.RawQuery = full.Encode()
	c.decorate(request)
	return c.do(ctx, request)
}

// post issues one multipart POST (upload) and decodes its reply.
func (c *webClient) post(ctx context.Context, target, contentType string, body io.Reader) (*elfinderResponse, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, body)
	if err != nil {
		return nil, fmt.Errorf("build elFinder upload: %w", err)
	}
	request.Header.Set("Content-Type", contentType)
	c.decorate(request)
	return c.do(ctx, request)
}

// decorate adds the shared web session headers to one request.
func (c *webClient) decorate(request *http.Request) {
	if cookies := cookieHeader(c.cookies); cookies != "" {
		request.Header.Set("Cookie", cookies)
	}
	if c.sid != "" {
		request.Header.Set("JMS-KoKo-Request-ID", c.sid)
	}
	request.Header.Set("Accept", "application/json")
}

// do executes the request and decodes the elFinder response.
func (c *webClient) do(ctx context.Context, request *http.Request) (*elfinderResponse, error) {
	response, err := c.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("KoKo elFinder request failed: %w", err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("read elFinder response: %w", err)
	}
	if response.StatusCode >= 400 {
		trimmed := strings.TrimSpace(string(payload))
		if len(trimmed) > 400 {
			trimmed = trimmed[:400]
		}
		return nil, model.Errorf("NATIVE_UNAVAILABLE", "KoKo elFinder command failed with HTTP %d: %s", response.StatusCode, trimmed)
	}
	decoded, err := decodeResponse(payload)
	if err != nil {
		snippet := strings.Join(strings.Fields(string(payload)), " ")
		if len(snippet) > 240 {
			snippet = snippet[:240]
		}
		return nil, model.Errorf("NATIVE_UNAVAILABLE", "KoKo elFinder response could not be decoded (%v; HTTP %d, Content-Type %q): %s", err, response.StatusCode, response.Header.Get("Content-Type"), snippet)
	}
	return decoded, nil
}

// stream opens a raw download response body for incremental reading. The
// request context drives cancellation; closing the reader releases the body.
func (c *webClient) stream(ctx context.Context, target string, params url.Values) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("build elFinder download: %w", err)
	}
	request.URL.RawQuery = params.Encode()
	c.decorate(request)
	response, err := c.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("KoKo elFinder download failed: %w", err)
	}
	if response.StatusCode >= 400 {
		payload, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		response.Body.Close()
		trimmed := strings.TrimSpace(string(payload))
		return nil, model.Errorf("NATIVE_UNAVAILABLE", "KoKo elFinder download failed with HTTP %d: %s", response.StatusCode, trimmed)
	}
	return response.Body, nil
}
