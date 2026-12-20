package devstorage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// SeedTree makes dst a tree equal to the directory src: the same entries,
// modes, ownership, symbolic links and hard links, with nested subvolumes
// kept as subvolumes. Where src is a btrfs subvolume it is snapshotted, which
// costs the same whatever its size; otherwise each file is cloned or copied.
// An existing dst is replaced once the new tree is complete, so a failure
// leaves nothing new at dst and no half-built tree beside it. dst is a clean
// absolute path, as for Release, because replacing it removes the tree that is
// there; a relative path is never resolved against the working directory.
//
// Entries that are neither regular files, directories nor symbolic links are
// refused. Ownership is set only where it differs from the caller's, so a
// tree owned by other IDs needs the caller to run in the namespace that maps
// them.
func SeedTree(src, dst string) error {
	return native.SeedTree(src, dst)
}

// SeedTree is the operation of the same name for this backend.
func (s store) SeedTree(src, dst string) error {
	if !filepath.IsAbs(dst) || filepath.Clean(dst) != dst || filepath.Dir(dst) == dst {
		return fmt.Errorf("refusing to seed %q: not a clean absolute path below the filesystem root", dst)
	}
	src = filepath.Clean(src)
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", src)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}

	building := tempName(dst, "seed")
	if err := s.seed(src, building, map[inode]string{}); err != nil {
		return abandon(building, err)
	}
	if _, err := os.Lstat(dst); err == nil {
		if err := Release(dst); err != nil {
			return abandon(building, err)
		}
	}
	if err := os.Rename(building, dst); err != nil {
		return abandon(building, err)
	}
	return nil
}

// abandon removes the half-built tree and returns err, joined with the reason
// the tree could not be removed.
func abandon(building string, err error) error {
	return errors.Join(err, Release(building))
}

// inode identifies a file for hard link detection.
type inode struct {
	dev, ino uint64
}

func (s store) seed(src, dst string, links map[inode]string) error {
	if s.clone && isSubvolume(src) {
		if err := snapshot(src, dst); err == nil {
			return s.seedNested(src, dst, links)
		}
		// A failed snapshot creates nothing, so the walk starts clean.
	}

	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	// The directory is made read-only last so that its entries can be created.
	if err := os.Mkdir(dst, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := s.seedEntry(filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name()), links); err != nil {
			return err
		}
	}
	return finishDir(dst, info)
}

// seedNested replaces the empty directories that stand for nested subvolumes
// in a snapshot with snapshots of those subvolumes.
func (s store) seedNested(src, dst string, links map[inode]string) error {
	return filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == src || !entry.IsDir() {
			return nil
		}
		if !isSubvolume(path) {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if err := os.Remove(target); err != nil {
			return err
		}
		if err := s.seed(path, target, links); err != nil {
			return err
		}
		return fs.SkipDir
	})
}

func (s store) seedEntry(src, dst string, links map[inode]string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case info.IsDir():
		return s.seed(src, dst, links)
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.Symlink(target, dst); err != nil {
			return err
		}
		return chownLike(dst, info)
	case info.Mode().IsRegular():
		stat := info.Sys().(*syscall.Stat_t)
		key := inode{uint64(stat.Dev), stat.Ino}
		if first, ok := links[key]; ok && stat.Nlink > 1 {
			return os.Link(first, dst)
		}
		if err := s.CloneFile(src, dst, info.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)); err != nil {
			return err
		}
		if stat.Nlink > 1 {
			links[key] = dst
		}
		return chownLike(dst, info)
	default:
		return fmt.Errorf("unsupported entry %s: only regular files, directories and symbolic links are seeded", src)
	}
}

// finishDir gives a directory built with room to grow the mode and owner of
// its source.
func finishDir(dst string, info os.FileInfo) error {
	if err := chownLike(dst, info); err != nil {
		return err
	}
	return os.Chmod(dst, info.Mode()&(fs.ModePerm|fs.ModeSetgid|fs.ModeSticky))
}

func chownLike(path string, info os.FileInfo) error {
	stat := info.Sys().(*syscall.Stat_t)
	if int(stat.Uid) == os.Getuid() && int(stat.Gid) == os.Getgid() {
		return nil
	}
	return os.Lchown(path, int(stat.Uid), int(stat.Gid))
}
