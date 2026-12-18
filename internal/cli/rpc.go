package cli

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/OpenTritium/jump-over/internal/model"
)

// The CLI talks to the daemon exclusively through the shared rpc.Client
// (parent-owned): no socket handling, no HTTP logic, no daemon logic here.

// ---------------- typed wrappers over the shared HTTP contract ----------------

func (c *cmdEnv) Login(ctx context.Context, req model.LoginRequest) (model.AuthStatus, error) {
	var st model.AuthStatus
	err := c.client.Call(ctx, "POST", "/v1/auth/login", req, &st)
	return st, err
}

func (c *cmdEnv) AuthStatus(ctx context.Context, profile string) (model.AuthStatus, error) {
	var st model.AuthStatus
	err := c.client.Call(ctx, "GET", "/v1/auth/"+url.PathEscape(profile), nil, &st)
	return st, err
}

func (c *cmdEnv) Logout(ctx context.Context, profile string) error {
	return c.client.Call(ctx, "DELETE", "/v1/auth/"+url.PathEscape(profile), nil, nil)
}

func (c *cmdEnv) ImportAuth(ctx context.Context, profile, path string) (model.AuthStatus, error) {
	var st model.AuthStatus
	body := map[string]string{"profile": profile, "path": path}
	err := c.client.Call(ctx, "POST", "/v1/auth/import", body, &st)
	return st, err
}

func (c *cmdEnv) Assets(ctx context.Context, profile, search string) ([]model.Asset, error) {
	var assets []model.Asset
	path := "/v1/assets?profile=" + url.QueryEscape(profile) + "&search=" + url.QueryEscape(search)
	err := c.client.Call(ctx, "GET", path, nil, &assets)
	return assets, err
}

func (c *cmdEnv) Sessions(ctx context.Context) ([]model.Session, error) {
	var sessions []model.Session
	err := c.client.Call(ctx, "GET", "/v1/sessions", nil, &sessions)
	return sessions, err
}

func (c *cmdEnv) OpenSession(ctx context.Context, req model.OpenRequest) (model.Session, error) {
	var sess model.Session
	err := c.client.Call(ctx, "POST", "/v1/sessions", req, &sess)
	return sess, err
}

func (c *cmdEnv) Session(ctx context.Context, id string) (model.Session, error) {
	var sess model.Session
	err := c.client.Call(ctx, "GET", "/v1/sessions/"+url.PathEscape(id), nil, &sess)
	return sess, err
}

func (c *cmdEnv) Close(ctx context.Context, id string) (model.Session, error) {
	var sess model.Session
	err := c.client.Call(ctx, "DELETE", "/v1/sessions/"+url.PathEscape(id), nil, &sess)
	return sess, err
}

func (c *cmdEnv) Run(ctx context.Context, id string, req model.RunRequest) (*model.Operation, error) {
	var op model.Operation
	err := c.client.Call(ctx, "POST", "/v1/sessions/"+url.PathEscape(id)+"/run", req, &op)
	return &op, err
}

func (c *cmdEnv) Input(ctx context.Context, id string, req model.InputRequest) (model.Session, error) {
	var sess model.Session
	err := c.client.Call(ctx, "POST", "/v1/sessions/"+url.PathEscape(id)+"/input", req, &sess)
	return sess, err
}

func (c *cmdEnv) Resize(ctx context.Context, id string, req model.ResizeRequest) (model.Session, error) {
	var sess model.Session
	err := c.client.Call(ctx, "POST", "/v1/sessions/"+url.PathEscape(id)+"/resize", req, &sess)
	return sess, err
}

func (c *cmdEnv) Interrupt(ctx context.Context, id string) (model.Session, error) {
	var sess model.Session
	err := c.client.Call(ctx, "POST", "/v1/sessions/"+url.PathEscape(id)+"/interrupt", nil, &sess)
	return sess, err
}

func (c *cmdEnv) Cancel(ctx context.Context, id, opID string) (*model.Operation, error) {
	var op model.Operation
	err := c.client.Call(ctx, "POST", "/v1/sessions/"+url.PathEscape(id)+"/operations/"+url.PathEscape(opID)+"/cancel", nil, &op)
	return &op, err
}

// WaitOperation reads one operation with an optional bounded server-side wait.
func (c *cmdEnv) WaitOperation(ctx context.Context, id, opID string, wait time.Duration) (*model.Operation, error) {
	path := "/v1/sessions/" + url.PathEscape(id) + "/operations/" + url.PathEscape(opID)
	if wait > 0 {
		path += "?wait_ms=" + strconv.FormatInt(wait.Milliseconds(), 10)
	}
	var op model.Operation
	err := c.client.Call(ctx, "GET", path, nil, &op)
	return &op, err
}

func (c *cmdEnv) Events(ctx context.Context, id string, after uint64, limit int) (model.EventPage, error) {
	path := fmt.Sprintf("/v1/sessions/%s/events?after=%d&limit=%d", url.PathEscape(id), after, limit)
	var page model.EventPage
	err := c.client.Call(ctx, "GET", path, nil, &page)
	return page, err
}

func (c *cmdEnv) Files(ctx context.Context, id string, req model.FileRequest) (model.FileResult, error) {
	var res model.FileResult
	err := c.client.Call(ctx, "POST", "/v1/sessions/"+url.PathEscape(id)+"/files", req, &res)
	return res, err
}

// Watch streams NDJSON model.Event records; callback errors (including
// errWatchDone) and context cancellation stop the stream promptly.
func (c *cmdEnv) Watch(ctx context.Context, id string, after uint64, fn func(model.Event) error) error {
	return c.client.Watch(ctx, id, after, fn)
}
