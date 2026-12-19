package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/OpenTritium/jump-over/internal/model"
)

type authCmd struct {
	Status authStatusCmd `cmd:"" name:"status" help:"Show authentication status for a profile."`
	Logout logoutCmd     `cmd:"" name:"logout" help:"Clear the saved session of a profile."`
}

// authHelp prints the auth subcommand overview when invoked as `jump auth`.
func authHelp(env *cmdEnv) error {
	env.printf("usage: jump auth <status|logout> — login lives at top level: `jump login`")
	return nil
}

type loginCmd struct {
	Profile         string   `default:"default" help:"Auth profile name."`
	BaseURL         string   `help:"JumpServer base URL (required for a new profile)."`
	Username        string   `help:"JumpServer username (required for a new profile)."`
	PasswordStdin   bool     `help:"Read the password as one line from stdin instead of the terminal (never from argv)."`
	Remember        bool     `help:"Store the password in the system keyring for automatic re-login."`
	OrgID           string   `help:"Organization id for multi-org deployments."`
	MFAType         string   `help:"Retry: MFA type from 'jump auth status' (only needed when several types are offered)."`
	MFACode         string   `help:"Retry: MFA verification code."`
	Captcha         string   `help:"Retry: answer a pending captcha challenge."`
	CaptchaProtocol string   `default:"auto" enum:"auto,kitty,iterm2,sixel,text,none" help:"Display the login captcha using auto, kitty, iterm2, sixel, text, or none (path only)."`
	Validate        bool     `help:"Validate only: do not prompt; report the current status or pending challenge."`
	Timeout         duration `default:"2m" help:"Overall budget for the interactive login flow."`
}

type authStatusCmd struct {
	Profile string `default:"default" help:"Auth profile name."`
}

type logoutCmd struct {
	Profile string `default:"default" help:"Auth profile name."`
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
	var status model.AuthStatus
	var err error
	resume := req.MFACode != "" || req.Captcha != "" || req.MFAType != ""
	if c.Validate || (!resume && !c.PasswordStdin && req.BaseURL == "" && req.Username == "") {
		status, err = env.AuthStatus(env.ctx, req.Profile)
		if err != nil {
			return err
		}
		if c.Validate || (status.WebAuthenticated && (!c.Remember || status.Remembered) && c.OrgID == "") {
			if err := env.emit(status); err != nil {
				return err
			}
			if status.State == "needs_input" {
				return authChallenge(&status)
			}
			if !status.WebAuthenticated {
				return model.Errorf("AUTH_REQUIRED", "run jump login locally%s", messageSuffix(status.Message))
			}
			return nil
		}
		req.BaseURL, req.Username = status.BaseURL, status.Username
	}
	if c.PasswordStdin {
		req.Password, err = readStdinLine()
	} else if !resume && status.State != "needs_input" {
		if req.BaseURL == "" || req.Username == "" {
			return usageFailure("for a new profile run jump login --base-url <url> --username <user>")
		}
		req.Password, err = readPassword(req.Username, req.BaseURL)
	}
	if err != nil {
		return err
	}
	deadline := time.Now().Add(c.Timeout.Duration())
	if status.State != "needs_input" {
		status, err = env.Login(env.ctx, req)
		req.Password = ""
		if err != nil {
			return err
		}
	}
	for status.State == "needs_input" {
		if time.Now().After(deadline) || env.ctx.Err() != nil {
			return env.pendingChallenge(&status)
		}
		tty, err := openTTY()
		if err != nil {
			return env.pendingChallenge(&status)
		}
		answer, err := readChallenge(tty, status, c.CaptchaProtocol)
		_ = tty.Close()
		if err != nil {
			return err
		}
		if answer == "" {
			return env.pendingChallenge(&status)
		}
		applyChallenge(&req, &status, answer)
		status, err = env.Login(env.ctx, req)
		if err != nil {
			return err
		}
	}
	return env.emit(status)
}

func (c *cmdEnv) pendingChallenge(status *model.AuthStatus) error {
	if err := c.emit(status); err != nil {
		return err
	}
	return authChallenge(status)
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
		if len(status.MFATypes) > 1 && req.MFAType == "" && slices.ContainsFunc(status.MFATypes, func(s string) bool { return strings.EqualFold(s, answer) }) {
			// The answer names the challenge type; the code follows next round.
			req.MFAType = answer
			req.MFACode = ""
		} else {
			req.MFACode = answer
		}
		req.Captcha = ""
	}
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

// ---------------- terminal input (never argv, never echoed) ----------------

func readPassword(username, baseURL string) (string, error) {
	tty, err := openTTY()
	if err != nil {
		return "", model.Errorf("AUTH_REQUIRED", "no terminal available for the password prompt; rerun on a terminal or use --password-stdin")
	}
	defer tty.Close()
	fmt.Fprintf(tty, "Password for %q at %q: ", username, baseURL)
	pw, err := term.ReadPassword(int(tty.Fd()))
	if err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	fmt.Fprintln(tty)
	if len(pw) == 0 {
		return "", failure("no password entered")
	}
	return string(pw), nil
}

func readChallenge(tty *os.File, status model.AuthStatus, protocol string) (string, error) {
	if status.NeedsInput == "captcha" && displayCaptcha(tty, status.CaptchaPath, protocol) {
		fmt.Fprintln(tty, "Enter the characters shown above:")
	} else {
		fmt.Fprintln(tty, challengePrompt(status))
	}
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
