package extensionsdk

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"github.com/katl-dev/katl/internal/extensionbuild"
)

const (
	// buildDirectory holds fetched sources and built layouts at the workspace root.
	buildDirectory = "_build"

	// Sources are large downloads: bound each attempt and the whole command.
	sourceAttemptTimeout = 10 * time.Minute
	sourceTimeout        = 30 * time.Minute
)

// Run executes one author command against the workspace in the current
// directory and reports to stdout. It is the only implementation of the
// author commands: the SDK image runs it, and `katlctl` and the build
// workflow run the SDK.
func Run(ctx context.Context, c Command, stdout io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	directory := filepath.Join("extensions", c.Name)
	client := &http.Client{Timeout: sourceAttemptTimeout}

	switch c.Verb {
	case "new":
		created, err := extensionbuild.New(directory, c.Name)
		for _, file := range created {
			fmt.Fprintf(stdout, "created %s\n", file)
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "next: edit %s, then run `katlctl system-extension pin %s 1.0.0`, `%s` and `%s --target IMAGE`\n",
			filepath.Join(directory, extensionbuild.RecipeFile), c.Name, authorCommand("build", c), authorCommand("test", c))
		return nil

	case "pin":
		recipe := filepath.Join(directory, extensionbuild.RecipeFile)
		pinned, err := extensionbuild.PinFile(ctx, client, recipe, c.Version, c.ResetRevision)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "pinned %s version %s\n", recipe, c.Version)
		for _, source := range pinned {
			state := "unchanged"
			if source.Changed {
				state = "updated"
			}
			fmt.Fprintf(stdout, "  %s sha256:%s (%s)\n", source.Name, source.SHA256, state)
		}
		if c.ResetRevision {
			fmt.Fprintln(stdout, "  revision 1")
		}
		return nil

	case "build":
		built, err := extensionbuild.Build(ctx, extensionbuild.BuildRequest{
			Directory:      directory,
			Version:        c.Version,
			BuildDirectory: buildDirectory,
			Client:         client,
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "built %s %s\n", built.Name, built.Tag)
		fmt.Fprintf(stdout, "  version       %s (revision %d)\n", built.Version, built.Revision)
		fmt.Fprintf(stdout, "  architecture  %s\n", built.Architecture)
		fmt.Fprintf(stdout, "  layout        %s (OCI layout)\n", built.Layout)
		fmt.Fprintf(stdout, "  manifest      %s\n", built.ManifestDigest)
		fmt.Fprintf(stdout, "  sbom          %s %s\n", built.SBOMDigest, built.SBOM)
		fmt.Fprintf(stdout, "  check         not run; run `%s --target IMAGE`\n", authorCommand("test", c))
		return nil

	case "test":
		return check(ctx, directory, buildDirectory, Target, c, stdout)
	}
	return fmt.Errorf("unknown command %s", c.Verb)
}

// authorCommand is the command line that runs verb for the extension and
// version c names. A new extension has no version to name yet.
func authorCommand(verb string, c Command) string {
	command := "katlctl system-extension " + verb + " " + c.Name
	if c.Version != "" {
		command += " " + c.Version
	}
	return command
}
