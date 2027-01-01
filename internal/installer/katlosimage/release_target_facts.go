package katlosimage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/katl-dev/katl/internal/flavour"
	"github.com/katl-dev/katl/internal/targetfacts"
)

const releaseTargetFactsKind = "KatlOSReleaseTargetFacts"

// ReleaseTargetFacts is the release asset that carries the target facts of
// every published flavour, so that they can be read without an image. It is not
// trusted by itself: check each entry against that flavour's image metadata
// with ArtifactMetadata.ValidateTargetFacts.
type ReleaseTargetFacts struct {
	APIVersion string                        `json:"apiVersion"`
	Kind       string                        `json:"kind"`
	Version    string                        `json:"version"`
	Flavours   map[string]FlavourTargetFacts `json:"flavours"`
}

// FlavourTargetFacts is one flavour's entry in ReleaseTargetFacts.
type FlavourTargetFacts struct {
	RuntimeTargetFacts
	// FactsDigest is RuntimeTargetFacts.FactsDigest, recorded by the release.
	FactsDigest string `json:"factsDigest"`
}

// FactsDigest identifies the facts of a target, wherever they were read from.
// It is the SHA-256 of their compact JSON, prefixed with "sha256:", and does not
// cover the runtime digest.
func (f RuntimeTargetFacts) FactsDigest() (string, error) {
	data, err := json.Marshal(f.Facts)
	if err != nil {
		return "", fmt.Errorf("encode target facts: %w", err)
	}
	return factsDigest(data)
}

// factsDigest takes the facts as written, so that a program that knows more
// fields than their writer computes the same digest.
func factsDigest(data []byte) (string, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, data); err != nil {
		return "", fmt.Errorf("encode target facts: %w", err)
	}
	sum := sha256.Sum256(compact.Bytes())
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ReleaseTargetFactsName is the name of the asset in the release of version.
func ReleaseTargetFactsName(version string) string {
	return "katlos-target-facts-" + version + ".json"
}

// ReleaseTargetFactsVersion returns the version in the name of a release's
// target facts asset.
func ReleaseTargetFactsVersion(name string) (string, bool) {
	version, prefixed := strings.CutPrefix(name, "katlos-target-facts-")
	version, suffixed := strings.CutSuffix(version, ".json")
	return version, prefixed && suffixed
}

// NewReleaseTargetFacts describes the flavours of one release.
func NewReleaseTargetFacts(version string, flavours map[string]RuntimeTargetFacts) (ReleaseTargetFacts, error) {
	entries := make(map[string]FlavourTargetFacts, len(flavours))
	for name, facts := range flavours {
		digest, err := facts.FactsDigest()
		if err != nil {
			return ReleaseTargetFacts{}, err
		}
		entries[name] = FlavourTargetFacts{RuntimeTargetFacts: facts, FactsDigest: digest}
	}
	return releaseTargetFacts(version, entries), nil
}

func releaseTargetFacts(version string, flavours map[string]FlavourTargetFacts) ReleaseTargetFacts {
	return ReleaseTargetFacts{APIVersion: APIVersion, Kind: releaseTargetFactsKind, Version: version, Flavours: flavours}
}

// Only returns the document of one of the flavours, as that flavour's own
// build published it.
func (f ReleaseTargetFacts) Only(name string) (ReleaseTargetFacts, bool) {
	entry, ok := f.Flavours[name]
	if !ok {
		return ReleaseTargetFacts{}, false
	}
	return releaseTargetFacts(f.Version, map[string]FlavourTargetFacts{name: entry}), true
}

// Encode returns the asset's bytes. Equal documents encode to equal bytes,
// which lets release equivalence recompute the asset of a single flavour.
func (f ReleaseTargetFacts) Encode() ([]byte, error) {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode release target facts: %w", err)
	}
	return append(data, '\n'), nil
}

// DecodeReleaseTargetFacts reads the asset of the release of version.
func DecodeReleaseTargetFacts(data []byte, version string) (ReleaseTargetFacts, error) {
	var document struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Version    string `json:"version"`
		Flavours   map[string]struct {
			RuntimeSHA256 string          `json:"runtimeSHA256"`
			Facts         json.RawMessage `json:"facts"`
			FactsDigest   string          `json:"factsDigest"`
		} `json:"flavours"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil {
		return ReleaseTargetFacts{}, fmt.Errorf("decode release target facts: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return ReleaseTargetFacts{}, fmt.Errorf("decode release target facts: multiple JSON values")
	}
	if document.APIVersion != APIVersion || document.Kind != releaseTargetFactsKind {
		return ReleaseTargetFacts{}, fmt.Errorf("release target facts: apiVersion must be %s and kind %s", APIVersion, releaseTargetFactsKind)
	}
	if document.Version != version {
		return ReleaseTargetFacts{}, fmt.Errorf("release target facts: version %q does not match %q", document.Version, version)
	}
	if len(document.Flavours) == 0 {
		return ReleaseTargetFacts{}, fmt.Errorf("release target facts: no flavours")
	}
	flavours := make(map[string]FlavourTargetFacts, len(document.Flavours))
	for name, entry := range document.Flavours {
		if canonical, err := flavour.Normalize(name); err != nil || canonical != name {
			return ReleaseTargetFacts{}, fmt.Errorf("release target facts: unknown flavour %q", name)
		}
		facts, err := targetfacts.Decode(entry.Facts)
		if err != nil {
			return ReleaseTargetFacts{}, fmt.Errorf("release target facts of %s: %w", name, err)
		}
		digest, err := factsDigest(entry.Facts)
		if err != nil {
			return ReleaseTargetFacts{}, err
		}
		if entry.FactsDigest != digest {
			return ReleaseTargetFacts{}, fmt.Errorf("release target facts of %s: factsDigest does not match the facts", name)
		}
		flavours[name] = FlavourTargetFacts{
			RuntimeTargetFacts: RuntimeTargetFacts{RuntimeSHA256: entry.RuntimeSHA256, Facts: facts},
			FactsDigest:        digest,
		}
	}
	return releaseTargetFacts(version, flavours), nil
}

// ValidateTargetFacts refuses facts that describe another runtime than the one
// in the image this metadata describes.
func (m ArtifactMetadata) ValidateTargetFacts(facts RuntimeTargetFacts) error {
	release := m.ExtensionRelease
	if release == nil {
		return fmt.Errorf("target facts: image metadata names no runtime")
	}
	if err := facts.Validate(release.Target.Kernel.RuntimeSHA256, m.Architecture, m.Flavour); err != nil {
		return err
	}
	return validateKernelRelease(facts, release.Target.Kernel.Release)
}
