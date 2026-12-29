package manifest

import (
	"fmt"
	"slices"

	"github.com/katl-dev/katl/internal/recoverykey"
)

const (
	EncryptionLUKS2 = "luks2"
	EncryptionNone  = "none"
)

// EncryptionFeature is the installer feature a config bundle requires when a
// node in it asks for encryption, so an installer without support refuses it.
const EncryptionFeature = "storage-encryption-v1"

// StateConfig configures the system disk's state partition.
type StateConfig struct {
	Encryption *Encryption `json:"encryption,omitempty" yaml:"encryption,omitempty"`
}

// Encryption requests or refuses encryption at rest. It never holds a key.
type Encryption struct {
	Type   string  `json:"type" yaml:"type"`
	Unlock *Unlock `json:"unlock,omitempty" yaml:"unlock,omitempty"`
}

// Unlock lists what opens an encrypted volume at boot, besides the recovery
// key that every encrypted volume has.
type Unlock struct {
	TPM2 *TPM2Unlock `json:"tpm2,omitempty" yaml:"tpm2,omitempty"`
}

// TPM2Unlock seals a volume's key to the node's TPM, bound to no PCR.
type TPM2Unlock struct{}

// Encrypted reports whether the state partition is to be encrypted.
func (s StateConfig) Encrypted() bool {
	return s.Encryption != nil && s.Encryption.Type == EncryptionLUKS2
}

// EncryptionType is the type the state partition is to have. Saying nothing and
// saying none are the same request.
func (s StateConfig) EncryptionType() string {
	if s.Encrypted() {
		return EncryptionLUKS2
	}
	return EncryptionNone
}

// Validate reports errors by field path relative to the state configuration,
// which each caller prefixes with where its document keeps it.
func (s StateConfig) Validate() error {
	return s.Encryption.validate()
}

// Encrypted reports whether the volume is to be encrypted.
func (v Volume) Encrypted() bool {
	return v.Encryption != nil && v.Encryption.Type == EncryptionLUKS2
}

// EncryptionType is the type the volume is to have, as StateConfig's is.
func (v Volume) EncryptionType() string {
	if v.Encrypted() {
		return EncryptionLUKS2
	}
	return EncryptionNone
}

// RequiresEncryption reports whether state or any volume is to be encrypted.
func (c InstallConfig) RequiresEncryption() bool {
	return c.State.Encrypted() || slices.ContainsFunc(c.Volumes, Volume.Encrypted)
}

// EncryptedCreations names what an install creates encrypted, by the name its
// recovery key is held under.
func (c InstallConfig) EncryptedCreations() []string {
	var names []string
	if c.State.Encrypted() {
		names = append(names, recoverykey.StateVolume)
	}
	for _, volume := range c.Volumes {
		if volume.Encrypted() && volume.Wipe {
			names = append(names, volume.Name)
		}
	}
	return names
}

func (e *Encryption) validate() error {
	if e == nil {
		return nil
	}
	switch e.Type {
	case EncryptionLUKS2:
		if e.Unlock == nil || e.Unlock.TPM2 == nil {
			return fmt.Errorf("encryption.unlock.tpm2 is required with type %s", EncryptionLUKS2)
		}
	case EncryptionNone:
		if e.Unlock != nil {
			return fmt.Errorf("encryption.unlock must be omitted with type %s", EncryptionNone)
		}
	default:
		return fmt.Errorf("encryption.type %q must be %s or %s", e.Type, EncryptionLUKS2, EncryptionNone)
	}
	return nil
}
