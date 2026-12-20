package devstorage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// LeftoverError reports that Release left entries behind.
type LeftoverError struct {
	Root string
	// Paths are some of the entries still present under Root.
	Paths []string
}

func (e *LeftoverError) Error() string {
	return fmt.Sprintf("could not remove %s; still present: %s", e.Root, strings.Join(e.Paths, ", "))
}

const maxLeftovers = 5

// Release removes the directory dir and everything under it, including
// read-only directories, read-only btrfs snapshots and nested subvolumes. A
// subvolume is deleted in one step where the host allows it and is emptied
// and removed otherwise. It does not follow symbolic links, refuses a tree
// that holds a mount point because deleting one deletes the contents of the
// filesystem mounted there, and succeeds only when dir is gone. A directory
// that does not exist is already released.
//
// Release names the directory by a clean absolute path and never resolves a
// relative one against the working directory, which would turn an empty or
// dot-dot operand into the directory the caller stands in. Symbolic links in
// the parents of dir are resolved before anything is checked or removed,
// because the mount table names real paths and a link would hide a mount
// from it. A removal never descends into a directory on another device unless
// it is a nested subvolume of the same btrfs filesystem.
//
// Release runs in the caller's user namespace, so it cannot remove files that
// belong to IDs the caller does not map. It reports those as a
// *LeftoverError; the build namespace of scripts/mkosi-userns maps them.
func Release(dir string) error {
	real, err := resolve(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("refusing to remove %s: %w", dir, err)
	}
	info, err := os.Lstat(real)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("refusing to remove %s: not a directory", dir)
	}
	mounts, err := mountsAt(real)
	if err != nil {
		return fmt.Errorf("refusing to remove %s: %w", dir, err)
	}
	if len(mounts) > 0 {
		return fmt.Errorf("refusing to remove %s: it holds mounted filesystems whose contents would be deleted: %s; unmount them with umount <path> and run the command again", dir, strings.Join(mounts, ", "))
	}

	removeTree(real, info.Sys().(*syscall.Stat_t).Dev)
	// The result is judged by looking at the filesystem, never by what the
	// removals reported.
	if _, err := os.Lstat(real); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return &LeftoverError{Root: dir, Paths: leftovers(real)}
}

// removeTree deletes path and what is below it, which is on the device dev.
// Failures are ignored: what stays is reported by the final check.
func removeTree(path string, dev uint64) {
	info, err := os.Lstat(path)
	if err != nil {
		return
	}
	if info.IsDir() {
		// A mount that the mount table check missed, such as one made after
		// it, has another device, and removing its contents deletes the
		// mounted filesystem's data. Subvolumes of one btrfs filesystem have
		// devices of their own and are the one crossing allowed.
		if got := info.Sys().(*syscall.Stat_t).Dev; got != dev {
			if !isSubvolume(path) || !sameFilesystem(path, filepath.Dir(path)) {
				return
			}
			dev = got
		}
		if isSubvolume(path) {
			// A read-only snapshot refuses every change, including its own
			// deletion.
			_ = clearReadOnly(path)
			if destroySubvolume(path) == nil {
				return
			}
		}
		// Directories the caller owns may be read-only.
		_ = os.Chmod(path, 0o700)
		list, err := os.ReadDir(path)
		if err != nil {
			return
		}
		for _, entry := range list {
			removeTree(filepath.Join(path, entry.Name()), dev)
		}
	}
	_ = os.Remove(path)
}

// leftovers returns up to maxLeftovers of the innermost entries still present
// under root.
func leftovers(root string) []string {
	var found []string
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if path == root {
			return nil
		}
		switch {
		case err != nil:
			// An unreadable directory is a leaf.
			found = append(found, path)
			return fs.SkipDir
		case entry.IsDir():
			if list, readErr := os.ReadDir(path); readErr == nil && len(list) == 0 {
				found = append(found, path)
			}
		default:
			found = append(found, path)
		}
		if len(found) >= maxLeftovers {
			return fs.SkipAll
		}
		return nil
	})
	if len(found) == 0 {
		found = []string{root}
	}
	return found
}

// Mounts returns the mount points of the caller's mount namespace that are
// dir or below it, so that a caller removing a tree in several steps can refuse
// before deleting any of it.
//
// dir is a clean absolute path whose parents are resolved first, as for
// Release.
func Mounts(dir string) ([]string, error) {
	real, err := resolve(dir)
	if err != nil {
		return nil, err
	}
	return mountsAt(real)
}

// resolve returns dir with the symbolic links in its parents resolved. The
// mount table names real paths, so a link in a parent would hide a mount from
// a comparison with the path as the caller wrote it.
func resolve(dir string) (string, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || filepath.Dir(dir) == dir {
		return "", errors.New("not a clean absolute path below the filesystem root")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(dir)), nil
}

// mountsAt returns the mount points that are the resolved path real or below it.
func mountsAt(real string) ([]string, error) {
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("cannot read the mount table to check for mounted filesystems: %w", err)
	}
	return mountsUnder(string(mountinfo), real), nil
}

// mountsUnder returns the mount points in mountinfo that are root or below it.
func mountsUnder(mountinfo, root string) []string {
	var found []string
	for _, line := range strings.Split(mountinfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		point := unescapeMountinfo(fields[4])
		if point == root || strings.HasPrefix(point, root+"/") {
			found = append(found, point)
		}
	}
	slices.Sort(found)
	return slices.Compact(found)
}

// unescapeMountinfo decodes the octal escapes, such as \040 for a space, that
// the kernel uses for whitespace and backslashes in mountinfo paths.
func unescapeMountinfo(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
