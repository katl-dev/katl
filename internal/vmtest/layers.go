package vmtest

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

// CheckKatlLayer requires a generation's extensions.json to inventory path for
// the sysext named name, under the digest its spec.json selects.
func CheckKatlLayer(specData, records []byte, name, path string) error {
	specEnvelope, err := persistedrecord.DecodeEnvelope(specData)
	if err != nil {
		return fmt.Errorf("decode generation spec: %w", err)
	}
	spec, err := persistedrecord.DecodePayload[generation.GenerationSpec](specEnvelope)
	if err != nil {
		return fmt.Errorf("decode generation spec: %w", err)
	}
	ref := slices.IndexFunc(spec.Sysexts, func(ref generation.ExtensionRef) bool { return ref.Name == name })
	if ref < 0 {
		return fmt.Errorf("generation %s selects no %s sysext", spec.GenerationID, name)
	}
	digest := spec.Sysexts[ref].SHA256

	envelope, err := persistedrecord.DecodeEnvelope(records)
	if err != nil {
		return fmt.Errorf("decode extension records of generation %s: %w", spec.GenerationID, err)
	}
	var payload struct {
		Layers []generation.LayerEntry `json:"layers"`
	}
	if err := json.Unmarshal(envelope.Payload, &payload); err != nil {
		return fmt.Errorf("decode extension records of generation %s: %w", spec.GenerationID, err)
	}
	for _, layer := range payload.Layers {
		if _, ok := layer.Image.Paths[path]; ok && layer.SHA256 == digest {
			return nil
		}
	}
	return fmt.Errorf("generation %s records no layer with %s for %s %s:\n%s", spec.GenerationID, path, name, digest, records)
}
