package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/katl-dev/katl/internal/extensionbuild"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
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
// author commands: the SDK image runs it, and `katl-extension` and the
// build workflow run the SDK.
func Run(ctx context.Context, c Command, stdout io.Writer) error {
	directory := ExtensionDirectory(c.Name)
	client := &http.Client{Timeout: sourceAttemptTimeout}

	request := extensionbuild.BuildRequest{Directory: directory, Version: c.Version, BuildDirectory: buildDirectory, SDK: c.SDK}

	switch c.Verb {
	case "new":
		created, err := extensionbuild.New(directory, c.Name)
		for _, file := range created {
			fmt.Fprintf(stdout, "created %s\n", file)
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "next: edit %s, then run `katl-extension pin %s 1.0.0`, `%s` and `%s --target IMAGE`\n",
			filepath.Join(directory, extensionbuild.RecipeFile), c.Name, authorCommand("build", c), authorCommand("test", c))
		return nil

	case "pin":
		recipe := filepath.Join(directory, extensionbuild.RecipeFile)
		ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
		defer cancel()
		pinned, err := extensionbuild.PinFile(ctx, client, recipe, c.Version, c.ResetRevision, buildDirectory)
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

	case "fetch":
		ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
		defer cancel()
		return extensionbuild.Fetch(ctx, client, request, stdout)

	case "stage":
		return extensionbuild.Stage(request)

	case "compile":
		recipe, _, err := extensionbuild.ReadEntry(directory, c.Version)
		if err != nil || recipe.Build == nil {
			return err
		}
		if err := requireNoNetwork(net.Interfaces); err != nil {
			return err
		}
		return extensionbuild.Compile(ctx, request, Scratch, stdout)

	case "build":
		targets, err := buildTargets(".")
		if err != nil {
			return err
		}
		request.Targets = targets
		built, err := extensionbuild.Build(ctx, request)
		var missing *systemextensionbundle.TargetFactsError
		if len(targets) == 0 && errors.As(err, &missing) {
			return fmt.Errorf("%w\nname a KatlOS release in targets.newest of %s and run `katl-extension fetch`, so that build has its facts", err, WorkspaceFile)
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "built %s %s\n", built.Name, built.Tag)
		fmt.Fprintf(stdout, "  version       %s (revision %d)\n", built.Version, built.Revision)
		fmt.Fprintf(stdout, "  architecture  %s\n", built.Architecture)
		fmt.Fprintf(stdout, "  layout        %s (OCI layout)\n", built.Layout)
		fmt.Fprintf(stdout, "  manifest      %s\n", built.ManifestDigest)
		fmt.Fprintf(stdout, "  fingerprint   %s\n", built.Fingerprint)
		fmt.Fprintf(stdout, "  sdk           %s\n", built.SDK)
		fmt.Fprintf(stdout, "  sbom          %s %s\n", built.SBOMDigest, built.SBOM)
		for _, target := range targets {
			fmt.Fprintf(stdout, "  inspected     against %s\n", target.Name)
		}
		fmt.Fprintf(stdout, "  check         not run; run `%s --target IMAGE`\n", authorCommand("test", c))
		return nil

	case "test":
		return check(ctx, directory, buildDirectory, Target, c, stdout)
	}
	return fmt.Errorf("unknown command %s", c.Verb)
}

// requireNoNetwork refuses to run a build script where it could reach anything
// but itself, whatever started the SDK.
func requireNoNetwork(interfaces func() ([]net.Interface, error)) error {
	found, err := interfaces()
	if err != nil {
		return fmt.Errorf("check that the build has no network: %w", err)
	}
	for _, i := range found {
		if i.Flags&net.FlagUp != 0 && i.Flags&net.FlagLoopback == 0 {
			return fmt.Errorf("the build script runs only without network, and the interface %s is up; run the SDK's compile command with --network=none", i.Name)
		}
	}
	return nil
}

// The workspace paths that compile sees, and no other: the extension's own
// directory, the sources of the entry being built at SourcesDirectory, and
// CompiledDirectory, the only one a build script can write. stage leaves those
// sources in InputsDirectory.
func ExtensionDirectory(name string) string { return filepath.Join("extensions", name) }

func SourcesDirectory() string { return extensionbuild.SourcesDirectory(buildDirectory) }

func InputsDirectory(name string) string {
	return extensionbuild.InputsDirectory(buildDirectory, name)
}

func CompiledDirectory(name string) string {
	return extensionbuild.CompiledDirectory(buildDirectory, name)
}

// authorCommand is the command line that runs verb for the extension and
// version c names. A new extension has no version to name yet.
func authorCommand(verb string, c Command) string {
	command := "katl-extension " + verb + " " + c.Name
	if c.Version != "" {
		command += " " + c.Version
	}
	return command
}
