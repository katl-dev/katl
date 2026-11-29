package extensionimage

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/workstationtest"
)

// fixtureEnv names a directory of prebuilt fixtures, NAME.raw, for hosts
// without mkfs.erofs. exportEnv names a directory to write them to.
const (
	fixtureEnv = "KATL_EXTENSIONIMAGE_FIXTURES"
	exportEnv  = "KATL_EXTENSIONIMAGE_EXPORT"
)

type node struct {
	path     string
	mode     os.FileMode
	content  string
	link     string
	hardlink string
	xattr    string
}

func dir(p string) node             { return node{path: p, mode: os.ModeDir | 0o755} }
func file(p, content string) node   { return node{path: p, mode: 0o644, content: content} }
func exe(p, content string) node    { return node{path: p, mode: 0o755, content: content} }
func symlink(p, target string) node { return node{path: p, mode: os.ModeSymlink | 0o777, link: target} }

func numbers(n int) (content string) {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		b.WriteString(strconv.Itoa(i))
		b.WriteByte('\n')
	}
	return b.String()
}

const (
	sysextRelease  = "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\nSYSEXT_SCOPE=system\nARCHITECTURE=x86-64\nKATL_EXTENSION_ABI=katl-extension-1\n"
	confextRelease = "ID=katlos\nCONFEXT_LEVEL=1\nCONFEXT_SCOPE=system\nARCHITECTURE=x86-64\nKATL_EXTENSION_ABI=katl-extension-1\n"
)

// The sysext and confext trees are the ones merged natively in E0.
var sysextTree = []node{
	dir("usr"), dir("usr/bin"), dir("usr/lib"), dir("usr/lib/e0demo"),
	dir("usr/lib/extension-release.d"), dir("usr/share"), dir("usr/share/e0demo"),
	file("usr/lib/extension-release.d/extension-release.e0demo", sysextRelease),
	exe("usr/bin/e0demo", "#!/bin/sh\necho e0demo\n"),
	file("usr/share/e0demo/hello.txt", "hello from the e0demo sysext\n"),
	file("usr/share/e0demo/numbers.txt", numbers(2000)),
	symlink("usr/lib/e0demo/hello", "../../share/e0demo/hello.txt"),
}

var confextTree = []node{
	dir("etc"), dir("etc/e0demo"), dir("etc/extension-release.d"),
	file("etc/extension-release.d/extension-release.e0demo-conf", confextRelease),
	file("etc/e0demo/e0demo.conf", "greeting=hello from the e0demo confext\n"),
}

const hardlinkContents = "one regular inode, two directory entries\n"

var hardlinkTree = []node{
	dir("d"),
	file("d/a", hardlinkContents),
	{path: "d/b", mode: 0o644, content: hardlinkContents, hardlink: "d/a"},
	file("d/c", hardlinkContents),
}

var legacyTree = []node{
	{path: "usr", mode: os.ModeDir | 0o755, xattr: "user.overlay.origin"},
	file("usr/payload", numbers(2000)),
}

func withXattr(tree []node) []node {
	return append(append([]node{}, tree...), node{path: "usr/share/e0demo/tagged", mode: 0o644, content: "x\n", xattr: "user.katl.tag"})
}

// tailFiles are regular files whose sizes, each 29 bytes longer than the one
// before, give a range of inline tail lengths and include files over a block,
// so inode placement runs across block boundaries.
func tailFiles() []node {
	var tree []node
	for i := range 150 {
		size := 29*i + 1
		tree = append(tree, file(fmt.Sprintf("t%03d", i), strings.Repeat(fmt.Sprintf("%03d:", i), size)[:size]))
	}
	return tree
}

func manyFiles(n int) []node {
	tree := []node{dir("usr"), dir("usr/share"), file("header", "\x7fELF"+numbers(2000))}
	for i := range n {
		tree = append(tree, file(fmt.Sprintf("usr/share/f%04d", i), "x"))
	}
	return tree
}

func deepTree(depth int) []node {
	var tree []node
	p := "d"
	for range depth {
		tree = append(tree, dir(p))
		p += "/d"
	}
	return tree
}

type fixtureSpec struct {
	tree []node
	args []string
	// blobdev adds an extra blob device next to the image.
	blobdev bool
}

// fixtures are the producer fixtures: two valid images and one image per
// feature the profile excludes, built with the builder's image profile plus the listed
// options.
var fixtures = map[string]fixtureSpec{
	"e0demo":      {tree: sysextTree},
	"e0demo-conf": {tree: confextTree},
	"noinline":    {tree: sysextTree, args: []string{"-Enoinline_data"}},
	"extended":    {tree: sysextTree, args: []string{"-Eforce-inode-extended"}},
	// The inode layout is fixed by option, not by what mkfs.erofs derives
	// from SOURCE_DATE_EPOCH or the build time.
	"tails-compact":  {tree: tailFiles(), args: []string{"-Eforce-inode-compact"}},
	"tails-extended": {tree: tailFiles(), args: []string{"-Eforce-inode-extended"}},
	"xattr":          {tree: withXattr(sysextTree)},
	"xattr-namespaces": {tree: []node{
		{path: "trusted", mode: 0o644, content: "x", xattr: "trusted.overlay.opaque"},
		{path: "security", mode: 0o644, content: "x", xattr: "security.capability"},
	}},
	"loops":          {tree: append(append([]node{}, sysextTree...), symlink("usr/lib/e0demo/a", "b"), symlink("usr/lib/e0demo/b", "a"), symlink("usr/lib/e0demo/self", "self"), symlink("usr/lib/e0demo/up", "../../../../../.."))},
	"many":           {tree: manyFiles(300)},
	"deep":           {tree: deepTree(12)},
	"root":           {},
	"hardlink":       {tree: hardlinkTree},
	"legacy":         {tree: legacyTree},
	"lz4":            {tree: sysextTree, args: []string{"-zlz4"}},
	"zstd":           {tree: sysextTree, args: []string{"-zzstd"}},
	"ztailpacking":   {tree: sysextTree, args: []string{"-zlz4hc", "-Eztailpacking"}},
	"fragments":      {tree: sysextTree, args: []string{"-zlz4hc", "-Efragments"}},
	"dedupe":         {tree: []node{file("first", numbers(20000)), file("second", numbers(20000))}, args: []string{"-zlz4hc", "-Ededupe"}},
	"metabox":        {tree: sysextTree, args: []string{"-zlz4", "-m4096"}},
	"chunked":        {tree: sysextTree, args: []string{"--chunksize=4096"}},
	"blobdev":        {tree: sysextTree, args: []string{"--chunksize=4096"}, blobdev: true},
	"48bit":          {tree: sysextTree, args: []string{"-E48bit"}},
	"dot-omitted":    {tree: sysextTree, args: []string{"-Edot-omitted"}},
	"xattr-prefix":   {tree: withXattr(sysextTree), args: []string{"--xattr-prefix=user.katl."}},
	"xattr-digest":   {tree: sysextTree, args: []string{"--xattr-inode-digest=user.katl.digest"}},
	"blocksize-1024": {tree: sysextTree, args: []string{"-b1024"}},
}

func fixture(t testing.TB, name string) []byte {
	t.Helper()
	if dir := os.Getenv(fixtureEnv); dir != "" {
		data, err := os.ReadFile(filepath.Join(dir, name+".raw"))
		if err != nil {
			t.Fatalf("prebuilt fixture: %v", err)
		}
		return data
	}
	spec, ok := fixtures[name]
	if !ok {
		t.Fatalf("no fixture %q", name)
	}
	if os.Getenv("KATL_REQUIRE_TOOLS") != "1" {
		t.Setenv("KATL_REQUIRE_TOOLS", "1")
	}
	return build(t, workstationtest.Tool(t, "mkfs.erofs"), spec)
}

func build(t testing.TB, mkfs string, spec fixtureSpec) []byte {
	t.Helper()
	work := t.TempDir()

	image := filepath.Join(work, "image.raw")
	args := slices.Clone(spec.args)
	if spec.blobdev {
		args = append(args, "--blobdev="+filepath.Join(work, "blob"))
	}
	if err := MakeImage(t.Context(), mkfs, image, fixtureTar(t, spec.tree), args...); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(image)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyFixtureXattrs(t, image, data, spec); err != nil {
		t.Fatalf("fixture producer: %v", err)
	}
	return data
}

// fixtureTar supplies only the declared metadata, avoiding host filesystem
// attributes such as com.apple.provenance on macOS.
func fixtureTar(t testing.TB, tree []node) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, n := range append([]node{dir(".")}, tree...) {
		h := tar.Header{Name: n.path, Mode: int64(n.mode.Perm())}
		switch {
		case n.hardlink != "":
			h.Typeflag, h.Linkname = tar.TypeLink, n.hardlink
		case n.mode.IsDir():
			h.Typeflag = tar.TypeDir
		case n.mode&os.ModeSymlink != 0:
			h.Typeflag, h.Linkname = tar.TypeSymlink, n.link
		default:
			h.Typeflag, h.Size = tar.TypeReg, int64(len(n.content))
		}
		if n.xattr != "" {
			h.PAXRecords = map[string]string{"SCHILY.xattr." + n.xattr: "1"}
		}
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := w.Write([]byte(n.content)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

// verifyFixtureXattrs checks the bytes mkfs wrote before the fixture reaches
// any reader test. For deliberately out-of-profile images, dump.erofs resolves
// the fixture's paths and metadata layout while the same xattr scanner reads
// the records, including names without a Linux namespace.
func verifyFixtureXattrs(t testing.TB, image string, data []byte, spec fixtureSpec) error {
	t.Helper()
	img, err := open(data, DefaultLimits())
	if err != nil {
		if len(spec.args) == 0 {
			return err
		}
		return verifyFeatureFixtureXattrs(t, image, data, spec)
	}
	entries, err := img.Entries()
	if err != nil {
		return err
	}
	want := make(map[string]string, len(spec.tree))
	for _, n := range spec.tree {
		if n.xattr != "" {
			want["/"+n.path] = n.xattr
		}
	}
	for _, entry := range entries {
		if err := checkFixtureXattrs(entry.Path, want[entry.Path], entry.Xattrs); err != nil {
			return err
		}
		delete(want, entry.Path)
	}
	for path, name := range want {
		return fmt.Errorf("%s: missing xattr %q", path, name)
	}
	return nil
}

func checkFixtureXattrs(path, want string, names []string) error {
	for _, name := range names {
		if name != want || want == "" {
			return fmt.Errorf("%s: undeclared xattr %q", path, name)
		}
		want = ""
	}
	if want != "" {
		return fmt.Errorf("%s: missing xattr %q", path, want)
	}
	return nil
}

func TestFixtureXattrLeak(t *testing.T) {
	data := fixture(t, "xattr")
	// Keep the file in the specification and withdraw only its xattr.
	spec := fixtures["xattr"]
	spec.tree = slices.Clone(spec.tree)
	spec.tree[len(spec.tree)-1].xattr = ""

	err := verifyFixtureXattrs(t, "", data, spec)
	if err == nil || !strings.Contains(err.Error(), `/usr/share/e0demo/tagged: undeclared xattr "user.katl.tag"`) {
		t.Fatalf("fixture verification = %v, want undeclared xattr and its path", err)
	}
}

func verifyFeatureFixtureXattrs(t testing.TB, image string, data []byte, spec fixtureSpec) error {
	t.Helper()
	if len(data) < superblockOffset+superblockSize {
		return fmt.Errorf("image is too short for an EROFS superblock")
	}
	dump := workstationtest.Tool(t, "dump.erofs")
	dumpInode := func(option string) ([]byte, error) {
		args := []string{option}
		if spec.blobdev {
			args = append(args, "--device="+filepath.Join(filepath.Dir(image), "blob"))
		}
		return exec.CommandContext(t.Context(), dump, append(args, image)...).CombinedOutput()
	}
	le := binary.LittleEndian
	sb := data[superblockOffset:]
	block := uint64(1) << sb[12]
	metaBase := uint64(le.Uint32(sb[40:44])) * block
	sharedBase := uint64(le.Uint32(sb[44:48])) * block
	raw := &Image{r: bytes.NewReader(data), fsBytes: uint64(len(data))}
	budget := xattrBudget{max: DefaultLimits().MaxXattrBytes}
	var metabox []byte
	var digest string
	for _, arg := range spec.args {
		if value, ok := strings.CutPrefix(arg, "--xattr-inode-digest="); ok {
			digest = value
		}
	}

	for _, n := range append([]node{dir("")}, spec.tree...) {
		path := "/" + n.path
		output, err := dumpInode("--path=" + path)
		if err != nil {
			return fmt.Errorf("%s: read fixture inode: %w\n%s", path, err, output)
		}
		var nid, inodeSize, xattrSize uint64
		for line := range strings.Lines(string(output)) {
			switch {
			case strings.HasPrefix(line, "NID:"):
				_, err = fmt.Sscanf(line, "NID: %d", &nid)
			case strings.HasPrefix(line, "Inode size:"):
				_, err = fmt.Sscanf(line, "Inode size: %d   Xattr size: %d", &inodeSize, &xattrSize)
			}
			if err != nil {
				return fmt.Errorf("%s: read fixture inode: %w", path, err)
			}
		}
		if inodeSize == 0 {
			return fmt.Errorf("%s: missing fixture inode metadata in %q", path, output)
		}
		want := n.xattr
		if digest != "" && n.mode.IsRegular() {
			want = digest
		}
		if xattrSize == 0 {
			if err := checkFixtureXattrs(path, want, nil); err != nil {
				return err
			}
			continue
		}

		metadata, base := data, metaBase
		const metaboxNIDFlag = 1 << 63
		if nid&metaboxNIDFlag != 0 {
			nid &^= metaboxNIDFlag
			if metabox == nil {
				if len(sb) < 136 {
					return fmt.Errorf("%s: fixture superblock is missing its metabox nid", path)
				}
				metaboxNID := le.Uint64(sb[128:136])
				metabox, err = exec.CommandContext(t.Context(), dump, "--cat", fmt.Sprintf("--nid=%d", metaboxNID), image).Output()
				if err != nil {
					return fmt.Errorf("%s: read fixture metabox: %w", path, err)
				}
			}
			metadata, base = metabox, 0
		}
		off := base + nid<<inodeSlotBits + inodeSize
		if off > uint64(len(metadata)) || xattrSize > uint64(len(metadata))-off {
			return fmt.Errorf("%s: fixture xattr body is outside its metadata", path)
		}
		var names []string
		xattrImage := raw
		if le.Uint32(sb[8:12])&0x08 != 0 { // Shared attributes also live in the metabox.
			xattrImage = &Image{r: bytes.NewReader(metabox), fsBytes: uint64(len(metabox))}
		}
		err = xattrImage.scanXattrs(metadata[off:off+xattrSize], sharedBase, &budget, func(index uint8, suffix []byte) error {
			name, err := featureFixtureXattrName(data, index, suffix)
			if err != nil {
				return err
			}
			names = append(names, name)
			return nil
		})
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err := checkFixtureXattrs(path, want, names); err != nil {
			return err
		}
	}
	return nil
}

func featureFixtureXattrName(data []byte, index uint8, suffix []byte) (string, error) {
	infix := ""
	if index&0x80 != 0 {
		// Both feature fixtures ask mkfs for exactly one plain long prefix.
		sb := data[superblockOffset:]
		off := uint64(binary.LittleEndian.Uint32(sb[92:96])) * 4
		if index != 0x80 || sb[91] != 1 || off+3 > uint64(len(data)) {
			return "", fmt.Errorf("unexpected fixture xattr prefix index %d", index)
		}
		size := uint64(binary.LittleEndian.Uint16(data[off:]))
		if size == 0 || off+2+size > uint64(len(data)) {
			return "", fmt.Errorf("invalid fixture xattr prefix size %d", size)
		}
		index = data[off+2]
		infix = string(data[off+3 : off+2+size])
	}
	prefix, ok := xattrPrefixes[index]
	if !ok && index != 0 {
		return "", fmt.Errorf("unknown fixture xattr index %d for %q", index, suffix)
	}
	return prefix + infix + string(suffix), nil
}

// TestExportFixtures writes the producer fixtures for hosts without
// mkfs.erofs and for the native merge.
func TestExportFixtures(t *testing.T) {
	out := os.Getenv(exportEnv)
	if out == "" {
		t.Skipf("%s is unset", exportEnv)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(fixtures))
	for name := range fixtures {
		names = append(names, name)
	}
	slices.Sort(names)
	var hashes strings.Builder
	for _, name := range names {
		data := fixture(t, name)
		filename := name + ".raw"
		if err := os.WriteFile(filepath.Join(out, filename), data, 0o644); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&hashes, "%x  %s\n", sha256.Sum256(data), filename)
	}
	if err := os.WriteFile(filepath.Join(out, "SHA256SUMS"), []byte(hashes.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Hostile images are derived from producer fixtures by patching on-disk
// structures at offsets found through the reader itself; the tests assert
// only the reader's verdict on the result.

func patchUint(t *testing.T, image []byte, off uint64, size int, value uint64) {
	t.Helper()
	switch size {
	case 1:
		image[off] = byte(value)
	case 2:
		binary.LittleEndian.PutUint16(image[off:], uint16(value))
	case 4:
		binary.LittleEndian.PutUint32(image[off:], uint32(value))
	case 8:
		binary.LittleEndian.PutUint64(image[off:], value)
	default:
		t.Fatalf("patch size %d", size)
	}
}

func resealSuperblock(image []byte) {
	sb := image[superblockOffset:blockSize]
	clear(sb[4:8])
	binary.LittleEndian.PutUint32(sb[4:8], ^crc32.Checksum(sb, crc32.MakeTable(crc32.Castagnoli)))
}

type located struct {
	img     *Image
	entries map[string]Entry
}

func locate(t *testing.T, image []byte) located {
	t.Helper()
	img, err := Open(bytes.NewReader(image), int64(len(image)), DefaultLimits())
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	list, err := img.Entries()
	if err != nil {
		t.Fatalf("Entries() = %v", err)
	}
	byPath := map[string]Entry{}
	for _, e := range list {
		byPath[e.Path] = e
	}
	return located{img: img, entries: byPath}
}

func (l located) inodeOffset(t *testing.T, p string) uint64 {
	t.Helper()
	e, ok := l.entries[p]
	if !ok {
		t.Fatalf("no entry %s", p)
	}
	off, err := l.img.inodeOffset(e.ino.nid)
	if err != nil {
		t.Fatal(err)
	}
	return off
}

type fixtureBlock struct {
	offset, size uint64
}

func (l located) directoryBlocks(t *testing.T, dirPath string) []fixtureBlock {
	t.Helper()
	e, ok := l.entries[dirPath]
	if !ok || e.Type != TypeDirectory {
		t.Fatalf("no directory %s", dirPath)
	}
	var blocks []fixtureBlock
	for at := uint64(0); at < e.Size; at += blockSize {
		block := fixtureBlock{offset: e.ino.startBlk*blockSize + at, size: min(blockSize, e.Size-at)}
		if e.ino.layout == layoutFlatInline && at+blockSize >= e.Size {
			block.offset = e.ino.inlineOff
		}
		blocks = append(blocks, block)
	}
	return blocks
}

type fixtureDirent struct {
	offset, nameOffset uint64
	name               string
}

func (b fixtureBlock) dirents(image []byte) []fixtureDirent {
	data := image[b.offset : b.offset+b.size]
	count := uint64(binary.LittleEndian.Uint16(data[8:10])) / direntSize
	var entries []fixtureDirent
	for i := range count {
		start := uint64(binary.LittleEndian.Uint16(data[i*direntSize+8:]))
		end := b.size
		if i+1 < count {
			end = uint64(binary.LittleEndian.Uint16(data[(i+1)*direntSize+8:]))
		}
		name, _, _ := bytes.Cut(data[start:end], []byte{0})
		entries = append(entries, fixtureDirent{b.offset + i*direntSize, b.offset + start, string(name)})
	}
	return entries
}

func (l located) dirent(t *testing.T, image []byte, dirPath, child string) fixtureDirent {
	t.Helper()
	for _, block := range l.directoryBlocks(t, dirPath) {
		for _, entry := range block.dirents(image) {
			if entry.name == child {
				return entry
			}
		}
	}
	t.Fatalf("no dirent %s in %s", child, dirPath)
	return fixtureDirent{}
}
