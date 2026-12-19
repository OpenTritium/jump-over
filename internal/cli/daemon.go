package cli

import (
	"github.com/OpenTritium/jump-over/internal/daemon"
)

type spawnCmd struct{}

func (*spawnCmd) noRPCClient() {}

func (c *spawnCmd) Run(env *cmdEnv) error {
	return daemon.Spawn(env.ctx, env.cfg)
}

type daemonCmd struct {
	Listen    string `default:"127.0.0.1:18765" help:"Loopback address for Streamable HTTP MCP at /mcp."`
	TokenFile string `help:"Private Bearer token file. By default the daemon creates mcp.token in the state directory on first start."`
}

func (*daemonCmd) noRPCClient() {}

func (c *daemonCmd) Run(env *cmdEnv) error {
	return daemon.Run(env.ctx, env.cfg, c.Listen, c.TokenFile)
}
