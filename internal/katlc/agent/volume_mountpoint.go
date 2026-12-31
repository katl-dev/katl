package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/katl-dev/katl/internal/installer/disk"
)

// fsImmutableFlag is FS_IMMUTABLE_FL from linux/fs.h.
const fsImmutableFlag = 0x10

// protectVolumeMountPoints makes the mount directory of every volume of a
// generation immutable, so while a volume is not mounted nothing, root
// included, can write into the directory on the state partition that lies
// under its mount point. Mounting over an immutable directory still works.
func protectVolumeMountPoints(root, generationID string, protect func(dir string) error) error {
	mounted, err := generationManifest(root, generationID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, volume := range mounted.Install.Volumes {
		dir := filepath.Join(root, disk.VolumeMountRoot, volume.Name)
		if err := protect(dir); err != nil {
			failures = append(failures, fmt.Errorf("keep %s unwritable while volume %q is not mounted: %w", filepath.Join(disk.VolumeMountRoot, volume.Name), volume.Name, err))
		}
	}
	return errors.Join(failures...)
}

// makeImmutable creates dir if it is missing and sets the immutable attribute
// on it. A mounted directory is left alone: the attribute would land on the
// volume's own root instead of the directory beneath it.
func makeImmutable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// The open descriptor pins one inode, so a mount that lands after the
	// check below cannot redirect the change to the volume.
	file, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	fd := int(file.Fd())

	var stat unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_TYPE, &stat); err != nil {
		return fmt.Errorf("statx: %w", err)
	}
	if stat.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0 {
		return nil
	}

	flags, err := unix.IoctlGetUint32(fd, unix.FS_IOC_GETFLAGS)
	if err != nil {
		return fmt.Errorf("read file attributes: %w", err)
	}
	if flags&fsImmutableFlag != 0 {
		return nil
	}
	if err := unix.IoctlSetPointerInt(fd, unix.FS_IOC_SETFLAGS, int(flags|fsImmutableFlag)); err != nil {
		return fmt.Errorf("set the immutable attribute: %w", err)
	}
	return nil
}
