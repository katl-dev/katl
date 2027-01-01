package katlosimage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/katl-dev/katl/internal/flavour"
	"github.com/katl-dev/katl/internal/targetfacts"
)

const RuntimeMetadataPath = "components/metadata/runtime-root.json"

// RuntimeTargetFacts binds a copy of the measured contents to the packed root.
type RuntimeTargetFacts struct {
	RuntimeSHA256 string            `json:"runtimeSHA256"`
	Facts         targetfacts.Facts `json:"facts"`
}

func (f RuntimeTargetFacts) Validate(runtimeSHA256, architecture, kernelFlavour string) error {
	if err := validateSHA256(f.RuntimeSHA256); err != nil {
		return fmt.Errorf("target facts: invalid runtime digest: %w", err)
	}
	if err := f.Facts.Validate(); err != nil {
		return err
	}
	canonical, err := flavour.Normalize(kernelFlavour)
	if err != nil {
		return err
	}
	if f.RuntimeSHA256 != runtimeSHA256 || f.Facts.Architecture != architecture || f.Facts.Kernel.Flavour != canonical {
		return fmt.Errorf("target facts: runtime digest, architecture or flavour does not match the image")
	}
	return nil
}

// TargetFacts reads the upgrade or install target from the already resolved
// image. It returns nil for images produced before target facts were shipped.
func (p Payload) TargetFacts() (*RuntimeTargetFacts, error) {
	root, err := os.OpenRoot(p.Root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, err := root.ReadFile(RuntimeMetadataPath)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return boundTargetFacts(data, p.Index, p.Runtime.SHA256)
}

// MeasuredFacts returns the measured facts of the image's runtime, and an error
// when the image carries none.
func (p Payload) MeasuredFacts() (targetfacts.Facts, error) {
	facts, err := p.TargetFacts()
	if err != nil {
		return targetfacts.Facts{}, err
	}
	if facts == nil {
		return targetfacts.Facts{}, errors.New("the KatlOS image carries no target facts")
	}
	return facts.Facts, nil
}

// boundTargetFacts decodes the facts of runtime metadata and refuses facts
// that describe another runtime than the image's.
func boundTargetFacts(data []byte, index Index, runtimeSHA256 string) (*RuntimeTargetFacts, error) {
	facts, err := decodeRuntimeMetadataFacts(data)
	if err != nil || facts == nil {
		return facts, err
	}
	if err := facts.Validate(runtimeSHA256, index.Architecture, index.Flavour); err != nil {
		return nil, err
	}
	if release := index.ExtensionRelease; release != nil {
		if err := validateKernelRelease(*facts, release.Target.Kernel.Release); err != nil {
			return nil, err
		}
	}
	return facts, nil
}

func validateKernelRelease(facts RuntimeTargetFacts, release string) error {
	if facts.Facts.Kernel.Release != release {
		return fmt.Errorf("target facts: kernel release does not match the image target")
	}
	return nil
}

// ReadRuntimeMetadataFacts reads facts from the runtime component's metadata,
// either adjacent to a runtime artifact or copied into an enclosing image.
func ReadRuntimeMetadataFacts(path string) (*RuntimeTargetFacts, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return decodeRuntimeMetadataFacts(data)
}

func decodeRuntimeMetadataFacts(data []byte) (*RuntimeTargetFacts, error) {
	var metadata struct {
		SHA256      string          `json:"sha256"`
		TargetFacts json.RawMessage `json:"targetFacts"`
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		return nil, fmt.Errorf("decode runtime metadata: %w", err)
	}
	if len(metadata.TargetFacts) == 0 {
		return nil, nil
	}
	facts, err := targetfacts.Decode(metadata.TargetFacts)
	if err != nil {
		return nil, err
	}
	return &RuntimeTargetFacts{RuntimeSHA256: metadata.SHA256, Facts: facts}, nil
}
