package verify

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
)

// Admit classifies the supplied attestations and binds the verdict to a selection.
func Admit(trust TrustRoot, request Request, attestations []Attestation, listed bool, writer extensionprovenance.Writer) (extensionprovenance.Record, []extensionprovenance.Source, error) {
	return admit(trust, request, slices.Clone(attestations), listed, writer)
}

// admit takes ownership of attestations and clears the bytes of those that
// classify as out of scope, which the record does not retain.
func admit(trust TrustRoot, request Request, attestations []Attestation, listed bool, writer extensionprovenance.Writer) (extensionprovenance.Record, []extensionprovenance.Source, error) {
	policyDigest, err := request.Policy.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		return extensionprovenance.Record{}, nil, err
	}
	if request.ReleasedTags != nil {
		request.ReleasedTags = sync.OnceValues(request.ReleasedTags)
	}

	record := extensionprovenance.Record{
		Repository:         request.Repository,
		OCIManifestDigest:  request.ManifestDigest,
		PolicyDigest:       policyDigest,
		Writer:             writer,
		AttestationsListed: listed,
		Identities:         []extensionprovenance.Identity{},
		Evidence:           []extensionprovenance.Evidence{},
	}
	classes := make([]extensionprovenance.Class, 0, len(attestations))
	var hints []extensionprovenance.Source
	var reasons []string
	if !listed {
		reasons = append(reasons, "attestation listing is incomplete")
	} else if len(attestations) == 0 {
		reasons = append(reasons, "no attestations were listed")
	}
	for i, attestation := range attestations {
		result := Classify(trust, request, attestation)
		classes = append(classes, result.Class)
		if evidence := result.retainedEvidence(attestation); evidence != nil {
			record.Evidence = append(record.Evidence, *evidence)
		} else {
			attestations[i].Data = nil
		}
		if result.Identity != nil {
			record.Identities = append(record.Identities, *result.Identity)
		}
		if result.Hint != nil {
			hints = append(hints, *result.Hint)
		}
		reasons = append(reasons, fmt.Sprintf("%s: %s", attestation.Digest, result.Reason))
	}
	// An earlier trust root can still verify, so report this under any verdict.
	if trust.cacheErr != nil {
		reasons = append(reasons, trust.cacheErr.Error())
	}
	record.Verdict = extensionprovenance.Decide(classes, listed)
	record.Reason = strings.Join(reasons, "\n")
	if err := record.Validate(extensionrelease.ValidateRepository); err != nil {
		return extensionprovenance.Record{}, nil, fmt.Errorf("invalid extension admission record: %w", err)
	}
	return record, hints, nil
}
