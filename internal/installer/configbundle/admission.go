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
	digest "github.com/opencontainers/go-digest"
)

// ExtensionAdmitter resolves bundle tags and judges their provenance. The
// caller supplies it because node programs link this package and carry no
// Sigstore dependency.
type ExtensionAdmitter interface {
	ResolveTag(ctx context.Context, reference string) (string, error)
	// Runs reports that node already records reference, without a digest, for
	// manifestDigest and stores admission records. Pinning it would change the
	// node's reference, which released agents apply only with a reboot.
	Runs(ctx context.Context, node, reference, manifestDigest string) (bool, error)
	// Recorded returns the record that node already holds for exactly this
	// repository, manifest and policy, if it still re-verifies, or nil.
	Recorded(ctx context.Context, node string, repository reference.Named, manifestDigest string, policy extensionprovenance.Policy) (*extensionprovenance.Record, error)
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
	// Reverified marks a record that the node already held.
	Reverified bool
}

// IncompleteAdmissionError reports a selection that has no verdict because the
// admission did not finish.
type IncompleteAdmissionError struct {
	Reference string
	Err       error
}

func (e *IncompleteAdmissionError) Error() string {
	return fmt.Sprintf("admission of %s: %v", e.Reference, e.Err)
}

func (e *IncompleteAdmissionError) Unwrap() error { return e.Err }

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

// binds refuses a record for anything but the selection it was asked for, since
// the node receives it beside that selection's pin.
func (k admissionKey) binds(record extensionprovenance.Record) error {
	if record.Repository != k.repository || record.OCIManifestDigest != k.manifestDigest || record.PolicyDigest != k.policyDigest {
		return fmt.Errorf("admission of %s@%s returned a record for another selection or policy", k.repository, k.manifestDigest)
	}
	return nil
}

// admitExtensions pins every present bundle selection to the manifest digest it
// judged, so that the node installs what the verdict describes; a node that
// already runs that digest under the written reference keeps it, and refuses a
// moved tag by its admission records. Each tag is resolved once, and each
// repository, manifest and policy is judged once. A record that the node holds is kept, so that an unchanged selection does not
// change the node, except that an unavailable one is collected again and is
// replaced only by a different verdict. If the policy refuses any selection it
// returns that refusal and nothing else.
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
					if contextErr := retry.ContextError(ctx); contextErr != nil {
						return admissions{}, fmt.Errorf("node %s: %w", node.name, &IncompleteAdmissionError{Reference: tagged, Err: contextErr})
					}
					if err != nil {
						return admissions{}, fmt.Errorf("node %s: system extension %q: %w", node.name, named.Name(), err)
					}
					if parsed := digest.Digest(manifestDigest); parsed.Validate() != nil || parsed.Algorithm() != digest.SHA256 {
						return admissions{}, fmt.Errorf("node %s: system extension %q: the tag did not resolve to a SHA-256 digest", node.name, named.Name())
					}
					digests[tagged] = manifestDigest
				}
				runs, err := admitter.Runs(ctx, node.name, selection.Bundle, manifestDigest)
				if err != nil {
					return admissions{}, fmt.Errorf("node %s: %w", node.name, err)
				}
				if !runs {
					selections[i].Bundle = tagged + "@" + manifestDigest
				}
			}

			key := admissionKey{repository: named.Name(), manifestDigest: manifestDigest, policyDigest: policyDigest}
			incomplete := func(err error) error {
				// An admission cut short by the caller is not a verdict.
				if contextErr := retry.ContextError(ctx); contextErr != nil {
					err = &IncompleteAdmissionError{Reference: key.repository + "@" + key.manifestDigest, Err: contextErr}
				} else if err != nil {
					err = fmt.Errorf("admission of %s@%s: %w", key.repository, key.manifestDigest, err)
				}
				if err != nil {
					return fmt.Errorf("node %s: %w", node.name, err)
				}
				return nil
			}

			recorded, err := admitter.Recorded(ctx, node.name, named, manifestDigest, node.policy)
			if err := incomplete(err); err != nil {
				return admissions{}, err
			}
			var outcome admitted
			if recorded != nil {
				if err := key.binds(*recorded); err != nil {
					return admissions{}, fmt.Errorf("node %s: %w", node.name, err)
				}
				outcome.record = *recorded
			}
			reverified := recorded != nil
			if recorded == nil || recorded.Verdict == extensionprovenance.Unavailable {
				fresh, ok := cache[key]
				if !ok {
					fresh.record, fresh.hints, err = admitter.Admit(ctx, named, manifestDigest, node.policy)
					if err := incomplete(err); err != nil {
						return admissions{}, err
					}
					if err := key.binds(fresh.record); err != nil {
						return admissions{}, fmt.Errorf("node %s: %w", node.name, err)
					}
					cache[key] = fresh
				}
				if recorded == nil || fresh.record.Verdict != extensionprovenance.Unavailable {
					outcome, reverified = fresh, false
				}
			}
			if err := node.policy.Refusal(outcome.record); err != nil {
				return admissions{}, fmt.Errorf("node %s: %w; no node was changed. Select a bundle whose attestation verifies, or remove it from spec.nodes[].systemExtensions.", node.name, err)
			}

			record := outcome.record
			result.records[node.name] = append(result.records[node.name], record)
			result.report = append(result.report, ExtensionReportEntry{Node: node.name, Repository: named.Name(), Record: &record, Hints: outcome.hints, Reverified: reverified})
		}
		result.selections[node.name] = selections
	}
	return result, nil
}
