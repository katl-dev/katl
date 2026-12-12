package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
)

// tightenKubeadmInputModes restricts kubeadm input stored by earlier versions
// to root, so a node converges on the modes new input is written with. It
// changes modes only, repeats safely and never follows symbolic links.
// Confext copies are left alone: their directory digest covers file modes.
//
// It takes no lock: every writer of these trees writes the same modes, so a
// concurrent write and the repair converge in either order.
func tightenKubeadmInputModes(root string) error {
	roots := []string{filepath.Join(runtimeRoot(root), "var/lib/katl/cluster/kubeadm")}
	stored, err := filepath.Glob(filepath.Join(runtimeRoot(root), "var/lib/katl/generations/*/kubeadm-input"))
	if err != nil {
		return err
	}
	var errs []error
	for _, tree := range append(roots, stored...) {
		if err := filepath.WalkDir(tree, tightenEntry); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// tightenEntry restricts one entry of a kubeadm input tree. An entry that is
// missing, or vanishes before it is restricted, needs no repair and does not
// end the walk.
func tightenEntry(path string, entry fs.DirEntry, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	want := kubeadmconfig.StoredFileMode
	switch {
	case entry.IsDir():
		want = kubeadmconfig.StoredDirMode
	case !entry.Type().IsRegular():
		return nil
	}
	info, err := entry.Info()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || info.Mode().Perm() == want {
		return err
	}
	if err := os.Chmod(path, want); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
