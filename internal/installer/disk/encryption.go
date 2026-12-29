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
	"slices"

	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/recoverykey"
)

// EncryptedStorage is one encrypted filesystem of an installed layout.
type EncryptedStorage struct {
	// Name is the volume name, or recoverykey.StateVolume.
	Name     string
	LUKSUUID string
	// Created reports that the install made the volume, so both of its
	// credentials were proved. One it preserved was opened with the TPM only.
	Created bool
}

// EncryptedStorageOf returns what plan encrypts, as discovered.
func EncryptedStorageOf(facts HardwareFacts, plan DiskLayoutPlan) ([]EncryptedStorage, error) {
	var storage []EncryptedStorage
	add := func(name string, partition BlockDevice, created bool) error {
		if partition.FilesystemUUID == "" {
			return fmt.Errorf("%s has no LUKS UUID", partition.Path)
		}
		storage = append(storage, EncryptedStorage{Name: name, LUKSUUID: partition.FilesystemUUID, Created: created})
		return nil
	}
	if planned, encrypted := plan.encryptedState(); encrypted {
		target, err := discovery.MatchBoundDisk(facts, plan.TargetDisk)
		if err != nil {
			return nil, fmt.Errorf("target disk: %w", err)
		}
		partition, err := partitionOnDisk(target, "labelled "+planned.GPTLabel, func(candidate BlockDevice) bool {
			return candidate.GPTLabel == planned.GPTLabel
		})
		if err != nil {
			return nil, err
		}
		if err := add(recoverykey.StateVolume, partition, true); err != nil {
			return nil, err
		}
	}
	for _, volume := range plan.VolumeMounts {
		if !volume.Encrypted {
			continue
		}
		partition, err := boundVolumePartition(facts, volume)
		if err != nil {
			return nil, fmt.Errorf("volume %q: %w", volume.Name, err)
		}
		if err := add(volume.Name, partition, volume.Destructive()); err != nil {
			return nil, fmt.Errorf("volume %q: %w", volume.Name, err)
		}
	}
	return storage, nil
}

// EncryptedCreations names what plan creates encrypted, each of which needs a
// recovery key.
func (p DiskLayoutPlan) EncryptedCreations() []string {
	var names []string
	if _, encrypted := p.encryptedState(); encrypted {
		names = append(names, recoverykey.StateVolume)
	}
	for _, volume := range p.VolumeMounts {
		if volume.Encrypted && volume.Destructive() {
			names = append(names, volume.Name)
		}
	}
	return names
}

// Encrypts reports whether plan creates or opens anything encrypted.
func (p DiskLayoutPlan) Encrypts() bool {
	_, state := p.encryptedState()
	return state || slices.ContainsFunc(p.VolumeMounts, func(volume VolumePlan) bool { return volume.Encrypted })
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

// CheckEncryption reports whether this machine can create and open what plan
// encrypts. It changes no disk, so it must run before the first destructive
// command: each volume to be created needs a recovery key, and anything
// encrypted needs a TPM2 that unseals what it sealed.
func (e DiskExecutor) CheckEncryption(ctx context.Context, plan DiskLayoutPlan, keys map[string]recoverykey.Key) error {
	if !plan.Encrypts() {
		return nil
	}
	for _, name := range plan.EncryptedCreations() {
		if _, err := recoverykey.Parse(string(keys[name].Secret())); err != nil {
			return fmt.Errorf("%s is to be encrypted: %w", name, ErrNoRecoveryKey)
		}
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
