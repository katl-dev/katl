package extensionprovenance

import (
	"errors"
	"fmt"
	"strings"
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

// Records is the payload of the generation's extension-admissions record.
type Records struct {
	Records []Record `json:"records"`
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
	if r.Records == nil {
		return errors.New("records array is required")
	}
	for i, record := range r.Records {
		if i > 0 && r.Records[i-1].Repository >= record.Repository {
			return fmt.Errorf("records[%d] must be ordered by unique repository", i)
		}
		if err := record.Validate(validateRepository); err != nil {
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
		switch r.Verdict {
		case Verified, Unsigned, Unavailable, Invalid:
		default:
			return fmt.Errorf("workstation-written record has invalid verdict %q", r.Verdict)
		}
	default:
		return fmt.Errorf("unknown writer role %q", r.Writer.Role)
	}

	validEvidence := make(map[string]int)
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
	}
	for i, identity := range r.Identities {
		if validEvidence[identity.EvidenceDigest] == 0 {
			return fmt.Errorf("identities[%d] requires corresponding valid evidence", i)
		}
		validEvidence[identity.EvidenceDigest]--
		if validEvidence[identity.EvidenceDigest] == 0 {
			delete(validEvidence, identity.EvidenceDigest)
		}
		if !fullURI(identity.CertificateIdentity) || !fullURI(identity.Issuer) || !fullURI(identity.WorkflowRef) ||
			!validGitHubRepository(identity.SourceRepository) || !validHex(identity.SourceCommit, 20) ||
			!validSourceRef(identity.SourceRef) || !validHex(identity.WorkflowRevision, 20) {
			return fmt.Errorf("identities[%d] has incomplete certificate, source or workflow fields", i)
		}
		if _, ok := workflowTagVersion(identity.WorkflowTag); !ok {
			return fmt.Errorf("identities[%d].workflowTag must be a final or rc extension workflow tag", i)
		}
	}
	if len(validEvidence) != 0 {
		return errors.New("each valid attestation must have an identity")
	}
	return nil
}
