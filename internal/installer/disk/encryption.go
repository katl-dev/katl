package disk

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/recoverykey"
)

// EncryptedState returns the discovered partition that plan encrypts, whose
// filesystem UUID is the LUKS UUID, or false when it encrypts none.
func EncryptedState(facts HardwareFacts, plan DiskLayoutPlan) (BlockDevice, bool, error) {
	planned, encrypted := plan.encryptedState()
	if !encrypted {
		return BlockDevice{}, false, nil
	}
	target, err := discovery.MatchBoundDisk(facts, plan.TargetDisk)
	if err != nil {
		return BlockDevice{}, true, fmt.Errorf("target disk: %w", err)
	}
	partition, err := partitionOnDisk(target, "labelled "+planned.GPTLabel, func(candidate BlockDevice) bool {
		return candidate.GPTLabel == planned.GPTLabel
	})
	if err != nil {
		return BlockDevice{}, true, err
	}
	if partition.FilesystemUUID == "" {
		return BlockDevice{}, true, fmt.Errorf("%s on %s has no LUKS UUID", planned.GPTLabel, target.Path)
	}
	return partition, true, nil
}

// DefaultKeyDir holds recovery keys on the installer while a command reads
// them.
const DefaultKeyDir = "/run/katl/recovery-keys"

var (
	ErrNoRecoveryKey = errors.New("no recovery key was sent for it")
	ErrNoTPM         = errors.New("no usable TPM2 device")
)

func (e DiskExecutor) keyDir() string {
	if e.KeyDir != "" {
		return e.KeyDir
	}
	return DefaultKeyDir
}

// CheckEncryption reports whether this machine can create what plan encrypts.
// It changes no disk, so it must run before the first destructive command: a
// recovery key is needed, and a TPM2 that unseals what it sealed.
func (e DiskExecutor) CheckEncryption(ctx context.Context, plan DiskLayoutPlan, stateKey recoverykey.Key) error {
	if _, encrypted := plan.encryptedState(); !encrypted {
		return nil
	}
	if _, err := recoverykey.Parse(string(stateKey.Secret())); err != nil {
		return fmt.Errorf("state is to be encrypted: %w", ErrNoRecoveryKey)
	}
	if e.Commands == nil {
		return fmt.Errorf("command runner is required")
	}
	if err := e.checkTPM(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrNoTPM, err)
	}
	return nil
}

// checkTPM seals a random value to the TPM and unseals it again.
func (e DiskExecutor) checkTPM(ctx context.Context) error {
	if err := os.MkdirAll(e.keyDir(), 0o700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(e.keyDir(), "tpm-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	value := []byte(hex.EncodeToString(random[:]))
	plain, sealed, unsealed := filepath.Join(dir, "plain"), filepath.Join(dir, "sealed"), filepath.Join(dir, "unsealed")
	if err := os.WriteFile(plain, value, 0o600); err != nil {
		return err
	}
	const name = "--name=katl-tpm-check"
	if err := e.Commands.Run(ctx, "systemd-creds", name, "--with-key=tpm2", "--tpm2-device=auto", "--tpm2-pcrs=", "encrypt", plain, sealed); err != nil {
		return fmt.Errorf("seal a test value: %w", err)
	}
	if err := e.Commands.Run(ctx, "systemd-creds", name, "decrypt", sealed, unsealed); err != nil {
		return fmt.Errorf("unseal a test value: %w", err)
	}
	got, err := os.ReadFile(unsealed)
	if err != nil {
		return fmt.Errorf("read the unsealed test value: %w", err)
	}
	if !bytes.Equal(got, value) {
		return fmt.Errorf("the TPM unsealed a different value from the one it sealed")
	}
	return nil
}

// writeKeyFile writes key as it is typed at the console, with no newline. It
// accepts only a well-formed key, because an empty or truncated file makes a
// volume that such a key opens.
func writeKeyFile(path string, key recoverykey.Key) error {
	if _, err := recoverykey.Parse(string(key.Secret())); err != nil {
		return fmt.Errorf("write recovery key file: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("write recovery key file: %w", err)
	}
	// A command interrupted in this boot may have left the file.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("write recovery key file: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("write recovery key file: %w", err)
	}
	_, writeErr := file.Write(key.Secret())
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("write recovery key file: %w", errors.Join(err, os.Remove(path)))
	}
	return nil
}
