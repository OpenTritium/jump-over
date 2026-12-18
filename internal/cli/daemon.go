package cli

import (
	"github.com/OpenTritium/jump-over/internal/daemon"
)

// daemonCmd runs the local daemon in the foreground. Ensure's auto-start
// invokes this same command with --state-dir; the daemon never calls Ensure.
type daemonCmd struct{}

func (c *daemonCmd) Run(env *cmdEnv) error {
	return daemon.Run(env.ctx, env.cfg)
}
