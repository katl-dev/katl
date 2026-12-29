package disk

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/discovery"
)

// The testdata is lsblk and findmnt output captured in a VM. On /dev/vda,
// each partition is named for what it holds: a LUKS2 volume with its mapping
// mounted, one left locked, a LUKS1 volume, nothing, a plaintext ext4
// filesystem, a LUKS2 volume opened but not mounted, and an LVM member with a
// mounted logical volume. udev reported no filesystem inside the mappings.
type capturedOutput struct{}

func (capturedOutput) Output(_ context.Context, name string, _ ...string) ([]byte, error) {
	if name == "ip" {
		return []byte("[]"), nil
	}
	return os.ReadFile(filepath.Join("testdata", name+"-stacked.json"))
}

func stackedFacts(t *testing.T) HardwareFacts {
	t.Helper()
	empty := t.TempDir()
	sysBlock := t.TempDir()
	for name, attribute := range map[string]string{
		"vda": "diskseq", "vda1": "partition", "vda2": "partition", "vda3": "partition",
		"vda4": "partition", "vda5": "partition", "vda6": "partition", "vda7": "partition",
	} {
		value := strings.TrimPrefix(name, "vda")
		if value == "" {
			value = "9"
		}
		if err := os.MkdirAll(filepath.Join(sysBlock, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sysBlock, name, attribute), []byte(value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	facts, err := discovery.CommandDiscoverySource{
		Commands: capturedOutput{}, ByIDDir: empty, ByPathDir: empty, ByDiskSeqDir: empty, SysBlockDir: sysBlock,
	}.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	return facts
}

func TestPreservingAPartitionThatIsNotPlaintext(t *testing.T) {
	system := BlockDevice{Path: "/dev/vdz", Type: DeviceDisk}

	for _, test := range []struct {
		label   string
		content discovery.Content
		want    string
	}{
		{"u-mounted", discovery.ContentUnlocked, "partition /dev/vda1 is mounted"},
		{"u-locked", discovery.ContentLocked, "partition /dev/vda2 is encrypted with LUKS"},
		{"u-luks1", discovery.ContentUnsupported, "holds crypto_LUKS 1, which Katl cannot reuse"},
		{"u-blank", discovery.ContentUninitialised, "has no reusable filesystem"},
		{"u-plain", discovery.ContentFilesystem, ""},
		{"u-open", discovery.ContentUnlocked, "/dev/vda6 is in use by the open crypt mapping"},
		{"u-lvm", discovery.ContentUnsupported, "partition /dev/vda7 is mounted"},
	} {
		t.Run(test.label, func(t *testing.T) {
			facts := stackedFacts(t)
			var content discovery.Content
			for _, partition := range facts.BlockDevices[0].Partitions {
				if partition.GPTLabel == test.label {
					content = discovery.PartitionContent(partition)
				}
			}

			_, err := PlanVolumes(facts, system, []VolumeRequest{{
				Name: "data", Partition: &PartitionSelector{PartLabel: test.label}, Filesystem: "ext4",
			}}, nil)

			if content != test.content {
				t.Errorf("PartitionContent() = %q, want %q", content, test.content)
			}
			if test.want == "" {
				if err != nil {
					t.Fatalf("PlanVolumes() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("PlanVolumes() error = %v, want %q", err, test.want)
			}
		})
	}
}

// A blank-looking partition with a mapping on it, as plain dm-crypt or a
// detached LUKS header leaves it, is in use.
func TestPartitionWithMappingAndNoSignatureIsNotBlank(t *testing.T) {
	partition := BlockDevice{Type: DevicePartition, Partitions: []BlockDevice{{Type: discovery.DeviceCrypt}}}

	if got := discovery.PartitionContent(partition); got != discovery.ContentUnsupported {
		t.Fatalf("PartitionContent() = %q, want %q", got, discovery.ContentUnsupported)
	}
}

func TestMountedMappingKeepsItsDiskInUse(t *testing.T) {
	for _, test := range []struct {
		name string
		// mapping is the only mount left on the disk.
		mapping string
		// lsblk is false when only findmnt reports the mount.
		lsblk bool
	}{
		{"crypt mapping, from lsblk", "/dev/mapper/data", true},
		{"crypt mapping, from findmnt", "/dev/mapper/data", false},
		{"logical volume, from lsblk", "/dev/mapper/vg-lv", true},
		{"logical volume, from findmnt", "/dev/mapper/vg-lv", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			facts := stackedFacts(t)
			var mounts []MountFact
			for _, mount := range facts.Mounts {
				if mount.Source == test.mapping && !test.lsblk {
					mounts = append(mounts, mount)
				}
			}
			facts.Mounts = mounts
			keepMountpoints(facts.BlockDevices, func(device BlockDevice) bool {
				return test.lsblk && device.Path == test.mapping
			})

			_, err := discovery.MatchTargetDisk(facts, TargetDiskSelector{Name: "/dev/vda"})

			if err == nil || !strings.Contains(err.Error(), "is mounted") {
				t.Fatalf("MatchTargetDisk() error = %v, want a mounted refusal", err)
			}
		})
	}
}

func keepMountpoints(devices []BlockDevice, keep func(BlockDevice) bool) {
	for i := range devices {
		if !keep(devices[i]) {
			devices[i].Mountpoints = nil
		}
		keepMountpoints(devices[i].Partitions, keep)
	}
}
