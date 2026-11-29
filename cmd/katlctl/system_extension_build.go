package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"github.com/katl-dev/katl/internal/extensionbuild"
	"github.com/spf13/cobra"
)

const (
	// extensionBuildDirectory holds fetched sources and built layouts at the workspace root.
	extensionBuildDirectory = "_build"

	// Sources are large downloads: bound each attempt and the whole command.
	extensionSourceAttemptTimeout = 10 * time.Minute
	extensionSourceTimeout        = 30 * time.Minute
)

func newSystemExtensionNewCommand(stdout io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "new NAME",
		Short: "Create a recipe and unit skeleton for a new system extension in extensions/NAME",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			directory, err := extensionDirectory(args[0])
			if err != nil {
				return err
			}
			created, err := extensionbuild.New(directory, args[0])
			for _, file := range created {
				fmt.Fprintf(stdout, "created %s\n", file)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "next: edit %s, then run `katlctl system-extension pin %s 1.0.0` and `katlctl system-extension build %s`\n",
				filepath.Join(directory, extensionbuild.RecipeFile), args[0], args[0])
			return nil
		},
	}
}

func newSystemExtensionPinCommand(ctx context.Context, stdout io.Writer) *cobra.Command {
	var resetRevision bool
	cmd := &cobra.Command{
		Use:   "pin NAME VERSION",
		Short: "Write the SHA-256 of each source of a recipe version into the recipe",
		Long: "Download each source of the recipe entry for VERSION and write its SHA-256 into recipe.yaml in place.\n" +
			"Only those digests change, and the entry's revision when --reset-revision is set; comments, annotations\n" +
			"and every other entry stay as written. The command never prompts.",
		Args: cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(ctx, extensionSourceTimeout)
			defer cancel()
			client := &http.Client{Timeout: extensionSourceAttemptTimeout}
			directory, err := extensionDirectory(args[0])
			if err != nil {
				return err
			}
			recipe := filepath.Join(directory, extensionbuild.RecipeFile)
			pinned, err := extensionbuild.PinFile(ctx, client, recipe, args[1], resetRevision)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "pinned %s version %s\n", recipe, args[1])
			for _, source := range pinned {
				state := "unchanged"
				if source.Changed {
					state = "updated"
				}
				fmt.Fprintf(stdout, "  %s sha256:%s (%s)\n", source.Name, source.SHA256, state)
			}
			if resetRevision {
				fmt.Fprintln(stdout, "  revision 1")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&resetRevision, "reset-revision", false, "set the entry's revision to 1, for a new upstream version")
	return cmd
}

func newSystemExtensionBuildCommand(ctx context.Context, stdout io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "build NAME [VERSION]",
		Short: "Build a recipe version into a local OCI layout without running any of its content",
		Long: "Fetch the pinned sources of one recipe version, assemble the sysext from the recipe's install entries and\n" +
			"rootfs usr and opt, assemble a confext from rootfs/etc when it has files, and write the bundle as an OCI\n" +
			"layout. The build is unprivileged, runs no extension code, and needs mkfs.erofs on PATH. VERSION may be\n" +
			"omitted when the recipe lists one version. The build does not check the extension against a target.",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(_ *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(ctx, extensionSourceTimeout)
			defer cancel()
			directory, err := extensionDirectory(args[0])
			if err != nil {
				return err
			}
			request := extensionbuild.BuildRequest{
				Directory:      directory,
				BuildDirectory: extensionBuildDirectory,
				Client:         &http.Client{Timeout: extensionSourceAttemptTimeout},
			}
			if len(args) == 2 {
				request.Version = args[1]
			}
			built, err := extensionbuild.Build(ctx, request)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "built %s %s\n", built.Name, built.Tag)
			fmt.Fprintf(stdout, "  version       %s (revision %d)\n", built.Version, built.Revision)
			fmt.Fprintf(stdout, "  architecture  %s\n", built.Architecture)
			fmt.Fprintf(stdout, "  layout        %s (OCI layout)\n", built.Layout)
			fmt.Fprintf(stdout, "  manifest      %s\n", built.ManifestDigest)
			fmt.Fprintln(stdout, "  check         not run; the extension has not been checked against a target")
			return nil
		},
	}
	return cmd
}

// extensionDirectory resolves an extension's name to its directory under the
// workspace root, which is the current directory.
func extensionDirectory(name string) (string, error) {
	if name == "" || name != filepath.Base(name) || name == "." || name == ".." {
		return "", fmt.Errorf("extension name %q must be a name, not a path; recipes live in extensions/NAME", name)
	}
	return filepath.Join("extensions", name), nil
}
