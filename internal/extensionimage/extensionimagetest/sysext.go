// Package extensionimagetest builds extension images for tests.
package extensionimagetest

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/workstationtest"
)

// KatlSysext returns an image shaped like one of Katl's own sysexts, a GPT disk
// whose root partition holds an EROFS file system with usr/bin/kubelet and the
// extension release named name. Its contents, and so its digest, differ between
// names, and between variants of one name.
func KatlSysext(t testing.TB, name string, variant ...string) []byte {
	t.Helper()
	var entries bytes.Buffer
	writer := tar.NewWriter(&entries)
	release := "ID=katlos\nSYSEXT_ID=" + name + "\n"
	for _, v := range variant {
		release += "VARIANT=" + strconv.Quote(v) + "\n"
	}
	releasePath, err := extensionrecord.Path(extensionrecord.Sysext, name)
	if err != nil {
		t.Fatal(err)
	}
	for _, header := range []*tar.Header{
		{Name: "usr", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "usr/bin", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "usr/bin/kubelet", Typeflag: tar.TypeReg, Mode: 0o755},
		{Name: releasePath, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(release))},
	} {
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.Write([]byte(release)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "root.erofs")
	if err := extensionimage.MakeImage(t.Context(), workstationtest.Tool(t, "mkfs.erofs"), path, &entries); err != nil {
		t.Fatal(err)
	}
	filesystem, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const sector, first = 4096, 16
	last := first + int64(len(filesystem)+sector-1)/sector - 1
	// The backup partition array and header follow the root partition.
	disk := workstationtest.GPTImage(t, sector, last+6, []workstationtest.GPTPartition{
		{Type: workstationtest.GPTRootX86_64, First: first, Last: uint64(last)},
	}, nil)
	copy(disk[first*sector:], filesystem)
	return disk
}
