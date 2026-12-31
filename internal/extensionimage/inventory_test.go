package extensionimage

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/pathinventory"
)

func TestInventory(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		want    pathinventory.Inventory
	}{
		{"e0demo", pathinventory.Inventory{
			"opt":                         {Type: "directory"},
			"opt/katl":                    {Type: "directory"},
			"opt/katl/e0demo":             {Type: "directory"},
			"opt/katl/e0demo/bin":         {Type: "directory"},
			"opt/katl/e0demo/bin/e0demo":  {Type: "file"},
			"opt/katl/e0demo/hello.txt":   {Type: "file"},
			"opt/katl/e0demo/numbers.txt": {Type: "file"},
			"usr":                         {Type: "directory"},
			"usr/bin":                     {Type: "directory"},
			"usr/bin/e0demo":              {Type: "symlink", Target: "../../opt/katl/e0demo/bin/e0demo"},
			"usr/lib":                     {Type: "directory"},
			"usr/lib/extension-release.d": {Type: "directory"},
			"usr/lib/extension-release.d/extension-release.e0demo": {Type: "file"},
		}},
		{"hardlink", pathinventory.Inventory{
			"d":   {Type: "directory"},
			"d/a": {Type: "file"},
			"d/b": {Type: "file"},
			"d/c": {Type: "file"},
		}},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			img, err := open(fixture(t, tc.fixture), DefaultLimits())
			if err != nil {
				t.Fatalf("Open() = %v", err)
			}

			got, err := img.Inventory()
			if err != nil {
				t.Fatalf("Inventory() = %v", err)
			}

			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Inventory() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLegacyInventoryMatchesMeasure(t *testing.T) {
	// The builder measures a source tree, so a legacy image's inventory has to
	// describe the same tree in the same terms.
	source := fstest.MapFS{}
	for _, n := range legacyTypesTree {
		source[n.path] = &fstest.MapFile{Mode: n.mode, Data: []byte(cmp.Or(n.link, n.content))}
	}
	want, err := pathinventory.Measure(source)
	if err != nil {
		t.Fatal(err)
	}
	root := fixture(t, "legacy-types")
	disk := legacyDisk(t, 4096, root, len(root))

	got, err := LegacyInventory(bytes.NewReader(disk), int64(len(disk)))
	if err != nil {
		t.Fatalf("LegacyInventory() = %v", err)
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LegacyInventory() = %v, want %v", got, want)
	}
}

func TestLegacyLimitsRequireLegacyForm(t *testing.T) {
	const (
		rootOffset = 1 << 18 // Where legacyDisk places the root partition.
		large      = "opt/katl/e0demo/numbers.txt"
		largeBytes = 256<<20 + blockSize
		overV3     = largeBytes/blockSize + 16
		atBound    = payloadbundle.MaxBundleBytes / blockSize
	)
	// declare returns a file system that states the given size and holds a file
	// larger than the v3 limits admit. Its tail reads as zeros.
	declare := func(t *testing.T, blocks int) []byte {
		image := fixture(t, "noinline")
		l := locate(t, image)
		patchUint(t, image, l.inodeOffset(t, "/"+large)+8, 4, largeBytes)
		patchUint(t, image, superblockOffset+36, 4, uint64(blocks))
		resealSuperblock(image)
		return image
	}
	legacy := func(t *testing.T, blocks int) zeroExtended {
		disk := legacyDisk(t, 4096, declare(t, blocks), blocks*blockSize)
		return zeroExtended{data: disk, size: rootOffset + int64(blocks)*blockSize}
	}

	for _, blocks := range []int{overV3, atBound} {
		disk := legacy(t, blocks)
		inventory, err := LegacyInventory(disk, disk.size)
		if err != nil {
			t.Fatalf("LegacyInventory() of %d blocks = %v", blocks, err)
		}
		if inventory[large].Type != pathinventory.File {
			t.Fatalf("LegacyInventory() of %d blocks = %v, want %s", blocks, inventory, large)
		}
	}

	disk := legacy(t, atBound+1)
	var limit *LimitError
	if _, err := LegacyInventory(disk, disk.size); !errors.As(err, &limit) || limit.Limit != "image size" {
		t.Fatalf("LegacyInventory() beyond the bundle bound = %v, want the image size limit", err)
	}

	// A v3 image is a bare file system. Whatever its bundle claims, the legacy
	// limits are out of its reach, and the v3 reader refuses the legacy form.
	bare := zeroExtended{data: declare(t, overV3), size: overV3 * blockSize}
	if _, err := LegacyInventory(bare, bare.size); err == nil || !strings.Contains(err.Error(), "no GPT partition table") {
		t.Fatalf("LegacyInventory() of a bare file system = %v, want it refused for its form", err)
	}
	if _, err := Open(bare, bare.size, DefaultLimits()); !errors.As(err, &limit) || limit.Limit != "image size" {
		t.Fatalf("Open() of a large bare file system = %v, want the image size limit", err)
	}
	disk = legacy(t, overV3)
	if _, err := Open(disk, disk.size, DefaultLimits()); err == nil || !strings.Contains(err.Error(), "partition table") {
		t.Fatalf("Open() of a legacy disk = %v, want its partition table refused", err)
	}
}

// zeroExtended reads data followed by zeros up to size, standing for a large
// image without allocating it.
type zeroExtended struct {
	data []byte
	size int64
}

func (z zeroExtended) ReadAt(p []byte, off int64) (int, error) {
	if off >= z.size {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), z.size-off))
	clear(p[:n])
	if off < int64(len(z.data)) {
		copy(p[:n], z.data[off:])
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
