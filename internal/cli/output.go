package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/OpenTritium/jump-over/internal/model"
)

// classify maps daemon errors to exit statuses; nil stays nil.
func classify(err error) (int, error) {
	if err == nil {
		return exitSuccess, nil
	}
	var merr *model.Error
	if errors.As(err, &merr) {
		switch merr.Code {
		case "AUTH_REQUIRED", "MFA_REQUIRED", "CAPTCHA_REQUIRED", "AUTH_FAILED":
			return exitAuth, err
		case "SESSION_CLOSED", "CONTEXT_RESET":
			return exitContextReset, err
		default:
			return exitFailure, err
		}
	}
	var ce *cliError
	if errors.As(err, &ce) {
		return ce.status, ce.err
	}
	return exitFailure, err
}

// cliError carries an explicit exit status through Run.
type cliError struct {
	err    error
	status int
}

func (e *cliError) Error() string { return e.err.Error() }
func (e *cliError) Unwrap() error { return e.err }

func failure(format string, args ...any) error {
	return &cliError{err: fmt.Errorf(format, args...), status: exitFailure}
}

func usageFailure(format string, args ...any) error {
	return &cliError{err: fmt.Errorf(format, args...), status: exitUsage}
}

func operationFailure(err error) error {
	return &cliError{err: err, status: exitOperationFail}
}

// emitHuman renders human-readable output for the common value kinds.
func (c *cmdEnv) emitHuman(v any) error {
	switch t := v.(type) {
	case nil:
		return nil
	case string:
		fmt.Fprintln(c.stdout, t)
		return nil
	case *model.AuthStatus:
		fmt.Fprint(c.stdout, authStatusText(t))
		return nil
	case model.AuthStatus:
		fmt.Fprint(c.stdout, authStatusText(&t))
		return nil
	case []model.Asset:
		return emitTable(c.stdout, []string{"ID", "NAME", "ADDRESS"}, len(t), func(i int) []string {
			return []string{t[i].ID, t[i].Name, t[i].Address}
		})
	case []model.Session:
		return emitTable(c.stdout, []string{"SESSION", "STATE", "ASSET", "TRANSPORT"}, len(t), func(i int) []string {
			return []string{t[i].ID, t[i].State, t[i].Target.Asset.Name, t[i].Transport}
		})
	case model.Session:
		return c.emitHuman([]model.Session{t})
	case []model.FileInfo:
		return emitTable(c.stdout, []string{"PATH", "SIZE", "MODE"}, len(t), func(i int) []string {
			return []string{t[i].Path, fmt.Sprint(t[i].Size), t[i].Mode}
		})
	case []model.Event:
		for _, ev := range t {
			if err := c.emitLine(ev); err != nil {
				return err
			}
		}
		return nil
	case model.FileResult:
		fmt.Fprintf(c.stdout, "account:   %s\ntransport: %s\n", t.Account, t.Transport)
		if t.Root != "" {
			fmt.Fprintf(c.stdout, "root:      %s\n", t.Root)
		}
		if t.File != nil {
			return c.emitHuman(*t.File)
		}
		if len(t.Files) > 0 {
			return c.emitHuman(t.Files)
		}
		if t.Operation != nil {
			return c.emitHuman(*t.Operation)
		}
		return nil
	case model.Operation:
		return c.emitHuman(&t)
	case *model.Operation:
		fmt.Fprintf(c.stdout, "operation: %s (%s)\nstate:     %s\n", t.ID, t.Kind, t.State)
		if t.Command != "" {
			fmt.Fprintf(c.stdout, "command:   %s\n", firstLine(t.Command))
		}
		if t.ExitCode != nil {
			fmt.Fprintf(c.stdout, "exit:      %d\n", *t.ExitCode)
		}
		if t.Output != "" {
			fmt.Fprint(c.stdout, t.Output)
		}
		if t.Notice != "" {
			fmt.Fprintf(c.stdout, "notice:    %s\n", t.Notice)
		}
		return nil
	default:
		enc := json.NewEncoder(c.stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
}

func authStatusText(s *model.AuthStatus) string {
	var lines []string
	add := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	add("profile:     %s", s.Profile)
	if s.BaseURL != "" {
		add("base_url:    %s", s.BaseURL)
	}
	if s.Username != "" {
		add("username:    %s", s.Username)
	}
	add("state:       %s", s.State)
	add("web:         %v", s.WebAuthenticated)
	add("api:         %v", s.APIAuthenticated)
	add("remembered:  %v", s.Remembered)
	if s.NeedsInput != "" {
		add("needs_input: %s", s.NeedsInput)
	}
	if len(s.MFATypes) > 0 {
		add("mfa_types:   %s", strings.Join(s.MFATypes, ","))
	}
	if s.CaptchaPath != "" {
		add("captcha:     %s", s.CaptchaPath)
	}
	if s.ExpiresAt != nil {
		add("expires_at:  %s", s.ExpiresAt.Format(time.RFC3339))
	}
	if s.Message != "" {
		add("message:     %s", s.Message)
	}
	return strings.Join(lines, "\n") + "\n"
}

// emitTable prints aligned columns; rows come from the cell callback.
func emitTable(w io.Writer, header []string, rows int, cell func(int) []string) error {
	if rows == 0 {
		fmt.Fprintln(w, "(none)")
		return nil
	}
	widths := make([]int, len(header))
	for i, h := range header {
		widths[i] = len(h)
	}
	records := make([][]string, rows)
	for r := range rows {
		records[r] = cell(r)
		for i, v := range records[r] {
			if i < len(widths) && len(v) > widths[i] {
				widths[i] = len(v)
			}
		}
	}
	printRow := func(cells []string) {
		var b strings.Builder
		for i, v := range cells {
			if i == len(cells)-1 {
				b.WriteString(v)
			} else {
				b.WriteString(v)
				b.WriteString(strings.Repeat(" ", widths[i]+2-len(v)))
			}
		}
		fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	}
	printRow(header)
	for _, r := range records {
		printRow(r)
	}
	return nil
}

func firstLine(s string) string {
	if before, _, ok := strings.Cut(s, "\n"); ok {
		return before
	}
	return s
}
