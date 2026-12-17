package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/AbrahamCete/portus-cli/internal/cli"
	"github.com/AbrahamCete/portus-cli/internal/mcp"
	"github.com/AbrahamCete/portus-cli/internal/portus"
)

var version = "dev"

func resolveVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return "dev"
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var opts []portus.Option
	var configErr error
	if raw := os.Getenv("PORTUS_BASE_URL"); raw != "" {
		u, err := portus.ValidateBaseURL("PORTUS_BASE_URL", raw, true)
		if err != nil {
			configErr = err
		} else {
			opts = append(opts, portus.WithPortusBaseURL(u))
		}
	}
	if raw := os.Getenv("PORTUS_SIMO_BASE_URL"); raw != "" && configErr == nil {
		u, err := portus.ValidateBaseURL("PORTUS_SIMO_BASE_URL", raw, true)
		if err != nil {
			configErr = err
		} else {
			opts = append(opts, portus.WithSimoBaseURL(u))
		}
	}

	resolvedVersion := resolveVersion()
	app := &cli.App{
		Version:   resolvedVersion,
		Client:    portus.NewClient(opts...),
		ConfigErr: configErr,
		Stdin:     os.Stdin,
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
		RunMCP: func(ctx context.Context, client *portus.Client, in io.Reader, out io.Writer) error {
			return mcp.ServeStdio(ctx, client, resolvedVersion, in, out)
		},
	}
	os.Exit(app.Run(ctx, os.Args[1:]))
}
