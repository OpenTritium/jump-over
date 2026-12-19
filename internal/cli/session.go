package cli

import (
	"context"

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
	ctx := env.ctx
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout.Duration())
		defer cancel()
	}
	sess, err := env.OpenSession(ctx, req)
	if err != nil {
		return err
	}
	if sess.ContextReset && !env.quiet {
		env.printf("notice: shell context was reset; verify cwd and user before running commands")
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
	return env.emit(model.FilterSessions(sessions, c.State))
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
	return c.OnlyLiveSession(c.ctx)
}
