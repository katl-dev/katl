package devstorage

import (
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"syscall"

	"github.com/katl-dev/katl/internal/flavour"
)

// Names inside <root>/mkosi, which docs/internal/build-test-storage.md lays
// out.
const (
	cacheLockName    = "lock"
	checkoutsName    = "checkouts"
	retiredName      = "retired"
	packageCacheName = "package-cache"
	checkoutLockName = "lock"
	imageCacheName   = "image-cache"
)

// Checkout is a build's view of mkosi's image and package caches.
//
// Where the root's filesystem can seed a tree cheaply, a checkout is a
// private copy that the build alone writes, so builds in any number of
// worktrees run at once and the cache lock is held only to seed and to
// publish. Where it cannot, the checkout names the shared directories and
// holds the cache lock until CheckIn, so builds run one after the other as
// they always did.
type Checkout struct {
	// ImageCache and PackageCache are the directories the build uses.
	ImageCache, PackageCache string

	mkosi     string
	imageName string
	// dir is the private checkout, empty when the build uses the shared
	// caches.
	dir string
	// own is the checkout's lock, held until CheckIn so that a collector can
	// tell a live checkout from a killed build's.
	own *Lock
	// cache is the cache lock, held for the whole build when the caches are
	// shared and released after seeding otherwise.
	cache *Lock
	// seeded is the state of every image cache entry when the build received
	// it, so that check-in can tell which entries the build wrote.
	seeded map[string]entryState
	store  store
	log    io.Writer
}

// CheckOut gives a build of the given flavour its caches under the storage
// root. holder describes the build for a process that waits for the cache
// lock, and log receives that wait's message. The caller must run CheckIn
// when the build ends, and every process of the build must inherit the files
// from Held, so that the locks last as long as the build does.
func CheckOut(flavourName, holder string, log io.Writer) (*Checkout, error) {
	root, err := Root()
	if err != nil {
		return nil, err
	}
	return native.checkOut(root, flavourName, holder, log)
}

func (s store) checkOut(root, flavourName, holder string, log io.Writer) (*Checkout, error) {
	kind, err := flavour.Normalize(flavourName)
	if err != nil {
		return nil, err
	}
	c := &Checkout{
		mkosi:     filepath.Join(root, "mkosi"),
		imageName: imageCacheName + flavour.Suffix(kind),
		store:     s,
		log:       log,
	}
	shared := []string{filepath.Join(c.mkosi, c.imageName), filepath.Join(c.mkosi, packageCacheName)}
	for _, dir := range shared {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}

	if c.cache, err = Acquire(filepath.Join(c.mkosi, cacheLockName), holder, log); err != nil {
		return nil, err
	}
	if !s.cheap(c.mkosi) {
		c.ImageCache, c.PackageCache = shared[0], shared[1]
		return c, nil
	}

	c.dir = filepath.Join(c.mkosi, checkoutsName, fmt.Sprintf("%x", rand.Uint64()))
	if err := os.MkdirAll(filepath.Dir(c.dir), 0o755); err != nil {
		return nil, errors.Join(err, c.cache.Release())
	}
	if err := os.Mkdir(c.dir, 0o755); err != nil {
		return nil, errors.Join(err, c.cache.Release())
	}
	// The cache lock is held, so a collector cannot look at this checkout
	// before its lock is taken.
	if c.own, err = Acquire(filepath.Join(c.dir, checkoutLockName), holder, log); err != nil {
		return nil, errors.Join(err, Release(c.dir), c.cache.Release())
	}
	c.ImageCache = filepath.Join(c.dir, c.imageName)
	c.PackageCache = filepath.Join(c.dir, packageCacheName)
	if err := s.seedContents(shared[0], c.ImageCache); err != nil {
		return nil, c.abandon(err)
	}
	if err := s.seedContents(shared[1], c.PackageCache); err != nil {
		return nil, c.abandon(err)
	}
	if c.seeded, err = entryStates(c.ImageCache); err != nil {
		return nil, c.abandon(err)
	}
	if err := c.cache.Release(); err != nil {
		return nil, c.abandon(err)
	}
	c.cache = nil
	return c, nil
}

// abandon drops a checkout that failed before the build started.
func (c *Checkout) abandon(cause error) error {
	errs := []error{cause, Release(c.dir), c.own.Release()}
	if c.cache != nil {
		errs = append(errs, c.cache.Release())
	}
	return errors.Join(errs...)
}

// Held returns the open lock files the build's processes must inherit, so
// that each lock lasts until the last of them exits.
func (c *Checkout) Held() []*os.File {
	var files []*os.File
	for _, lock := range []*Lock{c.own, c.cache} {
		if lock != nil {
			files = append(files, lock.file)
		}
	}
	return files
}

// CheckIn ends a build. When publish is set, the image cache entries the
// build wrote reach the shared cache by rename, replacing older ones, and the
// package files the shared cache lacks join it; a failed build passes false and
// publishes nothing. The checkout is released either way.
//
// A cache never changes a result, so a failure to publish costs time only and
// is returned for the caller to report, not to fail the build with.
func (c *Checkout) CheckIn(publish bool) error {
	if c.dir == "" {
		return c.cache.Release()
	}
	var errs []error
	var retired []string
	if publish {
		lock, err := Acquire(filepath.Join(c.mkosi, cacheLockName), "check-in of "+c.dir, c.log)
		if err != nil {
			errs = append(errs, err)
		} else {
			var err error
			if retired, err = c.publish(); err != nil {
				errs = append(errs, err)
			}
			errs = append(errs, lock.Release())
		}
	}
	// The retired entries and the checkout go after the lock, because their
	// removal can take seconds and no other build needs to wait for it.
	for _, dir := range append(retired, c.dir) {
		errs = append(errs, Release(dir))
	}
	return errors.Join(append(errs, c.own.Release())...)
}

func (c *Checkout) publish() (retired []string, err error) {
	changed, err := entryStates(c.ImageCache)
	if err != nil {
		return nil, err
	}
	var names []string
	for name, state := range changed {
		if c.seeded[name] != state {
			names = append(names, name)
		}
	}
	// A manifest names the tree it describes, and mkosi trusts a tree whose
	// manifest matches. Directories therefore go in before files, so that no
	// interruption leaves a manifest newer than its tree.
	sort.SliceStable(names, func(i, j int) bool {
		return changed[names[i]].mode.IsDir() && !changed[names[j]].mode.IsDir()
	})
	retired, err = c.swapIn(names)
	if err != nil {
		return retired, err
	}
	for _, name := range names {
		if err := stampEntry(c.mkosi, c.imageName, name); err != nil {
			return retired, err
		}
	}
	// Package files are keyed by name and version, so a file the shared cache
	// already has is the same package. Repository metadata is refreshed by
	// every build that reaches the network, and two builds refresh it
	// differently; the shared copy stays, so the metadata the cached packages
	// were resolved against stays consistent.
	return retired, addMissing(c.PackageCache, filepath.Join(c.mkosi, packageCacheName))
}

// swapIn replaces the shared entries of the given names with the checkout's, in
// order. It sets every replaced entry aside first and stops at the first
// failure, which puts the shared cache back as it was, so the entries it holds
// are never a mix of two builds.
func (c *Checkout) swapIn(names []string) (retired []string, err error) {
	shared := filepath.Join(c.mkosi, c.imageName)
	type aside struct{ name, dir string }
	var asides []aside
	var moved []string
	undo := func(cause error) error {
		errs := []error{cause}
		for i := len(moved) - 1; i >= 0; i-- {
			if err := move(filepath.Join(shared, moved[i]), filepath.Join(c.ImageCache, moved[i])); err != nil {
				// The checkout's entry is still in the shared cache, so putting
				// the old entries back would pair them with it. They stay set
				// aside: a missing entry costs a rebuild, a mismatched pair
				// does not.
				return errors.Join(append(errs, err)...)
			}
		}
		for _, a := range asides {
			errs = append(errs, move(filepath.Join(a.dir, a.name), filepath.Join(shared, a.name)))
		}
		return errors.Join(errs...)
	}
	for _, name := range names {
		to := filepath.Join(shared, name)
		if _, err := os.Lstat(to); err != nil {
			continue
		}
		dir, err := setAside(to, filepath.Join(c.mkosi, retiredName))
		if dir != "" {
			retired = append(retired, dir)
			asides = append(asides, aside{name, dir})
		}
		if err != nil {
			return retired, undo(err)
		}
	}
	for _, name := range names {
		if err := move(filepath.Join(c.ImageCache, name), filepath.Join(shared, name)); err != nil {
			return retired, undo(err)
		}
		moved = append(moved, name)
	}
	return retired, nil
}

// setAside moves path into a directory of its own under the retired directory
// and returns that directory, so that the removal of a large tree can wait
// until the cache lock is dropped. An entry can be a file, which Release
// refuses to remove, so each entry goes one level down.
func setAside(path, retired string) (string, error) {
	aside := filepath.Join(retired, fmt.Sprintf("%s-%x", filepath.Base(path), rand.Uint64()))
	if err := os.MkdirAll(aside, 0o755); err != nil {
		return "", err
	}
	if err := move(path, filepath.Join(aside, filepath.Base(path))); err != nil {
		return "", errors.Join(err, os.Remove(aside))
	}
	return aside, nil
}

// addMissing moves what src holds and dst lacks into dst and leaves every
// entry dst has, descending into directories both have.
func addMissing(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		from, to := filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())
		have, err := os.Lstat(to)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			errs = append(errs, move(from, to))
		case err != nil:
			errs = append(errs, err)
		case have.IsDir() && entry.IsDir():
			errs = append(errs, addMissing(from, to))
		}
	}
	return errors.Join(errs...)
}

// rename is os.Rename, replaced by tests to inject a failure.
var rename = os.Rename

// move renames a path, giving a read-only directory the write permission that
// a move between parents requires of its owner and taking it away again.
func move(from, to string) error {
	err := rename(from, to)
	switch {
	case errors.Is(err, fs.ErrPermission):
		info, statErr := os.Lstat(from)
		if statErr != nil || !info.IsDir() {
			return err
		}
		if chmodErr := os.Chmod(from, info.Mode().Perm()|0o200); chmodErr != nil {
			return err
		}
		if err := rename(from, to); err != nil {
			return errors.Join(err, os.Chmod(from, info.Mode().Perm()))
		}
		return os.Chmod(to, info.Mode().Perm())
	case errors.Is(err, unix.EROFS) && isSubvolume(from):
		// btrfs refuses to move a read-only subvolume to another parent, and
		// mkosi leaves its cached trees read-only. A checkout snapshots them
		// writable, so the writability this leaves behind is never seen.
		if clearErr := clearReadOnly(from); clearErr != nil {
			return errors.Join(err, clearErr)
		}
		return rename(from, to)
	}
	return err
}

// entryState identifies an entry's version: a rewritten file or a replaced or
// changed directory differs in at least one field.
type entryState struct {
	mode  fs.FileMode
	size  int64
	mtime int64
	ino   uint64
}

func entryStates(dir string) (map[string]entryState, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	states := make(map[string]entryState, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		states[entry.Name()] = entryState{info.Mode(), info.Size(), info.ModTime().UnixNano(), info.Sys().(*syscall.Stat_t).Ino}
	}
	return states, nil
}

// seedContents makes dst hold the entries of the directory src, whose mode it
// takes. dst is an ordinary directory even where src is a subvolume, because
// entries published from it later must rename into the shared directory, which
// btrfs refuses across subvolumes. Nested subvolumes stay snapshots.
func (s store) seedContents(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dst, 0o700); err != nil {
		return err
	}
	links := map[inode]string{}
	for _, entry := range entries {
		if err := s.seedEntry(filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name()), links); err != nil {
			return fmt.Errorf("seed %s: %w", entry.Name(), err)
		}
	}
	return finishDir(dst, info)
}

// cheap reports whether seeding a tree in dir shares blocks, so that it costs
// the same however large the tree is. It tries a clone between two files, which
// fails on a filesystem without them and creates nothing.
func (s store) cheap(dir string) bool {
	if s.private {
		return true
	}
	if !s.clone {
		return false
	}
	files := make([]*os.File, 2)
	for i := range files {
		file, err := os.CreateTemp(dir, ".clone-probe-")
		if err != nil {
			return false
		}
		defer os.Remove(file.Name())
		defer file.Close()
		files[i] = file
	}
	if _, err := files[0].Write(make([]byte, 4096)); err != nil {
		return false
	}
	return cloneInto(files[1], files[0]) == nil
}
