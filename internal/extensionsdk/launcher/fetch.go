package launcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/extensionbuild"
	"github.com/katl-dev/katl/internal/extensionsdk"
)

// Fetch leaves in the engine and the workspace everything that build and test
// need: the SDK image, the facts of each target the workspace names, and the
// sources of every version of the extension name, or of every extension when
// name is empty. It writes a digest into the workspace file where one is
// missing, once every target is verified. With --sdk it writes nothing there.
func (s SDK) Fetch(ctx context.Context, name string, stdout, stderr io.Writer) error {
	names, err := s.recipes(name)
	if err != nil {
		return err
	}
	config, selected, err := s.resolveWorkspace(ctx, stdout)
	if err != nil {
		return err
	}
	engine, err := s.engine()
	if err != nil {
		return err
	}
	if err := s.require(ctx, engine, selected, true, stderr); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "sdk %s\n", selected.image)

	if err := s.targets(ctx, config.Targets, stdout); err != nil {
		return err
	}
	if s.override == "" {
		wrote, err := extensionsdk.RecordDigests(s.workspace, config)
		if err != nil {
			return err
		}
		if wrote {
			fmt.Fprintf(stdout, "wrote digests into %s\n", extensionsdk.WorkspaceFile)
		}
	}

	user, err := s.user(ctx, engine)
	if err != nil {
		return err
	}
	for _, name := range names {
		command := extensionsdk.Command{Verb: "fetch", Name: name}
		if err := s.phase(ctx, engine, user, selected.image, command.Verb, command, stdout, stderr); err != nil {
			return err
		}
	}
	return nil
}

// recipes returns the extension name, or every extension of the workspace.
func (s SDK) recipes(name string) ([]string, error) {
	directory := filepath.Join(s.workspace, filepath.Dir(extensionsdk.ExtensionDirectory("x")))
	if name != "" {
		if _, err := os.Stat(filepath.Join(directory, name, extensionbuild.RecipeFile)); err != nil {
			return nil, fmt.Errorf("no recipe for %s: %w", name, err)
		}
		return []string{name}, nil
	}
	entries, err := os.ReadDir(directory)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		_, err := os.Stat(filepath.Join(directory, entry.Name(), extensionbuild.RecipeFile))
		if errors.Is(err, fs.ErrNotExist) || !entry.IsDir() || strings.HasPrefix(entry.Name(), "-") {
			continue
		}
		if err != nil {
			return nil, err
		}
		names = append(names, entry.Name())
	}
	return names, nil
}

// resolveWorkspace reads the workspace file, creating it as new does when there
// is none, and selects the SDK with the digest that the version's tag names. It
// returns the file's content with that digest.
func (s SDK) resolveWorkspace(ctx context.Context, stdout io.Writer) (extensionsdk.WorkspaceConfig, selection, error) {
	var none extensionsdk.WorkspaceConfig
	config, err := extensionsdk.ReadWorkspaceConfig(s.workspace)
	if err != nil {
		return none, selection{}, err
	}
	if s.override != "" {
		selected, err := s.overridden()
		return config, selected, err
	}

	recorded := config.SDK
	// The tag is looked up even when the file records a digest, so that a
	// digest of another version than the one written is refused.
	selected, err := s.tagged(ctx, recorded.Version, "")
	if err != nil {
		return none, selection{}, err
	}
	if recorded.Digest != "" && recorded.Digest != selected.pin.Digest {
		return none, selection{}, fmt.Errorf("%s: sdk names %s with %s, but the tag %s names %s; remove @%s and run `katl-extension fetch` again",
			extensionsdk.WorkspaceFile, recorded.Version, recorded.Digest, recorded.Version, selected.pin.Digest, recorded.Digest)
	}

	if recorded.Version == "" {
		created, err := extensionsdk.CreateWorkspaceConfig(s.workspace, selected.pin)
		if err != nil {
			return none, selection{}, err
		}
		if !created {
			return none, selection{}, fmt.Errorf("%s names no sdk; add `sdk: %s` to it and run `katl-extension fetch` again", extensionsdk.WorkspaceFile, selected.pin.Version)
		}
		fmt.Fprintf(stdout, "created %s\n", extensionsdk.WorkspaceFile)
	}
	config.SDK = selected.pin
	return config, selected, nil
}

// targets fetches the facts of each target and sets its digest.
func (s SDK) targets(ctx context.Context, targets []extensionsdk.TargetPin, stdout io.Writer) error {
	if len(targets) == 0 {
		fmt.Fprintf(stdout, "%s names no targets\n", extensionsdk.WorkspaceFile)
		return nil
	}
	root, err := os.OpenRoot(s.workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := s.directory(root, extensionsdk.TargetsDirectory, true); err != nil {
		return err
	}
	for i, target := range targets {
		digest, flavours, err := extensionsdk.FetchTarget(ctx, s.client, s.workspace, target)
		if err != nil {
			return err
		}
		targets[i].Digest = digest
		fmt.Fprintf(stdout, "target %s v%s (%s) facts %s\n", target.Name, target.Version, strings.Join(flavours, ", "), digest)
	}
	return nil
}
