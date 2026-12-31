package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/manifest"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

func nodeVolumeStatus(ctx context.Context, root, currentGeneration string, runner ToolRunner, devices volumeDevices, discoveryRun ToolRunner) ([]*agentapi.VolumeStatus, error) {
	installManifest, err := generationManifest(root, currentGeneration)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	volumes := append([]manifest.Volume(nil), installManifest.Install.Volumes...)
	spec, _, err := generation.ReadGeneration(root, currentGeneration)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	bindings := volumeBindingsByName(spec.VolumeBindings)
	sort.Slice(volumes, func(i, j int) bool { return volumes[i].Name < volumes[j].Name })
	out := make([]*agentapi.VolumeStatus, 0, len(volumes))
	var set volumeSet
	var setErr error
	if len(volumes) > 0 {
		set, setErr = discoverVolumeSet(ctx, devices, discoveryRun)
	}
	for _, volume := range volumes {
		unitName, err := generation.MountUnitName("/var/mnt/" + volume.Name)
		if err != nil {
			return nil, err
		}
		unit := systemExtensionUnitStatus(ctx, runner, manifest.SystemExtensionUnit{Name: unitName})
		targetKind := "partition"
		if volume.Selector.Disk != nil {
			targetKind = "disk"
		}
		binding := bindings[volume.Name]
		mountSource, _ := disk.VolumeBindingMountSource(diskVolumeBinding(binding))
		var mountDiagnostic string
		if setErr == nil {
			mountSource, mountDiagnostic = mountedVolumeSource(set, volume, diskVolumeBinding(binding), storageAuthorityNodeName("", installManifest), mountSource)
		} else if unit.ActiveState == "active" {
			mountDiagnostic = fmt.Sprintf("Katl could not check which storage is mounted at /var/mnt/%s: %v", volume.Name, setErr)
		}
		var encryption *agentapi.EncryptionStatus
		if setErr != nil {
			encryption = &agentapi.EncryptionStatus{RequestedType: volume.EncryptionType(), Diagnostic: setErr.Error()}
		} else {
			encryption = volumeEncryption(ctx, set, volume, diskVolumeBinding(binding), discoveryRun)
		}
		out = append(out, &agentapi.VolumeStatus{
			Encryption:           encryption,
			Name:                 volume.Name,
			TargetKind:           targetKind,
			MountPath:            "/var/mnt/" + volume.Name,
			Filesystem:           volume.Filesystem,
			LoadState:            unit.LoadState,
			ActiveState:          unit.ActiveState,
			SubState:             unit.SubState,
			Result:               unit.Result,
			StateChangeTimestamp: unit.StateChangeTimestamp,
			FailureDiagnostic:    strings.TrimSpace(mountDiagnostic + "\n" + unit.FailureDiagnostic),
			MountSource:          mountSource,
		})
	}

	// Activation mounts no volume while any binding does not resolve. The check
	// runs only when a volume is unmounted, so a healthy node pays nothing for
	// the explanation.
	if !slices.ContainsFunc(out, func(volume *agentapi.VolumeStatus) bool { return volume.ActiveState != "active" }) {
		return out, nil
	}
	names := make([]string, 0, len(out))
	for _, volume := range out {
		names = append(names, volume.Name)
	}
	faults := volumeFaultDiagnostics(ctx, devices, discoveryRun, root, currentGeneration, names)
	// A volume held back by a binding fault is not mounted by enrolling the TPM.
	if len(faults) == 0 {
		nameLockedVolumeRecovery(out)
	}
	for _, volume := range out {
		if fault, ok := faults[volume.Name]; ok && volume.ActiveState != "active" {
			volume.FailureDiagnostic = strings.TrimSpace(fault + "\n" + volume.FailureDiagnostic)
		}
	}
	return out, nil
}

// mountedVolumeSource returns the source to report for a volume, which is bound
// unless its mount point holds other storage, and then explains the mismatch.
func mountedVolumeSource(set volumeSet, volume manifest.Volume, binding disk.VolumeBinding, nodeName, bound string) (string, string) {
	binding.Name = volume.Name
	mounted, err := disk.ForeignVolumeMount(set.facts, set.system, binding, volume.Encrypted())
	if mounted == "" {
		return bound, ""
	}
	path := "/var/mnt/" + volume.Name
	var bindingErr *disk.VolumeBindingError
	if errors.As(err, &bindingErr) {
		fault := volumeFault{binding: bindingErr, rebindKey: nodeName + "/" + volume.Name}
		return mounted, fmt.Sprintf("%s is mounted from %s, which is not the volume's recorded storage: %s", path, mounted, fault)
	}
	return mounted, fmt.Sprintf("%s is mounted from %s, not from %s, which the volume is bound to. Stop workloads using %s, then reboot the node.", path, mounted, bound, path)
}

func nameLockedVolumeRecovery(volumes []*agentapi.VolumeStatus) {
	const remedy = "The volume is locked. Run 'katlctl node encryption enroll-tpm' to unlock it with its saved recovery key and replace its TPM credential."
	for _, volume := range volumes {
		if volume.ActiveState == "active" || volume.Encryption.GetState() != "locked" {
			continue
		}
		volume.Encryption.Diagnostic = strings.TrimSpace(remedy + "\n" + volume.Encryption.Diagnostic)
		volume.FailureDiagnostic = strings.TrimSpace(remedy + "\n" + volume.FailureDiagnostic)
	}
}
