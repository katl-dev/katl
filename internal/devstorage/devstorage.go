// Package devstorage owns file and tree operations on development build and
// test data: cloning files, pinning artifacts, seeding trees and releasing
// them. Callers say what they need and never name a filesystem, a clone ioctl
// or a reflink flag. See docs/internal/build-test-storage.md.
//
// Shipped binaries never import this package; their copy code is separate.
package devstorage

// store performs the operations with one backend. The native backend shares
// blocks and uses snapshots where the filesystem allows and falls back to
// copying where it does not, so a caller never depends on a filesystem
// feature. The copying backend never clones or snapshots; contract tests use
// it to exercise the fallback on any filesystem.
type store struct {
	clone bool
	// private makes CheckOut seed a private copy without asking the
	// filesystem whether that is cheap, so that tests exercise check-in on any
	// filesystem.
	private bool
}

var (
	native  = store{clone: true}
	copying = store{}
)
