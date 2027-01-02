// Package extensionsdk owns the contract between the extension SDK image, its
// builder entrypoint and the launcher that runs it.
package extensionsdk

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// Repository is where each release and candidate version publishes the SDK.
	Repository = "ghcr.io/katl-dev/katl/extension-sdk"

	// ContractLabel and ContractVersion identify the argv and mount contract
	// below. A launcher refuses an image that carries any other value.
	ContractLabel   = "dev.katl.extension-sdk.contract"
	ContractVersion = "5"

	// Workspace is where the launcher mounts the author's workspace.
	Workspace = "/workspace"
	// Target is where the launcher mounts, read-only and for test only, the
	// KatlOS image that test checks an extension against.
	Target = "/target"

	// BaselinePath holds the glibc ABI baseline inside the image.
	BaselinePath = "/usr/share/katl/extension-sdk/baseline/x86-64.tsv"

	// Scratch is where the SDK unpacks a source for its build script. The path
	// is fixed so that a compiler that records it builds the same bytes again.
	Scratch = "/tmp/katl-build"

	usage = "new|pin|fetch|stage|compile|build|test NAME [VERSION] [--reset-revision] [--output text|json] [--sdk IMAGE]"
)

var imageReference = regexp.MustCompile("^" + regexp.QuoteMeta(Repository) + "@sha256:[0-9a-f]{64}$")

// IsImage reports whether reference names an SDK image by digest: the SDK
// repository and a full digest, which is the only form that cannot move.
func IsImage(reference string) bool {
	return imageReference.MatchString(reference)
}

// Command is one author command in the SDK's argv, which is
// `new|pin|fetch|stage|compile|build|test NAME [VERSION] [--reset-revision] [--output text|json] [--sdk IMAGE]`.
// fetch and pin use the network and fill the cache. A build is stage, compile
// and build, none with network, and its last phase names the SDK image it runs
// in. It names no host path: test reads its image at Target.
type Command struct {
	Verb          string
	Name          string
	Version       string
	ResetRevision bool
	Output        string
	SDK           string
}

// Parse reads the argv after the entrypoint. new and fetch take only NAME, pin
// requires VERSION and accepts --reset-revision, stage, compile and build take
// an optional VERSION, build also accepts --sdk, and test takes an optional
// VERSION and accepts --output.
func Parse(args []string) (Command, error) {
	var command Command
	var positional []string
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "--reset-revision":
			command.ResetRevision = true
		case arg == "--output":
			i++
			if i == len(args) || (args[i] != "text" && args[i] != "json") {
				return Command{}, errors.New("--output takes text or json")
			}
			command.Output = args[i]
		case arg == "--sdk":
			i++
			if i == len(args) || !IsImage(args[i]) {
				return Command{}, fmt.Errorf("--sdk must name %s@sha256:DIGEST; a tag can move", Repository)
			}
			command.SDK = args[i]
		case strings.HasPrefix(arg, "-"):
			return Command{}, fmt.Errorf("unknown flag %s", arg)
		default:
			positional = append(positional, arg)
		}
	}
	if len(positional) == 0 {
		return Command{}, errors.New("expected " + usage)
	}
	command.Verb, positional = positional[0], positional[1:]
	if len(positional) == 0 {
		return Command{}, fmt.Errorf("%s needs NAME", command.Verb)
	}
	command.Name, positional = positional[0], positional[1:]
	if command.Name != filepath.Base(command.Name) || command.Name == "." || command.Name == ".." {
		return Command{}, fmt.Errorf("extension name %q must be a name, not a path; recipes live in extensions/NAME", command.Name)
	}

	if command.SDK != "" && command.Verb != "build" {
		return Command{}, fmt.Errorf("%s does not take --sdk", command.Verb)
	}

	switch command.Verb {
	case "new", "fetch":
		if len(positional) != 0 || command.ResetRevision || command.Output != "" {
			return Command{}, fmt.Errorf("%s takes only NAME", command.Verb)
		}
	case "pin":
		if len(positional) != 1 || command.Output != "" {
			return Command{}, errors.New("pin takes NAME VERSION")
		}
	case "stage", "compile", "build":
		if len(positional) > 1 || command.ResetRevision || command.Output != "" {
			return Command{}, fmt.Errorf("%s takes NAME [VERSION]", command.Verb)
		}
	case "test":
		if len(positional) > 1 || command.ResetRevision {
			return Command{}, errors.New("test takes NAME [VERSION] [--output text|json]")
		}
	default:
		return Command{}, fmt.Errorf("unknown command %s; expected new, pin, fetch, stage, compile, build or test", command.Verb)
	}
	if len(positional) == 1 {
		command.Version = positional[0]
	}
	return command, nil
}

// Args renders the argv that Parse reads back.
func (c Command) Args() []string {
	args := []string{c.Verb, c.Name}
	if c.Version != "" {
		args = append(args, c.Version)
	}
	if c.ResetRevision {
		args = append(args, "--reset-revision")
	}
	if c.Output != "" {
		args = append(args, "--output", c.Output)
	}
	if c.SDK != "" {
		args = append(args, "--sdk", c.SDK)
	}
	return args
}
