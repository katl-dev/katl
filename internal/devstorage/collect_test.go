package devstorage

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const day = 24 * time.Hour

func age(t *testing.T, path string, by time.Duration) {
	t.Helper()
	old := time.Now().Add(-by)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func collectRootOnly(t *testing.T, root string, now time.Time) {
	t.Helper()
	if err := collect(root, nil, now, unusedFor, io.Discard); err != nil {
		t.Fatal(err)
	}
}

// Entries of the image cache go by use: a build that read an entry leaves no
// trace, so publication stamps an entry and a change to it counts too. Wrong
// implementations this separates: releasing by the entry's own age, which loses
// the entry a build published into an old directory and then keeps; releasing
// by stamp alone, which keeps for ever an entry that no check-in has stamped;
// and releasing the package cache, which holds every download.
func TestCollectReleasesImageCacheEntriesUnusedForTheRetention(t *testing.T) {
	root := newCaches(t, map[string]string{"stale.cache": "s", "stamped.cache": "p", "fresh.cache": "f"}, map[string]string{"cache/pkg.rpm": "rpm"})
	image := filepath.Join(root, "mkosi", "image-cache")
	for _, name := range []string{"stale.cache", "stamped.cache", "fresh.cache"} {
		age(t, filepath.Join(image, name), 30*day)
	}
	age(t, filepath.Join(root, "mkosi", "package-cache", "cache", "pkg.rpm"), 30*day)
	age(t, filepath.Join(root, "mkosi", "package-cache"), 30*day)
	if err := os.WriteFile(filepath.Join(root, "mkosi", "lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := stampEntry(filepath.Join(root, "mkosi"), "image-cache", "stamped.cache"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(image, "fresh.cache"), time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}

	collectRootOnly(t, root, time.Now())

	if exists(filepath.Join(image, "stale.cache")) {
		t.Error("an entry unused for 30 days survives")
	}
	for _, name := range []string{"stamped.cache", "fresh.cache"} {
		if !exists(filepath.Join(image, name)) {
			t.Errorf("%s was released although a check-in published it or it changed recently", name)
		}
	}
	if !exists(filepath.Join(root, "mkosi", "package-cache", "cache", "pkg.rpm")) {
		t.Error("the package cache was released by age")
	}
	if left := names(t, filepath.Join(root, "mkosi", retiredName)); len(left) != 0 {
		t.Errorf("collection left retired entries: %v", left)
	}
}

func TestCheckInStampsWhatItPublishes(t *testing.T) {
	root := newCaches(t, map[string]string{"a.cache": "a0", "b.cache": "b0"}, nil)

	co := checkOut(t, private, root)
	rebuild(t, co, "a.cache", "a1")
	if err := co.CheckIn(true); err != nil {
		t.Fatal(err)
	}

	used := filepath.Join(root, "mkosi", usedName, "image-cache")
	if !exists(filepath.Join(used, "a.cache")) {
		t.Error("the published entry has no stamp")
	}
	// A stamp on every entry would keep every entry for ever.
	if exists(filepath.Join(used, "b.cache")) {
		t.Error("an entry that the build did not change was stamped")
	}
}

// A checkout whose lock is held is a build that runs; one whose lock is free
// is a build that died. Wrong implementations this separates: releasing every
// checkout, which deletes a running build's caches, and releasing none, which
// leaks one for each killed build.
func TestCollectReleasesCheckoutsOnlyWhenTheirBuildsAreGone(t *testing.T) {
	root := newCaches(t, map[string]string{"a.cache": "a0"}, nil)
	live := checkOut(t, private, root)
	defer live.CheckIn(false)
	dead := checkOut(t, private, root)
	if err := dead.own.Release(); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(root, "mkosi", checkoutsName, "no-lock")
	write(t, filepath.Join(orphan, "image-cache", "data"), []byte("x"), 0o644)

	collectRootOnly(t, root, time.Now())

	if !exists(live.dir) {
		t.Error("a running build's checkout was released")
	}
	for _, dir := range []string{dead.dir, orphan} {
		if exists(dir) {
			t.Errorf("%s survives although no build holds it", dir)
		}
	}
	if left := names(t, filepath.Join(root, "mkosi", retiredName)); len(left) != 0 {
		t.Errorf("retired entries left: %v", left)
	}
}

// A build in the shared directories holds the cache lock, and what it holds
// is not for a collector to release.
func TestCollectSkipsCachesWhileTheCacheLockIsHeld(t *testing.T) {
	root := newCaches(t, map[string]string{"stale.cache": "s"}, nil)
	age(t, filepath.Join(root, "mkosi", "image-cache", "stale.cache"), 30*day)
	co := checkOut(t, copying, root)
	defer co.CheckIn(false)

	collectRootOnly(t, root, time.Now())

	if !exists(filepath.Join(root, "mkosi", "image-cache", "stale.cache")) {
		t.Fatal("an entry was released while a build held the cache lock")
	}
}

func TestCollectTakesOverRetiredEntriesOnlyAfterTheyAreOld(t *testing.T) {
	root := newCaches(t, nil, nil)
	if err := os.WriteFile(filepath.Join(root, "mkosi", "lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(root, "mkosi", retiredName, "a.cache-1")
	write(t, filepath.Join(entry, "data"), []byte("old"), 0o644)

	// A check-in releases its own retired entries after it drops the lock.
	collectRootOnly(t, root, time.Now())
	if !exists(entry) {
		t.Fatal("a retired entry that a check-in is still releasing was removed")
	}

	collectRootOnly(t, root, time.Now().Add(2*time.Hour))
	if exists(entry) {
		t.Fatal("a retired entry that a dead build left survives")
	}
}

func TestCollectReleasesUnusedWorktreeDataUnderItsLock(t *testing.T) {
	worktree := t.TempDir()
	build := func(parts ...string) string {
		dir := filepath.Join(append([]string{worktree, "_build"}, parts...)...)
		write(t, filepath.Join(dir, "artifact"), []byte("data"), 0o644)
		return dir
	}
	stale := []string{build("mkosi"), build("vmtest"), build("gate", "lts", "mkosi"), build("gate", "lts", "vmtest")}
	running := build("gate", "standard", "mkosi")
	touched := build("gate", "standard", "vmtest")
	other := build("keep")
	for _, dir := range append(stale, running, touched, other) {
		age(t, filepath.Join(dir, "artifact"), 30*day)
		age(t, dir, 30*day)
	}
	held, err := Acquire(filepath.Join(running, "lock"), "a build", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	age(t, filepath.Join(running, "lock"), 30*day)
	age(t, running, 30*day)
	if err := Touch(touched); err != nil {
		t.Fatal(err)
	}

	if err := collect(t.TempDir(), []string{worktree}, time.Now(), unusedFor, io.Discard); err != nil {
		t.Fatal(err)
	}

	for _, dir := range stale {
		if exists(dir) {
			t.Errorf("%s survives although nothing used it for 30 days", dir)
		}
	}
	// Touch counts as use although it leaves the directory's contents alone,
	// and a held lock counts as one although no stamp has been written.
	for _, dir := range []string{running, touched, other} {
		if !exists(dir) {
			t.Errorf("%s was released", dir)
		}
	}
}

func TestTouchMakesADirectoryRecentlyUsed(t *testing.T) {
	dir := t.TempDir()
	age(t, dir, 30*day)
	if time.Since(lastUse(dir)) < 29*day {
		t.Fatal("test setup: directory is not old")
	}

	if err := Touch(dir); err != nil {
		t.Fatal(err)
	}

	if time.Since(lastUse(dir)) > time.Minute {
		t.Fatalf("directory last used %v ago after Touch", time.Since(lastUse(dir)))
	}
	if err := Touch(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Touch of a missing directory = %v, want it refused", err)
	}
}

// A waiter that was blocked on a lock file the holder then unlinked, as a
// release of the guarded directory does, must end up holding the file now at
// the path: a lock on the orphan would let a second build enter at once. Wrong
// implementation this separates: Acquire that returns once flock succeeds,
// without comparing the descriptor to the path.
func TestAcquireAfterTheLockFileWasUnlinkedLocksTheCurrentFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir", "lock")
	first, err := Acquire(path, "first", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	waiting := make(chan struct{})
	got := make(chan *Lock)
	go func() {
		lock, err := Acquire(path, "second", waitSignal{waiting})
		if err != nil {
			t.Error(err)
		}
		got <- lock
	}()
	<-waiting

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	second := <-got
	if second == nil {
		return
	}
	defer second.Release()

	if !second.isAt(path) {
		t.Fatal("the waiter holds a lock on a file that is no longer at the path")
	}
	if _, err := TryAcquire(path, "third"); !errors.Is(err, ErrLocked) {
		t.Fatalf("a third build can take the lock the waiter holds: %v", err)
	}
}

type waitSignal struct{ ch chan struct{} }

func (w waitSignal) Write(p []byte) (int, error) {
	close(w.ch)
	return len(p), nil
}

// A build that takes the output directory's lock while collection is deleting
// it must get a directory of its own, not the one under deletion. The removal
// unlinks the lock file partway; the test makes that happen first and then has
// a build acquire the lock. The wrong implementation this rejects removes the
// directory in place under its own name, so the new lock guards a directory
// that is still being deleted.
func TestBuildEnteringAReleasingDirectoryGetsAFreshOne(t *testing.T) {
	worktree := t.TempDir()
	dir := filepath.Join(worktree, "_build", "mkosi")
	write(t, filepath.Join(dir, "workspace", "file"), []byte("data"), 0o644)
	write(t, filepath.Join(dir, "lock"), nil, 0o644)
	age(t, filepath.Join(dir, "workspace", "file"), 30*day)
	age(t, dir, 30*day)

	real := releaseTree
	t.Cleanup(func() { releaseTree = real })
	var sawStale bool
	releaseTree = func(path string) error {
		if err := os.Remove(filepath.Join(path, "lock")); err != nil {
			t.Error(err)
		}
		build, err := Acquire(filepath.Join(dir, "lock"), "a build", io.Discard)
		if err != nil {
			t.Error(err)
			return real(path)
		}
		defer build.Release()
		sawStale = exists(filepath.Join(dir, "workspace"))
		return real(path)
	}

	if err := collect(t.TempDir(), []string{worktree}, time.Now(), unusedFor, io.Discard); err != nil {
		t.Fatal(err)
	}

	if sawStale {
		t.Fatal("a build that took the lock during the release found the directory being deleted")
	}
}

// A directory that a killed collection renamed and left is removed by the next
// one, and a leftover whose collector is still removing it is not.
func TestCollectFinishesDirectoriesLeftRenamed(t *testing.T) {
	worktree := t.TempDir()
	left := filepath.Join(worktree, "_build", "mkosi"+asideSuffix+"1")
	busy := filepath.Join(worktree, "_build", "vmtest"+asideSuffix+"2")
	for _, dir := range []string{left, busy} {
		write(t, filepath.Join(dir, "artifact"), []byte("data"), 0o644)
		write(t, filepath.Join(dir, "lock"), nil, 0o644)
	}
	held, err := Acquire(filepath.Join(busy, "lock"), "a collection", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	if err := collect(t.TempDir(), []string{worktree}, time.Now(), unusedFor, io.Discard); err != nil {
		t.Fatal(err)
	}

	if exists(left) {
		t.Error("a renamed directory nobody is removing survives")
	}
	if !exists(busy) {
		t.Error("a directory a collection is still removing was removed under it")
	}
}
