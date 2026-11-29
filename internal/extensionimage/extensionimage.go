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

	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/sysextimage"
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
	// MaxImageBytes bounds the declared file system bytes within the supplied section.
	MaxImageBytes uint64
	// MaxInodes bounds both the superblock's inode count and the entries
	// the walk produces.
	MaxInodes uint64
	// MaxExpandedBytes bounds the total size of regular files, counting
	// each inode once.
	MaxExpandedBytes uint64
	// MaxDepth bounds directory depth, with the root at zero.
	MaxDepth int
	// MaxXattrBytes bounds the combined bytes read for xattr metadata and
	// retained for names, including a per-name charge for the slice entries.
	MaxXattrBytes uint64
	// MaxPathBytes bounds the bytes retained for entry paths and symlink
	// targets, root included.
	MaxPathBytes uint64
}

// DefaultLimits returns the inspection limits for one file system. Bundle
// acquisition limits apply separately to the downloaded layer.
func DefaultLimits() Limits {
	// BIRD v3.4.0-katl.9 declares 729 blocks and 46 inodes, with 46
	// inventory entries, 2,978,866 regular-file bytes and a directory
	// depth of 4. The limits leave room for larger payloads, wider trees
	// and deeper private data directories while bounding inspection.
	//
	// MaxXattrBytes and MaxPathBytes each allow an average of 1 KiB per
	// inode at MaxInodes. For xattrs that is room for a POSIX ACL pair and
	// security.capability on every inode. For paths it is room for three
	// 255-byte components and a 255-byte symlink target on every entry,
	// against a worst case of about 12 KiB per entry (33 components at
	// MaxDepth and a 4095-byte target), about 100 MiB in all. The path
	// charge counts no string headers, unlike the xattr charge, because its
	// basis is that average.
	return Limits{
		MaxImageBytes:    256 << 20,
		MaxInodes:        8192,
		MaxExpandedBytes: 256 << 20,
		MaxDepth:         32,
		MaxXattrBytes:    8 << 20,
		MaxPathBytes:     8 << 20,
	}
}

// legacyLimits returns the limits for the file system of a legacy image: the
// default limits except in size, so that bundle acquisition admits no layer
// too large to inspect. An inventory reads no regular file contents, so the
// inode, path, xattr and depth limits alone bound its work. Only
// LegacyInventory applies these limits.
func legacyLimits() Limits {
	limits := DefaultLimits()
	limits.MaxImageBytes = payloadbundle.MaxBundleBytes
	limits.MaxExpandedBytes = payloadbundle.MaxBundleBytes
	return limits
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
	// Xattrs are the sorted, read-only names of the entry's extended
	// attributes. Hard-linked entries can share this slice.
	Xattrs []string

	ino *inode
	img *Image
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

// Open validates a bare EROFS image of size bytes. The reader must refer to
// stable content for the lifetime of the Image and any file readers it yields.
func Open(r io.ReaderAt, size int64, limits Limits) (*Image, error) {
	partitioned, err := sysextimage.HasPartitionTable(r, size)
	if err != nil {
		return nil, err
	}
	if partitioned {
		return nil, errors.New("image has a partition table; an extension image must be a bare EROFS file system")
	}
	return openFilesystem(r, size, limits)
}

// OpenLegacy validates the EROFS file system in a legacy extension image's
// GPT root partition. The reader must refer to stable content for the
// lifetime of the Image and any file readers it yields.
func OpenLegacy(r io.ReaderAt, size int64, limits Limits) (*Image, error) {
	root, err := sysextimage.RootPartition(r, size)
	if err != nil {
		return nil, err
	}
	return openFilesystem(root, root.Size(), limits)
}

func openFilesystem(r io.ReaderAt, size int64, limits Limits) (*Image, error) {
	if limits.MaxDepth < 0 {
		return nil, fmt.Errorf("maximum directory depth must be nonnegative, got %d", limits.MaxDepth)
	}
	if size < superblockOffset+superblockSize {
		return nil, corrupt("image of %d bytes is too small for an EROFS superblock", size)
	}
	block := make([]byte, blockSize)
	n, err := io.NewSectionReader(r, 0, size).ReadAt(block, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read superblock: %w", err)
	}
	if n < superblockOffset+superblockSize {
		return nil, fmt.Errorf("read superblock: %w", io.ErrUnexpectedEOF)
	}
	sbBytes := block[superblockOffset:]
	le := binary.LittleEndian

	if le.Uint32(sbBytes[0:4]) != magic {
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
		return nil, &FeatureError{Feature: fmt.Sprintf("xattr prefix count (%d)", prefixes)}
	}
	if packed := le.Uint64(sbBytes[96:104]); packed != 0 {
		return nil, &FeatureError{Feature: "packed inode"}
	}

	if sb.compat&compatSBChecksum != 0 {
		if size < blockSize {
			return nil, corrupt("image of %d bytes is shorter than its superblock block", size)
		}
		if n < blockSize {
			return nil, fmt.Errorf("read superblock checksum block: %w", io.ErrUnexpectedEOF)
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
	var names []string
	if extra := compat &^ acceptedCompat; extra != 0 {
		names = featureNames(names, extra, compatNames, "compat")
	}
	names = featureNames(names, incompat, incompatNames, "incompat")
	if len(names) != 0 {
		return &FeatureError{Feature: strings.Join(names, ", ")}
	}
	return nil
}

func featureNames(out []string, set uint32, names map[uint32]string, class string) []string {
	for set != 0 {
		bit := uint32(1) << bits.TrailingZeros32(set)
		set &^= bit
		if name, ok := names[bit]; ok {
			out = append(out, name)
		} else {
			out = append(out, fmt.Sprintf("unknown %s bit 0x%x", class, bit))
		}
	}
	return out
}

// readAt reads exactly len(p) bytes at off, within the file system.
func (img *Image) readAt(p []byte, off uint64) error {
	if err := img.checkRange(off, uint64(len(p))); err != nil {
		return err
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

func (img *Image) checkRange(off, size uint64) error {
	if off > img.fsBytes || size > img.fsBytes-off {
		return corrupt("read of %d bytes at %d is outside the %d-byte file system", size, off, img.fsBytes)
	}
	return nil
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

func (img *Image) readInode(nid uint64, name string, xattrs *xattrBudget) (*inode, error) {
	off, err := img.inodeOffset(nid)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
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

	if format&formatNlink1OrDotOmitted != 0 {
		feature := "nlink_1"
		if typ == TypeDirectory {
			feature = "dot-omitted"
		}
		return nil, &FeatureError{Feature: feature, Path: name}
	}
	if extra := format &^ formatKnownProfileBits; extra != 0 {
		return nil, &FeatureError{Feature: fmt.Sprintf("inode format bits 0x%x", extra), Path: name}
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
		names, err := img.readXattrs(off+size, xattrBytes, xattrs)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		ino.xattrs = names
	}

	switch typ {
	case TypeCharDevice, TypeBlockDevice, TypeFIFO, TypeSocket:
		if ino.size != 0 {
			return nil, corrupt("%s: special file has size %d", name, ino.size)
		}
		if typ == TypeCharDevice || typ == TypeBlockDevice {
			ino.rdev = iu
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
// with an inline tail that stays within one block. The tail may begin in the
// block after the one where the inode starts: a 64-byte inode that straddles a
// block boundary is valid, as the kernel and fsck.erofs read it.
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
			return corrupt("%s: inline data of %d bytes crosses a block boundary", name, tail)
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

type xattrBudget struct {
	used, max uint64
}

func (b *xattrBudget) charge(size uint64) error {
	total, overflow := bits.Add64(b.used, size, 0)
	if overflow != 0 {
		return corrupt("xattr byte count overflows uint64")
	}
	if total > b.max {
		return &LimitError{Limit: "xattr bytes", Value: total, Max: b.max}
	}
	b.used = total
	return nil
}

// readXattrs returns the names of the inline and shared xattrs in the
// xattrBytes-long body at off. Values are not needed for inventory.
func (img *Image) readXattrs(off, xattrBytes uint64, budget *xattrBudget) ([]string, error) {
	if err := img.checkRange(off, xattrBytes); err != nil {
		return nil, fmt.Errorf("xattrs: %w", err)
	}
	if err := budget.charge(xattrBytes); err != nil {
		return nil, err
	}
	body := make([]byte, xattrBytes)
	if err := img.readAt(body, off); err != nil {
		return nil, fmt.Errorf("xattrs: %w", err)
	}

	var names []string
	err := img.scanXattrs(body, img.sb.xattrBlock*blockSize, budget, func(index uint8, suffix []byte) error {
		name, err := budget.name(index, suffix)
		if err != nil {
			return err
		}
		names = append(names, name)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

func (img *Image) scanXattrs(body []byte, sharedBase uint64, budget *xattrBudget, visit func(uint8, []byte) error) error {
	xattrBytes := uint64(len(body))
	if xattrBytes < xattrHeader {
		return corrupt("truncated xattr body")
	}
	shared := uint64(body[4])
	if xattrHeader+4*shared > xattrBytes {
		return corrupt("xattr body of %d bytes cannot hold %d shared ids", xattrBytes, shared)
	}
	le := binary.LittleEndian
	var entry [4 + maxNameLen]byte
	for i := range shared {
		id := uint64(le.Uint32(body[xattrHeader+4*i:]))
		entryOff := sharedBase + id*4
		if err := budget.charge(4); err != nil {
			return err
		}
		if err := img.readAt(entry[:4], entryOff); err != nil {
			return fmt.Errorf("shared xattr %d: %w", id, err)
		}
		nameLen := uint64(entry[0])
		valueLen := uint64(le.Uint16(entry[2:4]))
		if err := img.checkRange(entryOff+4, nameLen+valueLen); err != nil {
			return fmt.Errorf("shared xattr %d: %w", id, err)
		}
		if err := budget.charge(nameLen); err != nil {
			return err
		}
		if err := img.readAt(entry[4:4+nameLen], entryOff+4); err != nil {
			return fmt.Errorf("shared xattr %d: %w", id, err)
		}
		if err := visit(entry[1], entry[4:4+nameLen]); err != nil {
			return err
		}
	}
	for pos := xattrHeader + 4*shared; pos < xattrBytes; {
		if pos+4 > xattrBytes {
			return corrupt("truncated inline xattr entry")
		}
		nameLen := uint64(body[pos])
		valueLen := uint64(le.Uint16(body[pos+2 : pos+4]))
		end := pos + 4 + nameLen + valueLen
		if end > xattrBytes {
			return corrupt("inline xattr entry of %d bytes overruns its body", end-pos)
		}
		if err := visit(body[pos+1], body[pos+4:pos+4+nameLen]); err != nil {
			return err
		}
		pos = (end + 3) &^ 3
	}
	return nil
}

func (b *xattrBudget) name(index uint8, suffix []byte) (string, error) {
	if index == 0 {
		return "", &FeatureError{Feature: fmt.Sprintf("xattr %q without a permitted namespace prefix", suffix)}
	}
	if index&0x80 != 0 {
		return "", &FeatureError{Feature: "xattr_prefixes"}
	}
	prefix, ok := xattrPrefixes[index]
	if !ok {
		return "", &FeatureError{Feature: fmt.Sprintf("xattr name index %d", index)}
	}
	acl := index == 2 || index == 3
	if (len(suffix) == 0) != acl || bytes.IndexByte(suffix, 0) >= 0 || len(prefix)+len(suffix) > maxNameLen {
		return "", corrupt("invalid xattr name %q", prefix+string(suffix))
	}
	// Charge a string slot at its size on 64-bit hosts, even for repeated
	// references to a shared attribute, before copying and sorting names.
	if err := b.charge(uint64(16 + len(prefix) + len(suffix))); err != nil {
		return "", err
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
func (img *Image) readDir(dir *inode, parent uint64, name string, inventoried uint64) ([]dirent, error) {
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
				if total := inventoried + uint64(len(entries)) + 1; total > img.limits.MaxInodes {
					return nil, &LimitError{Limit: "inode count", Value: total, Max: img.limits.MaxInodes}
				}
				entries = append(entries, dirent{name: entryName, nid: nid, typ: typ})
			}
		}
	}
	if !dot {
		return nil, corrupt("%s: directory lacks . entry", name)
	}
	if !dotdot {
		return nil, corrupt("%s: directory lacks .. entry", name)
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
	if img.limits.MaxInodes == 0 {
		return nil, &LimitError{Limit: "inode count", Value: 1, Max: 0}
	}
	xattrs := xattrBudget{max: img.limits.MaxXattrBytes}
	root, err := img.readInode(img.sb.rootNID, "/", &xattrs)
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
	var retained uint64
	// retain charges an entry's path and symlink target before the walk
	// keeps them.
	retain := func(p string, targetBytes uint64) error {
		total, overflow := bits.Add64(retained, uint64(len(p))+targetBytes, 0)
		if overflow != 0 {
			return corrupt("path byte count overflows uint64")
		}
		if total > img.limits.MaxPathBytes {
			return fmt.Errorf("%s: %w", p, &LimitError{Limit: "path bytes", Value: total, Max: img.limits.MaxPathBytes})
		}
		retained = total
		return nil
	}
	if err := retain("/", 0); err != nil {
		return nil, err
	}
	visitedDirs := map[uint64]string{root.nid: "/"}
	inodes := map[uint64]*inode{root.nid: root}
	var expanded uint64
	entries := []Entry{img.entryOf(root, "/", "")}
	stack := []pending{{dir: root, parent: root.nid, path: "/"}}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		children, err := img.readDir(cur.dir, cur.parent, cur.path, uint64(len(entries)))
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			childPath := path.Join(cur.path, child.name)
			ino, seen := inodes[child.nid]
			if !seen {
				ino, err = img.readInode(child.nid, childPath, &xattrs)
				if err != nil {
					return nil, err
				}
				inodes[child.nid] = ino
			}
			if ino.typ != child.typ {
				return nil, corrupt("%s: directory entry type %s does not match inode type %s", childPath, child.typ, ino.typ)
			}
			targetBytes := uint64(0)
			if ino.typ == TypeSymlink {
				if ino.size == 0 || ino.size > maxSymlinkLen {
					return nil, corrupt("%s: symlink target of %d bytes", childPath, ino.size)
				}
				targetBytes = ino.size
			}
			if err := retain(childPath, targetBytes); err != nil {
				return nil, err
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
				target := make([]byte, ino.size)
				if _, err := img.data(ino).ReadAt(target, 0); err != nil {
					return nil, fmt.Errorf("%s: read symlink: %w", childPath, err)
				}
				if bytes.IndexByte(target, 0) >= 0 {
					return nil, corrupt("%s: symlink target contains NUL", childPath)
				}
				link = string(target)
			case TypeRegular:
				if !seen {
					total, overflow := bits.Add64(expanded, ino.size, 0)
					if overflow != 0 {
						return nil, corrupt("expanded regular-file size overflows uint64")
					}
					expanded = total
					if expanded > img.limits.MaxExpandedBytes {
						return nil, &LimitError{Limit: "expanded size", Value: expanded, Max: img.limits.MaxExpandedBytes}
					}
				}
			}
			entries = append(entries, img.entryOf(ino, childPath, link))
		}
	}
	slices.SortFunc(entries, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
	return entries, nil
}

func (img *Image) entryOf(ino *inode, p, link string) Entry {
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
		ino:    ino,
		img:    img,
	}
}

// Open returns a reader over the contents of the regular file e, which
// must come from this image's Entries.
func (img *Image) Open(e Entry) (*io.SectionReader, error) {
	if e.img != img || e.ino == nil {
		return nil, fmt.Errorf("%s: entry does not belong to this image", e.Path)
	}
	if e.ino.typ != TypeRegular {
		return nil, fmt.Errorf("%s is a %s, not a regular file", e.Path, e.ino.typ)
	}
	return img.data(e.ino), nil
}
