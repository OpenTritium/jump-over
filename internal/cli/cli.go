package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/mcpserve"
	"github.com/OpenTritium/jump-over/internal/rpc"
)

// Exit-status conventions (main maps these to process exit codes):
// 0 success; 1 general failure; 2 usage; 3 authentication required or login
// challenge pending; 4 remote operation failed / non-zero remote exit;
// 5 session closed or shell context reset; 6 daemon unreachable.

const (
	exitSuccess       = 0
	exitFailure       = 1
	exitUsage         = 2
	exitAuth          = 3
	exitOperationFail = 4
	exitContextReset  = 5
	exitDaemonDown    = 6
)

// Run executes one CLI invocation; args excludes the program name. Returns
// the process exit status alongside any error.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
	parsed := parseArgs(args, stdout, stderr)
	if parsed.usageErr != nil {
		return exitUsage, parsed.usageErr
	}
	if parsed.help {
		return exitSuccess, nil
	}
	if parsed.serveCmd != nil {
		// MCP serve never emits CLI JSON envelopes on stdout; the stdio
		// transport owns stdout.
		cfg, err := config.New(parsed.stateDir)
		if err != nil {
			return exitFailure, fmt.Errorf("invalid state directory: %w", err)
		}
		if err := mcpserve.Run(ctx, cfg, parsed.serveCmd.StateDirOverride); err != nil {
			return exitFailure, err
		}
		return exitSuccess, nil
	}
	if parsed.run == nil {
		return exitUsage, fmt.Errorf("no command selected")
	}
	cfg, err := config.New(parsed.stateDir)
	if err != nil {
		return exitFailure, fmt.Errorf("invalid state directory: %w", err)
	}
	env := &cmdEnv{
		ctx:    ctx,
		cfg:    cfg,
		client: rpc.NewClient(cfg),
		stdout: stdout,
		stderr: stderr,
		json:   parsed.json,
		quiet:  parsed.quiet,
	}
	if err := parsed.run(env); err != nil {
		return classify(err)
	}
	return exitSuccess, nil
}

type cmdEnv struct {
	ctx    context.Context
	cfg    config.Config
	client *rpc.Client
	stdout io.Writer
	stderr io.Writer
	json   bool
	quiet  bool
}

// emit writes the structured (or human) representation of a value. Structured
// output is a single indented JSON object.
func (c *cmdEnv) emit(v any) error {
	if !c.json {
		return c.emitHuman(v)
	}
	enc := json.NewEncoder(c.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// emitLine writes one compact JSON line for NDJSON streams.
func (c *cmdEnv) emitLine(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal output: %w", err)
	}
	_, err = c.stdout.Write(append(b, '\n'))
	return err
}

func (c *cmdEnv) printf(format string, args ...any) {
	if c.quiet {
		return
	}
	fmt.Fprintf(c.stderr, format+"\n", args...)
}
