package devstorage

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"
)

// newSubvolume skips the test unless the test directory can hold subvolumes,
// which only btrfs can.
func newSubvolume(t *testing.T, path string) {
	t.Helper()
	if err := createSubvolume(path); err != nil {
		t.Skipf("the test directory's filesystem has no subvolumes: %v", err)
	}
}

func setReadOnly(t *testing.T, path string) {
	t.Helper()
	dir, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	flags := uint64(btrfsSubvolRDOnly)
	if err := ioctl(int(dir.Fd()), iocSubvolSetFlags, unsafe.Pointer(&flags)); err != nil {
		t.Fatal(err)
	}
}

func TestSeedTreeKeepsNestedSubvolumesAsSubvolumes(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	newSubvolume(t, src)
	t.Cleanup(func() { _ = Release(dir) })
	write(t, filepath.Join(src, "top"), []byte("top"), 0o644)
	nested := filepath.Join(src, "dir", "nested")
	if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := createSubvolume(nested); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(nested, "inner"), []byte("inner"), 0o644)
	// mkosi leaves its cached trees as read-only snapshots.
	setReadOnly(t, nested)

	if err := native.SeedTree(src, dst); err != nil {
		t.Fatal(err)
	}

	if !isSubvolume(dst) || !isSubvolume(filepath.Join(dst, "dir", "nested")) {
		t.Fatal("the seeded tree and its nested subvolume are not both subvolumes")
	}
	// A snapshot of the parent alone leaves an empty directory in place of the
	// nested subvolume.
	if got := read(t, filepath.Join(dst, "dir", "nested", "inner")); string(got) != "inner" {
		t.Fatalf("nested file = %q", got)
	}
	// A snapshot of a read-only source must be writable, as a build needs.
	write(t, filepath.Join(dst, "dir", "nested", "added"), []byte("added"), 0o644)
	write(t, filepath.Join(dst, "top"), []byte("changed"), 0o644)
	if got := read(t, filepath.Join(src, "top")); string(got) != "top" {
		t.Fatalf("source = %q after writing the snapshot", got)
	}
	if _, err := os.Stat(filepath.Join(nested, "added")); err == nil {
		t.Fatal("the nested snapshot shares its directory with the source")
	}
}

func TestReleaseRemovesReadOnlySnapshotsAndNestedSubvolumes(t *testing.T) {
	dir := t.TempDir()
	tree := filepath.Join(dir, "tree")
	newSubvolume(t, tree)
	t.Cleanup(func() { _ = Release(dir) })
	nested := filepath.Join(tree, "nested")
	if err := createSubvolume(nested); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(nested, "dir", "file"), []byte("file"), 0o644)
	snapshotPath := filepath.Join(tree, "snapshot")
	if err := snapshot(nested, snapshotPath); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(snapshotPath, "file"), []byte("file"), 0o444)
	setReadOnly(t, snapshotPath)
	setReadOnly(t, tree)

	if err := Release(tree); err != nil {
		t.Fatal(err)
	}

	// rm -rf on a read-only snapshot fails on every entry it holds.
	if _, err := os.Lstat(tree); err == nil {
		t.Fatal("tree still exists")
	}
}

func TestSeedTreeAcceptsRelativePaths(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	newSubvolume(t, "src")
	t.Cleanup(func() { _ = Release(dir) })
	write(t, "src/file", []byte("data"), 0o644)

	if err := native.SeedTree("src", "out/dst"); err != nil {
		t.Fatal(err)
	}

	// A snapshot named by a relative path would otherwise fail and silently
	// fall back to a copy.
	if !isSubvolume("out/dst") {
		t.Fatal("seeded tree is not a snapshot")
	}
	if got := read(t, "out/dst/file"); string(got) != "data" {
		t.Fatalf("file = %q", got)
	}
}
