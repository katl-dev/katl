package installer

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/discovery"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
)

// attemptCommands answers the TPM check, can refuse to open an encrypted
// volume, and records what was published when the first disk was wiped.
type attemptCommands struct {
	NoopCommandRunner
	store        *MemoryStateStore
	tpmOpensNot  bool
	statusAtWipe *installstatus.Record
}

func (c *attemptCommands) Run(ctx context.Context, name string, args ...string) error {
	if err := c.NoopCommandRunner.Run(ctx, name, args...); err != nil {
		return err
	}
	switch {
	case name == "systemd-creds":
		data, err := os.ReadFile(args[len(args)-2])
		if err != nil {
			return err
		}
		return os.WriteFile(args[len(args)-1], data, 0o600)
	case name == "systemd-cryptsetup" && args[0] == "attach" && c.tpmOpensNot:
		return errString("no token opens the volume")
	case name == "wipefs" && c.statusAtWipe == nil:
		status := c.store.Statuses[len(c.store.Statuses)-1]
		c.statusAtWipe = &status
	}
	return nil
}

func (c *attemptCommands) ran(name string) bool {
	for _, call := range c.Calls {
		if call.Name == name {
			return true
		}
	}
	return false
}

type unsaveableBindingStore struct{ *MemoryStateStore }

func (unsaveableBindingStore) SaveDiskBinding(context.Context, DiskBinding) error {
	return errString("no space left on device")
}

// A refusal before the first destructive command changed nothing, so the same
// installer boot takes a corrected configuration.
func TestRefusalBeforeWipingAcceptsCorrectedConfiguration(t *testing.T) {
	const alias = "/dev/disk/by-id/ata-data"
	root := planningFacts().BlockDevices[0]
	data := discovery.BlockDevice{Name: "vdb", Path: "/dev/vdb", Type: discovery.DeviceDisk, DiskSeq: 2, ByDiskSeq: "/dev/disk/by-diskseq/2", ByID: []string{alias}, SizeBytes: 64 << 30}
	facts := func(volume discovery.BlockDevice) discovery.HardwareFacts {
		return discovery.HardwareFacts{BlockDevices: []discovery.BlockDevice{root, volume}}
	}
	replaced := data
	replaced.SizeBytes = 128 << 30
	encrypted := data
	encrypted.Partitions = []discovery.BlockDevice{{
		Name: "vdb1", Path: "/dev/vdb1", Type: discovery.DevicePartition, PartitionNumber: 1,
		GPTLabel: "u-data", PartitionUUID: "aaaaaaaa-0000-0000-0000-000000000001", FilesystemSignature: discovery.SignatureLUKS, FilesystemVersion: "2", SizeBytes: 32 << 30,
	}}
	const target = `{"byID": "/dev/disk/by-id/ata-root", "minSizeMiB": 32768}`
	volume := func(options string) string {
		return target + `, "volumes": [{"name": "data", "selector": {"disk": {"byID": "` + alias + `"}}, "filesystem": "xfs", ` + options + `}]`
	}

	for _, test := range []struct {
		name        string
		manifest    string
		facts       []discovery.HardwareFacts
		tpmOpensNot bool
		saveFails   bool
		want        string
	}{
		{
			name:     "volume disk changed before wiping",
			manifest: volume(`"wipe": true`),
			facts:    []discovery.HardwareFacts{facts(data), facts(data), facts(data), facts(replaced)},
			want:     "no disk changes were made",
		},
		{
			name:        "preserved volume the TPM does not open",
			manifest:    volume(`"encryption": {"type": "luks2", "unlock": {"tpm2": {}}}`),
			facts:       []discovery.HardwareFacts{facts(encrypted), facts(encrypted), facts(encrypted), facts(encrypted), facts(encrypted)},
			tpmOpensNot: true,
			want:        "the TPM does not open it",
		},
		{
			name:      "disk binding cannot be saved",
			manifest:  volume(`"wipe": true`),
			facts:     []discovery.HardwareFacts{facts(data), facts(data), facts(data), facts(data)},
			saveFails: true,
			want:      "record the disks before wiping",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &MemoryStateStore{}
			attempt := func(path string, store StateStore, commands *attemptCommands, facts ...discovery.HardwareFacts) error {
				install := &Context{
					ManifestPath:   path,
					TargetRoot:     t.TempDir(),
					Commands:       commands,
					Store:          store,
					KatlosResolver: &recordingKatlosResolver{payload: encryptionCapablePayload(t)},
					Discovery:      &sequenceDiscoverySource{facts: facts},
					encryptionDir:  t.TempDir(),
				}
				plan := Plan{loadManifestStep{}, collectHardwareFactsStep{}, verifyKatlosImageStep{}, planInstallStep{}, prepareDiskStep{}}
				return NewRunner(plan, install).Run(context.Background())
			}
			refused := &attemptCommands{store: store, tpmOpensNot: test.tpmOpensNot}

			var refusedStore StateStore = store
			if test.saveFails {
				refusedStore = unsaveableBindingStore{store}
			}

			err := attempt(writeManifestWithTarget(t, test.manifest), refusedStore, refused, test.facts...)

			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "boot the installer again") {
				t.Fatalf("Run() error = %v, want a refusal saying %q that a rerun can fix", err, test.want)
			}
			if refused.ran("wipefs") || refused.ran("systemd-repart") {
				t.Fatalf("refused attempt changed a disk: %v", refused.Calls)
			}
			status := store.Statuses[len(store.Statuses)-1]
			if status.DestructiveMutation || status.Phase() != installstatus.PhaseFailedUnchanged {
				t.Fatalf("status = %s destructive=%v, want a failure that changed nothing", status.State, status.DestructiveMutation)
			}

			corrected := &attemptCommands{store: store}
			// The corrected configuration drops the volume.
			if err := attempt(writeManifest(t), store, corrected, facts(data), facts(data), facts(data), facts(data)); err != nil {
				t.Fatalf("corrected attempt: %v", err)
			}
			if corrected.statusAtWipe == nil || !corrected.statusAtWipe.DestructiveMutation {
				t.Fatalf("status while wiping = %#v, want the change reported", corrected.statusAtWipe)
			}
			if _, err := store.LoadDiskBinding(context.Background()); err != nil {
				t.Fatalf("LoadDiskBinding() after wiping: %v", err)
			}
		})
	}
}
