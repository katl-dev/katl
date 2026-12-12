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
		err := filepath.WalkDir(tree, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				// A vanished entry, or a node without this tree, needs no repair.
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
			if err != nil || info.Mode().Perm() == want {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if err := os.Chmod(path, want); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
