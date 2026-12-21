package devstorage

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// SeedRoot creates the storage root dst from the root src, so that work run
// against dst starts with src's caches and tools and cannot change src. dst
// must not exist, and Katl never releases a root it did not create. Where the
// filesystem shares blocks, dst is a snapshot, with the nested subvolumes of
// mkosi's image cache, or a clone of each file; otherwise dst is an empty
// root, which a build fills from nothing. log receives the message of a wait
// for src's cache lock.
func SeedRoot(src, dst string, log io.Writer) error {
	return native.SeedRoot(src, dst, log)
}

// SeedRoot is the operation of the same name for this backend.
func (s store) SeedRoot(src, dst string, log io.Writer) error {
	if !filepath.IsAbs(dst) || filepath.Clean(dst) != dst || filepath.Dir(dst) == dst {
		return fmt.Errorf("refusing to seed root %q: not a clean absolute path below the filesystem root", dst)
	}
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("refusing to seed root %s: it exists", dst)
	}
	if info, err := os.Stat(src); err != nil || !info.IsDir() {
		return fmt.Errorf("source root %s is not a directory: %v", src, err)
	}

	if !s.cheap(src) {
		return makeRoot(dst)
	}
	// Seeding must see the caches whole, between two builds' publications.
	lock, err := Acquire(filepath.Join(src, "mkosi", cacheLockName), "seeding the root "+dst, log)
	if err != nil {
		return err
	}
	err = s.SeedTree(src, dst)
	if err = errors.Join(err, lock.Release()); err != nil {
		return err
	}

	// Builds that were running when the root was seeded left checkouts and
	// retired entries that nothing will ever collect.
	for _, name := range []string{checkoutsName, retiredName} {
		if err := Release(filepath.Join(dst, "mkosi", name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return errors.Join(err, Release(dst))
		}
	}
	return nil
}
