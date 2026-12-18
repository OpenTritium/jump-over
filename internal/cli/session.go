package cli

import (
	"strings"

	"github.com/OpenTritium/jump-over/internal/model"
)

// ---------------- assets ----------------

type assetsCmd struct {
	Profile string `default:"default" help:"Auth profile name."`
	Search  string `help:"Show only assets whose name or address contains this text."`
}

func (c *assetsCmd) Run(env *cmdEnv) error {
	assets, err := env.Assets(env.ctx, c.Profile, c.Search)
	if err != nil {
		return err
	}
	return env.emit(assets)
}

// ---------------- open / sessions / status / close ----------------

type openCmd struct {
	Profile         string   `default:"default" help:"Auth profile name."`
	Asset           string   `arg:"" help:"Asset UUID, or a name when it matches exactly one permitted asset."`
	Account         string   `help:"Account UUID or unique account name; required when several accounts are authorized."`
	Transport       string   `enum:"auto,native,web" default:"auto" help:"Select native SSH/SFTP, KoKo web, or automatic connection selection."`
	PreviousSession string   `help:"Closed session being replaced; the new shell resets cwd, environment and switched user."`
	Columns         int      `help:"Initial terminal width (default 120)."`
	Rows            int      `help:"Initial terminal height (default 32)."`
	Timeout         duration `default:"60s" help:"How long opening may take before this command gives up (the remote session is not cancelled)."`
}

func (c *openCmd) Run(env *cmdEnv) error {
	req := model.OpenRequest{
		Profile:           c.Profile,
		Asset:             c.Asset,
		Account:           c.Account,
		Transport:         c.Transport,
		PreviousSessionID: c.PreviousSession,
		Columns:           c.Columns,
		Rows:              c.Rows,
	}
	if req.Columns <= 0 {
		req.Columns = 120
	}
	if req.Rows <= 0 {
		req.Rows = 32
	}
	sess, err := env.OpenSession(env.ctx, req)
	if err != nil {
		return err
	}
	if sess.ContextReset && !env.quiet {
		env.printf("notice: shell context was restored from a previous session; verify cwd and user before running commands")
	}
	return env.emit(sess)
}

type sessionsCmd struct {
	State string `enum:",open,closed" default:"" help:"Only list sessions in this state."`
}

func (c *sessionsCmd) Run(env *cmdEnv) error {
	sessions, err := env.Sessions(env.ctx)
	if err != nil {
		return err
	}
	if c.State != "" {
		filtered := make([]model.Session, 0, len(sessions))
		for _, s := range sessions {
			if s.State == c.State {
				filtered = append(filtered, s)
			}
		}
		sessions = filtered
	}
	return env.emit(sessions)
}

type sessionStatusCmd struct {
	Session string `arg:"" help:"Session id, or '-' for the only live session."`
}

func (c *sessionStatusCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	sess, err := env.Session(env.ctx, id)
	if err != nil {
		return err
	}
	return env.emit(sess)
}

type closeCmd struct {
	Session string `arg:"" help:"Session id to close, '-' for the only live one, or 'all'."`
}

func (c *closeCmd) Run(env *cmdEnv) error {
	if c.Session == "all" {
		sessions, err := env.Sessions(env.ctx)
		if err != nil {
			return err
		}
		closed := 0
		for _, s := range sessions {
			if s.State == "closed" {
				continue
			}
			if _, err := env.Close(env.ctx, s.ID); err != nil {
				env.printf("close %s: %v", s.ID, err)
				continue
			}
			closed++
		}
		return env.emit(map[string]any{"closed": closed})
	}
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	sess, err := env.Close(env.ctx, id)
	if err != nil {
		return err
	}
	return env.emit(sess)
}

// resolveSession expands '-' to the only live session.
func (c *cmdEnv) resolveSession(ref string) (string, error) {
	if ref != "" && ref != "-" {
		return ref, nil
	}
	sessions, err := c.Sessions(c.ctx)
	if err != nil {
		return "", err
	}
	live := make([]model.Session, 0, len(sessions))
	for _, s := range sessions {
		if s.State != "closed" {
			live = append(live, s)
		}
	}
	switch {
	case len(live) == 1:
		return live[0].ID, nil
	case len(live) == 0:
		return "", failure("no live session; open one with `jump open <asset>`")
	default:
		ids := make([]string, 0, len(live))
		for _, s := range live {
			ids = append(ids, s.ID)
		}
		return "", failure("multiple live sessions (%s); pick one explicitly or close extras", strings.Join(ids, ", "))
	}
}
