package devstorage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// rootVariable relocates the storage root. It is the only variable that does.
const rootVariable = "KATL_DEV_CACHE"

// Root returns the storage root of the checkout the working directory belongs
// to, creating it on first use. The root is $KATL_DEV_CACHE when set and
// otherwise katl-dev inside the Git common directory, which every worktree of
// a checkout shares. It is created as a btrfs subvolume where the filesystem
// has them, so a snapshot of an enclosing subvolume leaves its caches out.
func Root() (string, error) {
	root := os.Getenv(rootVariable)
	if root == "" {
		out, err := exec.Command("git", "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
		if err != nil {
			return "", fmt.Errorf("find the Git common directory (set %s to choose a storage root): %w", rootVariable, err)
		}
		root = filepath.Join(strings.TrimSpace(string(out)), "katl-dev")
	}
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("%s must be an absolute path, not %q", rootVariable, root)
	}
	root = filepath.Clean(root)

	if info, err := os.Stat(root); err == nil {
		if !info.IsDir() {
			return "", fmt.Errorf("storage root %s is not a directory", root)
		}
		return root, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := makeRoot(root); err != nil {
		return "", err
	}
	return root, nil
}

// makeRoot creates the directory root and its parents, as a btrfs subvolume
// where the filesystem has them.
func makeRoot(root string) error {
	if err := os.MkdirAll(filepath.Dir(root), 0o755); err != nil {
		return err
	}
	var fsStat unix.Statfs_t
	if unix.Statfs(filepath.Dir(root), &fsStat) == nil && fsStat.Type == btrfsSuperMagic && createSubvolume(root) == nil {
		return nil
	}
	if err := os.Mkdir(root, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}
