package persistedrecord

import (
	"path/filepath"
	"testing"
)

// The crash model is shared with this package's external tests, which drive
// callers such as the generation records through it without widening the API.

type CrashFS = crashFS

var (
	CrashEachStep       = crashEachStep
	CrashEachStepOnDisk = crashEachStepOnDisk
)

func (fs *crashFS) SeedVolatile(path string, data []byte) { fs.seedVolatile(path, data) }

func (fs *crashFS) SeedVolatileDir(path string) { fs.seedVolatileDir(path) }

// SeedVolatileRename adds a durable file at oldpath that another program
// renamed to newpath without syncing the directory.
func (fs *crashFS) SeedVolatileRename(oldpath, newpath string, data []byte) {
	fs.seed(oldpath, data)
	fs.rename(oldpath, newpath)
}

// SeedVolatileRemoval adds a durable file at path that another program
// removed without syncing the directory.
func (fs *crashFS) SeedVolatileRemoval(path string, data []byte) {
	fs.seed(path, data)
	dir := fs.dir(filepath.Dir(path))
	delete(dir.names, filepath.Base(path))
	delete(dir.slots, filepath.Base(path))
}

// Mount makes root a separate filesystem for SyncFilesystem.
func (fs *crashFS) Mount(root string) { fs.mounts = append(fs.mounts, root) }

func (fs *crashFS) Read(path string) ([]byte, bool) { return fs.read(path) }

// InterceptSyncFilesystem routes SyncFilesystem to sync for the rest of the
// test while every other operation reaches the real filesystem.
func InterceptSyncFilesystem(t *testing.T, sync func(path string) error) {
	t.Helper()
	previous := fsys
	fsys = interceptedSync{fileSystem: previous, sync: sync}
	t.Cleanup(func() { fsys = previous })
}

type interceptedSync struct {
	fileSystem
	sync func(path string) error
}

func (fs interceptedSync) SyncFilesystem(path string) error { return fs.sync(path) }
