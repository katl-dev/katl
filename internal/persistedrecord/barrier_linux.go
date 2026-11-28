package persistedrecord

import (
	"os"

	"golang.org/x/sys/unix"
)

func (osFileSystem) SyncFilesystem(path string) error {
	handle, err := os.Open(path)
	if err != nil {
		return err
	}
	defer handle.Close()
	return unix.Syncfs(int(handle.Fd()))
}
