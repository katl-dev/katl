package installer

import (
	"context"
	"errors"
	"fmt"

	"github.com/katl-dev/katl/internal/installer/disk"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/recoverykey"
)

// checkEncryption refuses an install that asks for encryption this machine or
// this submission cannot deliver, before anything changes a disk.
func checkEncryption(ctx context.Context, install *Context) error {
	if install.DiskLayout == nil {
		return nil
	}
	err := diskExecutor(install).CheckEncryption(ctx, *install.DiskLayout, install.RecoveryKeys[recoverykey.StateVolume])
	node := install.Manifest.Node.Identity.Hostname
	outcome := "Nothing was changed on this node."
	if install.binding != nil {
		outcome = diskChangeNote(install)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, disk.ErrNoTPM):
		return fmt.Errorf("%w: node %s requests encrypted storage, but it has no usable TPM2 device. Enable the TPM (often \"fTPM\" or \"PTT\") in firmware setup and boot the installer again, or set storage.state.encryption.type to none. %s Detail: %w", ErrInstallRefused, node, outcome, err)
	case errors.Is(err, disk.ErrNoRecoveryKey):
		return fmt.Errorf("%w: node %s requests encrypted storage, but no recovery key was sent for it. An encrypted node cannot be installed unattended: boot the installer without a preseeded configuration and run katlctl install apply. %s Detail: %w", ErrInstallRefused, node, outcome, err)
	default:
		return fmt.Errorf("%w: check encrypted storage for node %s: %w. %s", ErrInstallRefused, node, err, outcome)
	}
}

// reportEncryption records what status reports about each encrypted volume.
// The disk operations fail the install unless both credentials open it.
func reportEncryption(install *Context, facts disk.HardwareFacts) error {
	volume, encrypted, err := disk.EncryptedState(facts, *install.DiskLayout)
	if err != nil || !encrypted {
		return err
	}
	install.encryptedVolumes = []installstatus.EncryptedVolume{{
		Name:     recoverykey.StateVolume,
		LUKSUUID: volume.FilesystemUUID,
		Proved:   []string{installstatus.ProvedRecoveryKey, installstatus.ProvedTPM2},
	}}
	return nil
}
