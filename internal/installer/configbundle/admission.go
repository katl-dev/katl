package configbundle

import (
	"context"
	"fmt"
	"slices"

	"github.com/distribution/reference"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/retry"
)

// ExtensionAdmitter resolves bundle tags and judges their provenance. The
// caller supplies it because node programs link this package and carry no
// Sigstore dependency.
type ExtensionAdmitter interface {
	ResolveTag(ctx context.Context, reference string) (string, error)
	Admit(ctx context.Context, repository reference.Named, manifestDigest string, policy extensionprovenance.Policy) (extensionprovenance.Record, []extensionprovenance.Source, error)
}

// ExtensionReportEntry is the admission outcome of one selection on one node.
type ExtensionReportEntry struct {
	Node       string
	Repository string
	// Record is nil for a release-owned selection, which the release manifest
	// binds and which takes no admission.
	Record *extensionprovenance.Record
	// Hints are policy sources that would bind an attestation to the repository.
	Hints []extensionprovenance.Source
}

type admissionNode struct {
	name       string
	policy     extensionprovenance.Policy
	selections []systemextensionbundle.Selection
}

type admissions struct {
	selections map[string][]systemextensionbundle.Selection
	records    map[string][]extensionprovenance.Record
	report     []ExtensionReportEntry
}

type admissionKey struct {
	repository     string
	manifestDigest string
	policyDigest   string
}

type admitted struct {
	record extensionprovenance.Record
	hints  []extensionprovenance.Source
}

// admitExtensions pins every present bundle selection to the manifest digest it
// judged, so that the node installs what the verdict describes. Each tag is
// resolved once, and each repository, manifest and policy is judged once. If
// the policy refuses any selection it returns that refusal and nothing else.
func admitExtensions(ctx context.Context, admitter ExtensionAdmitter, nodes []admissionNode) (admissions, error) {
	result := admissions{
		selections: make(map[string][]systemextensionbundle.Selection, len(nodes)),
		records:    make(map[string][]extensionprovenance.Record, len(nodes)),
	}
	digests := make(map[string]string)
	cache := make(map[admissionKey]admitted)
	for _, node := range nodes {
		policyDigest, err := node.policy.Digest(extensionrelease.ValidateRepository)
		if err != nil {
			return admissions{}, fmt.Errorf("node %s: systemExtensionPolicy: %w", node.name, err)
		}
		selections := slices.Clone(node.selections)
		for i, selection := range selections {
			if selection.State == manifest.SystemExtensionAbsent {
				continue
			}
			if selection.Release != "" {
				result.report = append(result.report, ExtensionReportEntry{Node: node.name, Repository: selection.Release})
				continue
			}
			named, err := payloadbundle.ParseReference(selection.Bundle)
			if err != nil {
				return admissions{}, fmt.Errorf("node %s: system extension %q: %w", node.name, selection.Bundle, err)
			}

			// A pinned reference is kept as written.
			manifestDigest := payloadbundle.ManifestDigest(named)
			if manifestDigest == "" {
				tagged := named.String()
				if manifestDigest = digests[tagged]; manifestDigest == "" {
					manifestDigest, err = admitter.ResolveTag(ctx, tagged)
					if err != nil {
						return admissions{}, fmt.Errorf("node %s: system extension %q: %w", node.name, named.Name(), err)
					}
					digests[tagged] = manifestDigest
				}
				selections[i].Bundle = tagged + "@" + manifestDigest
			}

			key := admissionKey{repository: named.Name(), manifestDigest: manifestDigest, policyDigest: policyDigest}
			outcome, ok := cache[key]
			if !ok {
				outcome.record, outcome.hints, err = admitter.Admit(ctx, named, manifestDigest, node.policy)
				// An admission cut short by the caller is not a verdict.
				if contextErr := retry.ContextError(ctx); contextErr != nil {
					err = contextErr
				}
				if err != nil {
					return admissions{}, fmt.Errorf("node %s: admission of %s@%s: %w", node.name, named.Name(), manifestDigest, err)
				}
				cache[key] = outcome
			}
			if err := node.policy.Refusal(outcome.record); err != nil {
				return admissions{}, fmt.Errorf("node %s: %w; no node was changed. Select a bundle whose attestation verifies, or remove it from spec.nodes[].systemExtensions.", node.name, err)
			}

			record := outcome.record
			result.records[node.name] = append(result.records[node.name], record)
			result.report = append(result.report, ExtensionReportEntry{Node: node.name, Repository: named.Name(), Record: &record, Hints: outcome.hints})
		}
		result.selections[node.name] = selections
	}
	return result, nil
}
