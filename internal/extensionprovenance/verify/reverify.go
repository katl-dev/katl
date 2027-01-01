package verify

import (
	"context"
	"fmt"
	"reflect"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
)

// Lookups supplies the inputs to classification that are not part of a record.
type Lookups struct {
	TrustRoot    func() TrustRoot
	ReleasedTags func() (map[string]string, error)
}

// WorkstationLookups reads the public-good Sigstore trust root and the
// released workflow tags through this workstation's cache and network.
func WorkstationLookups(ctx context.Context) Lookups {
	return workstationServices().lookups(ctx)
}

// Reverification reports whether a stored admission record still holds.
type Reverification struct {
	Verified bool
	Reason   string
	// PolicyMismatch marks a record admitted under a different policy than the
	// one supplied, which says nothing about its evidence.
	PolicyMismatch bool
}

// Reverify classifies the evidence retained in a workstation-written record
// again, with this workstation's trust root, and accepts the record only when
// the result is the record: its policy binding, verdict, identities and
// evidence classes. The policy is the one the record should have been admitted
// under.
func Reverify(stored extensionprovenance.Record, policy extensionprovenance.Policy, lookups Lookups) Reverification {
	if err := stored.Validate(extensionrelease.ValidateRepository); err != nil {
		return Reverification{Reason: fmt.Sprintf("the record is invalid: %v", err)}
	}
	if stored.Writer.Role != extensionprovenance.Workstation {
		return Reverification{Reason: "the record was not written by a workstation and carries no evidence"}
	}
	policyDigest, err := policy.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		return Reverification{Reason: fmt.Sprintf("the policy is invalid: %v", err)}
	}
	if policyDigest != stored.PolicyDigest {
		return Reverification{Reason: fmt.Sprintf("the record was admitted under policy %s, not the policy used here, %s", stored.PolicyDigest, policyDigest), PolicyMismatch: true}
	}

	fresh, err := admitRetained(stored, policy, lookups, stored.Writer)
	if err != nil {
		return Reverification{Reason: fmt.Sprintf("the retained evidence cannot be classified: %v", err)}
	}

	if fresh.Verdict != stored.Verdict {
		return Reverification{Reason: fmt.Sprintf("the retained evidence now gives verdict %s, but the record says %s: %s",
			fresh.Verdict, stored.Verdict, fresh.ReasonLine())}
	}
	fresh.Reason = stored.Reason
	if !reflect.DeepEqual(fresh, stored) {
		return Reverification{Reason: "the retained evidence gives different identities or evidence classes than the record states"}
	}
	return Reverification{Verified: true}
}

// Readmit admits the evidence retained in a record under another policy, with no
// registry access. It reports false unless that evidence is verified under the
// policy: a record does not retain the attestations that were out of scope
// under the policy it was admitted under, so any other verdict needs them to be
// collected again. The caller has established with Reverify that stored is a
// valid workstation record.
func Readmit(stored extensionprovenance.Record, policy extensionprovenance.Policy, lookups Lookups, writer extensionprovenance.Writer) (extensionprovenance.Record, bool) {
	if len(stored.Evidence) == 0 {
		return extensionprovenance.Record{}, false
	}
	fresh, err := admitRetained(stored, policy, lookups, writer)
	if err != nil || fresh.Verdict != extensionprovenance.Verified {
		return extensionprovenance.Record{}, false
	}
	return fresh, true
}

func admitRetained(stored extensionprovenance.Record, policy extensionprovenance.Policy, lookups Lookups, writer extensionprovenance.Writer) (extensionprovenance.Record, error) {
	attestations := make([]Attestation, 0, len(stored.Evidence))
	for _, evidence := range stored.Evidence {
		attestations = append(attestations, Attestation{Digest: evidence.Digest, MediaType: evidence.MediaType, Data: evidence.Data})
	}
	var trust TrustRoot
	if len(attestations) > 0 {
		trust = lookups.TrustRoot()
	}
	request := Request{
		Repository: stored.Repository, ManifestDigest: stored.OCIManifestDigest,
		Policy: policy, ReleasedTags: lookups.ReleasedTags,
	}
	fresh, _, err := Admit(trust, request, attestations, stored.AttestationsListed, writer)
	return fresh, err
}
