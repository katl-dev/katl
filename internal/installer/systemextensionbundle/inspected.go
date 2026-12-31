package systemextensionbundle

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// Runtime is the runtime that a candidate generation boots.
type Runtime struct {
	Version string
	// TargetFacts reads the measured facts of that runtime. It is called only
	// for a selection that has to be inspected.
	TargetFacts func() (targetfacts.Facts, error)
}

// CarriedManifest returns the bundle manifest that has to travel with a
// selection's payloads for a node to record it, or "" when the payloads alone
// are enough.
func CarriedManifest(data []byte) string {
	bundle, err := decodeManifest(data, ResolveRequest{})
	if err != nil || bundle.ArtifactKind != ABIArtifactKind {
		return ""
	}
	return string(data)
}

// inspectedRecord builds the record of a v3 selection from its verified bundle
// manifest and payloads, keyed by file name, and refuses one that the runtime
// does not admit.
func inspectedRecord(selection manifest.SystemExtension, bundle Bundle, payloads map[string][]byte, runtime Runtime) (generation.ExtensionEntry, error) {
	repository := selection.Repository()
	refuse := func(err error) (generation.ExtensionEntry, error) {
		return generation.ExtensionEntry{}, fmt.Errorf("system extension %q: %w", repository, err)
	}
	if len(bundle.Payloads) != len(selection.Payloads) {
		return refuse(errors.New("bundle manifest payloads do not match the selection"))
	}
	images := make(map[string]io.ReaderAt, len(bundle.Payloads))
	for _, descriptor := range bundle.Payloads {
		data, supplied := payloads[descriptor.FileName]
		if !supplied || !slices.Contains(selection.Payloads, payloadReference(descriptor)) {
			return refuse(fmt.Errorf("no verified bytes were supplied for payload %q", descriptor.FileName))
		}
		images[descriptor.FileName] = bytes.NewReader(data)
	}

	measured, err := runtime.TargetFacts()
	if err != nil {
		return refuse(fmt.Errorf("read the runtime's target facts: %w", err))
	}
	record, err := Inspect(bundle, images, measured, nil)
	if err != nil {
		return refuse(err)
	}
	facts := abiFacts(runtime.Version)
	facts.Interfaces = RequirementFacts(measured).Interfaces
	if err := Evaluate(record.Requires, facts); err != nil {
		return refuse(err)
	}

	binding := SelectionBinding(selection)
	return generation.ExtensionEntry{
		Repository:           repository,
		OCIManifestDigest:    binding.OCIManifestDigest,
		BundleManifestDigest: binding.BundleManifestDigest,
		Payloads:             binding.Payloads,
		Record:               record,
	}, nil
}

// abiBundle decodes data when it is the manifest of a v3 bundle that a runtime
// of this version can admit. A runtime that advertises no ABI never reads it.
func abiBundle(data []byte, version string) (Bundle, bool) {
	if len(data) == 0 || len(abiFacts(version).ABIVersions) == 0 {
		return Bundle{}, false
	}
	bundle, err := decodeManifest(data, ResolveRequest{})
	return bundle, err == nil && bundle.ArtifactKind == ABIArtifactKind
}
