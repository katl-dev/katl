package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/runtimecapability"
	"github.com/katl-dev/katl/internal/systemdisk"
)

type stateVolumeReader func() (systemdisk.StateVolume, error)

// nodeRequirements is what booting the configuration of generationID on this
// node asks of a runtime. alsoEncrypted names encrypted volumes the node holds
// beyond that configuration's own.
func nodeRequirements(read stateVolumeReader, root, generationID string, alsoEncrypted ...string) []runtimecapability.Requirement {
	return []runtimecapability.Requirement{
		runtimecapability.EncryptedState(func() (bool, error) {
			return stateEncrypted(read, root)
		}),
		runtimecapability.EncryptedVolumes(func() ([]string, error) {
			names, err := encryptedVolumes(root, generationID)
			// Volumes the node holds establish the need by themselves.
			if err != nil && len(alsoEncrypted) == 0 {
				return nil, err
			}
			return appendMissing(names, alsoEncrypted...), nil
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

func stateEncrypted(read stateVolumeReader, root string) (bool, error) {
	if read == nil {
		read = func() (systemdisk.StateVolume, error) { return systemdisk.MountedStateVolume(root) }
	}
	volume, err := read()
	if err != nil {
		return false, fmt.Errorf("check whether state is encrypted: %w", err)
	}
	return volume.Encrypted(), nil
}

// encryptedVolumes names the encrypted volumes the configurations of the
// generations declare.
func encryptedVolumes(root string, generationIDs ...string) ([]string, error) {
	var names []string
	for _, id := range generationIDs {
		config, err := generationManifest(root, id)
		// A generation recorded without a configuration mounts no volumes.
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("check whether volumes are encrypted: %w", err)
		}
		names = appendMissing(names, declaredEncryptedVolumes(config)...)
	}
	return names, nil
}

func declaredEncryptedVolumes(config manifest.Manifest) []string {
	var names []string
	for _, volume := range config.Install.Volumes {
		if volume.Encrypted() {
			names = append(names, volume.Name)
		}
	}
	return names
}

// bootConditions is what booting a retained generation asks of its runtime on a
// node that is committed to some generations and is about to hold the proposed
// encrypted volumes.
func bootConditions(devices volumeDevices, read stateVolumeReader, root string, proposed []string) generation.BootConditionsSource {
	return func(running string, committed []string) (generation.BootConditions, error) {
		var volumes []string
		for _, id := range committed {
			names, err := encryptedVolumes(root, id)
			if err != nil {
				return generation.BootConditions{}, unreadableCommittedGeneration(root, running, id, err)
			}
			volumes = appendMissing(volumes, names...)
		}
		volumes = appendMissing(volumes, proposed...)
		restricted := func() (bool, error) {
			if len(volumes) > 0 {
				return true, nil
			}
			return stateEncrypted(read, root)
		}
		return generation.BootConditions{
			Refusal: func(spec generation.GenerationSpec) (string, error) {
				err := runtimecapability.Check(runtimecapability.Target{
					Name:     "its runtime",
					NextStep: "it can be booted again once that is no longer so",
					Read:     readRootSlot(devices, root, spec.Root.PartitionUUID),
				}, nodeRequirements(read, root, spec.GenerationID, volumes...)...)
				var missing *runtimecapability.MissingError
				if errors.As(err, &missing) {
					return missing.Error(), nil
				}
				if err == nil {
					return "", nil
				}
				// The generation's own records do not show what it needs. It is
				// withheld only from a node that holds something a runtime must
				// support, so an unreadable record takes no fallback from any
				// other node.
				held, heldErr := restricted()
				if heldErr != nil || !held {
					return "", heldErr
				}
				return fmt.Sprintf("%v; it can be booted again once its records can be read", err), nil
			},
			Restricted: restricted,
		}, nil
	}
}

// unreadableCommittedGeneration names a generation the node is committed to
// whose configuration cannot be read. That stops every change to the boot menu,
// and selecting the running generation persistently drops the commitment, so it
// says to do that when the running generation's own configuration can be read.
func unreadableCommittedGeneration(root, running, id string, cause error) error {
	advice := ""
	if running != id {
		if _, err := encryptedVolumes(root, running); err == nil {
			advice = fmt.Sprintf("; select the running generation first with 'katlctl node generations select %s %s', then retry", running, generation.NodeName(root))
		}
	}
	// The cause can span several lines, so the advice goes ahead of it.
	return fmt.Errorf("the configuration of generation %s cannot be read%s: %w", id, advice, cause)
}

// offerBootGenerations withholds from boot the retained generations that cannot
// honour what this node holds, and restores those that can again.
func (e *Executor) offerBootGenerations(ctx context.Context, proposed []string) error {
	mover, err := e.bootMover()
	if err != nil {
		return err
	}
	if e.MountBootRoot != nil {
		if err := e.MountBootRoot(ctx, filepath.Join(runtimeRoot(e.Root), "efi")); err != nil {
			return fmt.Errorf("mount boot root: %w", err)
		}
	}
	return mover.OfferBootable(bootConditions(e.volumeDevices, e.readStateVolume, e.Root, proposed))
}

// offerBootGenerations is the Server's form. The caller has mounted the boot
// root and excludes active operations.
func (s *Server) offerBootGenerations(proposed []string) error {
	return s.BootMover.OfferBootable(bootConditions(s.volumeDevices, s.readStateVolume, s.Root, proposed))
}

// unbootableWarnings tells a plan which retained generations its encrypted
// volumes take away.
func (s *Server) unbootableWarnings(proposed []string) ([]string, error) {
	if len(proposed) == 0 || s.BootMover == nil {
		return nil, nil
	}
	preview, err := s.BootMover.PreviewOffer(bootConditions(s.volumeDevices, s.readStateVolume, s.Root, proposed))
	if err != nil {
		return nil, fmt.Errorf("check which retained generations could still boot: %w", err)
	}
	var warnings []string
	for _, withheld := range preview.Withheld {
		warnings = append(warnings, fmt.Sprintf("generation %s (KatlOS %s) will not be bootable after this change: %s", withheld.GenerationID, withheld.RuntimeVersion, withheld.Reason))
	}
	if len(warnings) > 0 && !preview.OtherReleaseRemains {
		warnings = append(warnings, "no generation of another KatlOS release will remain bootable as a fallback")
	}
	return warnings, nil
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
