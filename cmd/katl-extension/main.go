// Command katl-extension is what the author of a KatlOS system extension runs:
// it creates, pins, builds, checks and publishes extensions.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "katl-extension: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cmd := newCommand(ctx, stdout, stderr)
	cmd.SetArgs(args)
	return cmd.Execute()
}

func newCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "katl-extension",
		Short:         "Author and publish KatlOS system extensions",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(command *cobra.Command, _ []string) error {
			return command.Help()
		},
	}
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	cmd.Version = fmt.Sprintf("version=%s commit=%s date=%s", version, commit, date)
	cmd.Flags().Bool("version", false, "print katl-extension version")
	cmd.SetVersionTemplate("katl-extension {{.Version}}\n")
	cmd.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print katl-extension version",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(stdout, "katl-extension version=%s commit=%s date=%s\n", version, commit, date)
			return err
		},
	})
	cmd.AddCommand(newAuthorCommands(ctx, stdout, stderr)...)
	cmd.AddCommand(newPublishCommand(ctx, stdout))
	return cmd
}
