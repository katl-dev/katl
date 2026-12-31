package extensionimage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/workstationtest"
)

func open(image []byte, limits Limits) (*Image, error) {
	return Open(bytes.NewReader(image), int64(len(image)), limits)
}

func TestEntries(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		tree    []node
	}{
		{"e0demo", sysextTree},
		{"e0demo-conf", confextTree},
		{"noinline", sysextTree},
		{"extended", sysextTree},
		{"xattr", withXattr(sysextTree)},
		{"hardlink", hardlinkTree},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			image := fixture(t, tc.fixture)
			img, err := open(image, DefaultLimits())
			if err != nil {
				t.Fatalf("Open() = %v", err)
			}

			checkTree(t, img, tc.tree)
		})
	}
}

func checkTree(t *testing.T, img *Image, tree []node) {
	t.Helper()
	entries, err := img.Entries()
	if err != nil {
		t.Fatalf("Entries() = %v", err)
	}

	want := map[string]node{"/": dir("")}
	for _, n := range tree {
		want["/"+n.path] = n
	}
	if len(entries) != len(want) {
		t.Fatalf("Entries() returned %d entries, want %d: %v", len(entries), len(want), paths(entries))
	}
	for _, e := range entries {
		n, ok := want[e.Path]
		if !ok {
			t.Errorf("unexpected entry %s", e.Path)
			continue
		}
		delete(want, e.Path)
		checkEntry(t, img, e, n)
	}
}

func paths(entries []Entry) []string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Path)
	}
	return out
}

func checkEntry(t *testing.T, img *Image, e Entry, n node) {
	t.Helper()
	if e.UID != 0 || e.GID != 0 {
		t.Errorf("%s: owner %d:%d, want 0:0", e.Path, e.UID, e.GID)
	}
	switch {
	case n.mode.IsDir():
		if e.Type != TypeDirectory || e.Mode != 0o755 {
			t.Errorf("%s: %s %v, want directory 0755", e.Path, e.Type, e.Mode)
		}
	case n.mode&fs.ModeSymlink != 0:
		if e.Type != TypeSymlink || e.Link != n.link {
			t.Errorf("%s: %s -> %q, want symlink -> %q", e.Path, e.Type, e.Link, n.link)
		}
	default:
		if e.Type != TypeRegular || e.Mode != n.mode.Perm() || e.Size != uint64(len(n.content)) {
			t.Errorf("%s: %s %v %d bytes, want regular %v %d bytes", e.Path, e.Type, e.Mode, e.Size, n.mode.Perm(), len(n.content))
		}
		r, err := img.Open(e)
		if err != nil {
			t.Fatalf("Open(%s) = %v", e.Path, err)
		}
		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("read %s: %v", e.Path, err)
		}
		if string(got) != n.content {
			t.Errorf("%s: contents differ from the source tree (%d bytes, want %d)", e.Path, len(got), len(n.content))
		}
	}
	if strings.Join(e.Xattrs, ",") != n.xattr {
		t.Errorf("%s: xattrs %v, want %q", e.Path, e.Xattrs, n.xattr)
	}
}

func TestOpenRejectsFeature(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		feature string
	}{
		{"lz4", "lz4_0padding"},
		{"zstd", "compr_cfgs/big_pcluster"},
		{"ztailpacking", "ztailpacking"},
		{"fragments", "fragments/dedupe"},
		{"dedupe", "fragments/dedupe"},
		{"metabox", "metabox"},
		{"chunked", "chunked_file"},
		{"blobdev", "device_table/compr_head2"},
		{"48bit", "48bit"},
		{"dot-omitted", "48bit"},
		{"xattr-prefix", "xattr_prefixes"},
		{"xattr-digest", "xattr_prefixes"},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			_, err := open(fixture(t, tc.fixture), DefaultLimits())

			var feature *FeatureError
			if !errors.As(err, &feature) || !strings.Contains(feature.Feature, tc.feature) {
				t.Fatalf("Open() = %v, want a FeatureError naming %s", err, tc.feature)
			}
		})
	}
}

func TestOpenRejectsLayout(t *testing.T) {
	t.Run("block size", func(t *testing.T) {
		_, err := open(fixture(t, "blocksize-1024"), DefaultLimits())
		if err == nil || !strings.Contains(err.Error(), "block size 1024") {
			t.Fatalf("Open() = %v, want block size 1024 rejected", err)
		}
	})

	bare := fixture(t, "e0demo")
	for _, tc := range []struct {
		name string
		disk func() []byte
	}{
		{"512-byte GPT", func() []byte {
			image := legacyDisk(t, 512, bare, len(bare))
			copy(image[superblockOffset:], bare[superblockOffset:blockSize])
			clear(image[:512]) // Test the GPT header without a protective MBR.
			return image
		}},
		{"4096-byte GPT", func() []byte {
			image := legacyDisk(t, 4096, bare, len(bare))
			copy(image[:blockSize], bare[:blockSize])
			copy(image[512:], "EFI PART") // A coincidental signature at another sector size.
			return image
		}},
		{"MBR", func() []byte {
			image := bytes.Clone(bare)
			image[450], image[458] = 0x83, 1 // Linux data, one sector.
			image[510], image[511] = 0x55, 0xaa
			return image
		}},
		{"Apple Partition Map", func() []byte {
			image := bytes.Clone(bare)
			be := binary.BigEndian
			be.PutUint16(image[0:2], 0x4552) // Driver Descriptor Record.
			be.PutUint16(image[2:4], 512)
			be.PutUint32(image[4:8], uint32(len(image)/512))
			entry := image[512:1024]
			be.PutUint16(entry[0:2], 0x504d)
			be.PutUint32(entry[4:8], 1)   // One partition map entry.
			be.PutUint32(entry[8:12], 1)  // The map itself starts at block 1.
			be.PutUint32(entry[12:16], 1) // The map spans one block.
			copy(entry[16:48], "Apple")
			copy(entry[48:80], "Apple_partition_map")
			be.PutUint32(entry[84:88], 1) // One block of data within the partition.
			be.PutUint32(entry[88:92], 3) // Valid and allocated.

			img, err := openFilesystem(bytes.NewReader(image), int64(len(image)), DefaultLimits())
			if err != nil {
				t.Fatalf("EROFS portion: %v", err)
			}
			checkTree(t, img, sysextTree)
			return image
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := open(tc.disk(), DefaultLimits())
			if err == nil || !strings.Contains(err.Error(), "partition table") {
				t.Fatalf("Open() = %v, want partition table rejection despite EROFS magic", err)
			}
		})
	}
}

func TestBareImageWithGPTSignature(t *testing.T) {
	image := fixture(t, "root")
	if len(image) != blockSize {
		t.Fatalf("root fixture length = %d, want one block", len(image))
	}
	image = append(image, []byte("EFI PART")...)

	img, err := open(image, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	checkTree(t, img, nil)
}

func legacyDisk(t *testing.T, sector int64, payload []byte, partitionBytes int) []byte {
	t.Helper()
	const diskBytes, rootOffset = 1 << 20, 1 << 18
	parts := []workstationtest.GPTPartition{
		{Type: workstationtest.GPTLinuxData, First: uint64((1 << 16) / sector), Last: uint64((1<<17)/sector - 1)},
		{Type: workstationtest.GPTRootX86_64, First: uint64(rootOffset / sector), Last: uint64((rootOffset+int64(partitionBytes))/sector - 1)},
	}
	image := workstationtest.GPTImage(t, sector, diskBytes/sector, parts, nil)
	copy(image[1<<16:], fixture(t, "e0demo-conf")) // A different, valid EROFS in partition one.
	copy(image[rootOffset:], payload)
	return image
}

func TestOpenLegacy(t *testing.T) {
	root := fixture(t, "legacy")
	for _, tc := range []struct {
		name   string
		sector int64
	}{
		{"512-byte sectors", 512},
		{"4096-byte sectors", 4096},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disk := legacyDisk(t, tc.sector, root, len(root))
			image, err := OpenLegacy(bytes.NewReader(disk), int64(len(disk)), DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			checkTree(t, image, legacyTree)
		})
	}

	t.Run("filesystem extends past partition", func(t *testing.T) {
		disk := legacyDisk(t, 4096, root, len(root)-blockSize)
		_, err := OpenLegacy(bytes.NewReader(disk), int64(len(disk)), DefaultLimits())
		if !isCorrupt("needs")(err) || !strings.Contains(err.Error(), "but the image has") {
			t.Fatalf("OpenLegacy() = %v, want filesystem size rejected at the partition boundary", err)
		}
	})
}

// Per-inode encodings outside the profile are rejected even when the
// superblock flags were cleared to hide them.
func TestEntriesRejectsInodeFormat(t *testing.T) {
	for _, tc := range []struct {
		name    string
		path    string
		format  uint64
		feature string
	}{
		{"compressed", "/opt/katl/e0demo/numbers.txt", layoutCompressedFull << 1, "compressed data layout"},
		{"compact compressed", "/opt/katl/e0demo/numbers.txt", layoutCompressedCompact << 1, "compressed data layout"},
		{"chunk-based", "/opt/katl/e0demo/numbers.txt", layoutChunkBased << 1, "chunk-based data layout"},
		{"dot-omitted", "/opt/katl/e0demo", formatNlink1OrDotOmitted | layoutFlatInline<<1, "dot-omitted"},
		{"nlink_1", "/opt/katl/e0demo/bin/e0demo", formatNlink1OrDotOmitted | layoutFlatInline<<1, "nlink_1"},
		{"unknown format bit", "/opt/katl/e0demo/bin/e0demo", 0x20 | layoutFlatInline<<1, "inode format bits 0x20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := fixture(t, "e0demo")
			l := locate(t, image)
			patchUint(t, image, l.inodeOffset(t, tc.path), 2, tc.format)
			resealSuperblock(image)

			img, err := open(image, DefaultLimits())
			if err != nil {
				t.Fatalf("Open() = %v", err)
			}
			_, err = img.Entries()

			var feature *FeatureError
			if !errors.As(err, &feature) || feature.Feature != tc.feature || feature.Path != tc.path {
				t.Fatalf("Entries() = %v, want FeatureError %s at %s", err, tc.feature, tc.path)
			}
		})
	}
}

func TestEntriesSymlinkLoops(t *testing.T) {
	img, err := open(fixture(t, "loops"), DefaultLimits())
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}

	entries, err := img.Entries()
	if err != nil {
		t.Fatalf("Entries() = %v", err)
	}

	got := map[string]string{}
	for _, e := range entries {
		if e.Type == TypeSymlink {
			got[e.Path] = e.Link
		}
	}
	for p, target := range map[string]string{
		"/opt/katl/e0demo/a":    "b",
		"/opt/katl/e0demo/b":    "a",
		"/opt/katl/e0demo/self": "self",
		"/opt/katl/e0demo/up":   "../../../../../..",
	} {
		if got[p] != target {
			t.Errorf("%s -> %q, want %q", p, got[p], target)
		}
	}
}

func TestHostile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture string
		limits  Limits
		// patch changes the image; l locates structures in the original.
		patch func(t *testing.T, image []byte, l located)
		// unsealed leaves the superblock checksum, which covers the first
		// block, as the patch left it.
		unsealed bool
		wantErr  func(error) bool
	}{
		{
			name: "directory cycle", fixture: "e0demo",
			patch: func(t *testing.T, image []byte, l located) {
				// The entry for e0demo in /opt/katl now names /opt.
				off := l.dirent(t, image, "/opt/katl", "e0demo").offset
				patchUint(t, image, off, 8, l.entries["/opt"].ino.nid)
			},
			wantErr: isCorrupt("already reachable"),
		},
		{
			name: "directory names its root", fixture: "deep",
			patch: func(t *testing.T, image []byte, l located) {
				off := l.dirent(t, image, "/d/d/d", "d").offset
				patchUint(t, image, off, 8, l.entries["/"].ino.nid)
			},
			wantErr: isCorrupt("already reachable"),
		},
		{
			name: "second path to a directory", fixture: "e0demo",
			patch: func(t *testing.T, image []byte, l located) {
				off := l.dirent(t, image, "/usr", "lib").offset
				patchUint(t, image, off, 8, l.entries["/usr/bin"].ino.nid)
			},
			wantErr: func(err error) bool {
				return isCorrupt("/usr/lib: directory inode")(err) && strings.Contains(err.Error(), "already reachable as /usr/bin")
			},
		},
		{
			name: "superblock inode count", fixture: "e0demo",
			patch: func(t *testing.T, image []byte, _ located) {
				patchUint(t, image, superblockOffset+16, 8, 1<<40)
			},
			wantErr: isLimit("inode count"),
		},
		{
			name: "understated inode count", fixture: "many",
			limits: Limits{MaxImageBytes: 1 << 30, MaxInodes: 100, MaxExpandedBytes: 1 << 30, MaxDepth: 8, MaxPathBytes: 1 << 20},
			patch: func(t *testing.T, image []byte, _ located) {
				patchUint(t, image, superblockOffset+16, 8, 1)
			},
			wantErr: isLimit("inode count"),
		},
		{
			name: "oversized inode", fixture: "e0demo",
			patch: func(t *testing.T, image []byte, l located) {
				patchUint(t, image, l.inodeOffset(t, "/opt/katl/e0demo/numbers.txt")+8, 4, 0xffffffff)
			},
			wantErr: isCorrupt("/opt/katl/e0demo/numbers.txt: size 4294967295 exceeds"),
		},
		{
			name: "data outside the image", fixture: "e0demo",
			patch: func(t *testing.T, image []byte, l located) {
				patchUint(t, image, l.inodeOffset(t, "/opt/katl/e0demo/numbers.txt")+16, 4, 0xfffffff0)
			},
			wantErr: isCorrupt("/opt/katl/e0demo/numbers.txt: data blocks"),
		},
		{
			name: "expanded size", fixture: "e0demo",
			limits:  Limits{MaxImageBytes: 1 << 30, MaxInodes: 100, MaxExpandedBytes: 1000, MaxDepth: 8, MaxPathBytes: 1 << 20},
			wantErr: isLimit("expanded size"),
		},
		{
			name: "depth", fixture: "deep",
			limits:  Limits{MaxImageBytes: 1 << 30, MaxInodes: 100, MaxExpandedBytes: 1 << 30, MaxDepth: 5, MaxPathBytes: 1 << 20},
			wantErr: isLimit("directory depth"),
		},
		{
			name: "superblock checksum", fixture: "e0demo",
			patch: func(t *testing.T, image []byte, l located) {
				image[superblockOffset+64] ^= 0xff
			},
			unsealed: true,
			wantErr:  isCorrupt("checksum"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := fixture(t, tc.fixture)
			if tc.patch != nil {
				tc.patch(t, image, locate(t, bytes.Clone(image)))
				if !tc.unsealed {
					resealSuperblock(image)
				}
			}
			limits := tc.limits
			if limits == (Limits{}) {
				limits = DefaultLimits()
			}

			err := inventory(image, limits)

			if !tc.wantErr(err) {
				t.Fatalf("inventory = %v", err)
			}
		})
	}
}

func TestTruncated(t *testing.T) {
	full := fixture(t, "e0demo")
	for _, size := range []int{len(full) - blockSize, blockSize + 1, 2000, 1100} {
		err := inventory(full[:size], DefaultLimits())
		if err == nil {
			t.Errorf("inventory of %d of %d bytes succeeded", size, len(full))
		}
	}
}

func inventory(image []byte, limits Limits) error {
	img, err := open(image, limits)
	if err != nil {
		return err
	}
	entries, err := img.Entries()
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Type != TypeRegular {
			continue
		}
		r, err := img.Open(e)
		if err != nil {
			return err
		}
		if _, err := io.Copy(io.Discard, r); err != nil {
			return err
		}
	}
	return nil
}

func isCorrupt(substr string) func(error) bool {
	return func(err error) bool {
		return errors.Is(err, ErrCorrupt) && strings.Contains(err.Error(), substr)
	}
}

func isLimit(name string) func(error) bool {
	return func(err error) bool {
		var limit *LimitError
		return errors.As(err, &limit) && limit.Limit == name
	}
}

func FuzzInventory(f *testing.F) {
	for _, name := range []string{"e0demo", "e0demo-conf", "loops", "many", "xattr", "xattr-namespaces"} {
		f.Add(fixture(f, name))
	}
	f.Fuzz(func(t *testing.T, image []byte) {
		// Resealing lets mutations of the first block reach the inode and
		// directory parsers. Keep the fuzz engine's input intact.
		if len(image) >= blockSize {
			image = bytes.Clone(image)
			resealSuperblock(image)
		}
		limits := DefaultLimits()
		limits.MaxImageBytes, limits.MaxExpandedBytes = 1<<24, 1<<24
		limits.MaxInodes = 1 << 12
		_ = inventory(image, limits)
	})
}
