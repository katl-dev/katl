package systemextensionbundle

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type v3Manifest struct {
	APIVersion                 string                       `json:"apiVersion"`
	Kind                       string                       `json:"kind"`
	Name                       string                       `json:"name"`
	ArtifactKind               string                       `json:"artifactKind"`
	ArtifactVersion            string                       `json:"artifactVersion"`
	PayloadVersion             string                       `json:"payloadVersion"`
	Architecture               string                       `json:"architecture"`
	Payloads                   []Descriptor                 `json:"payloads"`
	SupportedRuntimeInterfaces []string                     `json:"supportedRuntimeInterfaces"`
	CreatedAt                  string                       `json:"createdAt"`
	Requires                   []extensionfacts.Requirement `json:"requires"`
	Claims                     []extensionfacts.Claim       `json:"claims,omitempty"`
	Annotations                map[string]string            `json:"annotations,omitempty"`
}

func decodeBundle(config []byte, oci ocispec.Manifest, request ResolveRequest) (Bundle, error) {
	bundle, err := decodeManifest(config, request)
	if err != nil {
		return Bundle{}, err
	}
	layers := append(slices.Clone(bundle.Payloads), bundle.Metadata...)
	if err := payloadbundle.VerifyDescriptors(oci, layers); err != nil {
		return Bundle{}, fmt.Errorf("%w: %v", ErrInvalidBundle, err)
	}
	return bundle, nil
}

func decodeManifest(config []byte, request ResolveRequest) (Bundle, error) {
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

	if err := validateManifest(bundle, request); err != nil {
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
	if err := checkManifestFields("", input, output); err != nil {
		return Bundle{}, err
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

func checkManifestFields(path string, input, canonical any) error {
	if reflect.DeepEqual(input, canonical) {
		return nil
	}
	switch fields := canonical.(type) {
	case map[string]any:
		object, ok := input.(map[string]any)
		if !ok {
			return fmt.Errorf("%s must be an object", path)
		}
		prefix := path
		if prefix != "" {
			prefix += "."
		}
		for _, key := range slices.Sorted(maps.Keys(object)) {
			field := prefix + key
			value, exists := fields[key]
			if !exists {
				for expected := range fields {
					if strings.EqualFold(key, expected) {
						return fmt.Errorf("%s must use key %q", field, expected)
					}
				}
				// The typed decoder has already rejected unknown fields. Only
				// empty optional fields disappear from the canonical object.
				return fmt.Errorf("omit %s when empty", field)
			}
			if err := checkManifestFields(field, object[key], value); err != nil {
				return err
			}
		}
		for _, key := range slices.Sorted(maps.Keys(fields)) {
			if _, exists := object[key]; !exists {
				return fmt.Errorf("%s%s is required", prefix, key)
			}
		}
	case []any:
		array, ok := input.([]any)
		if !ok || len(array) != len(fields) {
			return fmt.Errorf("%s must be an array", path)
		}
		for i, value := range fields {
			if err := checkManifestFields(fmt.Sprintf("%s[%d]", path, i), array[i], value); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%s must be a non-null %T", path, canonical)
	}
	return nil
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
	if !extensionID.MatchString(id) {
		return fmt.Errorf("invalid extension id %q: use lowercase letters, digits and hyphens, starting with a letter", id)
	}
	for _, prefix := range []string{"katl", "zzzz"} {
		if strings.HasPrefix(id, prefix) {
			return fmt.Errorf("invalid extension id %q: reserved prefix %q", id, prefix)
		}
	}
	if strings.HasSuffix(id, "-conf") {
		return fmt.Errorf("invalid extension id %q: reserved suffix %q", id, "-conf")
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
	if _, err := (extensionrecord.Record{extensionrecord.SysextLevel: manifest.SupportedRuntimeInterfaces[0]}).Render(); err != nil {
		return fmt.Errorf("supportedRuntimeInterfaces[0] must be a valid SYSEXT_LEVEL: %w", err)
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
