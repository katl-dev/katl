package systemextensionbundle

import (
	"context"
	"fmt"
	"slices"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
)

// VerifyEmbeddedSelection checks the manifest and payload references carried by
// a compiled config bundle, which does not retain the registry's OCI manifest.
func VerifyEmbeddedSelection(data []byte, desired manifest.SystemExtension, target extensionrelease.Target) error {
	bundle, err := decodeManifest(data, ResolveRequest{
		Architecture:     target.Architecture,
		RuntimeInterface: target.RuntimeInterface,
		RuntimeSHA256:    target.Kernel.RuntimeSHA256,
	})
	if err != nil {
		return err
	}
	if len(bundle.Payloads) != len(desired.Payloads) {
		return fmt.Errorf("embedded manifest payloads do not match the selected extension")
	}
	for _, descriptor := range bundle.Payloads {
		if !slices.Contains(desired.Payloads, payloadReference(descriptor)) {
			return fmt.Errorf("embedded manifest payload %q does not match the selected extension", descriptor.FileName)
		}
	}
	return evaluateRelease(bundle, target)
}

// ValidateAdmissions binds each supplied record to one resolved selection and
// its effective policy, and refuses a record that policy refuses. It does not
// require a record, which a caller may hold elsewhere; RequireAdmissions does.
func ValidateAdmissions(node manifest.NodeConfig, records []extensionprovenance.Record) error {
	if len(records) == 0 {
		return nil
	}
	if err := extensionprovenance.NewRecords(records).ValidateForAdmission(extensionrelease.ValidateRepository); err != nil {
		return fmt.Errorf("systemExtensionAdmissions: %w", err)
	}
	policyDigest, err := node.SystemExtensionPolicy.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		return fmt.Errorf("systemExtensionPolicy: %w", err)
	}
	selected, releaseOwned := admissible(node)
	for _, record := range records {
		if releaseOwned[record.Repository] {
			return fmt.Errorf("systemExtensionAdmissions: %q is a release-owned selection, which the release manifest binds and which takes no admission record", record.Repository)
		}
		selection, ok := selected[record.Repository]
		if !ok || selection.OCIManifestDigest != record.OCIManifestDigest || record.PolicyDigest != policyDigest {
			// Only an unpinned reference can resolve away from the admitted
			// manifest, so its refusal has a remedy that needs no edit.
			if ok && record.PolicyDigest == policyDigest {
				if named, err := payloadbundle.ParseReference(selection.Bundle); err == nil && payloadbundle.ManifestDigest(named) == "" {
					return fmt.Errorf("systemExtensionAdmissions: %q resolved to a different manifest from the admitted one, as happens when a tag moves; rerun `katlctl cluster apply` to admit the manifest it names now", selection.Bundle)
				}
			}
			return fmt.Errorf("systemExtensionAdmissions: record for %q with manifest digest %s and policy digest %s matches no selected extension under the effective policy", record.Repository, record.OCIManifestDigest, record.PolicyDigest)
		}
		if err := node.SystemExtensionPolicy.Refusal(record); err != nil {
			return fmt.Errorf("systemExtensionAdmissions: %w", err)
		}
	}
	return nil
}

// RequireAdmissions refuses, under a required provenance policy, a present
// selection of node that records, the admissions it will run with, do not hold
// an accepted record for. A release-owned selection takes no record and is
// exempt only when it is the artifact that release, the manifest of the runtime
// that boots it, binds.
func RequireAdmissions(node manifest.NodeConfig, records []extensionprovenance.Record, release *extensionrelease.Manifest) error {
	if node.SystemExtensionPolicy.Provenance != extensionprovenance.Required {
		return nil
	}
	policyDigest, err := node.SystemExtensionPolicy.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		return fmt.Errorf("systemExtensionPolicy: %w", err)
	}
	for _, selection := range node.SystemExtensions {
		if selection.State == manifest.SystemExtensionAbsent {
			continue
		}
		if selection.Release != "" {
			if err := MatchReleaseSelection(release, selection); err != nil {
				return err
			}
			continue
		}
		index := slices.IndexFunc(records, func(record extensionprovenance.Record) bool {
			return record.Repository == selection.Repository() && record.OCIManifestDigest == selection.OCIManifestDigest && record.PolicyDigest == policyDigest
		})
		if index < 0 {
			return fmt.Errorf("system extension %s@%s has no provenance record for the current policy, and systemExtensionPolicy requires verified provenance", selection.Repository(), selection.OCIManifestDigest)
		}
		if err := node.SystemExtensionPolicy.Refusal(records[index]); err != nil {
			return err
		}
	}
	return nil
}

// MatchReleaseSelection refuses a release-owned selection that is not the
// artifact release binds for the selection's target.
func MatchReleaseSelection(release *extensionrelease.Manifest, selection manifest.SystemExtension) error {
	if release == nil || selection.ReleaseTarget == nil {
		return fmt.Errorf("system extension %q requires the target runtime's release manifest", selection.Repository())
	}
	ref, err := release.Resolve(*selection.ReleaseTarget, selection.Release)
	if err != nil {
		return err
	}
	parsed, err := payloadbundle.ParseReference(ref)
	if err != nil {
		return err
	}
	if selection.ResolvedBundle != parsed.Name()+"@"+payloadbundle.ManifestDigest(parsed) {
		return fmt.Errorf("system extension %q resolved artifact is not the target release's selection", selection.Repository())
	}
	return nil
}

// admissible returns each selection that takes an admission record, by
// repository, and the release-owned repositories, which
// take none.
func admissible(node manifest.NodeConfig) (map[string]manifest.SystemExtension, map[string]bool) {
	selected := make(map[string]manifest.SystemExtension, len(node.SystemExtensions))
	releaseOwned := make(map[string]bool)
	for _, selection := range node.SystemExtensions {
		if selection.State == manifest.SystemExtensionAbsent {
			continue
		}
		if selection.Release != "" {
			releaseOwned[selection.Repository()] = true
			continue
		}
		selected[selection.Repository()] = selection
	}
	return selected, releaseOwned
}

// CandidateAdmissions returns the admissions of a candidate generation: the
// supplied ones, and every record of the source generation that still binds a
// selection of node under its effective policy and that supplied does not
// replace. supplied must have passed ValidateAdmissions.
func CandidateAdmissions(node manifest.NodeConfig, source SourceGeneration, supplied []extensionprovenance.Record) ([]extensionprovenance.Record, error) {
	admissions := slices.Clone(supplied)
	if source.Records == nil {
		return admissions, nil
	}
	policyDigest, err := node.SystemExtensionPolicy.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		return nil, fmt.Errorf("systemExtensionPolicy: %w", err)
	}
	selected, _ := admissible(node)
	for _, record := range source.Records.Admissions {
		replaced := slices.ContainsFunc(supplied, func(other extensionprovenance.Record) bool { return other.Repository == record.Repository })
		if replaced || selected[record.Repository].OCIManifestDigest != record.OCIManifestDigest || record.PolicyDigest != policyDigest || node.SystemExtensionPolicy.Refusal(record) != nil {
			continue
		}
		admissions = append(admissions, record)
	}
	return admissions, nil
}

// ResolveSelection acquires an artifact using the same selection and target
// rules used to reuse retained generation assets.
func ResolveSelection(ctx context.Context, target extensionrelease.Target, release *extensionrelease.Manifest, source manifest.SystemExtension, fetch func(context.Context, ResolveRequest) (Resolved, error)) (manifest.SystemExtension, Resolved, error) {
	ref, err := selectionReference(target, release, source)
	if err != nil {
		return manifest.SystemExtension{}, Resolved{}, err
	}
	if source.State == manifest.SystemExtensionAbsent {
		return source, Resolved{}, nil
	}
	if fetch == nil {
		fetch = Resolve
	}
	resolved, err := fetch(ctx, ResolveRequest{
		Reference:        ref,
		Architecture:     target.Architecture,
		RuntimeInterface: target.RuntimeInterface,
		RuntimeSHA256:    target.Kernel.RuntimeSHA256,
	})
	if err != nil {
		return manifest.SystemExtension{}, Resolved{}, err
	}
	desired, err := resolvedSelection(target, ref, resolved.Desired(source))
	if err != nil {
		return desired, resolved, err
	}
	if err := evaluateRelease(resolved.Bundle, target); err != nil {
		return manifest.SystemExtension{}, Resolved{}, err
	}
	return desired, resolved, nil
}

// ReuseSelection selects metadata from an already verified generation only when
// its artifact matches the target's exact pin. It does not reconstruct OCI
// objects; the caller must verify the retained native payloads before use.
func ReuseSelection(target extensionrelease.Target, release *extensionrelease.Manifest, source manifest.SystemExtension, retained []manifest.SystemExtension) (manifest.SystemExtension, bool, error) {
	ref, err := selectionReference(target, release, source)
	if err != nil {
		return manifest.SystemExtension{}, false, err
	}
	if source.State == manifest.SystemExtensionAbsent {
		return source, true, nil
	}
	parsed, err := payloadbundle.ParseReference(ref)
	if err != nil {
		return manifest.SystemExtension{}, false, err
	}
	pin := payloadbundle.ManifestDigest(parsed)
	if pin == "" {
		return manifest.SystemExtension{}, false, nil
	}
	for _, previous := range retained {
		if previous.Repository() != source.Repository() || previous.OCIManifestDigest != pin || previous.State == manifest.SystemExtensionAbsent {
			continue
		}
		previous.Release = source.Release
		previous.Bundle = source.Bundle
		previous.Configuration = source.Configuration
		previous.Units = source.Units
		previous.State = manifest.SystemExtensionPresent
		desired, err := resolvedSelection(target, ref, previous)
		return desired, err == nil, err
	}
	return manifest.SystemExtension{}, false, nil
}

func selectionReference(target extensionrelease.Target, release *extensionrelease.Manifest, source manifest.SystemExtension) (string, error) {
	if err := manifest.ValidateSystemExtensions([]manifest.SystemExtension{source}, true); err != nil {
		return "", err
	}
	if source.State == manifest.SystemExtensionAbsent {
		return "", nil
	}
	if source.Release == "" {
		return source.Bundle, nil
	}
	if release == nil {
		return "", fmt.Errorf("target KatlOS release has no extension manifest; upgrade to a release providing %q", source.Release)
	}
	return release.Resolve(target, source.Release)
}

func resolvedSelection(target extensionrelease.Target, ref string, desired manifest.SystemExtension) (manifest.SystemExtension, error) {
	if err := CheckBinding(generation.RootSelection{
		Architecture:          target.Architecture,
		RuntimeInterface:      target.RuntimeInterface,
		RuntimeArtifactSHA256: target.Kernel.RuntimeSHA256,
	}, desired); err != nil {
		return manifest.SystemExtension{}, err
	}
	if desired.Kernel != nil && target.Kernel.Release != desired.Kernel.Target.Release {
		return manifest.SystemExtension{}, fmt.Errorf("extension %q kernel release does not match target", desired.Repository())
	}
	parsed, err := payloadbundle.ParseReference(ref)
	if err != nil {
		return manifest.SystemExtension{}, err
	}
	if pin := payloadbundle.ManifestDigest(parsed); pin != "" && pin != desired.OCIManifestDigest {
		return manifest.SystemExtension{}, fmt.Errorf("extension %q resolved OCI digest differs from its pin", desired.Repository())
	}
	desired.ResolvedBundle = parsed.Name() + "@" + desired.OCIManifestDigest
	desired.ReleaseTarget = nil
	if desired.Release != "" {
		desired.ReleaseTarget = &target
	}
	if err := manifest.ValidateSystemExtensions([]manifest.SystemExtension{desired}, false); err != nil {
		return manifest.SystemExtension{}, err
	}
	return desired, nil
}
