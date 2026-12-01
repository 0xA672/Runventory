// Command rnv retrieves, inspects and preserves CI run logs.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/runventory/rnv/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(cli.RunContext(ctx, os.Args[1:], os.Stdout, os.Stderr))
}
