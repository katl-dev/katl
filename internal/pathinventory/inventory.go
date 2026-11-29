// Package pathinventory describes filesystem entries without following symlinks.
package pathinventory

import (
	"fmt"
	"io/fs"
	"slices"
)

// Inventory maps slash-separated paths relative to an image root to their types.
type Inventory map[string]Entry

// The entry types an inventory records.
const (
	File            = "file"
	Directory       = "directory"
	Symlink         = "symlink"
	FIFO            = "fifo"
	Socket          = "socket"
	BlockDevice     = "block-device"
	CharacterDevice = "character-device"
)

type Entry struct {
	Type   string `json:"type"`
	Target string `json:"target,omitempty"`
}

// Measure records a tree as it will appear in the image. Excluded paths are
// literal root-relative entries that the packer will omit.
func Measure(tree fs.FS, excluded ...string) (Inventory, error) {
	inventory := make(Inventory)
	err := fs.WalkDir(tree, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		if slices.Contains(excluded, path) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		var value Entry
		switch entry.Type() {
		case fs.ModeDir:
			value.Type = Directory
		case 0:
			value.Type = File
		case fs.ModeSymlink:
			value.Type = Symlink
			value.Target, err = fs.ReadLink(tree, path)
			if err != nil {
				return err
			}
		case fs.ModeNamedPipe:
			value.Type = FIFO
		case fs.ModeSocket:
			value.Type = Socket
		case fs.ModeDevice:
			value.Type = BlockDevice
		case fs.ModeDevice | fs.ModeCharDevice:
			value.Type = CharacterDevice
		default:
			return fmt.Errorf("inventory %s: unsupported entry type %s", path, entry.Type())
		}
		inventory[path] = value
		return nil
	})
	if err != nil {
		return nil, err
	}
	return inventory, nil
}
