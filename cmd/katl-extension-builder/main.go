// Command katl-extension-builder is the entrypoint of the extension SDK
// image. It runs one author command, `new|pin|build|test NAME [VERSION]
// [--reset-revision] [--output text|json]`, against the workspace in the
// current directory.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"

	"github.com/katl-dev/katl/internal/extensionsdk"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "katl-extension-builder:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	command, err := extensionsdk.Parse(args)
	if err != nil {
		return err
	}
	return extensionsdk.Run(ctx, command, stdout)
}
