package devclean

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/devstorage"
)

// LeftoverError reports that a removal left files behind.
type LeftoverError struct {
	Root string
	// Paths are some of the entries still present under Root.
	Paths []string
	// Cause is the first failure of a removal.
	Cause error
}

func (e *LeftoverError) Error() string {
	msg := fmt.Sprintf("could not remove %s; still present: %s", e.Root, strings.Join(e.Paths, ", "))
	if e.Cause != nil {
		msg += fmt.Sprintf(" (%v)", e.Cause)
	}
	return msg + "; files that belong to subordinate IDs can be removed only from the build namespace, which the clean-up scripts enter where scripts/mkosi-userns works"
}

func (e *LeftoverError) Unwrap() error { return e.Cause }

const maxLeftovers = 5

// UsernsEnv names the command that runs another command in the build
// namespace, which scripts/katl-devclean sets where scripts/mkosi-userns
// works. Only the removal of a directory tree enters that namespace; the
// decisions that precede it run as the caller, so the caller's own git and
// SSH configuration keep working.
const UsernsEnv = "KATL_DEVCLEAN_USERNS"

// ReleaseTreeCommand is the command that removes one tree for a parent that
// runs the removal in the build namespace.
const ReleaseTreeCommand = "release-tree"

// release deletes a directory tree. Tests replace it to fail selected trees.
var release = releaseTree

// releaseTree removes dir in the build namespace when UsernsEnv names one,
// and as the caller otherwise. The namespace maps the subordinate IDs that
// own files a build left behind, which the caller cannot delete.
func releaseTree(dir string) error {
	userns := os.Getenv(UsernsEnv)
	if userns == "" {
		return devstorage.Release(dir)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd := exec.Command(userns, self, ReleaseTreeCommand, dir)
	cmd.Stderr = &stderr
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exit) && exit.ExitCode() == ExitIncomplete:
		// The caller judges the outcome by looking at the filesystem.
		return &devstorage.LeftoverError{Root: dir}
	case errors.As(err, &exit):
		return errors.New(strings.TrimSpace(strings.TrimPrefix(stderr.String(), "refused:")))
	}
	return fmt.Errorf("could not run %s: %w", userns, err)
}

// Exit statuses of the command: a refusal changed nothing; an incomplete
// removal changed something, and repeating it may finish it.
const (
	ExitIncomplete = 1
	ExitRefused    = 2
)

// Remove deletes the verified run directory. It does not follow symbolic
// links, refuses a run directory that holds a mount point, never touches a
// path other than the run directory, and succeeds only when it is gone. The
// ownership marker is removed last, so a partial removal can be retried.
//
// Files that belong to IDs the caller does not map are left behind and
// reported; the clean-up scripts run the command in the build namespace of
// scripts/mkosi-userns, which maps them.
func (r RunDir) Remove() error {
	if !r.verified || r.Path != r.root {
		return errors.New("refusing to remove a run directory that CheckRunDir did not verify")
	}
	if err := checkNoMounts(r.root); err != nil {
		return err
	}
	// A read-only run directory refuses the removal of its entries.
	_ = os.Chmod(r.root, 0o700)
	list, err := os.ReadDir(r.root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var entries []string
	for _, entry := range list {
		if entry.Name() != RunDirMarker {
			entries = append(entries, filepath.Join(r.root, entry.Name()))
		}
	}
	if err := removeEntries(r.root, RunDirMarker, entries); err != nil {
		return err
	}
	// Only the marker is left, and removing the root removes it with the root.
	if err := release(r.root); err != nil {
		return &LeftoverError{Root: r.root, Paths: leftovers(r.root, RunDirMarker), Cause: err}
	}
	return nil
}

// checkNoMounts refuses when a mount point is root or below it. Deleting a
// mount point deletes the contents of the filesystem mounted there, and a bind
// mount keeps the device of its surroundings, so mounts are found in the mount
// table rather than by comparing devices.
func checkNoMounts(root string) error {
	mounts, err := devstorage.Mounts(root)
	if err != nil {
		return fmt.Errorf("refusing to remove %q: %w", root, err)
	}
	if len(mounts) > 0 {
		return fmt.Errorf("refusing to remove %s: it holds mounted filesystems whose contents would be deleted: %s; unmount them with umount <path> and run the command again", root, strings.Join(mounts, ", "))
	}
	return nil
}

// removeEntries deletes each path, a directory tree or a file, and reports
// what is still present under root. Whether a removal worked is judged by
// looking at the filesystem, never by what it reported.
func removeEntries(root, marker string, paths []string) error {
	var cause error
	for _, path := range paths {
		if err := removeEntry(path); err != nil && cause == nil {
			cause = err
		}
	}
	for _, path := range paths {
		if present(path) {
			return &LeftoverError{Root: root, Paths: leftovers(root, marker), Cause: cause}
		}
	}
	return nil
}

func removeEntry(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		// The leftovers are reported with their paths, so the same words are
		// not repeated as a cause.
		var left *devstorage.LeftoverError
		if err := release(path); err != nil && !errors.As(err, &left) {
			return err
		}
		return nil
	}
	return os.Remove(path)
}

func present(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// leftovers returns up to maxLeftovers of the innermost entries still present
// under root, other than the marker.
func leftovers(root, marker string) []string {
	var found []string
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if path == root || (filepath.Dir(path) == root && entry != nil && entry.Name() == marker) {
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
