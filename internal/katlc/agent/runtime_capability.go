package agent

import (
	"errors"
	"fmt"
	"os"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/runtimecapability"
	"github.com/katl-dev/katl/internal/systemdisk"
)

type stateVolumeReader func() (systemdisk.StateVolume, error)

// nodeRequirements is what booting the configuration of generationID on this
// node asks of a runtime.
func nodeRequirements(read stateVolumeReader, root, generationID string) []runtimecapability.Requirement {
	return []runtimecapability.Requirement{
		runtimecapability.EncryptedState(func() (bool, error) {
			if read == nil {
				read = func() (systemdisk.StateVolume, error) { return systemdisk.MountedStateVolume(root) }
			}
			volume, err := read()
			if err != nil {
				return false, fmt.Errorf("check whether state is encrypted: %w", err)
			}
			return volume.Encrypted(), nil
		}),
		runtimecapability.EncryptedVolumes(func() ([]string, error) {
			config, err := generationManifest(root, generationID)
			// A generation recorded without a configuration mounts no volumes.
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			if err != nil {
				return nil, fmt.Errorf("check whether volumes are encrypted: %w", err)
			}
			var names []string
			for _, volume := range config.Install.Volumes {
				if volume.Encrypted() {
					names = append(names, volume.Name)
				}
			}
			return names, nil
		}),
		runtimecapability.SharedKubeletBase(func() (bool, error) {
			config, err := configapply.ReadGenerationConfiguration(root, generationID)
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("check whether the kubelet configuration has a shared base: %w", err)
			}
			return config.Kubeadm.Plan().SharedKubeletBase, nil
		}),
	}
}

// refuseIncapableRuntime refuses to select a generation whose runtime cannot do
// what the node would need of it.
func refuseIncapableRuntime(devices volumeDevices, read stateVolumeReader, root, generationID string) error {
	spec, _, err := generation.ReadGeneration(root, generationID)
	if err != nil {
		return err
	}
	return runtimecapability.Check(runtimecapability.Target{
		Name:     fmt.Sprintf("generation %s (KatlOS %s)", generationID, spec.Root.RuntimeVersion),
		NextStep: "select a generation whose runtime declares it",
		Read:     readRootSlot(devices, root, spec.Root.PartitionUUID),
	}, nodeRequirements(read, root, generationID)...)
}

// readRootSlot reads files of the runtime written to a root slot of the system
// disk, which may not be the running one.
func readRootSlot(devices volumeDevices, root, partitionUUID string) func(string) ([]byte, error) {
	return func(member string) ([]byte, error) {
		layout, err := devices.systemDisk()
		if err != nil {
			return nil, err
		}
		partition, found, err := layout.BootPartition(partitionUUID)
		if err != nil {
			return nil, fmt.Errorf("locate root PARTUUID %s: %w", partitionUUID, err)
		}
		if !found {
			return nil, fmt.Errorf("root PARTUUID %s is absent from the system disk", partitionUUID)
		}
		node, err := partition.Node()
		if err != nil {
			return nil, fmt.Errorf("locate root PARTUUID %s: %w", partitionUUID, err)
		}
		return katlosimage.ReadMember(rootedRuntimePath(root, node), member)
	}
}
