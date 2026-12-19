package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
)

type Client struct {
	http *http.Client
}

func NewClient(cfg config.Config) *Client {
	dialer := &net.Dialer{}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", cfg.Socket)
	}}
	return &Client{http: &http.Client{Transport: transport}}
}

// Health is the daemon self-report served by /v1/health.
type Health struct {
	Version string `json:"version"`
	PID     int    `json:"pid"`
}

// Health probes the daemon and returns its version and process id.
func (c *Client) Health(ctx context.Context) (Health, error) {
	var health Health
	err := c.Call(ctx, http.MethodGet, "/v1/health", nil, &health)
	return health, err
}

// callTimeout leaves margin over the longest bounded wait a daemon call may
// perform, so a valid wait_ms is not cut short by the transport deadline.
const callTimeout = model.MaxWaitMS*time.Millisecond + 30*time.Second

func (c *Client) Call(ctx context.Context, method, path string, body, out any) error {
	callContext, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var input io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		input = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(callContext, method, "http://jumpover"+path, input)
	if err != nil {
		return fmt.Errorf("create local request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("contact local daemon (start with `jump daemon`): %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	decoder := json.NewDecoder(io.LimitReader(response.Body, 64<<20))
	if response.StatusCode >= 400 {
		return decodeErrorResponse(decoder, fmt.Sprintf("daemon returned HTTP %d without a structured error", response.StatusCode))
	}
	if out == nil {
		_, err := io.Copy(io.Discard, response.Body)
		return err
	}
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("decode daemon response: %w", err)
	}
	return nil
}

// decodeErrorResponse turns one daemon error envelope into a model error.
func decodeErrorResponse(decoder *json.Decoder, fallback string) error {
	var failure struct {
		Error *model.Error `json:"error"`
	}
	if err := decoder.Decode(&failure); err != nil || failure.Error == nil {
		return model.Errorf("DAEMON_PROTOCOL_ERROR", "%s", fallback)
	}
	return failure.Error
}

func (c *Client) Watch(ctx context.Context, sessionID string, after uint64, callback func(model.Event) error) error {
	path := "/v1/sessions/" + url.PathEscape(sessionID) + "/watch?after=" + strconv.FormatUint(after, 10)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://jumpover"+path, nil)
	if err != nil {
		return err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("watch session: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	decoder := json.NewDecoder(response.Body)
	if response.StatusCode >= 400 {
		return decodeErrorResponse(decoder, "invalid watch error response")
	}
	for {
		var event model.Event
		if err := decoder.Decode(&event); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err := callback(event); err != nil {
			return err
		}
	}
}
