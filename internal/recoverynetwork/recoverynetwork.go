// Package recoverynetwork gives a node a network configuration when its
// selected generation's configuration is not in effect, so that the node stays
// reachable and its operator can read why activation failed.
// docs/internal/boot-health-semantics.md#recovery-network states which
// configuration a failed activation falls back to. The files it writes come
// from the generation's own rendered confext or from networkdconfig's default,
// which the installer also uses; nothing here renders network configuration.
package recoverynetwork

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/networkdconfig"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

const (
	Dir              = "run/katl/recovery-network"
	StatePath        = Dir + "/state.json"
	SourceGeneration = "generation"
	SourceDefault    = "default"
)

// runtimeNetworkDir is where networkd reads runtime configuration, relative to
// the root.
const runtimeNetworkDir = "run/systemd/network"

type State struct {
	Source       string   `json:"source"`
	GenerationID string   `json:"generationID,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	Files        []string `json:"files"` // relative to /run/systemd/network
}

type entry struct {
	rel     string
	link    string // symlink target; empty for a regular file
	content []byte
}

// Apply writes the recovery network configuration below root and records it.
// It prefers the selected generation's own networkd files, copied after the
// digest check that activation applies, and falls back to Katl's DHCP default.
// It returns an error only when the default itself cannot be written.
func Apply(root, commandLine string) (State, error) {
	if previous, ok, err := Read(root); err == nil && ok {
		removeFiles(root, previous.Files)
	}

	id, err := generation.SelectedGenerationFromCommandLine(commandLine)
	if err == nil {
		var files []string
		files, err = copyGeneration(root, id)
		if err == nil {
			return writeState(root, State{Source: SourceGeneration, GenerationID: id, Files: files})
		}
	}
	state := State{Source: SourceDefault, GenerationID: id, Reason: err.Error()}
	file := path.Base(networkdconfig.DefaultPath)
	if err := writeEntries(root, []entry{{rel: file, content: []byte(networkdconfig.DefaultContent)}}); err != nil {
		return State{}, fmt.Errorf("write default recovery network: %w", err)
	}
	state.Files = []string{file}
	return writeState(root, state)
}

// Clear removes the files the recorded state lists and the state itself. It
// does not reload networkd.
func Clear(root string) error {
	state, ok, err := Read(root)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	removeFiles(root, state.Files)
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(StatePath))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove recovery network state: %w", err)
	}
	// The directory is ours alone; leave it only if something unexpected is in it.
	_ = os.Remove(filepath.Join(root, filepath.FromSlash(Dir)))
	return nil
}

// Read returns the recorded state, and false when no recovery network is active.
func Read(root string) (State, bool, error) {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(StatePath)))
	if errors.Is(err, fs.ErrNotExist) {
		return State{}, false, nil
	}
	if err != nil {
		return State{}, false, fmt.Errorf("read recovery network state: %w", err)
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return State{}, false, fmt.Errorf("decode recovery network state: %w", err)
	}
	return state, true, nil
}

func (s State) Description() string {
	if s.Source == SourceGeneration {
		return fmt.Sprintf("The node is on its recovery network: the network configuration of generation %s, applied without the rest of the generation", s.GenerationID)
	}
	return fmt.Sprintf("The node is on its recovery network: DHCP on physical Ethernet links, because the network configuration of generation %s could not be verified (%s). If the node normally uses a static address, read its current address from the node console and pass it with --endpoint", s.GenerationID, s.Reason)
}

func copyGeneration(root, id string) ([]string, error) {
	confexts, err := generation.VerifiedConfextRoots(root, id)
	if err != nil {
		return nil, err
	}

	var entries []entry
	seen := map[string]struct{}{}
	hasUnit := false
	for _, confext := range confexts {
		found, err := readNetworkDir(filepath.Join(confext, filepath.FromSlash(strings.TrimPrefix(networkdconfig.Directory, "/"))))
		if err != nil {
			return nil, err
		}
		for _, e := range found {
			if _, dup := seen[e.rel]; dup {
				return nil, fmt.Errorf("confexts both supply %s/%s", networkdconfig.Directory, e.rel)
			}
			seen[e.rel] = struct{}{}
			if networkdconfig.IsNetworkUnitPath(networkdconfig.Directory + "/" + e.rel) {
				hasUnit = true
			}
			entries = append(entries, e)
		}
	}
	if !hasUnit {
		return nil, fmt.Errorf("generation %s has no %s .network unit", id, networkdconfig.Directory)
	}

	if err := writeEntries(root, entries); err != nil {
		return nil, err
	}
	files := make([]string, 0, len(entries))
	for _, e := range entries {
		files = append(files, e.rel)
	}
	return files, nil
}

// readNetworkDir reads a confext's networkd directory. A confext without one
// contributes nothing.
func readNetworkDir(dir string) ([]entry, error) {
	var entries []entry
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipAll
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if err := networkdconfig.ValidatePath(networkdconfig.Directory + "/" + rel); err != nil {
			return err
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			entries = append(entries, entry{rel: rel, link: target})
		case d.Type().IsRegular():
			content, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			entries = append(entries, entry{rel: rel, content: content})
		default:
			return fmt.Errorf("%s/%s is neither a regular file nor a symbolic link", networkdconfig.Directory, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// writeEntries writes entries below root, removing what it wrote if any entry
// fails.
func writeEntries(root string, entries []entry) error {
	base := filepath.Join(root, filepath.FromSlash(runtimeNetworkDir))
	var written []string
	for _, e := range entries {
		target := filepath.Join(base, filepath.FromSlash(e.rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			removeFiles(root, written)
			return err
		}
		var err error
		if e.link != "" {
			if err = os.Remove(target); err != nil && errors.Is(err, fs.ErrNotExist) {
				err = nil
			}
			if err == nil {
				err = os.Symlink(e.link, target)
			}
		} else {
			err = persistedrecord.WriteFileAtomic(target, e.content, 0o644)
		}
		if err != nil {
			removeFiles(root, written)
			return fmt.Errorf("write %s: %w", e.rel, err)
		}
		written = append(written, e.rel)
	}
	return nil
}

// removeFiles removes the listed files below /run/systemd/network, then the
// drop-in directories they leave empty.
func removeFiles(root string, files []string) {
	base := filepath.Join(root, filepath.FromSlash(runtimeNetworkDir))
	dirs := map[string]struct{}{}
	for _, rel := range files {
		// The list is read back from state.json; never act outside base.
		if !filepath.IsLocal(filepath.FromSlash(rel)) {
			continue
		}
		target := filepath.Join(base, filepath.FromSlash(rel))
		_ = os.Remove(target)
		if dir := filepath.Dir(target); dir != base {
			dirs[dir] = struct{}{}
		}
	}
	for _, dir := range slices.Sorted(func(yield func(string) bool) {
		for d := range dirs {
			if !yield(d) {
				return
			}
		}
	}) {
		_ = os.Remove(dir)
	}
}

func writeState(root string, state State) (State, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return State{}, err
	}
	if err := persistedrecord.WriteFileAtomic(filepath.Join(root, filepath.FromSlash(StatePath)), append(data, '\n'), 0o644); err != nil {
		return State{}, fmt.Errorf("write recovery network state: %w", err)
	}
	return state, nil
}
