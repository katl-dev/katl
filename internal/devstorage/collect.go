package devstorage

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/katl-dev/katl/internal/flavour"
)

// unusedFor is how long build data goes unused before Collect releases it. It
// matches the evidence store's retention and is a starting value.
const unusedFor = 14 * 24 * time.Hour

// retiredFor is how long an entry waits in the retired directory before Collect
// takes over its removal from the check-in that set it aside.
const retiredFor = time.Hour

const (
	stampName = ".katl-used"
	usedName  = "used"
)

// Touch records that dir is in use now, in a stamp file inside it, because
// access times are not reliable.
func Touch(dir string) error {
	return touchFile(filepath.Join(dir, stampName))
}

func touchFile(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	now := time.Now()
	return errors.Join(os.Chtimes(path, now, now), file.Close())
}

// stampEntry records that a check-in published the image cache entry name.
// mkosi gives no signal of which entries a build read, so publication is the
// use that is known: an entry that builds only read is released after 14 days
// and rebuilt by the next build that needs it.
func stampEntry(mkosi, imageName, name string) error {
	stamp := filepath.Join(mkosi, usedName, imageName, name)
	if err := os.MkdirAll(filepath.Dir(stamp), 0o755); err != nil {
		return err
	}
	return touchFile(stamp)
}

// lastUse is the later of the directory's own stamp and its modification time.
func lastUse(dir string) time.Time {
	var latest time.Time
	for _, path := range []string{dir, filepath.Join(dir, stampName)} {
		if info, err := os.Lstat(path); err == nil && info.ModTime().After(latest) {
			latest = info.ModTime()
		}
	}
	return latest
}

// Collect releases the build data that the lifecycle rules say has expired:
// checkouts whose builds are gone, image cache entries unused for 14 days,
// entries a check-in set aside, and the output directories and fixture caches
// of the checkout's worktrees that nothing has used for 14 days. It takes the
// lock of what it releases without waiting and skips what is in use, since a
// cache that is released too early costs only time. worktrees are the
// directories of the checkout's worktrees. log receives one line for each
// release.
func Collect(root string, worktrees []string, log io.Writer) error {
	return collect(root, worktrees, time.Now(), unusedFor, log)
}

func collect(root string, worktrees []string, now time.Time, age time.Duration, log io.Writer) error {
	errs := []error{collectRoot(filepath.Join(root, "mkosi"), now, age, log)}
	for _, worktree := range worktrees {
		errs = append(errs, collectWorktree(worktree, now, age, log))
	}
	return errors.Join(errs...)
}

// collectRoot releases the root's cache entries and checkouts. Under the cache
// lock it only sets entries aside, which is instant, and the removal of
// them waits until the lock is dropped.
func collectRoot(mkosi string, now time.Time, age time.Duration, log io.Writer) error {
	lock, err := TryAcquire(filepath.Join(mkosi, cacheLockName), "collecting caches")
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case errors.Is(err, ErrLocked):
		fmt.Fprintf(log, "collect: skipping %s, which a build holds\n", mkosi)
		return nil
	case err != nil:
		return err
	}

	var errs []error
	var released []string
	retired := filepath.Join(mkosi, retiredName)
	setAsideAll := func(paths ...string) {
		for _, path := range paths {
			aside, err := setAside(path, retired)
			errs = append(errs, err)
			if err == nil {
				released = append(released, aside)
				fmt.Fprintf(log, "collect: released %s\n", path)
			}
		}
	}
	// A checkout whose lock is free belongs to a build that is gone. The
	// cache lock is held, so none is being created.
	checkouts, _ := os.ReadDir(filepath.Join(mkosi, checkoutsName))
	for _, entry := range checkouts {
		dir := filepath.Join(mkosi, checkoutsName, entry.Name())
		own, err := TryAcquire(filepath.Join(dir, checkoutLockName), "collecting the checkout")
		if errors.Is(err, ErrLocked) {
			continue
		}
		setAsideAll(dir)
		if own != nil {
			errs = append(errs, own.Release())
		}
	}
	for _, kind := range flavour.Supported() {
		imageName := imageCacheName + flavour.Suffix(kind)
		entries, _ := os.ReadDir(filepath.Join(mkosi, imageName))
		for _, entry := range entries {
			path := filepath.Join(mkosi, imageName, entry.Name())
			// An entry is in use if it was published or changed recently.
			used := lastUse(path)
			if stamp := stampOf(mkosi, imageName, entry.Name()); stamp.After(used) {
				used = stamp
			}
			if now.Sub(used) >= age {
				setAsideAll(path)
				errs = append(errs, os.Remove(filepath.Join(mkosi, usedName, imageName, entry.Name())))
			}
		}
	}
	// A check-in sets its replaced entries aside and releases them after it
	// drops the lock. One that is old was left by a build that died between.
	leftovers, _ := os.ReadDir(retired)
	for _, entry := range leftovers {
		path := filepath.Join(retired, entry.Name())
		if info, err := os.Lstat(path); err == nil && now.Sub(ctime(info)) >= retiredFor {
			released = append(released, path)
		}
	}
	errs = append(errs, lock.Release())

	for _, path := range released {
		errs = append(errs, Release(path))
	}
	return errors.Join(filterNotExist(errs)...)
}

func stampOf(mkosi, imageName, name string) time.Time {
	info, err := os.Lstat(filepath.Join(mkosi, usedName, imageName, name))
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

func ctime(info fs.FileInfo) time.Time {
	stat := info.Sys().(*syscall.Stat_t)
	return time.Unix(stat.Ctim.Unix())
}

// asideSuffix marks an output directory that collectWorktree renamed so that
// its removal cannot race a build entering the original name.
const asideSuffix = ".released-"

// releaseTree is Release, replaced by tests to act while a removal is under way.
var releaseTree = Release

// collectWorktree releases a worktree's output directories and fixture caches
// that have gone unused. An output directory is released under its lock, and
// is skipped while a build holds it. Directories that an earlier collection
// renamed and did not finish removing are removed too.
func collectWorktree(worktree string, now time.Time, age time.Duration, log io.Writer) error {
	var dirs, asides []string
	for _, pattern := range []string{"_build/mkosi", "_build/vmtest", "_build/gate/*/mkosi", "_build/gate/*/vmtest"} {
		matches, _ := filepath.Glob(filepath.Join(worktree, pattern))
		dirs = append(dirs, matches...)
		left, _ := filepath.Glob(filepath.Join(worktree, pattern) + asideSuffix + "*")
		asides = append(asides, left...)
	}
	var errs []error
	for _, dir := range dirs {
		if now.Sub(lastUse(dir)) < age {
			continue
		}
		errs = append(errs, releaseDir(dir, log))
	}
	// Nothing can enter a renamed directory, so a leftover needs no age check.
	// Its lock is held while the collector that renamed it still removes it.
	for _, aside := range asides {
		errs = append(errs, releaseAside(aside, log))
	}
	return errors.Join(errs...)
}

// releaseDir renames dir under its lock and removes it under the new name. The
// removal deletes the lock file partway, and a build that took a fresh lock at
// dir meanwhile would build in a directory that is being deleted; after the
// rename the name belongs to the next build, which starts from nothing.
func releaseDir(dir string, log io.Writer) error {
	// A directory from before locks existed has no lock file. Create it
	// so that a build entering the directory waits for the release.
	lockPath := filepath.Join(dir, "lock")
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	f.Close()

	lock, err := TryAcquire(lockPath, "collecting the output directory")
	if errors.Is(err, ErrLocked) {
		return nil
	}
	if err != nil {
		return err
	}
	// A waiting build holds the lock file's old inode, which moves with the
	// directory, and sees that the file is no longer at dir/lock.
	aside := fmt.Sprintf("%s%s%x", dir, asideSuffix, rand.Uint64())
	if err := os.Rename(dir, aside); err != nil {
		return errors.Join(err, lock.Release())
	}
	err = releaseTree(aside)
	err = errors.Join(err, lock.Release())
	if err == nil {
		fmt.Fprintf(log, "collect: released %s\n", dir)
	}
	return err
}

func releaseAside(aside string, log io.Writer) error {
	lock, err := TryAcquire(filepath.Join(aside, "lock"), "collecting the output directory")
	switch {
	case errors.Is(err, ErrLocked):
		return nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	}
	err = releaseTree(aside)
	if lock != nil {
		err = errors.Join(err, lock.Release())
	}
	if err == nil {
		fmt.Fprintf(log, "collect: released %s\n", aside)
	}
	return err
}

func filterNotExist(errs []error) []error {
	var kept []error
	for _, err := range errs {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			kept = append(kept, err)
		}
	}
	return kept
}
