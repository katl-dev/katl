package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/manifest"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

var errNotEncryptedVolume = errors.New("not an encrypted volume of this node")

// volumeSet is the attached storage as the volumes of a node see it.
type volumeSet struct {
	facts  discovery.HardwareFacts
	system discovery.BlockDevice
}

func discoverVolumeSet(ctx context.Context, devices volumeDevices, run ToolRunner) (volumeSet, error) {
	facts, err := discoverVolumeFacts(ctx, devices.source(run))
	if err != nil {
		return volumeSet{}, err
	}
	system, err := systemDiskDevice(facts, devices.systemDisk)
	if err != nil {
		return volumeSet{}, err
	}
	return volumeSet{facts: facts, system: system}, nil
}

// partition returns the partition a binding selects, whatever it holds now.
func (s volumeSet) partition(binding disk.VolumeBinding) (disk.BlockDevice, error) {
	binding.FilesystemUUID = ""
	return disk.MatchVolumeBinding(s.facts, s.system, binding)
}

// volumeEncryption describes a volume's encryption from what its partition
// holds. Actual encryption is never taken from configuration.
func volumeEncryption(ctx context.Context, set volumeSet, volume manifest.Volume, binding disk.VolumeBinding, run ToolRunner) *agentapi.EncryptionStatus {
	status := &agentapi.EncryptionStatus{RequestedType: volume.EncryptionType()}
	partition, err := set.partition(binding)
	if err != nil {
		status.State, status.Diagnostic = "missing", err.Error()
		return status
	}
	switch content := discovery.PartitionContent(partition); content {
	case discovery.ContentFilesystem:
		status.ActualType = manifest.EncryptionNone
	case discovery.ContentUninitialised:
		status.ActualType, status.State = manifest.EncryptionNone, string(content)
	case discovery.ContentLocked, discovery.ContentUnlocked:
		status.ActualType, status.State, status.LuksUuid = manifest.EncryptionLUKS2, string(content), partition.FilesystemUUID
		if status.CredentialTypes, err = credentialTypes(ctx, partition.Path, run); err != nil {
			status.Diagnostic = err.Error()
		}
	default:
		status.State = string(content)
		status.Diagnostic = strings.TrimSpace(fmt.Sprintf("%s holds %s %s", partition.Path, partition.FilesystemSignature, partition.FilesystemVersion)) + ", which Katl cannot use"
	}
	return status
}

// encryptedVolume returns the partition of an encrypted volume that a
// generation configures.
func encryptedVolume(ctx context.Context, devices volumeDevices, run ToolRunner, root, generationID, name string) (disk.BlockDevice, error) {
	installManifest, err := generationManifest(root, generationID)
	if errors.Is(err, os.ErrNotExist) {
		return disk.BlockDevice{}, errNotEncryptedVolume
	}
	if err != nil {
		return disk.BlockDevice{}, err
	}
	for _, volume := range installManifest.Install.Volumes {
		if volume.Name != name || !volume.Encrypted() {
			continue
		}
		spec, _, err := generation.ReadGeneration(root, generationID)
		if err != nil {
			return disk.BlockDevice{}, err
		}
		set, err := discoverVolumeSet(ctx, devices, run)
		if err != nil {
			return disk.BlockDevice{}, err
		}
		partition, err := set.partition(diskVolumeBinding(volumeBindingsByName(spec.VolumeBindings)[name]))
		if err != nil {
			return disk.BlockDevice{}, err
		}
		if content := discovery.PartitionContent(partition); content != discovery.ContentLocked && content != discovery.ContentUnlocked {
			return disk.BlockDevice{}, fmt.Errorf("%s does not hold the LUKS2 container of volume %q", partition.Path, name)
		}
		return partition, nil
	}
	return disk.BlockDevice{}, errNotEncryptedVolume
}

// startVolume mounts a volume that stayed locked. It goes through the service
// that mounts volumes, which first checks every binding.
func startVolume(ctx context.Context, name string, run ToolRunner) error {
	unit, err := generation.MountUnitName("/var/mnt/" + name)
	if err != nil {
		return err
	}
	mounted := func() bool {
		result := run(ctx, []string{"systemctl", "is-active", "--quiet", unit}, nil)
		return result.Err == nil && result.ExitStatus == 0
	}
	if mounted() {
		return nil
	}
	// The service fails while any other volume is still locked or missing, so
	// only this volume's mount says whether it started.
	_ = run(ctx, []string{"systemctl", "restart", "katl-volumes-activate.service"}, nil)
	if !mounted() {
		return fmt.Errorf("volume %q did not mount; see 'journalctl -b -u %s' on the node", name, unit)
	}
	return nil
}
