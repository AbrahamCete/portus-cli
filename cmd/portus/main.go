package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/AbrahamCete/portus-cli/internal/cli"
	"github.com/AbrahamCete/portus-cli/internal/mcp"
	"github.com/AbrahamCete/portus-cli/internal/portus"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var opts []portus.Option
	if u := os.Getenv("PORTUS_BASE_URL"); u != "" {
		opts = append(opts, portus.WithPortusBaseURL(u))
	}
	if u := os.Getenv("PORTUS_SIMO_BASE_URL"); u != "" {
		opts = append(opts, portus.WithSimoBaseURL(u))
	}

	app := &cli.App{
		Version: version,
		Client:  portus.NewClient(opts...),
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		RunMCP: func(ctx context.Context, client *portus.Client, in io.Reader, out io.Writer) error {
			return mcp.ServeStdio(ctx, client, version, in, out)
		},
	}
	os.Exit(app.Run(ctx, os.Args[1:]))
}
