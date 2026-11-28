package persistedrecord

import (
	"bytes"
	"testing"
)

// The barrier makes durable what other programs wrote to the filesystem it
// names, including renames and removals, and nothing on another filesystem.
func TestSyncFilesystemCrash(t *testing.T) {
	const (
		state       = "/var"
		esp         = "/efi"
		written     = "/var/lib/kubelet/config.yaml"
		renamedFrom = "/var/lib/kubelet/pki/kubelet-client-current.pem.tmp"
		renamed     = "/var/lib/kubelet/pki/kubelet-client-current.pem"
		removed     = "/var/lib/katl/kubernetes/etc-kubernetes/bootstrap-kubelet.conf"
		espFile     = "/efi/loader/entries/katl-other.conf"
	)
	content := []byte("kind: KubeletConfiguration\n")
	crashEachStep(t, func(fs *crashFS) {
		fs.mounts = []string{state, esp}
		fs.seedVolatile(written, content)
		fs.SeedVolatileRename(renamedFrom, renamed, content)
		fs.SeedVolatileRemoval(removed, content)
		fs.seedVolatile(espFile, content)
		// Extra steps so the model sees a crash before and after the barrier.
		fs.seed("/var/lib/katl/marker", nil)
	}, func() error {
		if err := RemoveFile("/var/lib/katl/marker"); err != nil {
			return err
		}
		return SyncFilesystem("/var/lib/katl/operations")
	}, func(t *testing.T, fs *crashFS, returned bool) {
		if !returned {
			return
		}
		if got, ok := fs.read(written); !ok || !bytes.Equal(got, content) {
			t.Errorf("%s = %q (present %v) after the barrier returned", written, got, ok)
		}
		if _, ok := fs.read(renamed); !ok {
			t.Errorf("%s is missing after the barrier returned", renamed)
		}
		if _, ok := fs.read(renamedFrom); ok {
			t.Errorf("%s survived its rename after the barrier returned", renamedFrom)
		}
		if _, ok := fs.read(removed); ok {
			t.Errorf("%s survived its removal after the barrier returned", removed)
		}
		if _, ok := fs.read(espFile); ok {
			t.Errorf("%s on the ESP became durable through a barrier on the state filesystem", espFile)
		}
	})
}
