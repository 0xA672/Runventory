// Command rnv retrieves, inspects and preserves CI run logs.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/0xA672/rnv/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// The first signal cancels the context so cleanup can run gracefully. Once
	// that has happened, stop intercepting: a second Ctrl-C then terminates the
	// process immediately instead of being swallowed while cleanup finishes.
	go func() {
		<-ctx.Done()
		stop()
	}()
	code := cli.RunContext(ctx, os.Args[1:], os.Stdout, os.Stderr)
	// os.Exit skips defers, so restore the default signal disposition first.
	stop()
	os.Exit(code)
}
