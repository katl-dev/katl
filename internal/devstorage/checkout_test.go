package devstorage

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// private seeds a private checkout without asking the filesystem, so that the
// publication rules are tested on any filesystem. The copying backend is the
// other mode, which hands out the shared directories.
var private = store{private: true}

// newCaches returns a storage root whose standard image cache holds the given
// entries, each a directory with one file of that name, as mkosi's cached
// trees are, and the package cache holds the given files.
func newCaches(t *testing.T, images map[string]string, packages map[string]string) (root string) {
	t.Helper()
	root = t.TempDir()
	for name, content := range images {
		write(t, filepath.Join(root, "mkosi", "image-cache", name, "data"), []byte(content), 0o644)
	}
	for name, content := range packages {
		write(t, filepath.Join(root, "mkosi", "package-cache", name), []byte(content), 0o644)
	}
	if err := os.MkdirAll(filepath.Join(root, "mkosi", "image-cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "mkosi", "package-cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

// rebuild replaces a cached tree the way mkosi does: by removing it and
// moving a new one in.
func rebuild(t *testing.T, co *Checkout, name, content string) {
	t.Helper()
	dir := filepath.Join(co.ImageCache, name)
	if err := Release(dir); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "data"), []byte(content), 0o644)
	// A new tree can reuse the inode of the one it replaces, and a quick test
	// can finish inside one timestamp tick.
	later := time.Now().Add(time.Hour + time.Duration(len(content))*time.Second)
	if err := os.Chtimes(dir, later, later); err != nil {
		t.Fatal(err)
	}
}

func checkOut(t *testing.T, s store, root string) *Checkout {
	t.Helper()
	co, err := s.checkOut(root, "standard", "test build", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return co
}

func sharedImage(root, name string) string {
	return filepath.Join(root, "mkosi", "image-cache", name, "data")
}

// Two builds that run at once each change a different cached tree. Wrong
// implementations this separates: a check-in that replaces the whole shared
// cache with the checkout, which loses the other build's tree, and a check-out
// that holds the cache lock for the build, which blocks the second.
func TestCheckInsOfBuildsThatRanAtOnceKeepEachOthersTrees(t *testing.T) {
	root := newCaches(t, map[string]string{"a.cache": "a0", "b.cache": "b0", "c.cache": "c0"}, nil)

	first := checkOut(t, private, root)
	second := checkOut(t, private, root)
	rebuild(t, first, "a.cache", "a1")
	rebuild(t, second, "b.cache", "b1")
	if err := second.CheckIn(true); err != nil {
		t.Fatal(err)
	}
	if err := first.CheckIn(true); err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]string{"a.cache": "a1", "b.cache": "b1", "c.cache": "c0"} {
		if got := read(t, sharedImage(root, name)); string(got) != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestCheckOutSeedsTheSharedTreesAndChangesToTheCheckoutStayPrivate(t *testing.T) {
	root := newCaches(t, map[string]string{"a.cache": "a0"}, map[string]string{"cache/pkg.rpm": "rpm"})

	co := checkOut(t, private, root)
	defer co.CheckIn(false)

	if got := read(t, filepath.Join(co.ImageCache, "a.cache", "data")); string(got) != "a0" {
		t.Fatalf("seeded tree = %q", got)
	}
	if got := read(t, filepath.Join(co.PackageCache, "cache", "pkg.rpm")); string(got) != "rpm" {
		t.Fatalf("seeded package = %q", got)
	}
	// A checkout that shared the directory would show the write to everyone.
	write(t, filepath.Join(co.ImageCache, "a.cache", "data"), []byte("scribble"), 0o644)
	if got := read(t, sharedImage(root, "a.cache")); string(got) != "a0" {
		t.Fatalf("shared tree = %q after a write to the checkout", got)
	}
}

func TestBuildThatChangedNothingPublishesNothing(t *testing.T) {
	root := newCaches(t, map[string]string{"a.cache": "a0", "b.cache": "b0"}, nil)
	before := entryStatesOf(t, filepath.Join(root, "mkosi", "image-cache"))

	co := checkOut(t, private, root)
	if err := co.CheckIn(true); err != nil {
		t.Fatal(err)
	}

	// Publishing every entry blindly would replace each with a new tree.
	if after := entryStatesOf(t, filepath.Join(root, "mkosi", "image-cache")); !mapsEqual(before, after) {
		t.Fatalf("shared image cache changed: %v, was %v", after, before)
	}
}

func entryStatesOf(t *testing.T, dir string) map[string]entryState {
	t.Helper()
	states, err := entryStates(dir)
	if err != nil {
		t.Fatal(err)
	}
	return states
}

func mapsEqual(a, b map[string]entryState) bool {
	if len(a) != len(b) {
		return false
	}
	for name, state := range a {
		if b[name] != state {
			return false
		}
	}
	return true
}

func TestFailedBuildPublishesNothingAndReleasesItsCheckout(t *testing.T) {
	root := newCaches(t, map[string]string{"a.cache": "a0"}, nil)

	co := checkOut(t, private, root)
	rebuild(t, co, "a.cache", "a1")
	write(t, filepath.Join(co.ImageCache, "new.cache", "data"), []byte("new"), 0o644)
	write(t, filepath.Join(co.PackageCache, "downloaded.rpm"), []byte("rpm"), 0o644)
	if err := co.CheckIn(false); err != nil {
		t.Fatal(err)
	}

	if got := read(t, sharedImage(root, "a.cache")); string(got) != "a0" {
		t.Fatalf("shared tree = %q after a failed build", got)
	}
	if _, err := os.Stat(sharedImage(root, "new.cache")); err == nil {
		t.Fatal("a new tree of a failed build was published")
	}
	if _, err := os.Stat(filepath.Join(root, "mkosi", "package-cache", "downloaded.rpm")); err == nil {
		t.Fatal("a package of a failed build was published")
	}
	if _, err := os.Stat(co.dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("checkout survives its check-in: %v", err)
	}
}

func TestCheckInAddsNewTreesAndTheNextCheckOutSeesThem(t *testing.T) {
	root := newCaches(t, map[string]string{"a.cache": "a0"}, nil)

	co := checkOut(t, private, root)
	write(t, filepath.Join(co.ImageCache, "new.cache", "data"), []byte("new"), 0o644)
	write(t, filepath.Join(co.ImageCache, "new.manifest"), []byte("manifest"), 0o644)
	if err := co.CheckIn(true); err != nil {
		t.Fatal(err)
	}

	next := checkOut(t, private, root)
	defer next.CheckIn(false)
	if got := read(t, filepath.Join(next.ImageCache, "new.cache", "data")); string(got) != "new" {
		t.Fatalf("tree in the next checkout = %q", got)
	}
	if got := read(t, filepath.Join(next.ImageCache, "new.manifest")); string(got) != "manifest" {
		t.Fatalf("manifest in the next checkout = %q", got)
	}
}

func TestPackagePublicationAddsFilesAndKeepsSharedMetadata(t *testing.T) {
	root := newCaches(t, nil, map[string]string{
		"cache/repodata/repomd.xml": "shared metadata",
		"cache/pkgs/old.rpm":        "old",
	})

	first, second := checkOut(t, private, root), checkOut(t, private, root)
	for i, co := range []*Checkout{first, second} {
		// Both builds refreshed the metadata, differently, and downloaded a
		// package of their own.
		content := []string{"metadata of the first build", "metadata of the second build"}[i]
		write(t, filepath.Join(co.PackageCache, "cache", "repodata", "repomd.xml"), []byte(content), 0o644)
		write(t, filepath.Join(co.PackageCache, "cache", "pkgs", []string{"first.rpm", "second.rpm"}[i]), []byte(content), 0o644)
		write(t, filepath.Join(co.PackageCache, "runtime-rpms", "set-"+string(rune('a'+i)), "rpm"), []byte(content), 0o644)
		if err := co.CheckIn(true); err != nil {
			t.Fatal(err)
		}
	}

	packages := filepath.Join(root, "mkosi", "package-cache")
	// Overwriting would let the last build's metadata describe packages that
	// it never saw; dropping new files would lose every download.
	if got := read(t, filepath.Join(packages, "cache", "repodata", "repomd.xml")); string(got) != "shared metadata" {
		t.Fatalf("metadata = %q, want the shared copy", got)
	}
	for _, name := range []string{"cache/pkgs/old.rpm", "cache/pkgs/first.rpm", "cache/pkgs/second.rpm", "runtime-rpms/set-a/rpm", "runtime-rpms/set-b/rpm"} {
		if _, err := os.Stat(filepath.Join(packages, name)); err != nil {
			t.Errorf("%s is missing from the shared package cache: %v", name, err)
		}
	}
}

// A cached tree can be a read-only directory, which only its owner with write
// permission can move to another parent.
func TestCheckInPublishesReadOnlyTrees(t *testing.T) {
	root := newCaches(t, map[string]string{"a.cache": "a0"}, nil)
	t.Cleanup(func() { _ = Release(root) })

	co := checkOut(t, private, root)
	rebuild(t, co, "a.cache", "a1")
	if err := os.Chmod(filepath.Join(co.ImageCache, "a.cache"), 0o555); err != nil {
		t.Fatal(err)
	}
	if err := co.CheckIn(true); err != nil {
		t.Fatal(err)
	}

	if got := read(t, sharedImage(root, "a.cache")); string(got) != "a1" {
		t.Fatalf("shared tree = %q", got)
	}
	if info, err := os.Stat(filepath.Join(root, "mkosi", "image-cache", "a.cache")); err != nil || info.Mode().Perm() != 0o555 {
		t.Fatalf("published tree mode = %v, %v; want 0555", info, err)
	}
}

// Where seeding is not cheap the build uses the shared directories, holding
// the cache lock until check-in, which is what every build did before.
func TestCopyingBackendHandsOutTheSharedCachesUnderTheLock(t *testing.T) {
	root := newCaches(t, map[string]string{"a.cache": "a0"}, nil)
	lock := filepath.Join(root, "mkosi", cacheLockName)

	co := checkOut(t, copying, root)

	if co.ImageCache != filepath.Join(root, "mkosi", "image-cache") || co.dir != "" {
		t.Fatalf("image cache = %s in checkout %q, want the shared directory", co.ImageCache, co.dir)
	}
	// A backend that seeds a private copy here would copy every tree on a
	// filesystem where that costs as much as the build.
	if _, err := os.Stat(filepath.Join(root, "mkosi", checkoutsName)); err == nil {
		t.Fatal("a private checkout was made")
	}
	if _, err := TryAcquire(lock, "other build"); !errors.Is(err, ErrLocked) {
		t.Fatalf("cache lock during the build = %v, want it held", err)
	}
	if err := co.CheckIn(true); err != nil {
		t.Fatal(err)
	}
	other, err := TryAcquire(lock, "other build")
	if err != nil {
		t.Fatalf("cache lock after check-in: %v", err)
	}
	other.Release()
}

// Seeding is quick, so the cache lock is held only while it runs, and the
// checkout holds its own lock until check-in so that a collector can tell it
// from a dead build's.
func TestPrivateCheckoutFreesTheCacheLockAndHoldsItsOwn(t *testing.T) {
	root := newCaches(t, map[string]string{"a.cache": "a0"}, nil)

	co := checkOut(t, private, root)

	other, err := TryAcquire(filepath.Join(root, "mkosi", cacheLockName), "other build")
	if err != nil {
		t.Fatalf("cache lock during a private build = %v, want it free", err)
	}
	other.Release()
	own := filepath.Join(co.dir, checkoutLockName)
	if _, err := TryAcquire(own, "collector"); !errors.Is(err, ErrLocked) {
		t.Fatalf("checkout lock during the build = %v, want it held", err)
	}
	if len(co.Held()) != 1 {
		t.Fatalf("Held() = %d files, want the checkout lock", len(co.Held()))
	}
	if err := co.CheckIn(false); err != nil {
		t.Fatal(err)
	}
	if _, err := TryAcquire(own, "collector"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("checkout lock after check-in = %v, want the checkout gone", err)
	}
}

func TestCheckOutRefusesAnUnknownFlavour(t *testing.T) {
	root := newCaches(t, nil, nil)
	if _, err := private.checkOut(root, "../lts", "build", io.Discard); err == nil {
		t.Fatal("check-out accepted a flavour that names another directory")
	}
	co, err := private.checkOut(root, "lts", "build", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer co.CheckIn(false)
	if want := filepath.Join(co.dir, "image-cache-lts"); co.ImageCache != want {
		t.Fatalf("lts image cache = %s, want %s", co.ImageCache, want)
	}
}

// A waiter learns who holds the lock and proceeds the moment it is released.
func TestAcquireNamesTheHolderWhileItWaits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir", "lock")
	held, err := Acquire(path, "the first build", io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	waiting := make(chan struct{})
	var log lockedBuffer
	log.onWrite = func() { close(waiting) }
	acquired := make(chan error, 1)
	go func() {
		second, err := Acquire(path, "the second build", &log)
		if err == nil {
			err = second.Release()
		}
		acquired <- err
	}()

	select {
	case <-waiting:
	case <-time.After(30 * time.Second):
		t.Fatal("the waiter did not say it was waiting")
	}
	select {
	case err := <-acquired:
		t.Fatalf("the waiter took a held lock: %v", err)
	default:
	}
	held.Release()
	if err := <-acquired; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "held by the first build") {
		t.Fatalf("message = %q, want it to name the holder", log.String())
	}
}

type lockedBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	onWrite func()
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.onWrite != nil {
		b.onWrite()
		b.onWrite = nil
	}
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSeedRootStartsFromTheSourceCachesWithoutItsCheckouts(t *testing.T) {
	src := newCaches(t, map[string]string{"a.cache": "a0"}, map[string]string{"pkg.rpm": "rpm"})
	live := checkOut(t, private, src)
	defer live.CheckIn(false)
	write(t, filepath.Join(src, "tools", "digest", "bin", "tool"), []byte("tool"), 0o755)
	dst := filepath.Join(t.TempDir(), "root")

	if err := private.SeedRoot(src, dst, io.Discard); err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]string{
		"mkosi/image-cache/a.cache/data": "a0",
		"mkosi/package-cache/pkg.rpm":    "rpm",
		"tools/digest/bin/tool":          "tool",
	} {
		if got := read(t, filepath.Join(dst, path)); string(got) != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	// The seeded root's collector would find those lock files free and the
	// trees orphans, but they are the source's builds, not its own.
	for _, name := range []string{checkoutsName, retiredName} {
		if _, err := os.Stat(filepath.Join(dst, "mkosi", name)); err == nil {
			t.Errorf("seeded root holds the source's %s", name)
		}
	}
	// A root that shared its caches with the source would let work in dst
	// change what the trusted root builds from.
	write(t, filepath.Join(dst, "mkosi", "image-cache", "a.cache", "data"), []byte("changed"), 0o644)
	if got := read(t, sharedImage(src, "a.cache")); string(got) != "a0" {
		t.Fatalf("source tree = %q after a write to the seeded root", got)
	}
}

func TestSeedRootWithoutCheapSeedingIsAnEmptyRootAndRefusesAnExistingOne(t *testing.T) {
	src := newCaches(t, map[string]string{"a.cache": "a0"}, nil)
	dst := filepath.Join(t.TempDir(), "root")

	if err := copying.SeedRoot(src, dst, io.Discard); err != nil {
		t.Fatal(err)
	}

	// A copy would cost as much as the caches are worth; the build fills an
	// empty root from nothing and still succeeds.
	if info, err := os.Stat(dst); err != nil || !info.IsDir() || len(names(t, dst)) != 0 {
		t.Fatalf("seeded root = %v, %v; want an empty directory", info, err)
	}
	if err := private.SeedRoot(src, dst, io.Discard); err == nil {
		t.Fatal("SeedRoot replaced an existing root")
	}
	if len(names(t, dst)) != 0 {
		t.Fatal("a refused SeedRoot changed the existing root")
	}
}

// Nested subvolumes are what mkosi leaves its cached trees as on btrfs. A
// checkout snapshots them, and publication moves one subvolume into the
// shared cache by rename.
func TestCheckoutKeepsCachedSubvolumesAsSubvolumes(t *testing.T) {
	root := t.TempDir()
	newSubvolume(t, filepath.Join(root, "mkosi"))
	t.Cleanup(func() { _ = Release(root) })
	image := filepath.Join(root, "mkosi", "image-cache")
	if err := os.MkdirAll(image, 0o755); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(image, "a.cache")
	if err := createSubvolume(tree); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(tree, "data"), []byte("a0"), 0o644)
	setReadOnly(t, tree)

	co := checkOut(t, native, root)
	if co.dir == "" {
		t.Fatal("btrfs did not seed a private checkout")
	}
	if !isSubvolume(filepath.Join(co.ImageCache, "a.cache")) {
		t.Fatal("the cached tree is not a subvolume in the checkout")
	}
	rebuild(t, co, "a.cache", "a1")
	// mkosi moves a new tree into the cache as a read-only subvolume.
	fresh := filepath.Join(co.ImageCache, "new.cache")
	if err := createSubvolume(fresh); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(fresh, "data"), []byte("new"), 0o644)
	setReadOnly(t, fresh)
	if err := co.CheckIn(true); err != nil {
		t.Fatal(err)
	}

	if got := read(t, sharedImage(root, "a.cache")); string(got) != "a1" {
		t.Fatalf("shared tree = %q", got)
	}
	if got := read(t, sharedImage(root, "new.cache")); string(got) != "new" {
		t.Fatalf("new tree = %q", got)
	}
	if left := names(t, filepath.Join(root, "mkosi", checkoutsName)); len(left) != 0 {
		t.Fatalf("checkouts left after check-in: %v", left)
	}
	if left := names(t, filepath.Join(root, "mkosi", retiredName)); len(left) != 0 {
		t.Fatalf("retired trees left after check-in: %v", left)
	}
}

// mkosi keeps manifests beside its cached trees, so an entry can be a file,
// and replacing one must publish and leave no retired entry behind. A wrong
// implementation that releases a replaced entry directly fails here, because
// Release removes only directories.
func TestCheckInReplacesEntriesThatAreFiles(t *testing.T) {
	root := newCaches(t, nil, nil)
	t.Cleanup(func() { _ = Release(root) })
	shared := filepath.Join(root, "mkosi", "image-cache", "a.manifest")
	if err := os.WriteFile(shared, []byte("m0"), 0o644); err != nil {
		t.Fatal(err)
	}

	co := checkOut(t, private, root)
	if err := os.WriteFile(filepath.Join(co.ImageCache, "a.manifest.new"), []byte("m1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(co.ImageCache, "a.manifest.new"), filepath.Join(co.ImageCache, "a.manifest")); err != nil {
		t.Fatal(err)
	}
	if err := co.CheckIn(true); err != nil {
		t.Fatal(err)
	}

	if got := read(t, shared); string(got) != "m1" {
		t.Fatalf("shared manifest = %q, want the build's", got)
	}
	if left := names(t, filepath.Join(root, "mkosi", retiredName)); len(left) != 0 {
		t.Fatalf("retired entries left: %v", left)
	}
}

// A check-in whose move of a rebuilt tree fails must leave the shared manifest
// and tree as the pair they were. Wrong implementations this separates: one
// that moves entries in map order and carries on after a failure, which can
// leave the new manifest beside the old tree, and one that moves the manifest
// before the tree.
func TestFailedCheckInKeepsTheSharedManifestAndTreeConsistent(t *testing.T) {
	root := newCaches(t, map[string]string{"a.cache": "tree0"}, nil)
	t.Cleanup(func() { _ = Release(root) })
	manifest := filepath.Join(root, "mkosi", "image-cache", "a.manifest")
	if err := os.WriteFile(manifest, []byte("m0"), 0o644); err != nil {
		t.Fatal(err)
	}

	co := checkOut(t, private, root)
	rebuild(t, co, "a.cache", "tree1")
	if err := os.WriteFile(filepath.Join(co.ImageCache, "a.manifest"), []byte("m1"), 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(3 * time.Hour)
	if err := os.Chtimes(filepath.Join(co.ImageCache, "a.manifest"), later, later); err != nil {
		t.Fatal(err)
	}

	real := rename
	t.Cleanup(func() { rename = real })
	rename = func(from, to string) error {
		if filepath.Base(from) == "a.cache" && strings.HasPrefix(from, co.ImageCache) {
			return errors.New("injected")
		}
		return real(from, to)
	}
	if err := co.CheckIn(true); err == nil {
		t.Fatal("check-in reported no failure")
	}

	if got := read(t, manifest); string(got) != "m0" {
		t.Fatalf("shared manifest = %q, want the old one", got)
	}
	if got := read(t, sharedImage(root, "a.cache")); string(got) != "tree0" {
		t.Fatalf("shared tree = %q, want the old one", got)
	}
}

// A check-in that cannot move a swapped-in tree back after a later failure must
// not put the old entries back beside it. The wrong implementation this
// rejects restores the set-aside entries whatever happened to the move back,
// which leaves the old manifest beside the new tree.
func TestFailedUndoLeavesNoOldManifestBesideTheNewTree(t *testing.T) {
	root := newCaches(t, map[string]string{"a.cache": "tree0"}, nil)
	t.Cleanup(func() { _ = Release(root) })
	manifest := filepath.Join(root, "mkosi", "image-cache", "a.manifest")
	if err := os.WriteFile(manifest, []byte("m0"), 0o644); err != nil {
		t.Fatal(err)
	}

	co := checkOut(t, private, root)
	rebuild(t, co, "a.cache", "tree1")
	if err := os.WriteFile(filepath.Join(co.ImageCache, "a.manifest"), []byte("m1"), 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(3 * time.Hour)
	if err := os.Chtimes(filepath.Join(co.ImageCache, "a.manifest"), later, later); err != nil {
		t.Fatal(err)
	}

	shared := filepath.Join(root, "mkosi", "image-cache")
	real := rename
	t.Cleanup(func() { rename = real })
	rename = func(from, to string) error {
		intoShared := strings.HasPrefix(to, shared) && strings.HasPrefix(from, co.ImageCache)
		backToCheckout := strings.HasPrefix(to, co.ImageCache)
		if (intoShared && filepath.Base(from) == "a.manifest") || (backToCheckout && filepath.Base(to) == "a.cache") {
			return errors.New("injected")
		}
		return real(from, to)
	}
	if err := co.CheckIn(true); err == nil {
		t.Fatal("check-in reported no failure")
	}

	if got, err := os.ReadFile(manifest); err == nil && string(got) == "m0" &&
		string(read(t, sharedImage(root, "a.cache"))) == "tree1" {
		t.Fatal("old manifest sits beside the new tree")
	}
}
