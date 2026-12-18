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
	"github.com/OpenTritium/jump-over/internal/jms"
	"github.com/OpenTritium/jump-over/internal/model"
)

type server struct {
	engine  *engine.Engine
	gateway *jms.Manager
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		respond(w, map[string]any{"version": model.Version, "pid": os.Getpid()}, nil)
	})
	mux.HandleFunc("POST /v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		request, err := decode[model.LoginRequest](w, r)
		if err != nil {
			respond(w, nil, err)
			return
		}
		status, err := s.gateway.Login(r.Context(), request)
		respond(w, status, err)
	})
	mux.HandleFunc("POST /v1/auth/import", func(w http.ResponseWriter, r *http.Request) {
		request, err := decode[struct {
			Profile string `json:"profile"`
			Path    string `json:"path"`
		}](w, r)
		if err != nil {
			respond(w, nil, err)
			return
		}
		status, err := s.gateway.ImportLegacy(r.Context(), request.Profile, request.Path)
		respond(w, status, err)
	})
	mux.HandleFunc("GET /v1/auth/{profile}", func(w http.ResponseWriter, r *http.Request) {
		status, err := s.gateway.Status(r.Context(), r.PathValue("profile"))
		respond(w, status, err)
	})
	mux.HandleFunc("DELETE /v1/auth/{profile}", func(w http.ResponseWriter, r *http.Request) {
		err := s.gateway.Logout(r.Context(), r.PathValue("profile"))
		respond(w, map[string]bool{"logged_out": err == nil}, err)
	})
	mux.HandleFunc("GET /v1/assets", func(w http.ResponseWriter, r *http.Request) {
		assets, err := s.gateway.Assets(r.Context(), r.URL.Query().Get("profile"), r.URL.Query().Get("search"))
		respond(w, assets, err)
	})
	mux.HandleFunc("GET /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		sessions, err := s.engine.Sessions()
		respond(w, sessions, err)
	})
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		request, err := decode[model.OpenRequest](w, r)
		if err != nil {
			respond(w, nil, err)
			return
		}
		session, err := s.engine.Open(r.Context(), request)
		respond(w, session, err)
	})
	mux.HandleFunc("GET /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		session, err := s.engine.Session(r.PathValue("id"))
		respond(w, session, err)
	})
	mux.HandleFunc("DELETE /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		session, err := s.engine.CloseSession(r.PathValue("id"))
		respond(w, session, err)
	})
	mux.HandleFunc("POST /v1/sessions/{id}/run", func(w http.ResponseWriter, r *http.Request) {
		request, err := decode[model.RunRequest](w, r)
		if err != nil {
			respond(w, nil, err)
			return
		}
		operation, err := s.engine.Run(r.Context(), r.PathValue("id"), request)
		respond(w, operation, err)
	})
	mux.HandleFunc("POST /v1/sessions/{id}/input", func(w http.ResponseWriter, r *http.Request) {
		request, err := decode[model.InputRequest](w, r)
		if err != nil {
			respond(w, nil, err)
			return
		}
		session, err := s.engine.Input(r.PathValue("id"), request)
		respond(w, session, err)
	})
	mux.HandleFunc("POST /v1/sessions/{id}/resize", func(w http.ResponseWriter, r *http.Request) {
		request, err := decode[model.ResizeRequest](w, r)
		if err != nil {
			respond(w, nil, err)
			return
		}
		session, err := s.engine.Resize(r.PathValue("id"), request)
		respond(w, session, err)
	})
	mux.HandleFunc("POST /v1/sessions/{id}/interrupt", func(w http.ResponseWriter, r *http.Request) {
		session, err := s.engine.Interrupt(r.PathValue("id"))
		respond(w, session, err)
	})
	mux.HandleFunc("GET /v1/sessions/{id}/operations/{operation}", func(w http.ResponseWriter, r *http.Request) {
		wait, err := milliseconds(r, "wait_ms")
		if err != nil {
			respond(w, nil, err)
			return
		}
		operation, err := s.engine.Wait(r.Context(), r.PathValue("id"), r.PathValue("operation"), wait)
		respond(w, operation, err)
	})
	mux.HandleFunc("POST /v1/sessions/{id}/operations/{operation}/cancel", func(w http.ResponseWriter, r *http.Request) {
		operation, err := s.engine.Cancel(r.PathValue("id"), r.PathValue("operation"))
		respond(w, operation, err)
	})
	mux.HandleFunc("GET /v1/sessions/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		after, limit, err := eventQuery(r)
		if err != nil {
			respond(w, nil, err)
			return
		}
		page, err := s.engine.Events(r.PathValue("id"), after, limit)
		respond(w, page, err)
	})
	mux.HandleFunc("GET /v1/sessions/{id}/watch", s.watch)
	mux.HandleFunc("POST /v1/sessions/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		request, err := decode[model.FileRequest](w, r)
		if err != nil {
			respond(w, nil, err)
			return
		}
		result, err := s.engine.Files(r.Context(), r.PathValue("id"), request)
		respond(w, result, err)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		respond(w, nil, model.Errorf("NOT_FOUND", "unknown local API route"))
	})
	return mux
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
	if err != nil || number < 0 || number > 120000 {
		return 0, model.Errorf("INVALID_ARGUMENT", "%s must be between 0 and 120000 milliseconds", name)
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
