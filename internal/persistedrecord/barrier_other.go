//go:build !linux

package persistedrecord

import (
	"errors"
	"fmt"
)

// The barrier guards node state, which exists only on KatlOS. Workstation
// builds of packages that import this one never reach it.
func (osFileSystem) SyncFilesystem(string) error {
	return fmt.Errorf("syncfs: %w", errors.ErrUnsupported)
}
