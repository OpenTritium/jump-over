// Package main is the jump binary entrypoint.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/OpenTritium/jump-over/internal/cli"
)

func main() {
	// Signal context: Ctrl-C and SIGTERM cancel in-flight CLI work. Daemon
	// and MCP serve commands own their shutdown semantics on top of this.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	status, err := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "jump:", err)
	}
	if status < 0 || status > 255 {
		status = 1
	}
	os.Exit(status)
}
