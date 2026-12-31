package extensionprovenance

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

type Record struct {
	Repository         string     `json:"repository"`
	OCIManifestDigest  string     `json:"ociManifestDigest"`
	PolicyDigest       string     `json:"policyDigest"`
	Verdict            Verdict    `json:"verdict"`
	Writer             Writer     `json:"writer"`
	AttestationsListed bool       `json:"attestationsListed"`
	Identities         []Identity `json:"identities"`
	Evidence           []Evidence `json:"evidence"`
	Reason             string     `json:"reason"`
}

type WriterRole string

const (
	Workstation WriterRole = "workstation"
	Node        WriterRole = "node"
)

type Writer struct {
	Role        WriterRole `json:"role"`
	KatlVersion string     `json:"katlVersion"`
}

type Identity struct {
	EvidenceDigest      string `json:"evidenceDigest"`
	CertificateIdentity string `json:"certificateIdentity"`
	Issuer              string `json:"issuer"`
	SourceRepository    string `json:"sourceRepository"`
	SourceCommit        string `json:"sourceCommit"`
	SourceRef           string `json:"sourceRef"`
	WorkflowRef         string `json:"workflowRef"`
	WorkflowRevision    string `json:"workflowRevision"`
	WorkflowTag         string `json:"workflowTag"`
}

type Evidence struct {
	Digest    string `json:"digest"`
	MediaType string `json:"mediaType"`
	Class     Class  `json:"class"`
	Data      []byte `json:"data,omitempty"`
}

// ReasonLine folds the reason, which holds a line per attestation and can embed
// text from registry-supplied attestations, into one printable line.
func (r Record) ReasonLine() string {
	return Printable(strings.ReplaceAll(r.Reason, "\n", "; "))
}

// Printable replaces each rune that is not printable with a space, so that
// untrusted text in a reason cannot add lines or control characters.
func Printable(text string) string {
	return strings.Map(func(c rune) rune {
		if unicode.IsPrint(c) {
			return c
		}
		return ' '
	}, text)
}

// Records is the ordered set of admissions in the generation's extension records.
type Records struct {
	Records []Record `json:"records"`
}

// NewRecords orders a copy for the generation record without changing its input.
func NewRecords(records []Record) Records {
	ordered := append(make([]Record, 0, len(records)), records...)
	slices.SortFunc(ordered, func(a, b Record) int { return strings.Compare(a.Repository, b.Repository) })
	return Records{Records: ordered}
}

func DecodeRecord(data []byte, validateRepository func(string) error) (Record, error) {
	record, err := decode[Record](data)
	if err == nil {
		err = record.Validate(validateRepository)
	}
	return record, err
}

func DecodeRecords(data []byte, validateRepository func(string) error) (Records, error) {
	records, err := decode[Records](data)
	if err == nil {
		err = records.Validate(validateRepository)
	}
	return records, err
}

func (r Records) Validate(validateRepository func(string) error) error {
	return r.validate(validateRepository, Record.Validate)
}

func (r Records) ValidateForAdmission(validateRepository func(string) error) error {
	return r.validate(validateRepository, Record.ValidateForAdmission)
}

func (r Records) validate(validateRepository func(string) error, validateRecord func(Record, func(string) error) error) error {
	if r.Records == nil {
		return errors.New("records array is required")
	}
	for i, record := range r.Records {
		if i > 0 && r.Records[i-1].Repository >= record.Repository {
			return fmt.Errorf("records[%d] must be ordered by unique repository", i)
		}
		if err := validateRecord(record, validateRepository); err != nil {
			return fmt.Errorf("records[%d]: %w", i, err)
		}
	}
	return nil
}

// ValidateForAdmission checks a record received in a request or install
// material. Only the node itself can give a selection inherited status.
func (r Record) ValidateForAdmission(validateRepository func(string) error) error {
	if r.Writer.Role != Workstation {
		return errors.New("admission requests require a workstation-written record")
	}
	return r.Validate(validateRepository)
}

// Validate checks the record and its metadata links without verifying bundle
// contents. A record's selection binding is checked against the candidate.
func (r Record) Validate(validateRepository func(string) error) error {
	if err := validateOCIName("repository", r.Repository, validateRepository); err != nil {
		return err
	}
	if !validDigest(r.OCIManifestDigest) || !validDigest(r.PolicyDigest) {
		return errors.New("ociManifestDigest and policyDigest must be SHA-256 digests")
	}
	if strings.TrimSpace(r.Writer.KatlVersion) == "" {
		return errors.New("writer.katlVersion is required")
	}
	if r.Identities == nil || r.Evidence == nil {
		return errors.New("identities and evidence arrays are required")
	}
	switch r.Writer.Role {
	case Node:
		if r.Verdict != Inherited || len(r.Identities) != 0 || len(r.Evidence) != 0 {
			return errors.New("node-written records require an inherited verdict and empty identities and evidence")
		}
		return nil
	case Workstation:
	default:
		return fmt.Errorf("unknown writer role %q", r.Writer.Role)
	}

	validEvidence := make(map[string]int)
	classes := make([]Class, 0, len(r.Evidence))
	for i, evidence := range r.Evidence {
		if !validDigest(evidence.Digest) || strings.TrimSpace(evidence.MediaType) == "" {
			return fmt.Errorf("evidence[%d] requires a SHA-256 digest and media type", i)
		}
		switch evidence.Class {
		case Valid:
			validEvidence[evidence.Digest]++
		case Failed, Indeterminate:
		default:
			return fmt.Errorf("evidence[%d] has unsupported retained class %q", i, evidence.Class)
		}
		if len(evidence.Data) == 0 && (evidence.Class != Indeterminate || evidence.Data != nil) {
			return fmt.Errorf("evidence[%d] is missing bundle data", i)
		}
		if evidence.Data != nil && evidence.Digest != sha256Digest(evidence.Data) {
			return fmt.Errorf("evidence[%d].digest does not match bundle data", i)
		}
		classes = append(classes, evidence.Class)
	}
	if want := Decide(classes, r.AttestationsListed); r.Verdict != want {
		return fmt.Errorf("verdict %q disagrees with evidence and listing status, expected %q", r.Verdict, want)
	}
	// A verified verdict implies at least one valid item, and each valid item
	// must have a corresponding identity.
	for i, identity := range r.Identities {
		if validEvidence[identity.EvidenceDigest] == 0 {
			return fmt.Errorf("identities[%d] requires corresponding valid evidence", i)
		}
		validEvidence[identity.EvidenceDigest]--
		if validEvidence[identity.EvidenceDigest] == 0 {
			delete(validEvidence, identity.EvidenceDigest)
		}
		if !validGitHubRepository(identity.SourceRepository) || !validHex(identity.SourceCommit, 20) ||
			!validSourceRef(identity.SourceRef) || !validHex(identity.WorkflowRevision, 20) {
			return fmt.Errorf("identities[%d] has invalid source or workflow revision fields", i)
		}
		// The record carries the workstation's matched tag and revision. The
		// runner and the tag's actual commit are verified by the workstation.
		releasedTags := map[string]string{identity.WorkflowTag: identity.WorkflowRevision}
		tag, ok := MatchSigner(identity.Issuer, identity.CertificateIdentity, identity.WorkflowRef, RunnerEnvironment, releasedTags)
		if !ok || tag != identity.WorkflowTag {
			return fmt.Errorf("identities[%d] does not match the released workflow signer", i)
		}
	}
	if len(validEvidence) != 0 {
		return errors.New("each valid attestation must have an identity")
	}
	return nil
}
