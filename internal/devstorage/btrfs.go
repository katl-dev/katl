package devstorage

import (
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The btrfs ioctls are defined here because golang.org/x/sys/unix carries none
// of them. The numbers are _IOW(0x94, nr, argument) from linux/btrfs.h.
const (
	btrfsSuperMagic   = 0x9123683e
	btrfsFirstInode   = 256
	btrfsSubvolRDOnly = 1 << 1

	iocSnapCreateV2   = 0x50009417
	iocSubvolCreateV2 = 0x50009418
	iocSnapDestroy    = 0x5000940f
	iocSubvolGetFlags = 0x80089419
	iocSubvolSetFlags = 0x4008941a
	iocFsInfo         = 0x8400941f
)

// volArgsV2 is struct btrfs_ioctl_vol_args_v2.
type volArgsV2 struct {
	Fd      int64
	Transid uint64
	Flags   uint64
	_       [4]uint64
	Name    [4040]byte
}

// volArgs is struct btrfs_ioctl_vol_args.
type volArgs struct {
	Fd   int64
	Name [4088]byte
}

func ioctl(fd int, request uintptr, arg unsafe.Pointer) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), request, uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}

// isSubvolume reports whether path is the root of a btrfs subvolume. Every
// subvolume root has the same inode number.
func isSubvolume(path string) bool {
	var fsStat unix.Statfs_t
	if unix.Statfs(path, &fsStat) != nil || fsStat.Type != btrfsSuperMagic {
		return false
	}
	var st unix.Stat_t
	if unix.Lstat(path, &st) != nil {
		return false
	}
	return st.Mode&unix.S_IFMT == unix.S_IFDIR && st.Ino == btrfsFirstInode
}

// fsInfoArgs is struct btrfs_ioctl_fs_info_args.
type fsInfoArgs struct {
	MaxID      uint64
	NumDevices uint64
	FSID       [16]byte
	_          [992]byte
}

// sameFilesystem reports whether a and b are on one btrfs filesystem, which
// the subvolumes of it are although their device numbers differ. The statfs
// filesystem ID differs between subvolumes, so the filesystem's own UUID is
// compared.
func sameFilesystem(a, b string) bool {
	first, ok := btrfsFSID(a)
	if !ok {
		return false
	}
	second, ok := btrfsFSID(b)
	return ok && first == second
}

func btrfsFSID(path string) ([16]byte, bool) {
	dir, err := os.Open(path)
	if err != nil {
		return [16]byte{}, false
	}
	defer dir.Close()
	var args fsInfoArgs
	if ioctl(int(dir.Fd()), iocFsInfo, unsafe.Pointer(&args)) != nil {
		return [16]byte{}, false
	}
	return args.FSID, true
}

// parentAndName splits path and checks that its last element fits an ioctl
// argument of limit bytes.
func parentAndName(path string, limit int) (string, string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", "", err
	}
	dir, name := filepath.Split(abs)
	if len(name) == 0 || len(name) >= limit {
		return "", "", fmt.Errorf("subvolume name %q is not usable", name)
	}
	return dir, name, nil
}

// snapshot makes dst a writable snapshot of the subvolume src. Nested
// subvolumes of src appear in dst as empty directories.
func snapshot(src, dst string) error {
	dir, name, err := parentAndName(dst, len(volArgsV2{}.Name))
	if err != nil {
		return err
	}
	source, err := os.Open(src)
	if err != nil {
		return err
	}
	defer source.Close()
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()

	args := volArgsV2{Fd: int64(source.Fd())}
	copy(args.Name[:], name)
	return ioctl(int(parent.Fd()), iocSnapCreateV2, unsafe.Pointer(&args))
}

// createSubvolume creates an empty subvolume at path.
func createSubvolume(path string) error {
	dir, name, err := parentAndName(path, len(volArgsV2{}.Name))
	if err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()

	var args volArgsV2
	copy(args.Name[:], name)
	return ioctl(int(parent.Fd()), iocSubvolCreateV2, unsafe.Pointer(&args))
}

// clearReadOnly makes a read-only snapshot writable.
func clearReadOnly(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()

	var flags uint64
	if err := ioctl(int(dir.Fd()), iocSubvolGetFlags, unsafe.Pointer(&flags)); err != nil {
		return err
	}
	if flags&btrfsSubvolRDOnly == 0 {
		return nil
	}
	flags &^= btrfsSubvolRDOnly
	return ioctl(int(dir.Fd()), iocSubvolSetFlags, unsafe.Pointer(&flags))
}

// destroySubvolume deletes the subvolume at path in one step. A host that does
// not let the owner delete subvolumes answers EPERM.
func destroySubvolume(path string) error {
	dir, name, err := parentAndName(path, len(volArgs{}.Name))
	if err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()

	var args volArgs
	copy(args.Name[:], name)
	return ioctl(int(parent.Fd()), iocSnapDestroy, unsafe.Pointer(&args))
}
