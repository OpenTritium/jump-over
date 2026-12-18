package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/alecthomas/kong"
)

// rootCmd is the Kong model of the CLI. Parsing is separate from execution.
type rootCmd struct {
	StateDir string `help:"State directory holding the daemon socket and auth state (default $JUMPOVER_STATE_DIR or the platform config dir)."`

	JSON  bool `default:"true" negatable:"" help:"Structured JSON output (default true); --json=false selects human-readable text."`
	Quiet bool `help:"Suppress informational notes on stderr."`

	Login     loginCmd         `cmd:"" help:"Login with username/password; interactive, password never on argv."`
	Auth      authCmd          `cmd:"" help:"Auth status, logout and legacy state import."`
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
	Daemon    daemonCmd        `cmd:"" help:"Run the local daemon directly."`
	Mcp       mcpCmd           `cmd:"" help:"MCP server commands."`
}

type mcpCmd struct {
	Serve mcpServeCmd `cmd:"" help:"Run the MCP stdio server."`
}

type mcpServeCmd struct {
	StateDirOverride string `help:"State directory override for the MCP server."`
}

// parsedCLI carries the selected command; Kong parsing is separate from
// execution so tests can build command trees without running anything.
type parsedCLI struct {
	help     bool
	json     bool
	quiet    bool
	stateDir string
	run      func(*cmdEnv) error
	runName  string
	serveCmd *mcpServeCmd
	usageErr error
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
		kong.Description("JumpServer CLI and MCP adapter; all state lives in the local daemon."),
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

// selectCommand maps the active Kong command path to its Run method.
func selectCommand(root *rootCmd, ctx *kong.Context) *parsedCLI {
	p := &parsedCLI{json: root.JSON, stateDir: root.StateDir, quiet: root.Quiet}
	var cmdPath []string
	for _, seg := range ctx.Path {
		if seg.Command != nil && seg.Command.Name != "" {
			cmdPath = append(cmdPath, seg.Command.Name)
		}
	}
	switch strings.Join(cmdPath, " ") {
	case "login":
		p.run, p.runName = root.Login.Run, "login"
	case "auth status":
		p.run, p.runName = root.Auth.Status.Run, "auth status"
	case "auth logout":
		p.run, p.runName = root.Auth.Logout.Run, "auth logout"
	case "auth import":
		p.run, p.runName = root.Auth.Import.Run, "auth import"
	case "auth":
		p.run, p.runName = authHelp, "auth"
	case "assets":
		p.run, p.runName = root.Assets.Run, "assets"
	case "open":
		p.run, p.runName = root.Open.Run, "open"
	case "sessions":
		p.run, p.runName = root.Sessions.Run, "sessions"
	case "status":
		p.run, p.runName = root.Status.Run, "status"
	case "close":
		p.run, p.runName = root.Close.Run, "close"
	case "run":
		p.run, p.runName = root.Run.Run, "run"
	case "input":
		p.run, p.runName = root.Input.Run, "input"
	case "resize":
		p.run, p.runName = root.Resize.Run, "resize"
	case "interrupt":
		p.run, p.runName = root.Interrupt.Run, "interrupt"
	case "cancel":
		p.run, p.runName = root.Cancel.Run, "cancel"
	case "read":
		p.run, p.runName = root.Read.Run, "read"
	case "wait":
		p.run, p.runName = root.Wait.Run, "wait"
	case "watch":
		p.run, p.runName = root.Watch.Run, "watch"
	case "fs ls":
		p.run, p.runName = root.Fs.List.Run, "fs ls"
	case "fs stat":
		p.run, p.runName = root.Fs.Stat.Run, "fs stat"
	case "fs get":
		p.run, p.runName = root.Fs.Get.Run, "fs get"
	case "fs put":
		p.run, p.runName = root.Fs.Put.Run, "fs put"
	case "fs mkdir":
		p.run, p.runName = root.Fs.Mkdir.Run, "fs mkdir"
	case "fs mv":
		p.run, p.runName = root.Fs.Move.Run, "fs mv"
	case "fs rm":
		p.run, p.runName = root.Fs.Remove.Run, "fs rm"
	case "daemon":
		p.run, p.runName = root.Daemon.Run, "daemon"
	case "mcp serve":
		p.serveCmd = &root.Mcp.Serve
	default:
		return &parsedCLI{usageErr: fmt.Errorf("no command selected; run `jump --help`")}
	}
	return p
}
