package installer

import (
	"context"
	"errors"
	"fmt"

	"github.com/katl-dev/katl/internal/installer/disk"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
)

// checkEncryption refuses an install that asks for encryption this machine or
// this submission cannot deliver, before anything changes a disk.
func checkEncryption(ctx context.Context, install *Context) error {
	if install.DiskLayout == nil {
		return nil
	}
	err := diskExecutor(install).CheckEncryption(ctx, *install.DiskLayout, install.RecoveryKeys)
	node := install.Manifest.Node.Identity.Hostname
	outcome := "Nothing was changed on this node."
	if install.binding != nil {
		outcome = diskChangeNote(install)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, disk.ErrNoTPM):
		return fmt.Errorf("%w: node %s requests encrypted storage, but it has no usable TPM2 device. Enable the TPM (often \"fTPM\" or \"PTT\") in firmware setup and boot the installer again, or remove the encryption settings from the configuration. %s Detail: %w", ErrInstallRefused, node, outcome, err)
	case errors.Is(err, disk.ErrNoRecoveryKey):
		return fmt.Errorf("%w: node %s requests encrypted storage, but no recovery key was sent for it. An encrypted node cannot be installed unattended: boot the installer without a preseeded configuration and run katlctl install apply. %s Detail: %w", ErrInstallRefused, node, outcome, err)
	default:
		return fmt.Errorf("%w: check encrypted storage for node %s: %w. %s", ErrInstallRefused, node, err, outcome)
	}
}

// reportEncryption records what status reports about each encrypted volume.
// The disk operations fail the install unless each one opens.
func reportEncryption(install *Context, facts disk.HardwareFacts) error {
	storage, err := disk.EncryptedStorageOf(facts, *install.DiskLayout)
	if err != nil {
		return err
	}
	install.encryptedVolumes = nil
	for _, volume := range storage {
		proved := []string{installstatus.ProvedTPM2}
		if volume.Created {
			proved = []string{installstatus.ProvedRecoveryKey, installstatus.ProvedTPM2}
		}
		install.encryptedVolumes = append(install.encryptedVolumes, installstatus.EncryptedVolume{
			Name:     volume.Name,
			LUKSUUID: volume.LUKSUUID,
			Proved:   proved,
		})
	}
	return nil
}
