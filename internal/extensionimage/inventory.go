package extensionimage

import (
	"fmt"
	"io"
	"strings"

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
