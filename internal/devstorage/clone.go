package devstorage

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// fsNoCOW is FS_NOCOW_FL, the no-copy-on-write attribute of linux/fs.h.
const fsNoCOW = 0x00800000

// CloneFile makes dst hold the bytes of the regular file src, sharing blocks
// where the filesystem allows and keeping holes otherwise. A symbolic link at
// src is followed. dst is created with mode, replacing an existing file by
// rename, and its parent directories are created. A failed clone or copy
// leaves dst as it was.
func CloneFile(src, dst string, mode fs.FileMode) error {
	return native.CloneFile(src, dst, mode)
}

// CloneFile is the operation of the same name for this backend.
func (s store) CloneFile(src, dst string, mode fs.FileMode) error {
	in, info, err := openRegular(src)
	if err != nil {
		return err
	}
	defer in.Close()

	return publish(dst, mode, func(out *os.File) error {
		if s.clone && cloneInto(out, in) == nil {
			return nil
		}
		// A failed clone leaves the file empty, so any error falls back to
		// the copy, which reports a real failure such as a full disk.
		return copyInto(out, in, info.Size())
	})
}

func openRegular(path string) (*os.File, os.FileInfo, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, nil, fmt.Errorf("%s is not a regular file", path)
	}
	return file, info, nil
}

// publish writes dst through a temporary name in its directory, so dst never
// holds a partial file.
func publish(dst string, mode fs.FileMode, fill func(*os.File) error) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())

	if err := fill(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// cloneInto shares the blocks of in with out. Clones fail between files that
// differ in the no-copy-on-write attribute, and a file created in a
// no-copy-on-write directory inherits it, so out takes in's attribute first.
func cloneInto(out, in *os.File) error {
	if err := matchNoCOW(out, in); err != nil {
		return err
	}
	return unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
}

func matchNoCOW(out, in *os.File) error {
	want, err := unix.IoctlGetInt(int(in.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		// The filesystem has no attributes, so none can differ.
		return nil
	}
	have, err := unix.IoctlGetInt(int(out.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		return nil
	}
	if want&fsNoCOW == have&fsNoCOW {
		return nil
	}
	return unix.IoctlSetPointerInt(int(out.Fd()), unix.FS_IOC_SETFLAGS, have&^fsNoCOW|want&fsNoCOW)
}

// copyInto writes the data segments of in to out and extends out to size, so
// holes stay holes. It never uses copy_file_range, which can fill holes where
// it copies.
func copyInto(out, in *os.File, size int64) error {
	if err := out.Truncate(size); err != nil {
		return err
	}
	buf := make([]byte, 1<<20)
	for offset := int64(0); offset < size; {
		start, end, err := dataSegment(in, offset, size)
		if err != nil {
			return err
		}
		if start < 0 {
			break
		}
		for at := start; at < end; {
			n, err := in.ReadAt(buf[:min(int64(len(buf)), end-at)], at)
			if n > 0 {
				if _, werr := out.WriteAt(buf[:n], at); werr != nil {
					return werr
				}
				at += int64(n)
			}
			if errors.Is(err, io.EOF) {
				return fmt.Errorf("%s shrank while it was copied", in.Name())
			}
			if err != nil {
				return err
			}
		}
		offset = end
	}
	// A source that shrank leaves a hole where data was, and the copy would
	// pass for a complete file padded with zeros.
	if info, err := in.Stat(); err != nil {
		return err
	} else if info.Size() != size {
		return fmt.Errorf("%s changed size from %d to %d bytes while it was copied", in.Name(), size, info.Size())
	}
	return nil
}

// dataSegment returns the next stretch of data at or after offset, or -1 when
// the rest of the file is a hole. A filesystem that does not report holes
// yields the rest of the file as data.
func dataSegment(file *os.File, offset, size int64) (int64, int64, error) {
	start, err := unix.Seek(int(file.Fd()), offset, unix.SEEK_DATA)
	switch {
	case errors.Is(err, unix.ENXIO):
		return -1, 0, nil
	case err != nil:
		return offset, size, nil
	}
	end, err := unix.Seek(int(file.Fd()), start, unix.SEEK_HOLE)
	if err != nil || end > size {
		end = size
	}
	return start, end, nil
}

// tempName returns an unused sibling name for building a tree beside dst.
func tempName(dst, kind string) string {
	return filepath.Join(filepath.Dir(dst), fmt.Sprintf(".%s.%s-%x", filepath.Base(dst), kind, rand.Uint64()))
}
