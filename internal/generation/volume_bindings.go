package generation

import (
	"cmp"
	"crypto/sha256"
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

// retiredVolumeBindingsDir holds the bindings of generations removed while
// RetiredVolumeBindingsPath could not be read, one record per distinct set.
const retiredVolumeBindingsDir = "/var/lib/katl/volume-bindings.d"

type retiredVolumeBindings struct {
	Bindings []VolumeBinding `json:"bindings"`
	// UnreadGeneration names a removed generation whose bindings are unknown.
	UnreadGeneration string `json:"unreadGeneration,omitempty"`
}

// RecordedVolumeBindings returns every volume binding this node has recorded,
// whichever generation is running: those of its generations and those kept
// from removed ones. A rollback leaves the running generation without bindings
// for storage that still holds data, so anything that erases storage checks
// against these. An error means part of the history could not be read: the
// bindings returned are the rest, and any storage may hold a recorded volume.
func RecordedVolumeBindings(root string) ([]VolumeBinding, error) {
	records := rootedPathUnchecked(root, GenerationRecordsDir)
	var bindings []VolumeBinding
	var unread []error
	entries, err := os.ReadDir(records)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		unread = append(unread, fmt.Errorf("list generations: %w", err))
	}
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
			unread = append(unread, fmt.Errorf("generation %s: %w", entry.Name(), err))
			continue
		}
		bindings = append(bindings, spec.VolumeBindings...)
	}
	// Read after the generations: removal keeps a generation's bindings before
	// it hides the generation, so one removed meanwhile is still found here.
	retired, err := readRetiredVolumeBindings(root, RetiredVolumeBindingsPath)
	if err != nil {
		unread = append(unread, err)
	}
	bindings = append(bindings, retired...)
	kept, err := os.ReadDir(rootedPathUnchecked(root, retiredVolumeBindingsDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		unread = append(unread, fmt.Errorf("list retired volume bindings: %w", err))
	}
	for _, entry := range kept {
		// An interrupted atomic write leaves a hidden temporary file.
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		record, err := readRetiredVolumeBindings(root, filepath.Join(retiredVolumeBindingsDir, entry.Name()))
		if err != nil {
			unread = append(unread, err)
		}
		bindings = append(bindings, record...)
	}
	return uniqueVolumeBindings(bindings), errors.Join(unread...)
}

// keepVolumeBindings records the bindings of a generation that is about to be
// removed. An unreadable record is left as it is, so that erasing storage keeps
// requiring authority, and does not block the removal. Callers hold the boot
// state lock.
func keepVolumeBindings(root string, bindings []VolumeBinding) error {
	if len(bindings) == 0 {
		return nil
	}
	path := RetiredVolumeBindingsPath
	kept, readErr := readRetiredVolumeBindings(root, path)
	merged := uniqueVolumeBindings(append(slices.Clone(kept), bindings...))
	if readErr == nil && slices.Equal(merged, kept) {
		return nil
	}
	record := retiredVolumeBindings{Bindings: merged}
	if readErr != nil {
		path = ""
	}
	return writeRetiredVolumeBindings(root, path, record)
}

// keepUnknownVolumeBindings records that a generation is being removed without
// its bindings having been read, so that erasing storage keeps requiring
// authority. Callers hold the boot state lock.
func keepUnknownVolumeBindings(root, generationID string) error {
	return writeRetiredVolumeBindings(root, "", retiredVolumeBindings{UnreadGeneration: generationID})
}

// writeRetiredVolumeBindings writes record at path, or as its own record under
// retiredVolumeBindingsDir when path is empty.
func writeRetiredVolumeBindings(root, path string, record retiredVolumeBindings) error {
	data, err := marshalRecordEnvelope(VolumeBindingsRecordType, record)
	if err != nil {
		return err
	}
	if path == "" {
		path = filepath.Join(retiredVolumeBindingsDir, fmt.Sprintf("%x.json", sha256.Sum256(data)))
	}
	return persistedrecord.WriteFileAtomic(rootedPathUnchecked(root, path), data, 0o644)
}

func readRetiredVolumeBindings(root, path string) ([]VolumeBinding, error) {
	data, err := os.ReadFile(rootedPathUnchecked(root, path))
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
		return nil, fmt.Errorf("read retired volume bindings %s: %w", path, err)
	}
	if record.UnreadGeneration != "" {
		return record.Bindings, fmt.Errorf("generation %s was removed while its record could not be read", record.UnreadGeneration)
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
