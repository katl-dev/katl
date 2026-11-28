package extensionimage

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/workstationtest"
	"golang.org/x/sys/unix"
)

// producerArgs are the mkfs.erofs options of the extension image profile:
// 4096-byte blocks on every build host, a fixed timestamp applied to every
// inode, a cleared UUID and root ownership, and nothing that enables
// compression, chunks, extra devices, fragments or 48-bit layout.
var producerArgs = []string{"--quiet", "-b4096", "-T0", "--all-time", "-Uclear", "--all-root"}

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
// feature the profile excludes, built with producerArgs plus the listed
// options.
var fixtures = map[string]fixtureSpec{
	"e0demo":         {tree: sysextTree},
	"e0demo-conf":    {tree: confextTree},
	"noinline":       {tree: sysextTree, args: []string{"-Enoinline_data"}},
	"extended":       {tree: sysextTree, args: []string{"-Eforce-inode-extended"}},
	"xattr":          {tree: withXattr(sysextTree)},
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
	src := filepath.Join(work, "src")
	writeTree(t, src, spec.tree)

	image := filepath.Join(work, "image.raw")
	args := append(append([]string{}, producerArgs...), spec.args...)
	if spec.blobdev {
		args = append(args, "--blobdev="+filepath.Join(work, "blob"))
	}
	args = append(args, image, src)
	cmd := exec.CommandContext(t.Context(), mkfs, args...)
	cmd.Env = append(cmd.Environ(), "SOURCE_DATE_EPOCH=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mkfs.erofs %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	data, err := os.ReadFile(image)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// writeTree sets every mode explicitly so the image does not depend on the
// umask, and creates entries in reverse order so that it cannot depend on
// creation order either.
func writeTree(t testing.TB, root string, tree []node) {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	ordered := append([]node{}, tree...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].path > ordered[j].path })
	for _, n := range ordered {
		p := filepath.Join(root, n.path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		switch {
		case n.hardlink != "":
			// Create hard links after their targets exist.
			continue
		case n.mode.IsDir():
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
		case n.mode&os.ModeSymlink != 0:
			if err := os.Symlink(n.link, p); err != nil {
				t.Fatal(err)
			}
		default:
			if err := os.WriteFile(p, []byte(n.content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if n.xattr != "" {
			if err := unix.Setxattr(p, n.xattr, []byte("1"), 0); err != nil {
				t.Fatalf("set xattr %s on the fixture tree: %v", n.xattr, err)
			}
		}
	}
	for _, n := range ordered {
		if n.hardlink != "" {
			if err := os.Link(filepath.Join(root, n.hardlink), filepath.Join(root, n.path)); err != nil {
				t.Fatal(err)
			}
		}
		if n.mode&os.ModeSymlink == 0 {
			if err := os.Chmod(filepath.Join(root, n.path), n.mode.Perm()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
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
