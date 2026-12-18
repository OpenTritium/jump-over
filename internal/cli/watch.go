package cli

import (
	"context"
	"errors"
	"strings"

	"github.com/OpenTritium/jump-over/internal/model"
)

// ---------------- wait ----------------

type waitCmd struct {
	Session   string   `arg:"" help:"Session id (or '-')."`
	Operation string   `arg:"" help:"Operation id to wait for."`
	Timeout   duration `default:"30s" help:"Bounded wait; a running operation handle is returned on expiry."`
}

func (c *waitCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	op, err := env.WaitOperation(env.ctx, id, c.Operation, c.Timeout.Duration())
	if err != nil {
		return err
	}
	if err := env.emit(op); err != nil {
		return err
	}
	return operationExit(env, op)
}

// ---------------- watch ----------------

type watchCmd struct {
	Session        string   `arg:"" help:"Session id (or '-')."`
	After          uint64   `help:"Resume after this event sequence number."`
	Types          []string `help:"Only show these event types (repeat or comma-separate)." sep:","`
	Operations     []string `help:"Only show events for these operation ids." sep:","`
	UntilOperation string   `help:"Stop after this operation reaches a terminal state."`
	Timeout        duration `help:"Stop after this duration (default unlimited)."`
}

func (c *watchCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	filter := eventFilter{types: setOf(c.Types), operations: setOf(c.Operations), until: c.UntilOperation}
	ctx := env.ctx
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout.Duration())
		defer cancel()
	}
	err = env.client.Watch(ctx, id, c.After, func(ev model.Event) error {
		if !filter.matches(ev) {
			return nil
		}
		if err := env.emitLine(ev); err != nil {
			return err
		}
		if filter.until != "" && ev.OperationID == filter.until && operationTerminal(ev) {
			return errWatchDone
		}
		return nil
	})
	if err == nil || normalWatchEnd(err) {
		return nil
	}
	return err
}

// normalWatchEnd reports stream ends that are not failures: the callback
// stopped the stream, the caller cancelled, or a bounded watch expired.
func normalWatchEnd(err error) bool {
	return errors.Is(err, errWatchDone) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// errWatchDone stops a watch stream once --until-operation went terminal.
var errWatchDone = errors.New("watch: until-operation reached a terminal state")

type eventFilter struct {
	types      map[string]bool
	operations map[string]bool
	until      string
}

func setOf(values []string) map[string]bool {
	m := make(map[string]bool, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			m[strings.ToLower(v)] = true
		}
	}
	return m
}

func (f eventFilter) matches(ev model.Event) bool {
	if len(f.types) > 0 && !f.types[strings.ToLower(ev.Type)] {
		return false
	}
	if len(f.operations) > 0 && !f.operations[strings.ToLower(ev.OperationID)] {
		return false
	}
	return true
}

// operationTerminal reports terminal operation events even when the daemon
// carries the state only in the event type.
func operationTerminal(ev model.Event) bool {
	if ev.Operation != nil {
		return ev.Operation.Terminal()
	}
	for _, suffix := range []string{".completed", ".failed", ".cancelled", ".unknown"} {
		if strings.HasSuffix(strings.ToLower(ev.Type), suffix) {
			return true
		}
	}
	return false
}
