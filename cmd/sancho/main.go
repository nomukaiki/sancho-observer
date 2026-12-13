// Command sancho is the Sancho command-line client: sign in, read the analytics the Sancho
// MCP server offers, and create ingest tokens straight into a secret store. See docs/cli.md
// and ADR 0021.
package main

import (
	"context"
	"os"
	"os/signal"

	"github.com/nomukaiki/sancho-observer/pkg/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := cli.Run(ctx, cli.SystemEnv(), os.Args[1:])
	stop()
	os.Exit(code)
}
