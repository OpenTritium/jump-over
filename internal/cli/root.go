package cli

import (
	"fmt"
	"io"

	"github.com/alecthomas/kong"
)

// rootCmd is the Kong model of the CLI. Parsing is separate from execution.
type rootCmd struct {
	StateDir string `help:"Directory for login profiles, known hosts and daemon history (default $JUMPOVER_STATE_DIR or XDG state directory)."`

	JSON  bool `default:"true" negatable:"" help:"Structured JSON output (default true); --json=false selects human-readable text."`
	Quiet bool `help:"Suppress informational notes on stderr."`

	Login     loginCmd         `cmd:"" help:"Login with username/password; interactive, password never on argv."`
	Auth      authCmd          `cmd:"" help:"Auth status and logout."`
	Assets    assetsCmd        `cmd:"" help:"List assets your account may reach."`
	Open      openCmd          `cmd:"" help:"Open a persistent shell session on an asset."`
	Sessions  sessionsCmd      `cmd:"" help:"List sessions known to the daemon."`
	Status    sessionStatusCmd `cmd:"" help:"Show one session's detailed status."`
	Close     closeCmd         `cmd:"" help:"Close a session, or all sessions with 'all'."`
	Run       runCmd           `cmd:"" help:"Run a command in a session; put the command after '--'."`
	Input     inputCmd         `cmd:"" help:"Send raw bytes to a session terminal."`
	Resize    resizeCmd        `cmd:"" help:"Resize a session terminal."`
	Interrupt interruptCmd     `cmd:"" help:"Send interrupt intent (Ctrl-C) to a session."`
	Cancel    cancelCmd        `cmd:"" help:"Cancel a running operation (terminal work and transfers)."`
	Read      readCmd          `cmd:"" help:"Read retained session events or an operation's output."`
	Wait      waitCmd          `cmd:"" help:"Bounded wait for an operation to finish."`
	Watch     watchCmd         `cmd:"" help:"Stream session events as NDJSON."`
	Fs        fsCmd            `cmd:"" help:"File operations (ls/stat/get/put/mkdir/mv/rm) via SFTP."`
	Spawn     spawnCmd         `cmd:"" help:"Serve private MCP sessions on stdio. Closing the host pipe closes the remote connections and discards history."`
	Daemon    daemonCmd        `cmd:"" help:"Keep shared sessions running for CLI and HTTP MCP clients independently of client connections."`
}

// parsedCLI carries the selected command; Kong parsing is separate from
// execution so tests can build command trees without running anything.
type parsedCLI struct {
	help       bool
	json       bool
	quiet      bool
	stateDir   string
	run        func(*cmdEnv) error
	skipClient bool
	localAuth  bool
	usageErr   error
}

type parserExit struct{ code int }

// parseArgs keeps Kong's successful help exit inside the library boundary.
func parseArgs(args []string, stdout, stderr io.Writer) (parsed *parsedCLI) {
	defer func() {
		if recovered := recover(); recovered != nil {
			stopped, ok := recovered.(parserExit)
			if !ok {
				panic(recovered)
			}
			parsed = &parsedCLI{help: stopped.code == 0}
			if stopped.code != 0 {
				parsed.usageErr = fmt.Errorf("parser exited with status %d", stopped.code)
			}
		}
	}()
	var root rootCmd
	parser, err := kong.New(&root,
		kong.Name("jump"),
		kong.Description("JumpServer CLI and MCP server. Use spawn for host-owned sessions or daemon for shared sessions."),
		kong.Writers(stdout, stderr),
		kong.Exit(func(code int) { panic(parserExit{code: code}) }),
	)
	if err != nil {
		return &parsedCLI{usageErr: err}
	}
	ctx, err := parser.Parse(args)
	if err != nil {
		return &parsedCLI{usageErr: err}
	}
	return selectCommand(&root, ctx)
}

// selectCommand wires Kong's selected command node; execution itself stays in
// each command's Run method so the command tree is not duplicated here.
func selectCommand(root *rootCmd, ctx *kong.Context) *parsedCLI {
	p := &parsedCLI{json: root.JSON, stateDir: root.StateDir, quiet: root.Quiet}
	node := ctx.Selected()
	if node == nil {
		return &parsedCLI{usageErr: fmt.Errorf("no command selected; run `jump --help`")}
	}
	target := node.Target.Addr().Interface()
	_, p.skipClient = target.(interface{ noRPCClient() })
	_, p.localAuth = target.(interface{ supportsLocalAuth() })
	p.run = func(env *cmdEnv) error { return ctx.Run(env) }
	return p
}
