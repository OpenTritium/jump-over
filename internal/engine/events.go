package engine

import (
	"context"
	"strings"
	"time"

	"github.com/OpenTritium/jump-over/internal/model"
)

const eventPageSize = 256

// EventPages visits retained history without waiting for new output.
func (e *Engine) EventPages(ctx context.Context, sessionID string, visit func(model.EventPage) bool) error {
	const limit = eventPageSize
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

// ReplayOutput reconstructs an operation's retained output up to limit bytes.
// complete is false when the retained history has a gap, the operation start
// was evicted, or the output exceeds limit.
func (e *Engine) ReplayOutput(ctx context.Context, sessionID, operationID string, limit int) (string, bool, error) {
	if limit <= 0 {
		return "", false, model.Errorf("INVALID_ARGUMENT", "output limit must be positive")
	}
	var output strings.Builder
	missing, tooLarge := false, false
	err := e.EventPages(ctx, sessionID, func(page model.EventPage) bool {
		if page.Gap {
			missing = true
		}
		for _, event := range page.Events {
			if event.OperationID != operationID {
				continue
			}
			if event.Type == "operation.started" {
				missing = false
			}
			if event.OperationTerminal() {
				return false
			}
			if event.Type == "operation.output" {
				if output.Len()+len(event.Text) > limit {
					tooLarge = true
					return false
				}
				output.WriteString(event.Text)
			}
		}
		return true
	})
	if err != nil {
		return "", false, err
	}
	if missing || tooLarge {
		return "", false, nil
	}
	return output.String(), true, nil
}

// Watch delivers retained events and follows the session until it closes.
func (e *Engine) Watch(ctx context.Context, id string, after uint64, visit func(model.Event) error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		wake := e.Notifier()
		page, err := e.Events(id, after, eventPageSize)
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
