package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/OpenTritium/jump-over/internal/engine"
	"github.com/OpenTritium/jump-over/internal/model"
	"github.com/OpenTritium/jump-over/internal/rpc"
)

type server struct {
	engine  *engine.Engine
	gateway model.Gateway
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	route(mux, "GET /v1/health", func(*http.Request) (any, error) {
		return rpc.Health{Version: model.Version, PID: os.Getpid()}, nil
	})
	routeJSON(mux, "POST /v1/auth/login", func(r *http.Request, request model.LoginRequest) (any, error) {
		return s.gateway.Login(r.Context(), request)
	})
	route(mux, "GET /v1/auth/{profile}", func(r *http.Request) (any, error) {
		return s.gateway.Status(r.Context(), r.PathValue("profile"))
	})
	route(mux, "DELETE /v1/auth/{profile}", func(r *http.Request) (any, error) {
		err := s.gateway.Logout(r.Context(), r.PathValue("profile"))
		return map[string]bool{"logged_out": err == nil}, err
	})
	route(mux, "GET /v1/assets", func(r *http.Request) (any, error) {
		return s.gateway.Assets(r.Context(), r.URL.Query().Get("profile"), r.URL.Query().Get("search"))
	})
	route(mux, "GET /v1/sessions", func(*http.Request) (any, error) {
		return s.engine.Sessions()
	})
	routeJSON(mux, "POST /v1/sessions", func(r *http.Request, request model.OpenRequest) (any, error) {
		return s.engine.Open(r.Context(), request)
	})
	route(mux, "GET /v1/sessions/{id}", func(r *http.Request) (any, error) {
		return s.engine.Session(r.PathValue("id"))
	})
	route(mux, "DELETE /v1/sessions/{id}", func(r *http.Request) (any, error) {
		return s.engine.CloseSession(r.PathValue("id"))
	})
	routeJSON(mux, "POST /v1/sessions/{id}/run", func(r *http.Request, request model.RunRequest) (any, error) {
		return s.engine.Run(r.Context(), r.PathValue("id"), request)
	})
	routeJSON(mux, "POST /v1/sessions/{id}/input", func(r *http.Request, request model.InputRequest) (any, error) {
		return s.engine.Input(r.PathValue("id"), request)
	})
	routeJSON(mux, "POST /v1/sessions/{id}/resize", func(r *http.Request, request model.ResizeRequest) (any, error) {
		return s.engine.Resize(r.PathValue("id"), request)
	})
	route(mux, "POST /v1/sessions/{id}/interrupt", func(r *http.Request) (any, error) {
		return s.engine.Interrupt(r.PathValue("id"))
	})
	route(mux, "GET /v1/sessions/{id}/operations/{operation}", func(r *http.Request) (any, error) {
		wait, err := milliseconds(r, "wait_ms")
		if err != nil {
			return nil, err
		}
		return s.engine.Wait(r.Context(), r.PathValue("id"), r.PathValue("operation"), wait)
	})
	route(mux, "POST /v1/sessions/{id}/operations/{operation}/cancel", func(r *http.Request) (any, error) {
		return s.engine.Cancel(r.PathValue("id"), r.PathValue("operation"))
	})
	route(mux, "GET /v1/sessions/{id}/events", func(r *http.Request) (any, error) {
		after, limit, err := eventQuery(r)
		if err != nil {
			return nil, err
		}
		return s.engine.Events(r.PathValue("id"), after, limit)
	})
	mux.HandleFunc("GET /v1/sessions/{id}/watch", s.watch)
	routeJSON(mux, "POST /v1/sessions/{id}/files", func(r *http.Request, request model.FileRequest) (any, error) {
		return s.engine.Files(r.Context(), r.PathValue("id"), request)
	})
	route(mux, "/", func(*http.Request) (any, error) {
		return nil, model.Errorf("NOT_FOUND", "unknown local API route")
	})
	return mux
}

// route adapts one handler to the shared JSON response envelope.
func route(mux *http.ServeMux, pattern string, handle func(*http.Request) (any, error)) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		value, err := handle(r)
		respond(w, value, err)
	})
}

// routeJSON decodes one JSON request body before invoking the handler.
func routeJSON[In any](mux *http.ServeMux, pattern string, handle func(*http.Request, In) (any, error)) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		request, err := decode[In](w, r)
		if err != nil {
			respond(w, nil, err)
			return
		}
		value, err := handle(r, request)
		respond(w, value, err)
	})
}

func decode[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	var value T
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return value, model.Errorf("INVALID_ARGUMENT", "invalid JSON request: %v", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return value, model.Errorf("INVALID_ARGUMENT", "request must contain exactly one JSON value")
	}
	return value, nil
}

func respond(w http.ResponseWriter, value any, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		failure := model.PublicError(err)
		status := http.StatusBadRequest
		switch failure.Code {
		case "NOT_FOUND":
			status = http.StatusNotFound
		case "AUTH_REQUIRED", "MFA_REQUIRED", "CAPTCHA_REQUIRED":
			status = http.StatusUnauthorized
		case "PERMISSION_DENIED":
			status = http.StatusForbidden
		case "INTERNAL_ERROR":
			status = http.StatusInternalServerError
		case "SESSION_CLOSED", "SESSION_BUSY", "REQUEST_CONFLICT", "SESSION_LIMIT":
			status = http.StatusConflict
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusRequestTimeout
			failure = &model.Error{Code: "WAIT_INTERRUPTED", Message: "The caller stopped waiting. Already accepted remote work continues; query its operation ID."}
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]*model.Error{"error": failure})
		return
	}
	_ = json.NewEncoder(w).Encode(value)
}

func milliseconds(r *http.Request, name string) (time.Duration, error) {
	value := r.URL.Query().Get(name)
	if value == "" {
		return 0, nil
	}
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil || number < 0 || number > model.MaxWaitMS {
		return 0, model.Errorf("INVALID_ARGUMENT", "%s must be between 0 and %d milliseconds", name, model.MaxWaitMS)
	}
	return time.Duration(number) * time.Millisecond, nil
}

func eventQuery(r *http.Request) (uint64, int, error) {
	var after uint64
	var err error
	if value := r.URL.Query().Get("after"); value != "" {
		after, err = strconv.ParseUint(value, 10, 64)
		if err != nil {
			return 0, 0, model.Errorf("INVALID_ARGUMENT", "after must be a nonnegative cursor")
		}
	}
	limit := 100
	if value := r.URL.Query().Get("limit"); value != "" {
		limit, err = strconv.Atoi(value)
		if err != nil || limit < 1 || limit > 1000 {
			return 0, 0, model.Errorf("INVALID_ARGUMENT", "limit must be between 1 and 1000")
		}
	}
	return after, limit, nil
}

func (s *server) watch(w http.ResponseWriter, r *http.Request) {
	after, _, err := eventQuery(r)
	if err != nil {
		respond(w, nil, err)
		return
	}
	id := r.PathValue("id")
	if _, err := s.engine.Session(id); err != nil {
		respond(w, nil, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		respond(w, nil, fmt.Errorf("streaming is unavailable"))
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	encoder := json.NewEncoder(w)
	for {
		wake := s.engine.Notifier()
		page, err := s.engine.Events(id, after, 256)
		if err != nil {
			return
		}
		if page.Gap {
			gap := model.Event{SessionID: id, Type: "stream.gap", Sequence: page.OldestCursor - 1, At: time.Now().UTC(), Error: model.Errorf("CURSOR_EXPIRED", "events before cursor %d have been reclaimed; retained output follows", page.OldestCursor)}
			if err := encoder.Encode(gap); err != nil {
				return
			}
		}
		for _, event := range page.Events {
			if err := encoder.Encode(event); err != nil {
				return
			}
			after = event.Sequence
		}
		flusher.Flush()
		if len(page.Events) > 0 {
			continue
		}
		session, err := s.engine.Session(id)
		if err != nil || session.State == "closed" {
			return
		}
		select {
		case <-wake:
		case <-r.Context().Done():
			return
		}
	}
}
