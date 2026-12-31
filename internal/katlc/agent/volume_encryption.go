package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/manifest"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/retry"
)

var errNotEncryptedVolume = errors.New("not an encrypted volume of this node")

// systemd's own device and mount timeouts end a volume's mount job well
// within this.
var volumeMountWait = 3 * time.Minute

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

// volumeEncryption describes a volume's encryption from what its partition
// holds. Actual encryption is never taken from configuration.
func volumeEncryption(ctx context.Context, set volumeSet, volume manifest.Volume, binding disk.VolumeBinding, run ToolRunner) *agentapi.EncryptionStatus {
	status := &agentapi.EncryptionStatus{RequestedType: volume.EncryptionType()}
	// The report is of whatever the bound partition holds now, so a changed
	// filesystem UUID does not hide it.
	binding.FilesystemUUID = ""
	partition, err := disk.MatchVolumeBinding(set.facts, set.system, binding)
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
		partition, err := disk.MatchVolumeBinding(set.facts, set.system, diskVolumeBinding(volumeBindingsByName(spec.VolumeBindings)[name]))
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
	state, err := settledUnitState(ctx, unit, run)
	if err != nil {
		return fmt.Errorf("volume %q was not seen to mount: %w; see 'journalctl -b -u %s' on the node", name, err, unit)
	}
	if state != "active" {
		return fmt.Errorf("volume %q did not mount; see 'journalctl -b -u %s' on the node", name, unit)
	}
	return nil
}

// settledUnitState waits until systemd has no job for unit and returns its
// ActiveState. A failed volume ends the start of katl-volumes.target, and so
// of the activation service, while the jobs that mount the others still run.
func settledUnitState(ctx context.Context, unit string, run ToolRunner) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, volumeMountWait)
	defer cancel()
	backoff := retry.NewBackoff(200*time.Millisecond, 2*time.Second)
	return retry.Await(ctx, &backoff, func(ctx context.Context) (string, bool, error) {
		result := run(ctx, []string{"systemctl", "show", "--property=ActiveState", "--property=Job", unit}, nil)
		if result.Err != nil || result.ExitStatus != 0 {
			return "", false, fmt.Errorf("read %s: %s", unit, toolFailure(result))
		}
		properties := make(map[string]string)
		for _, line := range strings.Split(string(result.Stdout), "\n") {
			key, value, _ := strings.Cut(line, "=")
			properties[key] = value
		}
		return properties["ActiveState"], properties["Job"] == "", nil
	}, nil)
}
