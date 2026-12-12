package manifest

import (
	"encoding/json"
	"fmt"
	"io"
)

// Persisted is a manifest in the form that may be stored on a node after
// install. Management credentials are install-time input consumed by the
// install seed step, so Persist drops the whole management block and every
// stored manifest is built through it.
type Persisted struct {
	value Manifest
}

// Persist converts a manifest into its storable form.
func Persist(value Manifest) Persisted {
	value.Node.Identity.Management = ManagementIdentity{}
	return Persisted{value: value}
}

// DecodePersisted reads a stored manifest. Manifests written before
// management credentials left persisted state may still carry the block; it is
// dropped here and removed from disk by the agent-start repair.
func DecodePersisted(reader io.Reader) (Manifest, error) {
	value, err := Decode(reader)
	if err != nil {
		return Manifest{}, err
	}
	return Persist(value).Manifest(), nil
}

// ValidatePersisted validates a manifest for storage. Unlike Validate it
// refuses a management block.
func ValidatePersisted(value Manifest) error {
	if !value.Node.Identity.Management.Empty() {
		return fmt.Errorf("node.identity.management must not be persisted")
	}
	return Validate(value)
}

func (persisted Persisted) Manifest() Manifest { return persisted.value }

// Encode renders the stored JSON, validating it first.
func (persisted Persisted) Encode() ([]byte, error) {
	if err := ValidatePersisted(persisted.value); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(persisted.value, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode persisted manifest: %w", err)
	}
	return append(data, '\n'), nil
}
