// Package extensionsdk owns the contract between the extension SDK image, its
// builder entrypoint and the launcher that runs it.
package extensionsdk

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

const (
	// Repository is where each release and candidate version publishes the SDK.
	Repository = "ghcr.io/katl-dev/katl/extension-sdk"

	// ContractLabel and ContractVersion identify the argv and mount contract
	// below. A launcher refuses an image that carries any other value.
	ContractLabel   = "dev.katl.extension-sdk.contract"
	ContractVersion = "1"

	// Workspace is where the launcher mounts the author's workspace.
	Workspace = "/workspace"

	// BaselinePath holds the glibc ABI baseline inside the image.
	BaselinePath = "/usr/share/katl/extension-sdk/baseline/x86-64.tsv"
)

// Command is one author command in the SDK's argv, which is
// `new|pin|build NAME [VERSION] [--reset-revision]`.
type Command struct {
	Verb          string
	Name          string
	Version       string
	ResetRevision bool
}

// Parse reads the argv after the entrypoint. new takes only NAME, pin
// requires VERSION and accepts --reset-revision, and build takes an
// optional VERSION.
func Parse(args []string) (Command, error) {
	var command Command
	var positional []string
	for _, arg := range args {
		switch {
		case arg == "--reset-revision":
			command.ResetRevision = true
		case strings.HasPrefix(arg, "-"):
			return Command{}, fmt.Errorf("unknown flag %s", arg)
		default:
			positional = append(positional, arg)
		}
	}
	if len(positional) == 0 {
		return Command{}, errors.New("expected new|pin|build NAME [VERSION] [--reset-revision]")
	}
	command.Verb, positional = positional[0], positional[1:]
	if len(positional) == 0 {
		return Command{}, fmt.Errorf("%s needs NAME", command.Verb)
	}
	command.Name, positional = positional[0], positional[1:]
	if command.Name != filepath.Base(command.Name) || command.Name == "." || command.Name == ".." {
		return Command{}, fmt.Errorf("extension name %q must be a name, not a path; recipes live in extensions/NAME", command.Name)
	}

	switch command.Verb {
	case "new":
		if len(positional) != 0 || command.ResetRevision {
			return Command{}, errors.New("new takes only NAME")
		}
	case "pin":
		if len(positional) != 1 {
			return Command{}, errors.New("pin takes NAME VERSION")
		}
	case "build":
		if len(positional) > 1 || command.ResetRevision {
			return Command{}, errors.New("build takes NAME [VERSION]")
		}
	default:
		return Command{}, fmt.Errorf("unknown command %s; expected new, pin or build", command.Verb)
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
	return args
}
