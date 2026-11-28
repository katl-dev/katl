package systemextensionbundle

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"

	"github.com/katl-dev/katl/internal/extensionrecord"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type v3Manifest struct {
	APIVersion                 string            `json:"apiVersion"`
	Kind                       string            `json:"kind"`
	Name                       string            `json:"name"`
	ArtifactKind               string            `json:"artifactKind"`
	ArtifactVersion            string            `json:"artifactVersion"`
	PayloadVersion             string            `json:"payloadVersion"`
	Architecture               string            `json:"architecture"`
	Payloads                   []Descriptor      `json:"payloads"`
	SupportedRuntimeInterfaces []string          `json:"supportedRuntimeInterfaces"`
	CreatedAt                  string            `json:"createdAt"`
	Requires                   []Requirement     `json:"requires"`
	Claims                     []Claim           `json:"claims,omitempty"`
	Annotations                map[string]string `json:"annotations,omitempty"`
}

func decodeBundle(config []byte, oci ocispec.Manifest, request ResolveRequest) (Bundle, error) {
	var probe struct {
		ArtifactKind string          `json:"artifactKind"`
		Requires     json.RawMessage `json:"requires"`
		Claims       json.RawMessage `json:"claims"`
	}
	if err := json.Unmarshal(config, &probe); err != nil {
		return Bundle{}, fmt.Errorf("%w: decode custom manifest: %v", ErrInvalidBundle, err)
	}

	var bundle Bundle
	switch probe.ArtifactKind {
	case ArtifactKind, KernelArtifactKind:
		if probe.Requires != nil || probe.Claims != nil {
			return Bundle{}, fmt.Errorf("%w: requirements and claims require the v3 artifact contract", ErrInvalidBundle)
		}
		// Annotations were an unknown key in legacy manifests.
		legacy := struct {
			*Bundle
			Annotations json.RawMessage `json:"annotations"`
		}{Bundle: &bundle}
		if err := json.Unmarshal(config, &legacy); err != nil {
			return Bundle{}, fmt.Errorf("%w: decode custom manifest: %v", ErrInvalidBundle, err)
		}
	case ABIArtifactKind:
		var err error
		bundle, err = decodeV3(config)
		if err != nil {
			return Bundle{}, fmt.Errorf("%w: decode v3 manifest: %v", ErrInvalidBundle, err)
		}
	default:
		return Bundle{}, fmt.Errorf("%w: unexpected custom manifest identity", ErrInvalidBundle)
	}

	if err := validateBundle(bundle, oci, request); err != nil {
		return Bundle{}, err
	}
	return bundle, nil
}

func decodeV3(config []byte) (Bundle, error) {
	tokens := json.NewDecoder(bytes.NewReader(config))
	tokens.UseNumber()
	if err := rejectDuplicateKeys(tokens); err != nil {
		return Bundle{}, err
	}

	var manifest v3Manifest
	decoder := json.NewDecoder(bytes.NewReader(config))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return Bundle{}, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return Bundle{}, fmt.Errorf("unexpected data after the manifest")
	}

	// The standard decoder also accepts case variants and null for scalar fields.
	// Compare JSON values to enforce the declared spellings without fixing layout.
	canonical, err := json.Marshal(manifest)
	if err != nil {
		return Bundle{}, err
	}
	var input, output any
	if err := json.Unmarshal(config, &input); err != nil {
		return Bundle{}, err
	}
	if err := json.Unmarshal(canonical, &output); err != nil {
		return Bundle{}, err
	}
	if !reflect.DeepEqual(input, output) {
		return Bundle{}, fmt.Errorf("manifest keys or values do not use the v3 spelling")
	}
	if err := manifest.validate(); err != nil {
		return Bundle{}, err
	}

	return Bundle{
		APIVersion: manifest.APIVersion, Kind: manifest.Kind, Name: manifest.Name,
		ArtifactKind: manifest.ArtifactKind, ArtifactVersion: manifest.ArtifactVersion, PayloadVersion: manifest.PayloadVersion,
		Architecture: manifest.Architecture, Payloads: manifest.Payloads,
		SupportedRuntimeInterfaces: manifest.SupportedRuntimeInterfaces, CreatedAt: manifest.CreatedAt,
		Requires: manifest.Requires, Claims: manifest.Claims, Annotations: manifest.Annotations,
	}, nil
}

// The probe has already verified JSON syntax, including balanced delimiters.
func rejectDuplicateKeys(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		seen := make(map[json.Token]struct{})
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			if _, exists := seen[key]; exists {
				return fmt.Errorf("duplicate key %q", key)
			}
			seen[key] = struct{}{}
			if err := rejectDuplicateKeys(decoder); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for decoder.More() {
			if err := rejectDuplicateKeys(decoder); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = decoder.Token()
	return err
}

var extensionID = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// ValidateID checks the syntax and reserved affixes of an external extension ID.
func ValidateID(id string) error {
	if !extensionID.MatchString(id) || strings.HasPrefix(id, "katl") ||
		strings.HasPrefix(id, "zzzz") || strings.HasSuffix(id, "-conf") {
		return fmt.Errorf("invalid extension id %q", id)
	}
	return nil
}

func (manifest v3Manifest) validate() error {
	if err := ValidateID(manifest.Name); err != nil {
		return err
	}
	if _, err := extensionrecord.Architecture(manifest.Architecture); err != nil {
		return err
	}
	if len(manifest.SupportedRuntimeInterfaces) != 1 {
		return fmt.Errorf("v3 requires exactly one supported runtime interface")
	}
	if err := validateRequirements(manifest.Requires); err != nil {
		return err
	}
	if err := validateClaims(manifest.Claims); err != nil {
		return err
	}

	sysexts, confexts := 0, 0
	for _, descriptor := range manifest.Payloads {
		switch descriptor.Role {
		case SysextRole:
			sysexts++
			if descriptor.FileName != manifest.Name+".raw" {
				return fmt.Errorf("systemd-sysext fileName must be %q", manifest.Name+".raw")
			}
		case ConfextRole:
			confexts++
			if descriptor.FileName != manifest.Name+"-conf.raw" {
				return fmt.Errorf("systemd-confext fileName must be %q", manifest.Name+"-conf.raw")
			}
		}
	}
	if sysexts != 1 || confexts > 1 {
		return fmt.Errorf("v3 requires one systemd-sysext and at most one systemd-confext")
	}
	return nil
}
