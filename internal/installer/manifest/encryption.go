package manifest

import "fmt"

const (
	EncryptionLUKS2 = "luks2"
	EncryptionNone  = "none"
)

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

func (s StateConfig) validate() error {
	if s.Encryption == nil {
		return nil
	}
	switch s.Encryption.Type {
	case EncryptionLUKS2:
		if s.Encryption.Unlock == nil || s.Encryption.Unlock.TPM2 == nil {
			return fmt.Errorf("install.state.encryption.unlock.tpm2 is required with type %s", EncryptionLUKS2)
		}
	case EncryptionNone:
		if s.Encryption.Unlock != nil {
			return fmt.Errorf("install.state.encryption.unlock must be omitted with type %s", EncryptionNone)
		}
	default:
		return fmt.Errorf("install.state.encryption.type %q must be %s or %s", s.Encryption.Type, EncryptionLUKS2, EncryptionNone)
	}
	return nil
}
