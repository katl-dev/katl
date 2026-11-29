package extensionimage

import (
	"fmt"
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
