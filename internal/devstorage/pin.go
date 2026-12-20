package devstorage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Pin makes dst hold the bytes src has now, whatever later happens to src's
// path. It clones, then hard links, then copies, so a clone is preferred
// because a later in-place write to src never reaches it. The file at dst is
// read-only unless it is a hard link, which keeps the mode of src. A symbolic
// link at src is resolved first, so dst binds the target's inode. Pin refuses
// to replace an existing dst.
func Pin(src, dst string) error {
	return native.Pin(src, dst)
}

// Pin is the operation of the same name for this backend.
func (s store) Pin(src, dst string) error {
	resolved, err := filepath.EvalSymlinks(src)
	if err != nil {
		return fmt.Errorf("resolve pin source: %w", err)
	}
	in, info, err := openRegular(resolved)
	if err != nil {
		return fmt.Errorf("pin %s: %w", src, err)
	}
	defer in.Close()

	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("pin %s: %s already exists", src, dst)
	}
	// The copy is private to the run, so it can be made read-only.
	mode := info.Mode().Perm() &^ 0o222
	if s.clone {
		if err := publish(dst, mode, func(out *os.File) error { return cloneInto(out, in) }); err == nil {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	// A hard link is not possible across filesystems, and the kernel's
	// protected_hardlinks policy refuses it for files the caller does not own.
	if err := os.Link(resolved, dst); err == nil {
		return nil
	} else if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("pin %s: %s already exists", src, dst)
	}
	return publish(dst, mode, func(out *os.File) error { return copyInto(out, in, info.Size()) })
}
