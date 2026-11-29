// Package pathinventory describes filesystem entries without following symlinks.
package pathinventory

import (
	"fmt"
	"io/fs"
	"slices"
)

// Inventory maps slash-separated paths relative to an image root to their types.
type Inventory map[string]Entry

const File = "file"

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
			value.Type = "directory"
		case 0:
			value.Type = File
		case fs.ModeSymlink:
			value.Type = "symlink"
			value.Target, err = fs.ReadLink(tree, path)
			if err != nil {
				return err
			}
		case fs.ModeNamedPipe:
			value.Type = "fifo"
		case fs.ModeSocket:
			value.Type = "socket"
		case fs.ModeDevice:
			value.Type = "block-device"
		case fs.ModeDevice | fs.ModeCharDevice:
			value.Type = "character-device"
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
