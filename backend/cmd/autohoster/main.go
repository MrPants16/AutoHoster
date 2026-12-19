// Command autohoster runs the AutoHoster dashboard, executor and admin tools.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/mrpants16/autohoster/backend/internal/cli"
)

func main() {
	var ctx context.Context
	var stop context.CancelFunc
	ctx, stop = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var code int = cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Environ())
	stop()
	os.Exit(code)
}
