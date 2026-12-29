package manifest

import "fmt"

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
	if s.Encryption == nil {
		return nil
	}
	switch s.Encryption.Type {
	case EncryptionLUKS2:
		if s.Encryption.Unlock == nil || s.Encryption.Unlock.TPM2 == nil {
			return fmt.Errorf("encryption.unlock.tpm2 is required with type %s", EncryptionLUKS2)
		}
	case EncryptionNone:
		if s.Encryption.Unlock != nil {
			return fmt.Errorf("encryption.unlock must be omitted with type %s", EncryptionNone)
		}
	default:
		return fmt.Errorf("encryption.type %q must be %s or %s", s.Encryption.Type, EncryptionLUKS2, EncryptionNone)
	}
	return nil
}
