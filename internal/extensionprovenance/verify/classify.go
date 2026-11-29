// Package verify collects and classifies extension provenance on the workstation.
package verify

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	sigstore "github.com/sigstore/sigstore-go/pkg/verify"
)

type TrustRoot struct {
	Material root.TrustedMaterial
	Current  bool

	// cacheErr reports that the refresh could not create or write the cache.
	cacheErr error
}

type Request struct {
	Repository     string
	ManifestDigest string
	Policy         extensionprovenance.Policy
	ReleasedTags   func() (map[string]string, error)
}

type Attestation struct {
	Digest    string
	MediaType string
	Data      []byte // nil means no bundle was obtained
	Unfetched string // which fetch failed and how, when Data is nil because of one
	Rejected  string // why the referrer cannot hold a Katl bundle attestation; Data is nil
}

type Result struct {
	Class    extensionprovenance.Class
	Identity *extensionprovenance.Identity
	Hint     *extensionprovenance.Source
	Reason   string
}

func Classify(trust TrustRoot, request Request, attestation Attestation) Result {
	// What a digest names cannot change, so only a failed fetch is worth retrying.
	if attestation.Rejected != "" {
		return Result{Class: extensionprovenance.OutOfScope, Reason: attestation.Rejected + "; a retry will not change this"}
	}
	if attestation.Data == nil {
		reason := cmp.Or(attestation.Unfetched, "attestation blob could not be fetched")
		return Result{Class: extensionprovenance.Indeterminate, Reason: reason + "; a retry may help"}
	}

	var signed bundle.Bundle
	if err := signed.UnmarshalJSON(attestation.Data); err != nil {
		return Result{Class: extensionprovenance.OutOfScope, Reason: "attestation is not a parseable Sigstore bundle"}
	}
	content, err := signed.SignatureContent()
	if err != nil || content.EnvelopeContent() == nil {
		return Result{Class: extensionprovenance.OutOfScope, Reason: "bundle has no DSSE envelope"}
	}
	payload := signed.GetDsseEnvelope().GetPayload()
	var header struct {
		Type          string `json:"_type"`
		PredicateType string `json:"predicateType"`
	}
	if signed.GetDsseEnvelope().GetPayloadType() != bundle.IntotoMediaType ||
		json.Unmarshal(payload, &header) != nil || header.Type != extensionprovenance.StatementType ||
		header.PredicateType != extensionprovenance.PredicateType {
		return Result{Class: extensionprovenance.OutOfScope, Reason: "attestation does not carry Katl's in-toto predicate"}
	}

	verificationContent, err := signed.VerificationContent()
	if err != nil {
		return Result{Class: extensionprovenance.Failed, Reason: fmt.Sprintf("read signing certificate: %v", err)}
	}
	leaf := verificationContent.Certificate()
	if leaf == nil {
		return Result{Class: extensionprovenance.Failed, Reason: "attestation has no signing certificate"}
	}
	if err := sigstore.VerifySignature(content, verificationContent, trust.Material); err != nil {
		return Result{Class: extensionprovenance.Failed, Reason: fmt.Sprintf("DSSE signature verification failed: %v", err)}
	}
	if trust.Material == nil {
		return Result{Class: extensionprovenance.Indeterminate, Reason: "Sigstore trust root is unavailable"}
	}

	// Probe anchoring at issuance. Full verification below checks the chain at
	// the verified signing time as well as the Rekor proof and SCT.
	if _, err := sigstore.VerifyLeafCertificate(leaf.NotBefore, leaf, trust.Material); err != nil {
		return trust.failure(extensionprovenance.OutOfScope, "signing certificate does not anchor to the Sigstore trust root")
	}
	verifier, err := sigstore.NewVerifier(trust.Material,
		sigstore.WithTransparencyLog(1), sigstore.WithObserverTimestamps(1),
		sigstore.WithSignedCertificateTimestamps(1), sigstore.WithoutStatementPredicate())
	if err != nil {
		return trust.failure(extensionprovenance.Failed, fmt.Sprintf("configure Sigstore verifier: %v", err))
	}
	// Katl checks the signer and OCI manifest digest below in that order.
	policy := sigstore.NewPolicy(sigstore.WithoutArtifactUnsafe(), sigstore.WithoutIdentitiesUnsafe())
	verified, err := verifier.Verify(&signed, policy)
	if err != nil {
		return trust.failure(extensionprovenance.Failed, fmt.Sprintf("Sigstore verification failed: %v", err))
	}

	cert := verified.Signature.Certificate
	sha := extensionprovenance.SignerSHA(cert.SubjectAlternativeName)
	var releasedTags map[string]string
	if sha != "" {
		if request.ReleasedTags == nil {
			return Result{Class: extensionprovenance.Indeterminate, Reason: "released workflow tags are unavailable"}
		}
		releasedTags, err = request.ReleasedTags()
		if err != nil {
			return Result{Class: extensionprovenance.Indeterminate, Reason: fmt.Sprintf("look up released workflow tags: %v", err)}
		}
		if releasedTags == nil {
			return Result{Class: extensionprovenance.Indeterminate, Reason: "released workflow tags are unavailable"}
		}
	}
	tag, ok := extensionprovenance.MatchSigner(cert.Issuer, cert.SubjectAlternativeName, cert.BuildSignerURI, cert.RunnerEnvironment, releasedTags)
	if !ok {
		return Result{Class: extensionprovenance.OutOfScope, Reason: "signer is not the Katl extension workflow at a released ref"}
	}
	if !trust.Current {
		return Result{Class: extensionprovenance.Indeterminate, Reason: trust.outdated()}
	}

	subjects := verified.Statement.GetSubject()
	if len(subjects) != 1 || "sha256:"+subjects[0].GetDigest()["sha256"] != request.ManifestDigest {
		return Result{Class: extensionprovenance.Failed, Reason: "attestation subject does not match the OCI manifest digest"}
	}
	statement, err := extensionprovenance.DecodeStatement(payload, extensionrelease.ValidateRepository)
	if err != nil {
		return Result{Class: extensionprovenance.Failed, Reason: fmt.Sprintf("invalid Katl statement: %v", err)}
	}
	predicate := statement.Predicate
	if predicate.Source.Repository != cert.SourceRepositoryURI || predicate.Source.Commit != cert.SourceRepositoryDigest ||
		predicate.Source.Ref != cert.SourceRepositoryRef || predicate.Workflow.Ref != cert.BuildSignerURI ||
		predicate.Workflow.Ref != cert.SubjectAlternativeName || predicate.Workflow.Revision != cert.BuildSignerDigest ||
		(sha != "" && !strings.EqualFold(sha, cert.BuildSignerDigest)) {
		return Result{Class: extensionprovenance.Failed, Reason: "Katl predicate disagrees with the signing certificate identity"}
	}

	binding := request.Policy.BindSource(request.Repository, cert.SourceRepositoryURI)
	result := Result{Class: binding.Class, Hint: binding.Hint}
	switch {
	case binding.Hint != nil:
		result.Reason = fmt.Sprintf("add a systemExtensionPolicy.sources entry with repository %q and github %q", binding.Hint.Repository, binding.Hint.GitHub)
	case binding.Class == extensionprovenance.Valid:
		result.Identity = &extensionprovenance.Identity{
			EvidenceDigest:      attestation.Digest,
			CertificateIdentity: cert.SubjectAlternativeName,
			Issuer:              cert.Issuer,
			SourceRepository:    cert.SourceRepositoryURI,
			SourceCommit:        cert.SourceRepositoryDigest,
			SourceRef:           cert.SourceRepositoryRef,
			WorkflowRef:         cert.BuildSignerURI,
			WorkflowRevision:    cert.BuildSignerDigest,
			WorkflowTag:         tag,
		}
		result.Reason = fmt.Sprintf("verified Katl workflow %q for source %q", tag, cert.SourceRepositoryURI)
	default:
		result.Reason = fmt.Sprintf("source %q is not allowed for %q", cert.SourceRepositoryURI, request.Repository)
	}
	return result
}

func (trust TrustRoot) failure(currentClass extensionprovenance.Class, reason string) Result {
	if trust.Current {
		return Result{Class: currentClass, Reason: reason}
	}
	return Result{Class: extensionprovenance.Indeterminate, Reason: trust.outdated() + ": " + reason}
}

// outdated says why a trust root is not current.
func (trust TrustRoot) outdated() string {
	if trust.cacheErr != nil {
		return "Sigstore trust root could not be refreshed"
	}
	return "Sigstore trust root is stale"
}

func (result Result) retainedEvidence(attestation Attestation) *extensionprovenance.Evidence {
	if result.Class == extensionprovenance.OutOfScope {
		return nil
	}
	return &extensionprovenance.Evidence{
		Digest: attestation.Digest, MediaType: attestation.MediaType, Class: result.Class, Data: attestation.Data,
	}
}
