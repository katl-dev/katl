package persistedrecord

import "fmt"

// SyncFilesystem makes durable everything any program has written so far to
// the filesystem holding path. It reports an error that this syncfs call
// returns. It does not cover other filesystems.
//
// Only the claim owners call it, before they publish a completed operation
// phase, an operation success or a boot target; see
// docs/internal/durable-state-writes.md.
func SyncFilesystem(path string) error {
	if err := fsys.SyncFilesystem(path); err != nil {
		return fmt.Errorf("sync filesystem holding %s: %w", path, err)
	}
	return nil
}
