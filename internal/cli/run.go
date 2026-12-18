package cli

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/OpenTritium/jump-over/internal/model"
)

// ---------------- run ----------------

type runCmd struct {
	Session   string   `arg:"" help:"Session id, or '-' for the only live session."`
	Command   []string `arg:"" optional:"" passthrough:"" help:"Command tokens; pass them after '--'. One token is used verbatim, several are shell-quoted and joined."`
	Wait      duration `default:"15s" help:"Bounded wait for completion; a running operation handle is returned on expiry."`
	RequestID string   `help:"Stable request id so retries are idempotent."`
}

func (c *runCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	req := model.RunRequest{
		Command:   runCommandString(c.Command),
		RequestID: c.RequestID,
		WaitMS:    c.Wait.Duration().Milliseconds(),
	}
	if req.Command == "" {
		return usageFailure("empty command: pass the command after '--' (or as one quoted string)")
	}
	op, err := env.Run(env.ctx, id, req)
	if err != nil {
		return err
	}
	if err := env.emit(op); err != nil {
		return err
	}
	return operationExit(env, op)
}

// operationExit reports a finished operation through the exit status; a
// running handle is a normal outcome, not an error.
func operationExit(env *cmdEnv, op *model.Operation) error {
	if op == nil {
		return nil
	}
	switch op.State {
	case "completed":
		if op.ExitCode != nil && *op.ExitCode != 0 {
			return operationFailure(fmt.Errorf("remote command exited %d", *op.ExitCode))
		}
		return nil
	case "failed", "cancelled":
		detail := ""
		if op.Error != nil {
			detail = op.Error.Message
		}
		return operationFailure(fmt.Errorf("operation %s %s: %s", op.ID, op.State, detail))
	case "unknown":
		return operationFailure(fmt.Errorf("operation %s outcome unknown; check `jump read` before re-running", op.ID))
	default:
		return nil
	}
}

// runCommandString joins command tokens exactly once. A single token is the
// user's own shell command and is passed through verbatim (quotes preserved);
// multiple tokens are each shell-quoted so whitespace and metacharacters
// cannot split into an unintended command.
func runCommandString(tokens []string) string {
	if len(tokens) > 0 && tokens[0] == "--" {
		tokens = tokens[1:] // kong passthrough keeps the separator; drop it
	}
	switch len(tokens) {
	case 0:
		return ""
	case 1:
		return tokens[0]
	default:
		parts := make([]string, len(tokens))
		for i, t := range tokens {
			parts[i] = shellQuote(t)
		}
		return strings.Join(parts, " ")
	}
}

// shellQuote single-quotes a token for POSIX shells, embedding internal
// quotes using the '"'"' idiom.
func shellQuote(token string) string {
	return "'" + strings.ReplaceAll(token, "'", `'"'"'`) + "'"
}

// ---------------- input ----------------

type inputCmd struct {
	Session string `arg:"" help:"Session id (or '-')."`
	Data    string `arg:"" help:"Bytes to write to the terminal; combine with --newline to press Enter."`
	Newline bool   `help:"Append a newline after the data."`
}

func (c *inputCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	sess, err := env.Input(env.ctx, id, model.InputRequest{Data: c.Data, Newline: c.Newline})
	if err != nil {
		return err
	}
	return env.emit(sess)
}

// ---------------- resize ----------------

type resizeCmd struct {
	Session string `arg:"" help:"Session id (or '-')."`
	Columns int    `arg:"" help:"New terminal width in columns."`
	Rows    int    `arg:"" help:"New terminal height in rows."`
}

func (c *resizeCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	sess, err := env.Resize(env.ctx, id, model.ResizeRequest{Columns: c.Columns, Rows: c.Rows})
	if err != nil {
		return err
	}
	return env.emit(sess)
}

// ---------------- interrupt (session foreground intent) ----------------

type interruptCmd struct {
	Session string `arg:"" help:"Session id (or '-')."`
}

func (c *interruptCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	sess, err := env.Interrupt(env.ctx, id)
	if err != nil {
		return err
	}
	env.printf("interrupt sent; observe the result with `jump read`")
	return env.emit(sess)
}

// ---------------- cancel (operations, including transfers) ----------------

type cancelCmd struct {
	Session   string `arg:"" help:"Session id (or '-')."`
	Operation string `arg:"" help:"Operation id to cancel."`
}

func (c *cancelCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	op, err := env.Cancel(env.ctx, id, c.Operation)
	if err != nil {
		return err
	}
	return env.emit(op)
}

// ---------------- read ----------------

type readCmd struct {
	Session   string   `arg:"" help:"Session id (or '-')."`
	Operation string   `arg:"" optional:"" help:"Operation id; defaults to the session's latest operation."`
	Wait      duration `help:"Bounded wait for the operation to finish before returning."`
}

func (c *readCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	opID := c.Operation
	if opID == "" {
		latest, err := latestOperationID(env, id)
		if err != nil {
			return err
		}
		opID = latest
	}
	op, err := env.WaitOperation(env.ctx, id, opID, c.Wait.Duration())
	if err != nil {
		return err
	}
	if err := env.emit(op); err != nil {
		return err
	}
	return operationExit(env, op)
}

// latestOperationID finds the newest operation of a session from the event
// log; used when `read` is called without an explicit operation.
func latestOperationID(env *cmdEnv, id string) (string, error) {
	page, err := env.Events(env.ctx, id, 0, 100)
	if err != nil {
		return "", err
	}
	events := page.Events
	sort.SliceStable(events, func(i, j int) bool { return events[i].Sequence < events[j].Sequence })
	for _, event := range slices.Backward(events) {
		if event.OperationID != "" {
			return event.OperationID, nil
		}
	}
	return "", failure("no operations recorded for session %s yet", id)
}
