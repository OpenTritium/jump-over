package engine

import (
	"context"
	"time"

	"github.com/OpenTritium/jump-over/internal/model"
)

// EventPages visits retained history without waiting for new output.
func (e *Engine) EventPages(ctx context.Context, sessionID string, visit func(model.EventPage) bool) error {
	const limit = 256
	var after uint64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := e.Events(sessionID, after, limit)
		if err != nil {
			return err
		}
		if !visit(page) || len(page.Events) < limit {
			return nil
		}
		after = page.NextCursor
	}
}

// Watch delivers retained events and follows the session until it closes.
func (e *Engine) Watch(ctx context.Context, id string, after uint64, visit func(model.Event) error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		wake := e.Notifier()
		page, err := e.Events(id, after, 256)
		if err != nil {
			return err
		}
		if page.Gap {
			gap := model.Event{SessionID: id, Type: "stream.gap", Sequence: page.OldestCursor - 1, At: time.Now().UTC(), Error: model.Errorf("CURSOR_EXPIRED", "events before cursor %d have been reclaimed; retained output follows", page.OldestCursor)}
			if err := visit(gap); err != nil {
				return err
			}
		}
		for _, event := range page.Events {
			if err := visit(event); err != nil {
				return err
			}
		}
		if len(page.Events) > 0 {
			after = page.NextCursor
			continue
		}
		session, err := e.Session(id)
		if err != nil {
			return err
		}
		select {
		case <-wake:
			// A close may have committed a final event after the empty page.
			continue
		default:
		}
		if session.State == "closed" {
			return nil
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
