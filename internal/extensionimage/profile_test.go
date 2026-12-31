package extensionimage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"strings"
	"testing"
)

func TestSuperblockFeatureBits(t *testing.T) {
	base := fixture(t, "e0demo")
	for _, tc := range []struct {
		field uint64
		bit   uint32
		name  string
	}{
		{8, 0x08, "shared_ea_in_metabox"},
		{8, 0x10, "plain_xattr_pfx"},
		{8, 0x20, "ishare_xattrs"},
		{8, 0x80000000, "unknown compat bit 0x80000000"},
		{80, 0x001, "lz4_0padding"},
		{80, 0x002, "compr_cfgs/big_pcluster"},
		{80, 0x004, "chunked_file"},
		{80, 0x008, "device_table/compr_head2"},
		{80, 0x010, "ztailpacking"},
		{80, 0x020, "fragments/dedupe"},
		{80, 0x040, "xattr_prefixes"},
		{80, 0x080, "48bit"},
		{80, 0x100, "metabox"},
		{80, 0x80000000, "unknown incompat bit 0x80000000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := bytes.Clone(base)
			field := superblockOffset + tc.field
			patchUint(t, image, field, 4, uint64(binary.LittleEndian.Uint32(image[field:])|tc.bit))
			resealSuperblock(image)

			_, err := open(image, DefaultLimits())
			var feature *FeatureError
			if !errors.As(err, &feature) || feature.Path != "" || feature.Feature != tc.name {
				t.Fatalf("Open() = %v, want the single feature %q", err, tc.name)
			}
		})
	}
}

func TestSuperblockZeroFields(t *testing.T) {
	base := fixture(t, "e0demo")
	for _, tc := range []struct {
		offset uint64
		width  int
		name   string
	}{
		{13, 1, "extension slots"},
		{84, 2, "compression configuration"},
		{86, 2, "extra devices"},
		{90, 1, "directory block size bits"},
		{91, 1, "xattr prefix count"},
		{96, 8, "packed inode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := bytes.Clone(base)
			patchUint(t, image, superblockOffset+tc.offset, tc.width, 1)
			resealSuperblock(image)

			_, err := open(image, DefaultLimits())
			var feature *FeatureError
			if !errors.As(err, &feature) || feature.Path != "" || !strings.Contains(feature.Feature, tc.name) {
				t.Fatalf("Open() = %v, want FeatureError naming %q", err, tc.name)
			}
		})
	}
}

func TestSuperblockWithoutChecksum(t *testing.T) {
	image := fixture(t, "e0demo")
	field := image[superblockOffset+8:]
	binary.LittleEndian.PutUint32(field, binary.LittleEndian.Uint32(field)&^1)

	img, err := open(image, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	checkTree(t, img, sysextTree)
}

func TestSuperblockPlacement(t *testing.T) {
	image := fixture(t, "e0demo")
	copy(image[2048:], image[1024:1152])
	clear(image[1024:1152])

	_, err := open(image, DefaultLimits())
	if err == nil || !strings.Contains(err.Error(), "no superblock at offset 1024") {
		t.Fatalf("Open() = %v, want a missing superblock at the required offset", err)
	}
}

// Both inode layouts are accepted, with inline tails that mkfs.erofs places
// after the inode. For extended inodes it also emits tails that begin in the
// block after the one the inode starts in. A reader that required the tail in
// the inode's own block would reject those images; one that assumed 32-byte
// inodes would read the tail of every extended inode from the wrong offset.
func TestInodeLayouts(t *testing.T) {
	for _, tc := range []struct {
		fixture  string
		extended bool
	}{
		{"tails-compact", false},
		{"tails-extended", true},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			image := fixture(t, tc.fixture)
			l := locate(t, image)

			var straddling int
			for p, e := range l.entries {
				if e.Type != TypeRegular {
					continue
				}
				off := l.inodeOffset(t, p)
				if got := binary.LittleEndian.Uint16(image[off:])&1 == 1; got != tc.extended {
					t.Fatalf("%s: extended inode = %v, want %v", p, got, tc.extended)
				}
				if e.ino.layout == layoutFlatInline && e.Size%blockSize != 0 && e.ino.inlineOff/blockSize != off/blockSize {
					straddling++
				}
			}
			if tc.extended && straddling == 0 {
				t.Fatal("no inline tail starts in the block after its inode")
			}

			checkTree(t, l.img, tailFiles())
		})
	}
}

func TestInodeExtents(t *testing.T) {
	t.Run("inline tail crosses metadata block", func(t *testing.T) {
		const path = "/opt/katl/e0demo/bin/e0demo"
		image := fixture(t, "e0demo")
		l := locate(t, image)
		ino := l.entries[path].ino
		if ino.layout != layoutFlatInline || ino.inlineOff%blockSize == 0 {
			t.Fatalf("fixture must have an unaligned inline tail")
		}
		patchUint(t, image, l.inodeOffset(t, path)+8, 4, blockSize)
		resealSuperblock(image)

		err := inventory(image, DefaultLimits())
		if !isCorrupt(path + ": inline data of 4096 bytes crosses a block boundary")(err) {
			t.Fatalf("inventory = %v, want inline tail rejection", err)
		}
	})

	t.Run("inline tail after an inode that straddles a block boundary", func(t *testing.T) {
		const path = "/opt/katl/e0demo/bin/e0demo"
		image := fixture(t, "extended")
		l := locate(t, image)
		ino := l.entries[path].ino
		oldOff := l.inodeOffset(t, path)
		dataOff := uint64(len(image)) + blockSize
		newOff := dataOff - compactSize
		image = append(image, make([]byte, 2*blockSize)...)
		copy(image[newOff:newOff+extendedSize], image[oldOff:oldOff+extendedSize])
		copy(image[newOff+extendedSize:], image[ino.inlineOff:ino.inlineOff+ino.size])
		nid := (newOff - l.img.sb.metaBlock*blockSize) / compactSize
		patchUint(t, image, l.dirent(t, image, "/opt/katl/e0demo/bin", "e0demo").offset, 8, nid)
		patchUint(t, image, superblockOffset+36, 4, uint64(len(image))/blockSize)
		resealSuperblock(image)

		img, err := open(image, DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		checkTree(t, img, sysextTree)
	})

	t.Run("extended high block address", func(t *testing.T) {
		const path = "/opt/katl/e0demo/numbers.txt"
		image := fixture(t, "extended")
		l := locate(t, image)
		patchUint(t, image, l.inodeOffset(t, path)+6, 2, 1)
		resealSuperblock(image)

		err := inventory(image, DefaultLimits())
		var feature *FeatureError
		if !errors.As(err, &feature) || feature.Path != path || feature.Feature != "48bit block address" {
			t.Fatalf("inventory = %v, want high block address rejected at %s", err, path)
		}
	})
}

func TestDirectoryOrderAcrossBlocks(t *testing.T) {
	const path = "/usr/share"
	base := fixture(t, "many")
	blocks := locate(t, base).directoryBlocks(t, path)
	if len(blocks) < 2 {
		t.Fatal("fixture requires a multiblock directory")
	}
	firstBlock := blocks[0].dirents(base)
	previous := firstBlock[len(firstBlock)-1]
	next := blocks[1].dirents(base)[0]
	for _, tc := range []struct {
		name, replacement string
	}{
		{"duplicate name", previous.name},
		{"out of order", "e9999"}, // Unique in a tree of fNNNN names.
	} {
		t.Run(tc.name, func(t *testing.T) {
			if len(next.name) != len(tc.replacement) {
				t.Fatalf("cannot replace %q with %q", next.name, tc.replacement)
			}
			image := bytes.Clone(base)
			copy(image[next.nameOffset:], tc.replacement)
			resealSuperblock(image)

			err := inventory(image, DefaultLimits())
			if !isCorrupt(path+": directory entries")(err) ||
				!strings.Contains(err.Error(), "\""+previous.name+"\" and \""+tc.replacement+"\" are not in strictly increasing order") {
				t.Fatalf("inventory = %v, want rejection at the block boundary", err)
			}
		})
	}
}

func TestDirectoryEntryReferences(t *testing.T) {
	const path = "/opt/katl"
	base := fixture(t, "e0demo")
	l := locate(t, base)
	for _, tc := range []struct {
		name, entry string
		edit        func([]byte, fixtureDirent)
		want        string
	}{
		{"wrong .", ".", func(image []byte, d fixtureDirent) {
			patchUint(t, image, d.offset, 8, l.entries["/usr"].ino.nid)
		}, path + ": . does not refer to the directory"},
		{"wrong ..", "..", func(image []byte, d fixtureDirent) {
			patchUint(t, image, d.offset, 8, l.entries["/"].ino.nid)
		}, path + ": .. does not refer to the parent directory"},
		{"missing .", ".", func(image []byte, d fixtureDirent) {
			image[d.nameOffset] = '-'
		}, path + ": directory lacks . entry"},
		{"missing ..", "..", func(image []byte, d fixtureDirent) {
			copy(image[d.nameOffset:], "00")
		}, path + ": directory lacks .. entry"},
		{"type mismatch", "e0demo", func(image []byte, d fixtureDirent) {
			patchUint(t, image, d.offset+10, 1, 1) // A regular dirent naming a directory inode.
		}, path + "/e0demo: directory entry type regular does not match inode type directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := bytes.Clone(base)
			tc.edit(image, l.dirent(t, base, path, tc.entry))
			resealSuperblock(image)

			if err := inventory(image, DefaultLimits()); !isCorrupt(tc.want)(err) {
				t.Fatalf("inventory = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestXattrNameEncoding(t *testing.T) {
	const path = "/opt/katl/e0demo/tagged"
	base := fixture(t, "xattr")
	l := locate(t, base)
	// This fixture has one inline attribute. Its entry index follows the
	// inode, the twelve-byte xattr header and the entry's name length.
	inoOff := l.inodeOffset(t, path)
	inoSize := uint64(compactSize)
	if base[inoOff]&formatExtended != 0 {
		inoSize = extendedSize
	}
	index := inoOff + inoSize + xattrHeader + 1
	for _, tc := range []struct {
		name    string
		at      uint64
		set     byte
		profile bool
		want    string
	}{
		{"no namespace prefix", index, 0, true, `xattr "katl.tag" without a permitted namespace prefix`},
		{"unknown index", index, 5, true, "xattr name index 5"},
		{"long prefix", index, 0x80, true, "xattr_prefixes"},
		{"NUL in name", index + 3, 0, false, "invalid xattr name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := bytes.Clone(base)
			image[tc.at] = tc.set
			resealSuperblock(image)

			err := inventory(image, DefaultLimits())
			if err == nil || !strings.Contains(err.Error(), path+": ") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("inventory = %v, want %q at %s", err, tc.want, path)
			}
			if tc.profile {
				var featureErr *FeatureError
				if !errors.As(err, &featureErr) || errors.Is(err, ErrCorrupt) {
					t.Fatalf("inventory = %v, want a profile rejection", err)
				}
			}
		})
	}
}

func TestSharedXattrBudget(t *testing.T) {
	image := fixture(t, "xattr")
	l := locate(t, image)
	const dir = "/opt/katl/e0demo"
	const shared = 768 // Unused space before the EROFS superblock.
	copy(image[shared:], "\x08\x01\x01\x00katl.tag1")
	newBlock := uint64(len(image))
	image = append(image, make([]byte, blockSize)...)
	patchUint(t, image, superblockOffset+36, 4, uint64(len(image)/blockSize))

	// Two distinct, empty inodes refer to the same shared xattr. Unlike hard
	// links, both need their own names in the inventory.
	for i, name := range []string{"hello.txt", "tagged"} {
		off := newBlock + uint64(i)*64
		patchUint(t, image, off+2, 2, 2) // 12-byte header plus one shared ID.
		patchUint(t, image, off+4, 2, 0o100644)
		patchUint(t, image, off+6, 2, 1)
		image[off+compactSize+4] = 1
		patchUint(t, image, off+compactSize+xattrHeader, 4, shared/4)
		nid := (off - l.img.sb.metaBlock*blockSize) >> inodeSlotBits
		patchUint(t, image, l.dirent(t, image, dir, name).offset, 8, nid)
	}
	resealSuperblock(image)

	for _, tc := range []struct {
		name        string
		bytes       uint64
		sharedReads int
		wantPath    string
	}{
		{"body denied before read", 15, 0, dir + "/hello.txt"},
		{"suffix denied before read", 27, 1, dir + "/hello.txt"},
		{"shared header charged again", 76, 2, dir + "/tagged"},
		{"retained name charged again", 113, 4, dir + "/tagged"},
		{"exact allowance on each walk", 114, 4, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &readTrace{ReaderAt: bytes.NewReader(image)}
			limits := DefaultLimits()
			limits.MaxXattrBytes = tc.bytes
			img, err := Open(r, int64(len(image)), limits)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				r.reads = nil
				entries, err := img.Entries()
				if tc.wantPath != "" {
					if !isLimit("xattr bytes")(err) || !strings.HasPrefix(err.Error(), tc.wantPath+":") {
						t.Fatalf("Entries() = %v, want xattr budget error at %s", err, tc.wantPath)
					}
				} else if err != nil {
					t.Fatal(err)
				} else {
					var got int
					for _, entry := range entries {
						if strings.Join(entry.Xattrs, ",") == "user.katl.tag" {
							got++
						}
					}
					if got != 2 {
						t.Fatalf("found %d entries with user.katl.tag, want 2", got)
					}
				}
				var got int
				for _, read := range r.reads {
					if read.offset == shared || read.offset == shared+4 {
						got++
					}
					if tc.bytes == 15 && read.offset == newBlock+compactSize {
						t.Fatal("xattr body was read beyond the budget")
					}
				}
				if got != tc.sharedReads {
					t.Fatalf("read shared xattr %d times, want %d", got, tc.sharedReads)
				}
			}
		})
	}

	t.Run("body extends past filesystem", func(t *testing.T) {
		image := bytes.Clone(image)
		patchUint(t, image, newBlock+2, 2, 0xffff)
		limits := DefaultLimits()
		limits.MaxXattrBytes = 1
		if err := inventory(image, limits); !isCorrupt("xattrs: corrupt EROFS image: read of")(err) {
			t.Fatalf("inventory = %v, want the xattr body range checked first", err)
		}
	})
}

func TestSymlinkTargetEncoding(t *testing.T) {
	const path = "/usr/bin/e0demo"
	base := fixture(t, "e0demo")
	l := locate(t, base)
	for _, tc := range []struct {
		name string
		edit func([]byte)
		want string
	}{
		{"empty", func(image []byte) {
			patchUint(t, image, l.inodeOffset(t, path)+8, 4, 0)
		}, "symlink target of 0 bytes"},
		{"oversized", func(image []byte) {
			// Borrow the layout and data extent of an existing regular
			// file with enough bytes, so only the symlink size is invalid.
			source := l.inodeOffset(t, "/opt/katl/e0demo/numbers.txt")
			dest := l.inodeOffset(t, path)
			copy(image[dest:dest+2], image[source:source+2])
			copy(image[dest+8:dest+20], image[source+8:source+20])
			patchUint(t, image, dest+8, 4, 4096)
			patchUint(t, image, dest, 2, 0) // Flat plain, compact.
		}, "symlink target of 4096 bytes"},
		{"embedded NUL", func(image []byte) {
			image[l.entries[path].ino.inlineOff+1] = 0
		}, "symlink target contains NUL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := bytes.Clone(base)
			tc.edit(image)
			resealSuperblock(image)

			if err := inventory(image, DefaultLimits()); !isCorrupt(path + ": " + tc.want)(err) {
				t.Fatalf("inventory = %v, want %q at %s", err, tc.want, path)
			}
		})
	}
}

func TestSpecialEntries(t *testing.T) {
	image := fixture(t, "hardlink")
	l := locate(t, image)
	// Reinterpret three existing compact inodes without needing mknod
	// privileges or a Unix socket path short enough for every temp root.
	entries := []struct {
		path, name string
		mode       uint16
		dirType    uint64
		typ        Type
		rdev       uint32
		wantMode   fs.FileMode
	}{
		{"/d/a", "a", 0o026640, 3, TypeCharDevice, 0x103, fs.ModeSetuid | fs.ModeSetgid | 0o640},
		{"/d/b", "b", 0o026640, 3, TypeCharDevice, 0x103, fs.ModeSetuid | fs.ModeSetgid | 0o640},
		{"/d/c", "c", 0o061604, 4, TypeBlockDevice, 0x807, fs.ModeSticky | 0o604},
	}
	for _, e := range entries {
		d := l.dirent(t, image, "/d", e.name)
		off := l.inodeOffset(t, e.path)
		patchUint(t, image, d.offset+10, 1, e.dirType)
		patchUint(t, image, off, 2, 0) // Compact flat plain.
		patchUint(t, image, off+4, 2, uint64(e.mode))
		patchUint(t, image, off+8, 4, 0)
		patchUint(t, image, off+16, 4, uint64(e.rdev))
	}
	resealSuperblock(image)
	got := locate(t, image).entries
	for _, e := range entries {
		if entry := got[e.path]; entry.Type != e.typ || entry.Rdev != e.rdev || entry.Mode != e.wantMode || entry.Size != 0 {
			t.Errorf("%s = %+v, want %s mode %s device %#x and zero size", e.path, entry, e.typ, e.wantMode, e.rdev)
		}
	}

	for _, tc := range []struct {
		mode    uint64
		dirType uint64
		typ     Type
	}{
		{0o010644, 5, TypeFIFO},
		{0o140644, 6, TypeSocket},
	} {
		t.Run(tc.typ.String(), func(t *testing.T) {
			mutated := bytes.Clone(image)
			patchUint(t, mutated, l.dirent(t, image, "/d", "c").offset+10, 1, tc.dirType)
			off := l.inodeOffset(t, "/d/c")
			patchUint(t, mutated, off+4, 2, tc.mode)
			patchUint(t, mutated, off+16, 4, 0)
			resealSuperblock(mutated)

			if entry := locate(t, mutated).entries["/d/c"]; entry.Type != tc.typ || entry.Mode != 0o644 {
				t.Errorf("/d/c = %+v, want %s mode 0644", entry, tc.typ)
			}
		})
	}
}

func TestInventoryLimits(t *testing.T) {
	for _, tc := range []struct {
		name, fixture string
		max           uint64
		set           func(*Limits, uint64)
	}{
		{"image size", "hardlink", uint64(len(fixture(t, "hardlink"))), func(l *Limits, n uint64) { l.MaxImageBytes = n }},
		{"inode count", "hardlink", 5, func(l *Limits, n uint64) { l.MaxInodes = n }},
		{"expanded size", "hardlink", 2 * uint64(len(hardlinkContents)), func(l *Limits, n uint64) { l.MaxExpandedBytes = n }},
		{"directory depth", "deep", 12, func(l *Limits, n uint64) { l.MaxDepth = int(n) }},
		{"path bytes", "loops", retainedPathBytes(locate(t, fixture(t, "loops"))), func(l *Limits, n uint64) { l.MaxPathBytes = n }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := fixture(t, tc.fixture)
			if tc.name == "image size" {
				image = append(image, make([]byte, blockSize)...)
			}
			limits := DefaultLimits()
			tc.set(&limits, tc.max)

			if err := inventory(image, limits); err != nil {
				t.Fatalf("inventory at the limit: %v", err)
			}

			tc.set(&limits, tc.max-1)
			err := inventory(image, limits)
			var limit *LimitError
			if !errors.As(err, &limit) || limit.Limit != tc.name || limit.Max != tc.max-1 || limit.Value != tc.max {
				t.Fatalf("inventory one over the limit = %v, want %s value %d", err, tc.name, tc.max)
			}
		})
	}

	t.Run("declared inodes", func(t *testing.T) {
		image := fixture(t, "hardlink")
		limits := DefaultLimits()
		limits.MaxInodes = 5
		patchUint(t, image, superblockOffset+16, 8, 5)
		resealSuperblock(image)
		if err := inventory(image, limits); err != nil {
			t.Fatalf("inventory at declared inode limit: %v", err)
		}

		patchUint(t, image, superblockOffset+16, 8, 6)
		resealSuperblock(image)
		_, err := open(image, limits)
		if !isLimit("inode count")(err) {
			t.Fatalf("Open() = %v, want declared inode count rejection before walking", err)
		}
	})

	t.Run("root depth and entry", func(t *testing.T) {
		image := fixture(t, "root")
		limits := DefaultLimits()
		limits.MaxDepth = 0
		limits.MaxInodes = 1
		if err := inventory(image, limits); err != nil {
			t.Fatalf("inventory at depth zero with one entry: %v", err)
		}
		// Understate the on-disk count so the walk has to account for root.
		patchUint(t, image, superblockOffset+16, 8, 0)
		resealSuperblock(image)
		limits.MaxInodes = 0
		if err := inventory(image, limits); !isLimit("inode count")(err) {
			t.Fatalf("inventory with no entry allowance = %v, want root to count", err)
		}
	})
}

// retainedPathBytes is what a full walk of the located image keeps of its
// entry paths and symlink targets.
func retainedPathBytes(l located) (total uint64) {
	for _, e := range l.entries {
		total += uint64(len(e.Path) + len(e.Link))
	}
	return total
}

type readTrace struct {
	io.ReaderAt
	reads []fixtureBlock
}

func (r *readTrace) ReadAt(p []byte, off int64) (int, error) {
	r.reads = append(r.reads, fixtureBlock{uint64(off), uint64(len(p))})
	return r.ReaderAt.ReadAt(p, off)
}

func TestInventoryIsSinglePassAndFileReadsAreLazy(t *testing.T) {
	image := fixture(t, "many")
	l := locate(t, image)
	blocks := l.directoryBlocks(t, "/usr/share")
	if len(blocks) < 2 {
		t.Fatal("fixture requires a multiblock directory")
	}
	r := &readTrace{ReaderAt: bytes.NewReader(image)}
	img, err := Open(r, int64(len(image)), DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	r.reads = nil // Count the inventory operation independently of opening it.

	entries, err := img.Entries()
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range blocks {
		var bytesRead uint64
		for _, read := range r.reads {
			start := max(read.offset, block.offset)
			end := min(read.offset+read.size, block.offset+block.size)
			if start < end {
				bytesRead += end - start
			}
		}
		if bytesRead != block.size {
			t.Errorf("directory block at %d: read %d bytes, want %d", block.offset, bytesRead, block.size)
		}
	}
	var headerEntry Entry
	for _, e := range entries {
		if e.Path == "/header" {
			headerEntry = e
			break
		}
	}
	fileOffset := l.entries["/header"].ino.startBlk * blockSize
	for _, read := range r.reads {
		if read.offset < fileOffset+blockSize && read.offset+read.size > fileOffset {
			t.Fatalf("inventory read file data at %d", read.offset)
		}
	}

	r.reads = nil
	file, err := img.Open(headerEntry)
	if err != nil {
		t.Fatal(err)
	}
	var header [4]byte
	if _, err := file.ReadAt(header[:], 0); err != nil || string(header[:]) != "\x7fELF" {
		t.Fatalf("read header = %q, %v", header, err)
	}
	if len(r.reads) != 1 || r.reads[0] != (fixtureBlock{offset: fileOffset, size: 4}) {
		t.Fatalf("reads for a four-byte header = %v, want one four-byte read at %d", r.reads, fileOffset)
	}
}

func TestPathBudgetBeforeSymlinkRead(t *testing.T) {
	image := fixture(t, "loops")
	l := locate(t, image)

	// Sweeping every allowance exhausts the budget at each symlink in turn,
	// whatever order the walk takes.
	atSymlink := 0
	for allowance := range retainedPathBytes(l) {
		limits := DefaultLimits()
		limits.MaxPathBytes = allowance
		r := &readTrace{ReaderAt: bytes.NewReader(image)}
		img, err := Open(r, int64(len(image)), limits)
		if err != nil {
			t.Fatal(err)
		}
		r.reads = nil

		_, err = img.Entries()

		var limit *LimitError
		if !errors.As(err, &limit) || limit.Limit != "path bytes" {
			t.Fatalf("Entries() with %d path bytes = %v, want the path bytes limit", allowance, err)
		}
		refused, _, _ := strings.Cut(err.Error(), ": ")
		e, ok := l.entries[refused]
		if !ok {
			t.Fatalf("Entries() with %d path bytes = %v, want the refused entry's path", allowance, err)
		}
		if e.Type != TypeSymlink {
			continue
		}
		atSymlink++
		target := e.ino.startBlk * blockSize
		if e.ino.layout == layoutFlatInline {
			target = e.ino.inlineOff
		}
		for _, read := range r.reads {
			if read.offset < target+e.Size && read.offset+read.size > target {
				t.Fatalf("with %d path bytes, %s was refused after its target was read at %d", allowance, refused, read.offset)
			}
		}
	}
	if atSymlink == 0 {
		t.Fatal("no allowance was exhausted at a symlink")
	}
}

func TestXattrNamespaces(t *testing.T) {
	img, err := open(fixture(t, "xattr-namespaces"), DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	entries, err := img.Entries()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"/user":     "user.katl.tag",
		"/trusted":  "trusted.overlay.opaque",
		"/security": "security.capability",
		"/acl":      "system.posix_acl_access",
		"/acldir":   "system.posix_acl_default",
	}
	for _, entry := range entries {
		if name, ok := want[entry.Path]; ok {
			if len(entry.Xattrs) != 1 || entry.Xattrs[0] != name {
				t.Errorf("%s xattrs = %q, want %q", entry.Path, entry.Xattrs, name)
			}
			delete(want, entry.Path)
		}
	}
	if len(want) != 0 {
		t.Errorf("fixture paths missing: %v", want)
	}
}
