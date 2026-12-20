package devstorage

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/katl-dev/katl/internal/gittest"
	"github.com/katl-dev/katl/internal/workstationtest"
)

// The contract tests run every backend on whatever filesystem the test
// directory is on. The copying backend exercises the fallback everywhere, and
// the native backend exercises that filesystem's clone and snapshot support
// where it has any.
var backends = []struct {
	name  string
	store store
}{
	{"copying", copying},
	{"native", native},
}

func eachBackend(t *testing.T, test func(t *testing.T, s store)) {
	t.Helper()
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) { test(t, backend.store) })
	}
}

func write(t *testing.T, path string, data []byte, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := []string{}
	for _, entry := range entries {
		found = append(found, entry.Name())
	}
	return found
}

// sparseFile writes data, a 16 MiB hole and more data, and returns the
// contents the file must read as.
func sparseFile(t *testing.T, path string) []byte {
	t.Helper()
	const hole = 16 << 20
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	head, tail := bytes.Repeat([]byte("head"), 1024), bytes.Repeat([]byte("tail"), 1024)
	if _, err := file.WriteAt(head, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt(tail, int64(len(head))+hole); err != nil {
		t.Fatal(err)
	}
	return slices.Concat(head, make([]byte, hole), tail)
}

func allocated(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Blocks * 512
}

func TestCloneFileKeepsBytesAndHoles(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src")
		want := sparseFile(t, src)
		if allocated(t, src) > int64(len(want))/2 {
			t.Skip("the test directory's filesystem does not keep holes")
		}

		dst := filepath.Join(dir, "nested", "dst")
		if err := s.CloneFile(src, dst, 0o640); err != nil {
			t.Fatal(err)
		}

		// A copy through io.Copy or copy_file_range writes the hole out.
		if got := read(t, dst); !bytes.Equal(got, want) {
			t.Fatal("clone differs from its source")
		}
		if got := allocated(t, dst); got > int64(len(want))/2 {
			t.Fatalf("clone allocates %d bytes for a %d byte file that is mostly hole", got, len(want))
		}
		if info, err := os.Stat(dst); err != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("mode = %v, %v; want 0640", info, err)
		}
	})
}

func TestCloneFileGivesTheDestinationItsOwnBytes(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
		write(t, src, []byte("source"), 0o644)
		if err := s.CloneFile(src, dst, 0o644); err != nil {
			t.Fatal(err)
		}

		write(t, dst, []byte("changed"), 0o644)

		// A hard link would carry the change back to the source.
		if got := read(t, src); string(got) != "source" {
			t.Fatalf("source = %q after writing the clone", got)
		}
	})
}

func TestCloneFileReplacesByRename(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
		write(t, src, []byte("new contents"), 0o644)
		write(t, dst, []byte("old contents"), 0o644)
		// A VM of another run can still read the previous file as a backing
		// file.
		reader, err := os.Open(dst)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()

		if err := s.CloneFile(src, dst, 0o644); err != nil {
			t.Fatal(err)
		}

		if got := read(t, dst); string(got) != "new contents" {
			t.Fatalf("dst = %q", got)
		}
		old := make([]byte, 64)
		n, _ := reader.Read(old)
		if string(old[:n]) != "old contents" {
			t.Fatalf("a reader of the previous file now sees %q: the file was written in place", old[:n])
		}
	})
}

func TestFailedCloneFileLeavesNothingAtTheDestination(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src")
		write(t, src, []byte("data"), 0o644)
		// A non-empty directory cannot be replaced by a file, so this failure
		// comes after the new file is written.
		blocked := filepath.Join(dir, "out", "blocked")
		write(t, filepath.Join(blocked, "keep"), []byte("keep"), 0o644)
		before := names(t, filepath.Join(dir, "out"))

		if err := s.CloneFile(src, blocked, 0o644); err == nil {
			t.Fatal("CloneFile replaced a directory")
		}
		if err := s.CloneFile(filepath.Join(dir, "missing"), filepath.Join(dir, "out", "missing"), 0o644); err == nil {
			t.Fatal("CloneFile copied a file that does not exist")
		}
		if err := s.CloneFile(dir, filepath.Join(dir, "out", "dir"), 0o644); err == nil {
			t.Fatal("CloneFile copied a directory")
		}

		if after := names(t, filepath.Join(dir, "out")); !slices.Equal(before, after) {
			t.Fatalf("directory holds %v after the failures, was %v", after, before)
		}
		if got := read(t, filepath.Join(blocked, "keep")); string(got) != "keep" {
			t.Fatalf("existing content = %q", got)
		}
	})
}

func TestPinKeepsItsBytesWhenTheBuilderReplacesTheSource(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "build", "out.raw"), filepath.Join(dir, "pin", "out.raw")
		write(t, src, []byte("first build"), 0o644)

		if err := s.Pin(src, dst); err != nil {
			t.Fatal(err)
		}
		// The builder publishes by rename.
		next := filepath.Join(dir, "build", "next")
		write(t, next, []byte("second build"), 0o644)
		if err := os.Rename(next, src); err != nil {
			t.Fatal(err)
		}

		if got := read(t, dst); string(got) != "first build" {
			t.Fatalf("pin = %q after the source was replaced", got)
		}
	})
}

func TestPinIsImmuneToInPlaceWritesWhereClonesExist(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	write(t, src, []byte("first build"), 0o644)
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	probe, err := os.Create(filepath.Join(dir, "probe"))
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := cloneInto(probe, in); err != nil {
		t.Skipf("the test directory's filesystem cannot clone files: %v", err)
	}

	if err := native.Pin(src, dst); err != nil {
		t.Fatal(err)
	}
	write(t, src, []byte("rewritten"), 0o644)

	// Hard linking before cloning would show the rewrite.
	if got := read(t, dst); string(got) != "first build" {
		t.Fatalf("pin = %q after an in-place write to the source", got)
	}
}

func TestPinBindsTheTargetOfASymbolicLink(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		target, link, dst := filepath.Join(dir, "target"), filepath.Join(dir, "link"), filepath.Join(dir, "pin")
		write(t, target, []byte("bytes"), 0o644)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}

		if err := s.Pin(link, dst); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}

		info, err := os.Lstat(dst)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("pin = %v, %v; want a regular file", info, err)
		}
		if got := read(t, dst); string(got) != "bytes" {
			t.Fatalf("pin = %q", got)
		}
	})
}

func TestPinRefusesToReplaceAndLeavesNothingWhenItFails(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "pin", "dst")
		write(t, src, []byte("new"), 0o644)
		write(t, dst, []byte("existing"), 0o644)
		before := names(t, filepath.Dir(dst))

		if err := s.Pin(src, dst); err == nil {
			t.Fatal("Pin replaced an existing file")
		}
		if err := s.Pin(filepath.Join(dir, "missing"), filepath.Join(dir, "pin", "missing")); err == nil {
			t.Fatal("Pin bound a file that does not exist")
		}

		if got := read(t, dst); string(got) != "existing" {
			t.Fatalf("dst = %q", got)
		}
		if after := names(t, filepath.Dir(dst)); !slices.Equal(before, after) {
			t.Fatalf("directory holds %v, was %v", after, before)
		}
	})
}

func TestPinIsReadOnlyUnlessItSharesTheSourceInode(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
		write(t, src, []byte("data"), 0o644)
		if err := s.Pin(src, dst); err != nil {
			t.Fatal(err)
		}

		srcInfo, _ := os.Stat(src)
		dstInfo, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(srcInfo, dstInfo) && dstInfo.Mode().Perm()&0o222 != 0 {
			t.Fatalf("a pinned copy has mode %v and can be written", dstInfo.Mode().Perm())
		}
	})
}

// treeEntry describes one entry the way a user observes it.
type treeEntry struct {
	mode fs.FileMode
	link string
	data string
}

// describe lists every entry of the tree under root, and the groups of paths
// that are one file.
func describe(t *testing.T, root string) (map[string]treeEntry, [][]string) {
	t.Helper()
	entries := map[string]treeEntry{}
	byInode := map[uint64][]string{}
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		e := treeEntry{mode: info.Mode()}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			e.link, _ = os.Readlink(path)
		case info.Mode().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			e.data = string(data)
			ino := info.Sys().(*syscall.Stat_t).Ino
			byInode[ino] = append(byInode[ino], rel)
		}
		entries[rel] = e
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	groups := [][]string{}
	for _, group := range byInode {
		if len(group) > 1 {
			slices.Sort(group)
			groups = append(groups, group)
		}
	}
	slices.SortFunc(groups, slices.Compare)
	return entries, groups
}

// makeTree builds a tree with every kind of entry SeedTree must keep.
func makeTree(t *testing.T, root string) {
	t.Helper()
	write(t, filepath.Join(root, "bin", "tool"), []byte("#!tool"), 0o755)
	write(t, filepath.Join(root, "etc", "secret"), []byte("secret"), 0o600)
	write(t, filepath.Join(root, "etc", "readonly", "file"), []byte("in a read-only directory"), 0o444)
	write(t, filepath.Join(root, "data", "one"), []byte("shared inode"), 0o644)
	if err := os.Link(filepath.Join(root, "data", "one"), filepath.Join(root, "data", "two")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../bin/tool", filepath.Join(root, "etc", "tool")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "empty"), 0o750); err != nil {
		t.Fatal(err)
	}
	sparseFile(t, filepath.Join(root, "sparse"))
	if err := os.Chmod(filepath.Join(root, "etc", "readonly"), 0o555); err != nil {
		t.Fatal(err)
	}
}

func TestSeedTreeReproducesTheTree(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "out", "dst")
		if err := os.Mkdir(src, 0o755); err != nil {
			t.Fatal(err)
		}
		makeTree(t, src)
		t.Cleanup(func() { _ = Release(filepath.Join(dir, "out")); _ = Release(src) })

		if err := s.SeedTree(src, dst); err != nil {
			t.Fatal(err)
		}

		wantEntries, wantLinks := describe(t, src)
		gotEntries, gotLinks := describe(t, dst)
		if !reflect.DeepEqual(gotEntries, wantEntries) {
			t.Errorf("seeded entries = %+v, want %+v", gotEntries, wantEntries)
		}
		// A copy that gives each hard link its own inode has the same entries.
		if !reflect.DeepEqual(gotLinks, wantLinks) {
			t.Errorf("hard link groups = %v, want %v", gotLinks, wantLinks)
		}
	})
}

func TestSeedTreeIsIndependentOfItsSource(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
		write(t, filepath.Join(src, "file"), []byte("source"), 0o644)
		if err := s.SeedTree(src, dst); err != nil {
			t.Fatal(err)
		}

		write(t, filepath.Join(dst, "file"), []byte("changed"), 0o644)
		write(t, filepath.Join(dst, "added"), []byte("new"), 0o644)

		// A tree of hard links, or a snapshot that shares directories, would
		// carry these writes to the source.
		if got := read(t, filepath.Join(src, "file")); string(got) != "source" {
			t.Fatalf("source file = %q", got)
		}
		if _, err := os.Lstat(filepath.Join(src, "added")); err == nil {
			t.Fatal("an entry created in the seeded tree appears in the source")
		}
	})
}

func TestSeedTreeReplacesAnExistingTree(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
		write(t, filepath.Join(src, "new"), []byte("new"), 0o644)
		write(t, filepath.Join(dst, "stale"), []byte("stale"), 0o644)

		if err := s.SeedTree(src, dst); err != nil {
			t.Fatal(err)
		}

		if got := names(t, dst); !slices.Equal(got, []string{"new"}) {
			t.Fatalf("seeded tree holds %v, want only the source's entries", got)
		}
	})
}

func TestFailedSeedTreeLeavesNothingAtTheDestination(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src")
		write(t, filepath.Join(src, "a", "file"), []byte("file"), 0o644)
		// The copy of a read-only directory is read-only too, and the clean-up
		// of the half-built tree must still remove it.
		if err := os.Chmod(filepath.Join(src, "a"), 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(src, "a"), 0o755) })
		if err := syscall.Mkfifo(filepath.Join(src, "z-fifo"), 0o644); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "out")
		if err := os.Mkdir(out, 0o755); err != nil {
			t.Fatal(err)
		}

		if err := s.SeedTree(src, filepath.Join(out, "dst")); err == nil {
			t.Fatal("SeedTree accepted a named pipe")
		}

		// The regular files are copied before the pipe is reached, so a
		// destination written in place would hold them.
		if got := names(t, out); len(got) != 0 {
			t.Fatalf("output directory holds %v after the failure", got)
		}
	})
}

func TestFailedSeedTreeKeepsAnExistingTree(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
		write(t, filepath.Join(src, "file"), []byte("file"), 0o644)
		if err := syscall.Mkfifo(filepath.Join(src, "z-fifo"), 0o644); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dst, "previous"), []byte("previous"), 0o644)

		if err := s.SeedTree(src, dst); err == nil {
			t.Fatal("SeedTree accepted a named pipe")
		}

		if got := read(t, filepath.Join(dst, "previous")); string(got) != "previous" {
			t.Fatalf("existing tree changed: %q", got)
		}
	})
}

func TestSeedTreeNeverResolvesTheDestinationAgainstTheWorkingDirectory(t *testing.T) {
	eachBackend(t, func(t *testing.T, s store) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "src", "file"), []byte("file"), 0o644)
		write(t, filepath.Join(dir, "dst", "previous"), []byte("previous"), 0o644)
		t.Chdir(dir)

		// Relative, empty and unclean destinations name a directory by where
		// the caller stands, so each is refused whether or not it exists.
		for _, dst := range []string{"dst", "new", "", ".", "dst/sub/.."} {
			if err := s.SeedTree("src", dst); err == nil {
				t.Errorf("SeedTree to %q succeeded", dst)
			}
		}

		if got := names(t, dir); !slices.Equal(got, []string{"dst", "src"}) {
			t.Fatalf("working directory holds %v, want only dst and src", got)
		}
		if got := read(t, filepath.Join(dir, "dst", "previous")); string(got) != "previous" {
			t.Fatal("a refused seed changed the existing destination")
		}
	})
}

func TestCopyFailsWhenTheSourceShrinksWhileItIsCopied(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	write(t, src, []byte("0123456789"), 0o644)
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()

	// The size was read before the source shrank.
	if err := copyInto(out, in, 4096); err == nil {
		t.Fatal("copyInto reported success for a file that is shorter than it was")
	}
}

// release.go decides by the real path, which only a mount can tell apart from a
// link, so these cases run in a private mount namespace.
const mountHelperEnv = "KATL_DEVSTORAGE_MOUNT_HELPER"

func TestReleaseRefusesMountsReachedThroughSymbolicLinks(t *testing.T) {
	if dir := os.Getenv(mountHelperEnv); dir != "" {
		releaseMountsHelper(t, dir)
		return
	}
	unshare := workstationtest.Tool(t, "unshare")
	if err := exec.Command(unshare, "-rm", "true").Run(); err != nil {
		t.Skipf("unprivileged mount namespaces unavailable: %v", err)
	}
	dir := t.TempDir()

	cmd := exec.Command(unshare, "-rm", os.Args[0], "-test.run=^TestReleaseRefusesMountsReachedThroughSymbolicLinks$", "-test.v")
	cmd.Env = append(os.Environ(), mountHelperEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// A helper that skips still exits 0, so its own PASS line shows it ran.
	if !strings.Contains(string(out), "--- PASS: TestReleaseRefusesMountsReachedThroughSymbolicLinks") || strings.Contains(string(out), "SKIP") {
		t.Skipf("the mount helper did not run to a pass:\n%s", out)
	}
}

func releaseMountsHelper(t *testing.T, dir string) {
	real := filepath.Join(dir, "real")
	mounted := filepath.Join(real, "tree", "mounted")
	if err := os.MkdirAll(mounted, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mount("tmpfs", mounted, "tmpfs", 0, ""); err != nil {
		t.Skipf("cannot mount in this namespace: %v", err)
	}
	write(t, filepath.Join(mounted, "precious"), []byte("precious"), 0o644)
	write(t, filepath.Join(real, "tree", "plain"), []byte("plain"), 0o644)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	// The mount table names /real/tree/mounted, never the path through link.
	for _, path := range []string{filepath.Join(link, "tree"), filepath.Join(link, "tree", "mounted")} {
		if err := Release(path); err == nil || !strings.Contains(err.Error(), "mounted filesystems") {
			t.Errorf("Release(%s) = %v, want a refusal naming the mount", path, err)
		}
	}
	if got := read(t, filepath.Join(mounted, "precious")); string(got) != "precious" {
		t.Fatal("Release deleted the contents of a mounted filesystem")
	}
	if got, err := Mounts(filepath.Join(link, "tree")); err != nil || !slices.Equal(got, []string{mounted}) {
		t.Fatalf("Mounts through a link = %q, %v; want %q", got, err, mounted)
	}

	// A mount made after the mount table was read has another device, and the
	// removal stops at it.
	root := filepath.Join(real, "tree")
	info, err := os.Lstat(root)
	if err != nil {
		t.Fatal(err)
	}
	removeTree(root, info.Sys().(*syscall.Stat_t).Dev)
	if got := read(t, filepath.Join(mounted, "precious")); string(got) != "precious" {
		t.Fatal("removeTree crossed onto another device")
	}
	if _, err := os.Lstat(filepath.Join(root, "plain")); err == nil {
		t.Fatal("removeTree left a file on its own device")
	}
}

func TestReleaseRemovesReadOnlyDirectoriesAndLeavesWhatSymbolicLinksPointAt(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside")
	write(t, outside, []byte("outside"), 0o644)
	tree := filepath.Join(dir, "tree")
	makeTree(t, tree)
	if err := os.Symlink(dir, filepath.Join(tree, "up")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tree, 0o555); err != nil {
		t.Fatal(err)
	}

	if err := Release(tree); err != nil {
		t.Fatal(err)
	}

	// rm -rf without clearing modes stops at the read-only directories.
	if _, err := os.Lstat(tree); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("tree still exists: %v", err)
	}
	if got := read(t, outside); string(got) != "outside" {
		t.Fatal("Release followed a symbolic link out of the tree")
	}
	if err := Release(tree); err != nil {
		t.Fatalf("releasing a directory that is gone: %v", err)
	}
}

func TestReleaseRefusesWhatIsNotACleanDirectoryPath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	write(t, file, []byte("data"), 0o644)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"relative/path", dir + "/../" + filepath.Base(dir), file, link} {
		if err := Release(path); err == nil {
			t.Errorf("Release(%q) succeeded", path)
		}
	}
	if got := read(t, file); string(got) != "data" {
		t.Fatal("a refused release changed a file")
	}
}

func TestMountsUnderFindsMountPointsInsideTheTreeOnly(t *testing.T) {
	const mountinfo = `1 0 8:1 / / rw - ext4 /dev/sda1 rw
2 1 0:5 / /work/tree rw - tmpfs tmpfs rw
3 1 0:6 / /work/tree/with\040space/inner rw - tmpfs tmpfs rw
4 1 0:7 / /work/treehouse rw - tmpfs tmpfs rw
5 1 0:8 / /work rw - tmpfs tmpfs rw
`
	got := mountsUnder(mountinfo, "/work/tree")

	// A prefix match without a separator would add /work/treehouse; a parent
	// mount is not inside the tree.
	want := []string{"/work/tree", "/work/tree/with space/inner"}
	if !slices.Equal(got, want) {
		t.Fatalf("mounts = %q, want %q", got, want)
	}
}

func TestRootIsOneDirectoryForEveryWorktreeAndKatlDevCacheMovesIt(t *testing.T) {
	base := t.TempDir()
	repo, other := filepath.Join(base, "repo"), filepath.Join(base, "other-worktree")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, entry := range gittest.Env(nil, repo) {
		name, value, _ := strings.Cut(entry, "=")
		t.Setenv(name, value)
	}
	t.Setenv("KATL_DEV_CACHE", "")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "initial")
	git("worktree", "add", "-q", other)

	t.Chdir(repo)
	fromRepo, err := Root()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(other)
	fromWorktree, err := Root()
	if err != nil {
		t.Fatal(err)
	}

	// A root derived from the working directory would differ.
	if fromRepo != fromWorktree {
		t.Fatalf("roots differ: %s and %s", fromRepo, fromWorktree)
	}
	if want := filepath.Join(repo, ".git", "katl-dev"); fromRepo != want {
		t.Fatalf("root = %s, want %s", fromRepo, want)
	}
	if info, err := os.Stat(fromRepo); err != nil || !info.IsDir() {
		t.Fatalf("root was not created: %v", err)
	}

	moved := filepath.Join(base, "moved", "root")
	t.Setenv("KATL_DEV_CACHE", moved)
	got, err := Root()
	if err != nil || got != moved {
		t.Fatalf("Root() = %q, %v; want %s", got, err, moved)
	}
	if info, err := os.Stat(moved); err != nil || !info.IsDir() {
		t.Fatalf("moved root was not created: %v", err)
	}

	t.Setenv("KATL_DEV_CACHE", "relative/root")
	if _, err := Root(); err == nil {
		t.Fatal("Root accepted a relative KATL_DEV_CACHE")
	}
}

// A bare repository has no .git directory, so a root that assumed one would
// fall back to the worktree and share nothing.
func TestRootOfABareRepositoryIsSharedByItsWorktrees(t *testing.T) {
	base := t.TempDir()
	source, bare := filepath.Join(base, "source"), filepath.Join(base, "bare.git")
	first, second := filepath.Join(base, "first"), filepath.Join(base, "second")
	if err := os.Mkdir(source, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, entry := range gittest.Env(nil, base) {
		name, value, _ := strings.Cut(entry, "=")
		t.Setenv(name, value)
	}
	t.Setenv("KATL_DEV_CACHE", "")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(source, "init", "-q")
	git(source, "commit", "-q", "--allow-empty", "-m", "initial")
	git(base, "clone", "-q", "--bare", source, bare)
	git(bare, "worktree", "add", "-q", "--detach", first)
	git(bare, "worktree", "add", "-q", "--detach", second)

	var roots []string
	for _, worktree := range []string{first, second} {
		t.Chdir(worktree)
		root, err := Root()
		if err != nil {
			t.Fatal(err)
		}
		roots = append(roots, root)
	}

	if want := filepath.Join(bare, "katl-dev"); roots[0] != want || roots[1] != want {
		t.Fatalf("roots = %q, want both %s", roots, want)
	}
}

// Mounts reads the live mount table, so a mount point is found where it is and
// an ordinary directory has none. It rejects an implementation that reports
// nothing without reading the table.
func TestMountsFindsMountPoints(t *testing.T) {
	proc, err := Mounts("/proc")
	if err != nil || len(proc) == 0 || proc[0] != "/proc" {
		t.Fatalf("Mounts(/proc) = %v, %v; want /proc first", proc, err)
	}

	plain, err := Mounts(t.TempDir())
	if err != nil || len(plain) != 0 {
		t.Fatalf("Mounts of an ordinary directory = %v, %v; want none", plain, err)
	}
}
