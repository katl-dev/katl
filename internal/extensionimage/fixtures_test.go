package extensionimage

import (
	"archive/tar"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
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
	// value is the value of xattr, or "1" if empty.
	value string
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
	dir("opt"), dir("opt/katl"), dir("opt/katl/e0demo"), dir("opt/katl/e0demo/bin"),
	dir("usr"), dir("usr/bin"), dir("usr/lib"), dir("usr/lib/extension-release.d"),
	file("usr/lib/extension-release.d/extension-release.e0demo", sysextRelease),
	exe("opt/katl/e0demo/bin/e0demo", "#!/bin/sh\necho e0demo\n"),
	file("opt/katl/e0demo/hello.txt", "hello from the e0demo sysext\n"),
	file("opt/katl/e0demo/numbers.txt", numbers(2000)),
	symlink("usr/bin/e0demo", "../../opt/katl/e0demo/bin/e0demo"),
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

// aclValue is a minimal POSIX ACL in xattr version 2: a little-endian version,
// then a tag, permissions and ID for the owner, the group and others.
const aclValue = "\x02\x00\x00\x00" +
	"\x01\x00\x06\x00\xff\xff\xff\xff" +
	"\x04\x00\x04\x00\xff\xff\xff\xff" +
	"\x20\x00\x04\x00\xff\xff\xff\xff"

var legacyTree = []node{
	{path: "usr", mode: os.ModeDir | 0o755, xattr: "user.overlay.origin"},
	file("usr/payload", numbers(2000)),
}

var legacyTypesTree = []node{
	dir("usr"), dir("usr/lib"),
	file("usr/lib/payload", "payload\n"),
	symlink("usr/lib/relative", "payload"),
	symlink("usr/lib/absolute", "/usr/lib/payload"),
	{path: "usr/lib/pipe", mode: os.ModeNamedPipe | 0o600},
}

func withXattr(tree []node) []node {
	return append(append([]node{}, tree...), node{path: "opt/katl/e0demo/tagged", mode: 0o644, content: "x\n", xattr: "user.katl.tag"})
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
		{path: "user", mode: 0o644, content: "x", xattr: "user.katl.tag"},
		{path: "acl", mode: 0o644, content: "x", xattr: "system.posix_acl_access", value: aclValue},
		{path: "acldir", mode: os.ModeDir | 0o755, xattr: "system.posix_acl_default", value: aclValue},
	}},
	"loops":          {tree: append(append([]node{}, sysextTree...), symlink("opt/katl/e0demo/a", "b"), symlink("opt/katl/e0demo/b", "a"), symlink("opt/katl/e0demo/self", "self"), symlink("opt/katl/e0demo/up", "../../../../../.."))},
	"many":           {tree: manyFiles(300)},
	"deep":           {tree: deepTree(12)},
	"root":           {},
	"hardlink":       {tree: hardlinkTree},
	"legacy":         {tree: legacyTree},
	"legacy-types":   {tree: legacyTypesTree},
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
	if err := verifyFixtureXattrs(t, data, spec); err != nil {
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
		case n.mode&os.ModeNamedPipe != 0:
			h.Typeflag = tar.TypeFifo
		case n.mode&os.ModeSymlink != 0:
			h.Typeflag, h.Linkname = tar.TypeSymlink, n.link
		default:
			h.Typeflag, h.Size = tar.TypeReg, int64(len(n.content))
		}
		if n.xattr != "" {
			h.PAXRecords = map[string]string{"SCHILY.xattr." + n.xattr: cmp.Or(n.value, "1")}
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

// verifyFixtureXattrs checks the xattrs mkfs wrote to each inode before the
// fixture reaches any reader test. A fixture built with extra mkfs args may
// fail to open and then passes unchecked: such an image is only rejected at
// its superblock, before any inode is read, so an undeclared xattr in it
// cannot make a test pass.
func verifyFixtureXattrs(t testing.TB, data []byte, spec fixtureSpec) error {
	t.Helper()
	img, err := open(data, DefaultLimits())
	if err != nil {
		if len(spec.args) == 0 {
			return err
		}
		return nil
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

	err := verifyFixtureXattrs(t, data, spec)
	if err == nil || !strings.Contains(err.Error(), `/opt/katl/e0demo/tagged: undeclared xattr "user.katl.tag"`) {
		t.Fatalf("fixture verification = %v, want undeclared xattr and its path", err)
	}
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
