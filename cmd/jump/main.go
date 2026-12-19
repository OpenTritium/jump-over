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
	// SIGINT and SIGTERM close connections owned by this process.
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
