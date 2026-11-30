package kernelmodule

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/katl-dev/katl/internal/imagemount"
)

// Tests substitute the privilege probe and the command runner so that mount
// ownership can be exercised without mount privileges.
var (
	mountPrivileged                          = canMountImages
	mountCommands   imagemount.CommandRunner = imageCommands{}
)

// imageMounter mounts module inputs read-only after verifying their digests,
// and owns every mount and descriptor it creates until Close.
type imageMounter struct {
	ctx         context.Context
	workDir     string
	privileged  bool
	mounts      []string
	descriptors []*os.File
}

func newImageMounter(ctx context.Context, workDir string) (*imageMounter, error) {
	privileged, err := mountPrivileged()
	if err != nil {
		return nil, err
	}
	return &imageMounter{ctx: ctx, workDir: workDir, privileged: privileged}, nil
}

// open verifies image and returns the root directory of a read-only view of it,
// which lasts until Close.
func (m *imageMounter) open(image Image, runtime bool) (string, error) {
	if err := verifyImage(image, runtime); err != nil {
		return "", err
	}
	if !m.privileged {
		view, err := openServiceImage(m.ctx, "/run/systemd/io.systemd.MountFileSystem", image.Path)
		if err != nil {
			return "", fmt.Errorf("open module input %s through systemd-mountfsd: %w", image.Path, err)
		}
		m.descriptors = append(m.descriptors, view.descriptor)
		return view.root, nil
	}
	path := filepath.Join(m.workDir, fmt.Sprintf("mount-%d", len(m.mounts)))
	if err := os.Mkdir(path, 0o700); err != nil {
		return "", err
	}
	// Record the mount point first: a failed or cancelled mount command may
	// still have mounted it.
	m.mounts = append(m.mounts, path)
	if err := mountCommands.Run(m.ctx, "systemd-dissect", "--read-only", "--fsck=no", "--mount", "--mkdir", image.Path, path); err != nil {
		return "", fmt.Errorf("mount module input %s: %w", image.Path, err)
	}
	return path, nil
}

// Close releases every input, even after cancellation. When imagemount.Retained
// reports its error, a mount may remain and the caller must keep the work
// directory instead of traversing it.
func (m *imageMounter) Close() error {
	var result error
	// Detached mounts live only as long as their descriptors. They are never
	// attached to the planner's namespace or exposed as block devices.
	for _, descriptor := range m.descriptors {
		result = errors.Join(result, descriptor.Close())
	}
	// Unmount in reverse order.
	for i := len(m.mounts) - 1; i >= 0; i-- {
		if err := imagemount.DissectUnmount(mountCommands, m.mounts[i]); err != nil {
			result = errors.Join(result, fmt.Errorf("unmount module input %s: %w", m.mounts[i], err))
		}
	}
	return result
}
