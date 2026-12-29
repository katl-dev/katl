package agent

import (
	"errors"
	"fmt"
	"os"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/systemdisk"
)

type stateVolumeReader func() (systemdisk.StateVolume, error)

// strandedStorage reports the encrypted storage that booting runtimeVersion
// with the configuration of generationID would leave locked. It reads the
// running state volume and that configuration only for a runtime that cannot
// unlock them.
func strandedStorage(read stateVolumeReader, root, generationID, runtimeVersion string) (generation.EncryptedStorage, error) {
	var stranded generation.EncryptedStorage
	if !generation.UnlocksEncryptedState(runtimeVersion) {
		if read == nil {
			read = func() (systemdisk.StateVolume, error) { return systemdisk.MountedStateVolume(root) }
		}
		volume, err := read()
		if err != nil {
			return stranded, fmt.Errorf("check whether state is encrypted, which KatlOS %s cannot unlock: %w", runtimeVersion, err)
		}
		stranded.State = volume.Encrypted()
	}
	if !generation.UnlocksEncryptedVolumes(runtimeVersion) {
		config, err := generationManifest(root, generationID)
		// A generation recorded without a configuration mounts no volumes.
		if errors.Is(err, os.ErrNotExist) {
			return stranded, nil
		}
		if err != nil {
			return stranded, fmt.Errorf("check whether volumes are encrypted, which KatlOS %s cannot unlock: %w", runtimeVersion, err)
		}
		for _, volume := range config.Install.Volumes {
			if volume.Encrypted() {
				stranded.Volumes = append(stranded.Volumes, volume.Name)
			}
		}
	}
	return stranded, nil
}

// refuseLockedStorage refuses to select a generation whose runtime cannot
// unlock storage it would boot with.
func refuseLockedStorage(read stateVolumeReader, root, generationID string) error {
	spec, _, err := generation.ReadGeneration(root, generationID)
	if err != nil {
		return err
	}
	stranded, err := strandedStorage(read, root, generationID, spec.Root.RuntimeVersion)
	if err != nil {
		return err
	}
	if what, first := stranded.LockedUnder(spec.Root.RuntimeVersion); what != "" {
		return fmt.Errorf("generation %s runs KatlOS %s, which cannot unlock this node's %s; select a generation of KatlOS %s or later", generationID, spec.Root.RuntimeVersion, what, first)
	}
	return nil
}
