package generation

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/persistedrecord"
)

// RetiredVolumeBindingsPath holds the volume bindings of removed generations.
const RetiredVolumeBindingsPath = "/var/lib/katl/volume-bindings.json"

type retiredVolumeBindings struct {
	Bindings []VolumeBinding `json:"bindings"`
}

// RecordedVolumeBindings returns every volume binding this node has recorded,
// whichever generation is running: those of its generations and those kept
// from removed ones. A rollback leaves the running generation without bindings
// for storage that still holds data, so anything that erases storage checks
// against these.
func RecordedVolumeBindings(root string) ([]VolumeBinding, error) {
	records := rootedPathUnchecked(root, GenerationRecordsDir)
	entries, err := os.ReadDir(records)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("list generations: %w", err)
	}
	var bindings []VolumeBinding
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		spec, _, _, err := readGenerationMetadata(filepath.Join(records, entry.Name()))
		// A candidate that has no spec yet records nothing.
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("generation %s: %w", entry.Name(), err)
		}
		bindings = append(bindings, spec.VolumeBindings...)
	}
	// Read after the generations: removal keeps a generation's bindings before
	// it hides the generation, so one removed meanwhile is still found here.
	retired, err := readRetiredVolumeBindings(root)
	if err != nil {
		return nil, err
	}
	return uniqueVolumeBindings(append(bindings, retired...)), nil
}

// keepVolumeBindings records the bindings of a generation that is about to be
// removed. Callers hold the boot state lock.
func keepVolumeBindings(root string, bindings []VolumeBinding) error {
	if len(bindings) == 0 {
		return nil
	}
	kept, err := readRetiredVolumeBindings(root)
	if err != nil {
		return err
	}
	merged := uniqueVolumeBindings(append(slices.Clone(kept), bindings...))
	if slices.Equal(merged, kept) {
		return nil
	}
	data, err := marshalRecordEnvelope(VolumeBindingsRecordType, retiredVolumeBindings{Bindings: merged})
	if err != nil {
		return err
	}
	return persistedrecord.WriteFileAtomic(rootedPathUnchecked(root, RetiredVolumeBindingsPath), data, 0o644)
}

func readRetiredVolumeBindings(root string) ([]VolumeBinding, error) {
	data, err := os.ReadFile(rootedPathUnchecked(root, RetiredVolumeBindingsPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read retired volume bindings: %w", err)
	}
	record, ok, err := decodeRecordEnvelope[retiredVolumeBindings](data, VolumeBindingsRecordType)
	if err == nil && !ok {
		err = errors.New("not a persisted record")
	}
	if err != nil {
		return nil, fmt.Errorf("read retired volume bindings %s: %w", RetiredVolumeBindingsPath, err)
	}
	return record.Bindings, nil
}

func uniqueVolumeBindings(bindings []VolumeBinding) []VolumeBinding {
	slices.SortFunc(bindings, func(a, b VolumeBinding) int {
		return cmp.Or(
			strings.Compare(a.Name, b.Name),
			strings.Compare(a.PartitionUUID, b.PartitionUUID),
			strings.Compare(a.FilesystemUUID, b.FilesystemUUID),
		)
	})
	return slices.Compact(bindings)
}
