// Package artifactpin binds a build output to a run's own directory and checks
// it against the digests its build recorded beside it.
package artifactpin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Pin makes dst hold the bytes src has now, whatever later happens to src's
// path. A hard link does so because the builder publishes by rename; where a
// hard link is not possible, a clone or a copy gives dst its own bytes. A
// pinned file made by copy or clone is read-only; a hard link keeps the mode
// it shares with src.
func Pin(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("pin %s: %s already exists", src, dst)
	}
	info, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("stat %s: %w", src, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("pin %s: not a regular file", src)
	}
	// Hosted CI reconstructs runtime components as symlinks to its unpacked
	// install image. Bind the target inode, not the symlink.
	src, err = filepath.EvalSymlinks(src)
	if err != nil {
		return fmt.Errorf("resolve pin source: %w", err)
	}
	if err := os.Link(src, dst); err != nil {
		// Cross-device links and the kernel's protected_hardlinks policy both
		// land here; either way dst takes its own bytes.
		return cloneOrCopy(src, dst, info.Mode().Perm())
	}
	return nil
}

// cloneOrCopy writes dst through a temporary name so a failed copy never
// leaves a partial file at dst.
func cloneOrCopy(src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".pin-*")
	if err != nil {
		return fmt.Errorf("create pin file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err := unix.IoctlFileClone(int(tmp.Fd()), int(in.Fd())); err != nil {
		if _, err := io.Copy(tmp, in); err != nil {
			tmp.Close()
			return fmt.Errorf("copy %s: %w", src, err)
		}
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write %s: %w", dst, err)
	}
	// The copy is private to the run, so it can be made read-only; a hard link
	// shares its inode with the build output and keeps that file's mode.
	if err := os.Chmod(tmp.Name(), perm&^0o222); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// VerifySidecars compares digest, the SHA-256 of the pinned file at path, with
// the digests its build recorded in the .sha256 and .json files beside it. The
// sidecars were written by the build that wrote path, so a mismatch means the
// files come from different builds. A sidecar that is absent is not checked:
// not every output has both.
func VerifySidecars(path, digest string) error {
	for _, sidecar := range []struct {
		suffix string
		read   func(data []byte) (string, error)
	}{
		{".sha256", checksumDigest},
		{".json", metadataDigest},
	} {
		data, err := os.ReadFile(path + sidecar.suffix)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", path+sidecar.suffix, err)
		}
		want, err := sidecar.read(data)
		if err != nil {
			return fmt.Errorf("read %s: %w", path+sidecar.suffix, err)
		}
		if want != "" && want != digest {
			return fmt.Errorf("pinned %s has sha256 %s but %s records %s: it was pinned across two builds; rerun", filepath.Base(path), digest, filepath.Base(path)+sidecar.suffix, want)
		}
	}
	return nil
}

// checksumDigest reads the digest from the sha256sum format the build writes.
func checksumDigest(data []byte) (string, error) {
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return "", errors.New("checksum file is empty")
	}
	return fields[0], nil
}

// metadataDigest reads the top-level sha256 of an artifact's metadata. Metadata
// without the field is not checked.
func metadataDigest(data []byte) (string, error) {
	var metadata struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		return "", fmt.Errorf("decode metadata: %w", err)
	}
	return metadata.SHA256, nil
}
