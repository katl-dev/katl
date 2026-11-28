// Package extensionimage reads extension images in the EROFS profile of
// ADR-020 in userspace, without a mount or privilege.
//
// The profile is a bare EROFS file system: no partition table, 4096-byte
// blocks, one device, uncompressed flat data, no chunk-based files, long
// xattr prefixes, fragments, metabox or 48-bit layout. Open rejects any other
// feature flag by name before reading an inode, and the walk rejects
// per-inode encodings outside the profile, so the reader never needs to
// understand them.
//
// Every read is bounded by the file system's own block count and by Limits.
// The walk visits each directory once, so a crafted directory cycle or a
// directory reached by two paths fails rather than recursing.
//
// This is spike code for E0; E7 owns the production reader.
package extensionimage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math/bits"
	"path"
	"slices"
	"strings"
)

const (
	superblockOffset = 1024
	superblockSize   = 128
	magic            = 0xE0F5E1E2

	blockSizeBits = 12
	blockSize     = 1 << blockSizeBits

	// Inodes are addressed in 32-byte slots from the metadata start block.
	inodeSlotBits = 5
	compactSize   = 32
	extendedSize  = 64
	direntSize    = 12
	xattrHeader   = 12

	maxNameLen    = 255
	maxSymlinkLen = 4095
)

// Accepted compatible feature flags. Every other bit, known or not, is
// rejected by name so that the profile is closed.
const (
	compatSBChecksum  = 0x1
	compatMtime       = 0x2
	compatXattrFilter = 0x4
	acceptedCompat    = compatSBChecksum | compatMtime | compatXattrFilter
)

// Feature bit names follow dump.erofs. Several incompatible bits have two
// meanings in erofs-utils, depending on whether compression is enabled; both
// are named.
var compatNames = map[uint32]string{
	0x01: "sb_csum",
	0x02: "mtime",
	0x04: "xattr_filter",
	0x08: "shared_ea_in_metabox",
	0x10: "plain_xattr_pfx",
	0x20: "ishare_xattrs",
}

var incompatNames = map[uint32]string{
	0x001: "lz4_0padding",
	0x002: "compr_cfgs/big_pcluster",
	0x004: "chunked_file",
	0x008: "device_table/compr_head2",
	0x010: "ztailpacking",
	0x020: "fragments/dedupe",
	0x040: "xattr_prefixes",
	0x080: "48bit",
	0x100: "metabox",
}

// Data layouts from the inode's i_format.
const (
	layoutFlatPlain          = 0
	layoutCompressedFull     = 1
	layoutFlatInline         = 2
	layoutCompressedCompact  = 3
	layoutChunkBased         = 4
	formatExtended           = 0x1
	formatLayoutMask         = 0x7 << 1
	formatKnownProfileBits   = formatExtended | formatLayoutMask
	formatNlink1OrDotOmitted = 1 << 4
)

// FeatureError reports an image that uses an EROFS feature outside the
// profile.
type FeatureError struct {
	Feature string
	// Path is the entry that uses the feature, or empty for a superblock flag.
	Path string
}

func (e *FeatureError) Error() string {
	if e.Path == "" {
		return fmt.Sprintf("EROFS feature %s is not allowed in an extension image", e.Feature)
	}
	return fmt.Sprintf("%s: EROFS feature %s is not allowed in an extension image", e.Path, e.Feature)
}

// LimitError reports an image that exceeds one of the reader's limits.
type LimitError struct {
	Limit string
	Value uint64
	Max   uint64
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("extension image exceeds the %s limit: %d > %d", e.Limit, e.Value, e.Max)
}

// ErrCorrupt wraps every structural inconsistency in an image.
var ErrCorrupt = errors.New("corrupt EROFS image")

func corrupt(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, args...))
}

// Limits bound the work done on an untrusted image.
type Limits struct {
	// MaxImageBytes bounds the file system size the superblock declares.
	MaxImageBytes uint64
	// MaxInodes bounds both the superblock's inode count and the entries
	// the walk produces.
	MaxInodes uint64
	// MaxExpandedBytes bounds the total size of regular files, counting
	// each inode once.
	MaxExpandedBytes uint64
	// MaxDepth bounds directory nesting below the root.
	MaxDepth int
}

// DefaultLimits are placeholders for the spike; the ADR fixes the values.
var DefaultLimits = Limits{
	MaxImageBytes:    4 << 30,
	MaxInodes:        1 << 17,
	MaxExpandedBytes: 4 << 30,
	MaxDepth:         64,
}

// Type is the type of an entry.
type Type uint8

const (
	TypeRegular Type = iota + 1
	TypeDirectory
	TypeCharDevice
	TypeBlockDevice
	TypeFIFO
	TypeSocket
	TypeSymlink
)

func (t Type) String() string {
	switch t {
	case TypeRegular:
		return "regular"
	case TypeDirectory:
		return "directory"
	case TypeCharDevice:
		return "char-device"
	case TypeBlockDevice:
		return "block-device"
	case TypeFIFO:
		return "fifo"
	case TypeSocket:
		return "socket"
	case TypeSymlink:
		return "symlink"
	}
	return fmt.Sprintf("type(%d)", uint8(t))
}

// Entry is one path in an image.
type Entry struct {
	// Path is absolute and clean; the root is "/".
	Path string
	Type Type
	// Mode holds the permission bits and the setuid, setgid and sticky bits.
	Mode     fs.FileMode
	UID, GID uint32
	Nlink    uint32
	Size     uint64
	// Link is the target of a symlink.
	Link string
	// Rdev is the device number of a device node.
	Rdev uint32
	// Xattrs are the full names of the entry's extended attributes, sorted.
	Xattrs []string

	nid uint64
}

// Image is an open extension image.
type Image struct {
	r      io.ReaderAt
	limits Limits
	sb     superblock
	// fsBytes is the declared file system size; no read goes past it.
	fsBytes uint64
}

type superblock struct {
	compat, incompat uint32
	rootNID          uint64
	inodes           uint64
	blocks           uint64
	metaBlock        uint64
	xattrBlock       uint64
}

// Open validates the superblock of the image in r, which is size bytes
// long, against the profile and limits.
func Open(r io.ReaderAt, size int64, limits Limits) (*Image, error) {
	if size < superblockOffset+superblockSize {
		return nil, corrupt("image of %d bytes is too small for an EROFS superblock", size)
	}
	block := make([]byte, blockSize)
	n, err := r.ReadAt(block, 0)
	if n < superblockOffset+superblockSize {
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("read superblock: %w", err)
	}
	sbBytes := block[superblockOffset:]
	le := binary.LittleEndian

	if le.Uint32(sbBytes[0:4]) != magic {
		if len(block) >= 520 && string(block[512:520]) == "EFI PART" {
			return nil, errors.New("image has a GPT partition table; an extension image must be a bare EROFS file system")
		}
		return nil, errors.New("image is not an EROFS file system: no superblock at offset 1024")
	}
	if bitsVal := sbBytes[12]; bitsVal != blockSizeBits {
		return nil, fmt.Errorf("EROFS block size %d is not allowed in an extension image; the profile requires %d", uint64(1)<<min(bitsVal, 63), blockSize)
	}

	sb := superblock{
		compat:     le.Uint32(sbBytes[8:12]),
		incompat:   le.Uint32(sbBytes[80:84]),
		rootNID:    uint64(le.Uint16(sbBytes[14:16])),
		inodes:     le.Uint64(sbBytes[16:24]),
		blocks:     uint64(le.Uint32(sbBytes[36:40])),
		metaBlock:  uint64(le.Uint32(sbBytes[40:44])),
		xattrBlock: uint64(le.Uint32(sbBytes[44:48])),
	}

	// Feature flags are checked before anything they change the meaning of.
	if err := checkFeatures(sb.compat, sb.incompat); err != nil {
		return nil, err
	}
	if extSlots := sbBytes[13]; extSlots != 0 {
		return nil, &FeatureError{Feature: fmt.Sprintf("superblock extension slots (%d)", extSlots)}
	}
	if algs := le.Uint16(sbBytes[84:86]); algs != 0 {
		return nil, &FeatureError{Feature: fmt.Sprintf("compression configuration 0x%x", algs)}
	}
	if devices := le.Uint16(sbBytes[86:88]); devices != 0 {
		return nil, &FeatureError{Feature: fmt.Sprintf("extra devices (%d)", devices)}
	}
	if dirBits := sbBytes[90]; dirBits != 0 {
		return nil, &FeatureError{Feature: fmt.Sprintf("directory block size bits %d", dirBits)}
	}
	if prefixes := sbBytes[91]; prefixes != 0 {
		return nil, &FeatureError{Feature: "xattr_prefixes"}
	}
	if packed := le.Uint64(sbBytes[96:104]); packed != 0 {
		return nil, &FeatureError{Feature: "packed inode"}
	}

	if sb.compat&compatSBChecksum != 0 {
		if size < blockSize {
			return nil, corrupt("image of %d bytes is shorter than its superblock block", size)
		}
		checked := bytes.Clone(block[superblockOffset:])
		want := le.Uint32(checked[4:8])
		clear(checked[4:8])
		// erofs-utils and the kernel take crc32c seeded with ~0 and do not
		// invert the result; the standard library inverts both.
		if got := ^crc32.Checksum(checked, crc32.MakeTable(crc32.Castagnoli)); got != want {
			return nil, corrupt("superblock checksum 0x%08x, computed 0x%08x", want, got)
		}
	}

	fsBytes := sb.blocks * blockSize
	if fsBytes > limits.MaxImageBytes {
		return nil, &LimitError{Limit: "image size", Value: fsBytes, Max: limits.MaxImageBytes}
	}
	if fsBytes > uint64(size) {
		return nil, corrupt("file system of %d blocks needs %d bytes but the image has %d", sb.blocks, fsBytes, size)
	}
	if sb.inodes > limits.MaxInodes {
		return nil, &LimitError{Limit: "inode count", Value: sb.inodes, Max: limits.MaxInodes}
	}
	if sb.metaBlock >= sb.blocks {
		return nil, corrupt("metadata block %d is outside the %d-block file system", sb.metaBlock, sb.blocks)
	}
	if sb.xattrBlock >= sb.blocks {
		return nil, corrupt("shared xattr block %d is outside the %d-block file system", sb.xattrBlock, sb.blocks)
	}
	return &Image{r: r, limits: limits, sb: sb, fsBytes: fsBytes}, nil
}

func checkFeatures(compat, incompat uint32) error {
	if extra := incompat; extra != 0 {
		return &FeatureError{Feature: featureNames(extra, incompatNames, "incompat")}
	}
	if extra := compat &^ acceptedCompat; extra != 0 {
		return &FeatureError{Feature: featureNames(extra, compatNames, "compat")}
	}
	return nil
}

func featureNames(set uint32, names map[uint32]string, class string) string {
	var out []string
	for set != 0 {
		bit := uint32(1) << bits.TrailingZeros32(set)
		set &^= bit
		if name, ok := names[bit]; ok {
			out = append(out, name)
		} else {
			out = append(out, fmt.Sprintf("unknown %s bit 0x%x", class, bit))
		}
	}
	return strings.Join(out, ", ")
}

// readAt reads exactly len(p) bytes at off, within the file system.
func (img *Image) readAt(p []byte, off uint64) error {
	end := off + uint64(len(p))
	if end < off || end > img.fsBytes {
		return corrupt("read of %d bytes at %d is outside the %d-byte file system", len(p), off, img.fsBytes)
	}
	n, err := img.r.ReadAt(p, int64(off))
	if n == len(p) {
		return nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("read at %d: %w", off, err)
}

type inode struct {
	nid       uint64
	typ       Type
	mode      fs.FileMode
	uid, gid  uint32
	nlink     uint32
	size      uint64
	layout    uint8
	startBlk  uint64
	rdev      uint32
	xattrs    []string
	inlineOff uint64 // file system offset of inline tail data
}

func (img *Image) inodeOffset(nid uint64) (uint64, error) {
	if nid > (img.fsBytes >> inodeSlotBits) {
		return 0, corrupt("inode %d is outside the file system", nid)
	}
	return img.sb.metaBlock*blockSize + nid<<inodeSlotBits, nil
}

func (img *Image) readInode(nid uint64, name string) (*inode, error) {
	off, err := img.inodeOffset(nid)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, extendedSize)
	if err := img.readAt(buf[:compactSize], off); err != nil {
		return nil, fmt.Errorf("%s: inode %d: %w", name, nid, err)
	}
	le := binary.LittleEndian
	format := le.Uint16(buf[0:2])
	mode := le.Uint16(buf[4:6])
	ino := &inode{nid: nid, layout: uint8((format & formatLayoutMask) >> 1)}

	typ, err := modeType(mode)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	ino.typ = typ
	ino.mode = permissions(mode)

	if extra := format &^ formatKnownProfileBits; extra != 0 {
		feature := fmt.Sprintf("inode format bits 0x%x", extra)
		if extra == formatNlink1OrDotOmitted {
			feature = "nlink_1"
			if typ == TypeDirectory {
				feature = "dot-omitted"
			}
		}
		return nil, &FeatureError{Feature: feature, Path: name}
	}
	switch ino.layout {
	case layoutFlatPlain, layoutFlatInline:
	case layoutCompressedFull, layoutCompressedCompact:
		return nil, &FeatureError{Feature: "compressed data layout", Path: name}
	case layoutChunkBased:
		return nil, &FeatureError{Feature: "chunk-based data layout", Path: name}
	default:
		return nil, corrupt("%s: unknown data layout %d", name, ino.layout)
	}

	xattrCount := uint64(le.Uint16(buf[2:4]))
	iu := le.Uint32(buf[16:20])
	size := uint64(compactSize)
	if format&formatExtended != 0 {
		size = extendedSize
		if err := img.readAt(buf, off); err != nil {
			return nil, fmt.Errorf("%s: inode %d: %w", name, nid, err)
		}
		if hi := le.Uint16(buf[6:8]); hi != 0 {
			return nil, &FeatureError{Feature: "48bit block address", Path: name}
		}
		ino.size = le.Uint64(buf[8:16])
		ino.uid = le.Uint32(buf[24:28])
		ino.gid = le.Uint32(buf[28:32])
		ino.nlink = le.Uint32(buf[44:48])
	} else {
		ino.nlink = uint32(le.Uint16(buf[6:8]))
		ino.size = uint64(le.Uint32(buf[8:12]))
		ino.uid = uint32(le.Uint16(buf[24:26]))
		ino.gid = uint32(le.Uint16(buf[26:28]))
	}

	xattrBytes := uint64(0)
	if xattrCount > 0 {
		xattrBytes = xattrHeader + 4*(xattrCount-1)
		names, err := img.readXattrs(off+size, xattrBytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		ino.xattrs = names
	}

	switch typ {
	case TypeCharDevice, TypeBlockDevice, TypeFIFO, TypeSocket:
		ino.rdev = iu
		if ino.size != 0 {
			return nil, corrupt("%s: special file has size %d", name, ino.size)
		}
		return ino, nil
	}

	ino.startBlk = uint64(iu)
	if err := img.checkExtent(ino, off+size+xattrBytes, name); err != nil {
		return nil, err
	}
	return ino, nil
}

// checkExtent confirms that the inode's data lies inside the file system,
// with an inline tail confined to the inode's metadata block as the kernel
// requires.
func (img *Image) checkExtent(ino *inode, inlineOff uint64, name string) error {
	if ino.size > img.fsBytes {
		return corrupt("%s: size %d exceeds the %d-byte file system", name, ino.size, img.fsBytes)
	}
	blocks := (ino.size + blockSize - 1) / blockSize
	rawBlocks := blocks
	if ino.layout == layoutFlatInline && blocks > 0 {
		rawBlocks = blocks - 1
		tail := ino.size - rawBlocks*blockSize
		if inlineOff%blockSize+tail > blockSize {
			return corrupt("%s: inline data of %d bytes crosses its metadata block", name, tail)
		}
		if inlineOff+tail > img.fsBytes {
			return corrupt("%s: inline data is outside the file system", name)
		}
		ino.inlineOff = inlineOff
	}
	if rawBlocks > 0 {
		if ino.startBlk >= img.sb.blocks || rawBlocks > img.sb.blocks-ino.startBlk {
			return corrupt("%s: data blocks %d+%d are outside the %d-block file system", name, ino.startBlk, rawBlocks, img.sb.blocks)
		}
	}
	return nil
}

func modeType(mode uint16) (Type, error) {
	switch mode & 0o170000 {
	case 0o100000:
		return TypeRegular, nil
	case 0o040000:
		return TypeDirectory, nil
	case 0o020000:
		return TypeCharDevice, nil
	case 0o060000:
		return TypeBlockDevice, nil
	case 0o010000:
		return TypeFIFO, nil
	case 0o140000:
		return TypeSocket, nil
	case 0o120000:
		return TypeSymlink, nil
	}
	return 0, corrupt("unknown file type in mode 0%o", mode)
}

func permissions(mode uint16) fs.FileMode {
	m := fs.FileMode(mode & 0o777)
	if mode&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if mode&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if mode&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return m
}

var xattrPrefixes = map[uint8]string{
	1: "user.",
	2: "system.posix_acl_access",
	3: "system.posix_acl_default",
	4: "trusted.",
	6: "security.",
}

// readXattrs returns the names of the inline and shared xattrs in the
// xattrBytes-long body at off. Values are not needed for inventory.
func (img *Image) readXattrs(off, xattrBytes uint64) ([]string, error) {
	body := make([]byte, xattrBytes)
	if err := img.readAt(body, off); err != nil {
		return nil, fmt.Errorf("xattrs: %w", err)
	}
	shared := uint64(body[4])
	if xattrHeader+4*shared > xattrBytes {
		return nil, corrupt("xattr body of %d bytes cannot hold %d shared ids", xattrBytes, shared)
	}
	le := binary.LittleEndian
	var names []string
	for i := range shared {
		id := uint64(le.Uint32(body[xattrHeader+4*i:]))
		entry := make([]byte, 4+maxNameLen)
		entryOff := img.sb.xattrBlock*blockSize + id*4
		if err := img.readAt(entry[:4], entryOff); err != nil {
			return nil, fmt.Errorf("shared xattr %d: %w", id, err)
		}
		nameLen := uint64(entry[0])
		if err := img.readAt(entry[4:4+nameLen], entryOff+4); err != nil {
			return nil, fmt.Errorf("shared xattr %d: %w", id, err)
		}
		name, err := xattrName(entry[1], entry[4:4+nameLen])
		if err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	for pos := xattrHeader + 4*shared; pos < xattrBytes; {
		if pos+4 > xattrBytes {
			return nil, corrupt("truncated inline xattr entry")
		}
		nameLen := uint64(body[pos])
		valueLen := uint64(le.Uint16(body[pos+2 : pos+4]))
		end := pos + 4 + nameLen + valueLen
		if end > xattrBytes {
			return nil, corrupt("inline xattr entry of %d bytes overruns its body", end-pos)
		}
		name, err := xattrName(body[pos+1], body[pos+4:pos+4+nameLen])
		if err != nil {
			return nil, err
		}
		names = append(names, name)
		pos = (end + 3) &^ 3
	}
	slices.Sort(names)
	return names, nil
}

func xattrName(index uint8, suffix []byte) (string, error) {
	if index&0x80 != 0 {
		return "", &FeatureError{Feature: "xattr_prefixes"}
	}
	prefix, ok := xattrPrefixes[index]
	if !ok {
		return "", corrupt("xattr name index %d", index)
	}
	if len(suffix) == 0 && !strings.HasPrefix(prefix, "system.") {
		return "", corrupt("empty xattr name")
	}
	return prefix + string(suffix), nil
}

// data returns a reader over the inode's contents.
func (img *Image) data(ino *inode) *io.SectionReader {
	return io.NewSectionReader(&inodeData{img: img, ino: ino}, 0, int64(ino.size))
}

type inodeData struct {
	img *Image
	ino *inode
}

// ReadAt maps logical offsets to the inode's raw blocks and, for an inline
// layout, to the tail stored after the inode. Extents were checked when the
// inode was read.
func (d *inodeData) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	size := d.ino.size
	if uint64(off) >= size {
		return 0, io.EOF
	}
	rawBytes := size
	if d.ino.layout == layoutFlatInline && size > 0 {
		rawBytes = (size - 1) / blockSize * blockSize
	}
	n := 0
	for n < len(p) && uint64(off)+uint64(n) < size {
		pos := uint64(off) + uint64(n)
		var chunk []byte
		var at uint64
		if pos < rawBytes {
			chunk = p[n:min(uint64(len(p)), uint64(n)+rawBytes-pos)]
			at = d.ino.startBlk*blockSize + pos
		} else {
			chunk = p[n:min(uint64(len(p)), uint64(n)+size-pos)]
			at = d.ino.inlineOff + pos - rawBytes
		}
		if err := d.img.readAt(chunk, at); err != nil {
			return n, err
		}
		n += len(chunk)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

type dirent struct {
	name string
	nid  uint64
	typ  Type
}

var direntTypes = map[uint8]Type{
	1: TypeRegular,
	2: TypeDirectory,
	3: TypeCharDevice,
	4: TypeBlockDevice,
	5: TypeFIFO,
	6: TypeSocket,
	7: TypeSymlink,
}

// readDir returns the directory's entries without "." and "..", after
// checking that those two point at the directory and its parent and that
// names are unique and sorted, as the kernel's binary-search lookup assumes.
// A listing the kernel would resolve differently is corrupt.
func (img *Image) readDir(dir *inode, parent uint64, name string) ([]dirent, error) {
	if dir.size == 0 {
		return nil, corrupt("%s: empty directory has no . and .. entries", name)
	}
	data := img.data(dir)
	block := make([]byte, blockSize)
	var entries []dirent
	var dot, dotdot bool
	var last string
	for start := uint64(0); start < dir.size; start += blockSize {
		blockLen := min(uint64(blockSize), dir.size-start)
		if _, err := data.ReadAt(block[:blockLen], int64(start)); err != nil {
			return nil, fmt.Errorf("%s: read directory: %w", name, err)
		}
		b := block[:blockLen]
		if blockLen < direntSize {
			return nil, corrupt("%s: directory block of %d bytes", name, blockLen)
		}
		le := binary.LittleEndian
		first := uint64(le.Uint16(b[8:10]))
		if first < direntSize || first%direntSize != 0 || first > blockLen {
			return nil, corrupt("%s: directory block name offset %d", name, first)
		}
		count := first / direntSize
		for i := range count {
			d := b[i*direntSize:]
			nameOff := uint64(le.Uint16(d[8:10]))
			nameEnd := blockLen
			if i+1 < count {
				nameEnd = uint64(le.Uint16(b[(i+1)*direntSize+8:]))
			}
			if nameOff < first || nameEnd > blockLen || nameEnd <= nameOff {
				return nil, corrupt("%s: directory entry %d name bounds %d-%d", name, i, nameOff, nameEnd)
			}
			raw := b[nameOff:nameEnd]
			if i+1 == count {
				// The last name runs to the end of the block or its padding.
				if z := bytes.IndexByte(raw, 0); z >= 0 {
					raw = raw[:z]
				}
			}
			entryName := string(raw)
			if err := checkName(entryName); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			if entryName <= last {
				return nil, corrupt("%s: directory entries %q and %q are not in strictly increasing order", name, last, entryName)
			}
			last = entryName
			nid := le.Uint64(d[0:8])
			typ, ok := direntTypes[d[10]]
			if !ok {
				return nil, corrupt("%s/%s: directory entry type %d", name, entryName, d[10])
			}
			switch entryName {
			case ".":
				if nid != dir.nid || typ != TypeDirectory {
					return nil, corrupt("%s: . does not refer to the directory", name)
				}
				dot = true
			case "..":
				if nid != parent || typ != TypeDirectory {
					return nil, corrupt("%s: .. does not refer to the parent directory", name)
				}
				dotdot = true
			default:
				entries = append(entries, dirent{name: entryName, nid: nid, typ: typ})
				if uint64(len(entries)) > img.limits.MaxInodes {
					return nil, &LimitError{Limit: "inode count", Value: uint64(len(entries)), Max: img.limits.MaxInodes}
				}
			}
		}
	}
	if !dot || !dotdot {
		return nil, corrupt("%s: directory lacks . or ..", name)
	}
	return entries, nil
}

func checkName(name string) error {
	if name == "" || len(name) > maxNameLen || strings.ContainsAny(name, "/\x00") {
		return corrupt("invalid directory entry name %q", name)
	}
	return nil
}

// Entries walks the image and returns every path, sorted, root first.
func (img *Image) Entries() ([]Entry, error) {
	root, err := img.readInode(img.sb.rootNID, "/")
	if err != nil {
		return nil, err
	}
	if root.typ != TypeDirectory {
		return nil, corrupt("root inode is a %s", root.typ)
	}

	type pending struct {
		dir    *inode
		parent uint64
		path   string
		depth  int
	}
	visitedDirs := map[uint64]string{root.nid: "/"}
	counted := map[uint64]bool{}
	var expanded uint64
	entries := []Entry{entryOf(root, "/", "")}
	stack := []pending{{dir: root, parent: root.nid, path: "/"}}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		children, err := img.readDir(cur.dir, cur.parent, cur.path)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			childPath := path.Join(cur.path, child.name)
			if uint64(len(entries)) >= img.limits.MaxInodes {
				return nil, &LimitError{Limit: "inode count", Value: uint64(len(entries)) + 1, Max: img.limits.MaxInodes}
			}
			ino, err := img.readInode(child.nid, childPath)
			if err != nil {
				return nil, err
			}
			if ino.typ != child.typ {
				return nil, corrupt("%s: directory entry type %s does not match inode type %s", childPath, child.typ, ino.typ)
			}

			link := ""
			switch ino.typ {
			case TypeDirectory:
				if first, seen := visitedDirs[ino.nid]; seen {
					return nil, corrupt("%s: directory inode %d is already reachable as %s", childPath, ino.nid, first)
				}
				visitedDirs[ino.nid] = childPath
				if cur.depth+1 > img.limits.MaxDepth {
					return nil, &LimitError{Limit: "directory depth", Value: uint64(cur.depth + 1), Max: uint64(img.limits.MaxDepth)}
				}
				stack = append(stack, pending{dir: ino, parent: cur.dir.nid, path: childPath, depth: cur.depth + 1})
			case TypeSymlink:
				if ino.size == 0 || ino.size > maxSymlinkLen {
					return nil, corrupt("%s: symlink target of %d bytes", childPath, ino.size)
				}
				target := make([]byte, ino.size)
				if _, err := img.data(ino).ReadAt(target, 0); err != nil {
					return nil, fmt.Errorf("%s: read symlink: %w", childPath, err)
				}
				if bytes.IndexByte(target, 0) >= 0 {
					return nil, corrupt("%s: symlink target contains NUL", childPath)
				}
				link = string(target)
			case TypeRegular:
				if !counted[ino.nid] {
					counted[ino.nid] = true
					expanded += ino.size
					if expanded > img.limits.MaxExpandedBytes {
						return nil, &LimitError{Limit: "expanded size", Value: expanded, Max: img.limits.MaxExpandedBytes}
					}
				}
			}
			entries = append(entries, entryOf(ino, childPath, link))
		}
	}
	slices.SortFunc(entries, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
	return entries, nil
}

func entryOf(ino *inode, p, link string) Entry {
	return Entry{
		Path:   p,
		Type:   ino.typ,
		Mode:   ino.mode,
		UID:    ino.uid,
		GID:    ino.gid,
		Nlink:  ino.nlink,
		Size:   ino.size,
		Link:   link,
		Rdev:   ino.rdev,
		Xattrs: ino.xattrs,
		nid:    ino.nid,
	}
}

// Open returns a reader over the contents of the regular file e, which
// must come from this image's Entries.
func (img *Image) Open(e Entry) (*io.SectionReader, error) {
	if e.Type != TypeRegular {
		return nil, fmt.Errorf("%s is a %s, not a regular file", e.Path, e.Type)
	}
	ino, err := img.readInode(e.nid, e.Path)
	if err != nil {
		return nil, err
	}
	return img.data(ino), nil
}
