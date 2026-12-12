package configapply

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

const installedManifestPath = "var/lib/katl/install/manifest.json"

// RepairPersistedManifests removes the management block from the installed
// manifest and from every generation manifest written before persisted
// manifests stopped carrying it, and returns the files it rewrote. A manifest
// without the block is left untouched, so a second run writes nothing. The
// edit is on the raw document so a manifest that no longer validates is still
// repaired. Other generation records are not read or changed.
func RepairPersistedManifests(root string) ([]string, error) {
	root = filepath.Clean(root)
	var repaired []string
	var errs []error

	installed := filepath.Join(root, installedManifestPath)
	if changed, err := dropManagementBlock(installed); err != nil {
		errs = append(errs, err)
	} else if changed {
		repaired = append(repaired, installed)
	}

	generationsDir := filepath.Join(root, generation.GenerationRecordsDir)
	entries, err := os.ReadDir(generationsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return repaired, errors.Join(append(errs, err)...)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(generationsDir, entry.Name(), generationManifestName)
		err := generation.WithGenerationLock(root, entry.Name(), func() error {
			changed, err := dropManagementBlock(path)
			if changed {
				repaired = append(repaired, path)
			}
			return err
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	return repaired, errors.Join(errs...)
}

func dropManagementBlock(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		return false, fmt.Errorf("repair %s: %w", path, err)
	}
	node, err := objectField(document, "node")
	if err != nil {
		return false, fmt.Errorf("repair %s: %w", path, err)
	}
	identity, err := objectField(node, "identity")
	if err != nil {
		return false, fmt.Errorf("repair %s: %w", path, err)
	}
	if _, ok := identity["management"]; !ok {
		return false, nil
	}
	delete(identity, "management")
	if err := setObjectField(node, "identity", identity); err != nil {
		return false, err
	}
	if err := setObjectField(document, "node", node); err != nil {
		return false, err
	}
	repaired, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return false, fmt.Errorf("repair %s: %w", path, err)
	}
	repaired = append(bytes.TrimRight(repaired, "\n"), '\n')
	if err := persistedrecord.WriteFileAtomic(path, repaired, 0o644); err != nil {
		return false, fmt.Errorf("repair %s: %w", path, err)
	}
	return true, nil
}

func objectField(object map[string]json.RawMessage, name string) (map[string]json.RawMessage, error) {
	raw, ok := object[name]
	if !ok {
		return nil, nil
	}
	var field map[string]json.RawMessage
	if err := json.Unmarshal(raw, &field); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return field, nil
}

func setObjectField(object map[string]json.RawMessage, name string, field map[string]json.RawMessage) error {
	raw, err := json.Marshal(field)
	if err != nil {
		return err
	}
	object[name] = raw
	return nil
}
