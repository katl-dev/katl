package extensionimage

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/pathinventory"
)

// Inventory returns the typed path inventory of the image, which is the form a
// generation persists. Paths are relative to the image root and the root itself
// is omitted, as in pathinventory.Measure.
func (img *Image) Inventory() (pathinventory.Inventory, error) {
	entries, err := img.Entries()
	if err != nil {
		return nil, err
	}
	return inventoryOf(entries)
}

func inventoryOf(entries []Entry) (pathinventory.Inventory, error) {
	inventory := make(pathinventory.Inventory, len(entries))
	for _, entry := range entries {
		if entry.Path == "/" {
			continue
		}
		var value pathinventory.Entry
		switch entry.Type {
		case TypeRegular:
			value.Type = pathinventory.File
		case TypeDirectory:
			value.Type = pathinventory.Directory
		case TypeSymlink:
			value.Type = pathinventory.Symlink
			value.Target = entry.Link
		case TypeFIFO:
			value.Type = pathinventory.FIFO
		case TypeSocket:
			value.Type = pathinventory.Socket
		case TypeBlockDevice:
			value.Type = pathinventory.BlockDevice
		case TypeCharDevice:
			value.Type = pathinventory.CharacterDevice
		default:
			return nil, fmt.Errorf("inventory %s: unsupported entry type %s", entry.Path, entry.Type)
		}
		inventory[strings.TrimPrefix(entry.Path, "/")] = value
	}
	return inventory, nil
}

// LegacyInventory returns the path inventory of the file system in a legacy
// extension image's GPT root partition. It reads under the legacy size limits,
// and Open refuses every partitioned image, so no image that v3 inspection
// accepts can be read under those limits, whatever version its bundle states.
func LegacyInventory(r io.ReaderAt, size int64) (pathinventory.Inventory, error) {
	image, err := OpenLegacy(r, size, legacyLimits())
	if err != nil {
		return nil, err
	}
	return image.Inventory()
}

// MaxMetadataBytes bounds the contents read from one extension metadata file.
const MaxMetadataBytes = 1 << 20

// RejectedError reports a legacy image that LegacyFacts cannot describe: the
// reader rejects its contents, or it holds no usable release record at the path
// for its name. Neither says whether systemd merges the image.
type RejectedError struct{ Err error }

func (e *RejectedError) Error() string { return e.Err.Error() }

func (e *RejectedError) Unwrap() error { return e.Err }

// LegacyFacts reads the inventory and the one record named for the image's
// activation filename. All other file contents are left unread.
func LegacyFacts(r io.ReaderAt, size int64, fileName string, class extensionrecord.Class) (extensionfacts.Image, error) {
	name, err := extensionrecord.ImageName(fileName)
	if err != nil {
		return extensionfacts.Image{}, err
	}
	recordPath, err := extensionrecord.Path(class, name)
	if err != nil {
		return extensionfacts.Image{}, err
	}
	image, err := OpenLegacy(r, size, legacyLimits())
	if err != nil {
		return extensionfacts.Image{}, &RejectedError{err}
	}
	entries, err := image.Entries()
	if err != nil {
		return extensionfacts.Image{}, &RejectedError{err}
	}
	paths, err := inventoryOf(entries)
	if err != nil {
		return extensionfacts.Image{}, &RejectedError{err}
	}
	index := slices.IndexFunc(entries, func(entry Entry) bool { return entry.Path == "/"+recordPath })
	if index < 0 {
		return extensionfacts.Image{}, &RejectedError{fmt.Errorf("missing release record %q", recordPath)}
	}
	entry := entries[index]
	data, err := image.ReadMetadata(entry)
	if err != nil {
		return extensionfacts.Image{}, &RejectedError{err}
	}
	record, err := extensionrecord.ParseAll(data)
	if err != nil {
		return extensionfacts.Image{}, &RejectedError{fmt.Errorf("release record %q: %w", recordPath, err)}
	}
	if len(record) == 0 {
		return extensionfacts.Image{}, &RejectedError{fmt.Errorf("release record %q has no recognized fields", recordPath)}
	}
	return extensionfacts.Image{FileName: fileName, Class: class, Paths: paths, ReleaseRecord: record}, nil
}

// ReadMetadata reads a single regular file under the metadata size limit.
func (img *Image) ReadMetadata(entry Entry) ([]byte, error) {
	if entry.Size > MaxMetadataBytes {
		return nil, &LimitError{Limit: "metadata size", Value: entry.Size, Max: MaxMetadataBytes}
	}
	reader, err := img.Open(entry)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(reader)
}
