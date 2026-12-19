package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
)

type Client struct {
	cfg  config.Config
	http *http.Client
}

func NewClient(cfg config.Config) *Client {
	dialer := &net.Dialer{}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", cfg.Socket)
	}}
	return &Client{cfg: cfg, http: &http.Client{Transport: transport}}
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

func (c *Client) Call(ctx context.Context, method, path string, body, out any) error {
	callContext, cancel := context.WithTimeout(ctx, 2*time.Minute)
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
		return fmt.Errorf("contact local daemon: %w", err)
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

func (c *Client) Ensure(ctx context.Context) error {
	probe, cancel := context.WithTimeout(ctx, time.Second)
	health, err := c.Health(probe)
	cancel()
	if err == nil {
		if health.Version != model.Version {
			return model.Errorf("DAEMON_VERSION_MISMATCH", "running daemon is %s, client is %s; restart the daemon explicitly", health.Version, model.Version)
		}
		return nil
	}
	if err := c.cfg.Prepare(); err != nil {
		return err
	}
	if c.startSocketUnit(ctx) {
		if health, err := c.Health(ctx); err == nil && health.Version == model.Version {
			return nil
		}
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find current executable: %w", err)
	}
	logFile, err := os.OpenFile(filepath.Join(c.cfg.Dir, "daemon.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open daemon log: %w", err)
	}
	defer func() { _ = logFile.Close() }()
	readyReader, readyWriter, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create daemon readiness channel: %w", err)
	}
	defer func() { _ = readyReader.Close() }()
	command := exec.CommandContext(context.WithoutCancel(ctx), executable, "--state-dir", c.cfg.Dir, "daemon")
	// Pin both directories so the spawned daemon serves exactly the socket
	// this client resolved, regardless of the ambient environment.
	command.Env = append(os.Environ(), "JUMPOVER_READY_FD=3", "JUMPOVER_STATE_DIR="+c.cfg.Dir, "JUMPOVER_RUNTIME_DIR="+c.cfg.RuntimeDir)
	command.ExtraFiles = []*os.File{readyWriter}
	command.Stdout = logFile
	command.Stderr = logFile
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		_ = readyWriter.Close()
		return fmt.Errorf("start local daemon: %w", err)
	}
	_ = readyWriter.Close()
	go func() { _ = command.Wait() }()
	ready := make(chan error, 1)
	go func() {
		line, err := bufio.NewReader(readyReader).ReadString('\n')
		if err == nil && line != "ready\n" {
			err = errors.New("daemon returned an invalid readiness message")
		}
		ready <- err
	}()
	startupContext, startupCancel := context.WithTimeout(ctx, 20*time.Second)
	defer startupCancel()
	select {
	case <-startupContext.Done():
		return fmt.Errorf("daemon startup: %w", startupContext.Err())
	case err := <-ready:
		if err != nil {
			return fmt.Errorf("daemon startup failed; inspect %s: %w", filepath.Join(c.cfg.Dir, "daemon.log"), err)
		}
	}
	_, err = c.Health(ctx)
	return err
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

// startSocketUnit asks the user service manager to start the socket unit and
// reports whether the manager accepted the request at all.
func (c *Client) startSocketUnit(ctx context.Context) bool {
	startContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	start := exec.CommandContext(startContext, "systemctl", "--user", "start", "jumpover-daemon.socket")
	return start.Run() == nil
}

// EventPages visits retained history up to the current end of the log or
// until visit returns false. It never waits for new output.
func (c *Client) EventPages(ctx context.Context, sessionID string, visit func(model.EventPage) bool) error {
	const limit = 256
	var after uint64
	for {
		var page model.EventPage
		path := fmt.Sprintf("/v1/sessions/%s/events?after=%d&limit=%d", url.PathEscape(sessionID), after, limit)
		if err := c.Call(ctx, http.MethodGet, path, nil, &page); err != nil {
			return err
		}
		if !visit(page) || len(page.Events) < limit || page.NextCursor <= after {
			return nil
		}
		after = page.NextCursor
	}
}

func (c *Client) LatestOperationID(ctx context.Context, sessionID string) (string, error) {
	var latest string
	err := c.EventPages(ctx, sessionID, func(page model.EventPage) bool {
		if id := page.LatestOperationID(); id != "" {
			latest = id
		}
		return true
	})
	if err != nil {
		return "", err
	}
	if latest == "" {
		return "", fmt.Errorf("no operations recorded for session %s yet", sessionID)
	}
	return latest, nil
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
