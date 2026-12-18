package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/OpenTritium/jump-over/internal/model"
)

type authCmd struct {
	Status authStatusCmd `cmd:"" name:"status" help:"Show authentication status for a profile."`
	Logout logoutCmd     `cmd:"" name:"logout" help:"Clear the saved session of a profile."`
	Import importCmd     `cmd:"" name:"import" help:"Import legacy auth state JSON (base_url, cookies, headers, access keys)."`
}

// authHelp prints the auth subcommand overview when invoked as `jump auth`.
func authHelp(env *cmdEnv) error {
	env.printf("usage: jump auth <status|logout|import> — login lives at top level: `jump login`")
	return nil
}

type loginCmd struct {
	Profile       string   `default:"default" help:"Auth profile name."`
	BaseURL       string   `help:"JumpServer base URL (required for a fresh login)."`
	Username      string   `help:"JumpServer username (required for a fresh login)."`
	PasswordStdin bool     `help:"Read the password as one line from stdin instead of the terminal (never from argv)."`
	Remember      bool     `help:"Store the password in the system keyring for automatic re-login."`
	OrgID         string   `help:"Organization id for multi-org deployments."`
	MFAType       string   `help:"Retry: MFA type from 'jump auth status' (only needed when several types are offered)."`
	MFACode       string   `help:"Retry: MFA verification code."`
	Captcha       string   `help:"Retry: captcha answer for the image referenced by 'jump auth status'."`
	Validate      bool     `help:"Validate only: do not prompt; report the current status or pending challenge."`
	Timeout       duration `default:"2m" help:"Overall budget for the interactive login flow."`
}

type authStatusCmd struct {
	Profile string `default:"default" help:"Auth profile name."`
}

type logoutCmd struct {
	Profile string `default:"default" help:"Auth profile name."`
}

type importCmd struct {
	Profile string `default:"default" help:"Auth profile name."`
	Path    string `arg:"" help:"Path to legacy auth state JSON (base_url, cookies, headers, access_key_id, access_key_secret)."`
}

func (c *loginCmd) Run(env *cmdEnv) error {
	req := model.LoginRequest{
		Profile:  c.Profile,
		BaseURL:  c.BaseURL,
		Username: c.Username,
		Remember: c.Remember,
		OrgID:    c.OrgID,
		MFAType:  c.MFAType,
		MFACode:  c.MFACode,
		Captcha:  c.Captcha,
	}
	if c.PasswordStdin {
		line, err := readStdinLine()
		if err != nil {
			return err
		}
		req.Password = line
	} else if !c.Validate && freshLogin(&req) {
		pw, err := readPassword()
		if err != nil {
			return err
		}
		req.Password = pw
	}
	deadline := time.Now().Add(c.Timeout.Duration())
	for {
		status, err := env.Login(env.ctx, req)
		if err != nil {
			return err
		}
		if err := env.emit(status); err != nil {
			return err
		}
		if status.State != "needs_input" {
			return nil
		}
		if c.Validate || time.Now().After(deadline) || env.ctx.Err() != nil {
			return authChallenge(&status)
		}
		env.printf("%s", challengePrompt(status))
		answer, err := readChallenge()
		if err != nil {
			return err
		}
		if answer == "" {
			return authChallenge(&status)
		}
		applyChallenge(&req, &status, answer)
	}
}

// freshLogin reports whether this invocation starts a new login rather than
// resuming a pending MFA/captcha challenge (daemon keeps the pending secret).
func freshLogin(req *model.LoginRequest) bool {
	return req.MFACode == "" && req.Captcha == "" && req.MFAType == "" && req.BaseURL != "" && req.Username != ""
}

func authChallenge(status *model.AuthStatus) error {
	return &cliError{status: exitAuth, err: fmt.Errorf("login needs input (%s)%s; rerun `jump login` on a terminal to answer the challenge", status.NeedsInput, messageSuffix(status.Message))}
}

func messageSuffix(msg string) string {
	if msg == "" {
		return ""
	}
	return ": " + msg
}

func challengePrompt(status model.AuthStatus) string {
	switch status.NeedsInput {
	case "mfa":
		types := "mfa"
		if len(status.MFATypes) > 0 {
			types = strings.Join(status.MFATypes, ", ")
		}
		if len(status.MFATypes) > 1 {
			return fmt.Sprintf("MFA required (%s)%s: enter the code, or the type name to choose:", types, messageSuffix(status.Message))
		}
		return fmt.Sprintf("MFA code required (%s)%s:", types, messageSuffix(status.Message))
	case "captcha":
		path := status.CaptchaPath
		if path == "" {
			path = "(run `jump auth status` for the captcha path)"
		}
		return fmt.Sprintf("captcha required: open %s and enter the characters:", path)
	default:
		return fmt.Sprintf("login needs input (%s)%s:", status.NeedsInput, messageSuffix(status.Message))
	}
}

// applyChallenge moves the user's answer into the next Login request,
// clearing the other challenge field so the pending flow advances.
func applyChallenge(req *model.LoginRequest, status *model.AuthStatus, answer string) {
	switch status.NeedsInput {
	case "captcha":
		req.Captcha = answer
		req.MFACode = ""
		req.MFAType = ""
	default: // mfa and any other input kind
		if len(status.MFATypes) > 1 && req.MFAType == "" && containsFold(status.MFATypes, answer) {
			// The answer names the challenge type; the code follows next round.
			req.MFAType = answer
			req.MFACode = ""
		} else {
			req.MFACode = answer
		}
		req.Captcha = ""
	}
}

func containsFold(list []string, v string) bool {
	for _, s := range list {
		if strings.EqualFold(s, v) {
			return true
		}
	}
	return false
}

func (c *authStatusCmd) Run(env *cmdEnv) error {
	status, err := env.AuthStatus(env.ctx, c.Profile)
	if err != nil {
		return err
	}
	return env.emit(status)
}

func (c *logoutCmd) Run(env *cmdEnv) error {
	if err := env.Logout(env.ctx, c.Profile); err != nil {
		return err
	}
	return env.emit(map[string]any{"logged_out": true, "profile": c.Profile})
}

func (c *importCmd) Run(env *cmdEnv) error {
	status, err := env.ImportAuth(env.ctx, c.Profile, c.Path)
	if err != nil {
		return err
	}
	return env.emit(status)
}

// ---------------- terminal input (never argv, never echoed) ----------------

// terminal is swappable so tests can drive the login flow deterministically.
type terminal interface {
	ReadPassword() (string, error)
	ReadLine() (string, error)
}

var terminalFor = func() terminal {
	if hasTTY() {
		return ttyTerminal{}
	}
	if term.IsTerminal(int(os.Stdin.Fd())) {
		return ttyTerminal{}
	}
	return nil
}

func hasTTY() bool {
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

type ttyTerminal struct{}

func (ttyTerminal) ReadPassword() (string, error) {
	tty, err := openTTY()
	if err != nil {
		return "", err
	}
	defer tty.Close()
	pw, err := term.ReadPassword(int(tty.Fd()))
	if err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	fmt.Fprintln(tty)
	return string(pw), nil
}

func (ttyTerminal) ReadLine() (string, error) {
	tty, err := openTTY()
	if err != nil {
		return "", err
	}
	defer tty.Close()
	fmt.Fprint(tty, "> ")
	sc := bufio.NewScanner(tty)
	if !sc.Scan() {
		if serr := sc.Err(); serr != nil {
			return "", fmt.Errorf("read input: %w", serr)
		}
		return "", errors.New("no input entered")
	}
	return strings.TrimRight(sc.Text(), "\r"), nil
}

func openTTY() (*os.File, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open terminal: %w", err)
	}
	return tty, nil
}

func readPassword() (string, error) {
	t := terminalFor()
	if t == nil {
		return "", failure("no terminal available for the password prompt; rerun on a terminal or use --password-stdin")
	}
	return t.ReadPassword()
}

func readChallenge() (string, error) {
	t := terminalFor()
	if t == nil {
		return "", failure("no terminal available for the challenge prompt")
	}
	return t.ReadLine()
}

// readStdinLine reads exactly one line from stdin (--password-stdin).
func readStdinLine() (string, error) {
	sc := bufio.NewScanner(os.Stdin)
	if !sc.Scan() {
		if serr := sc.Err(); serr != nil {
			return "", fmt.Errorf("read stdin: %w", serr)
		}
		return "", failure("no password received on stdin")
	}
	return strings.TrimRight(sc.Text(), "\r"), nil
}
