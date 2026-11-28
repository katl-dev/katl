package extensionprovenance

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

const (
	PredicateType = "https://katl.dev/attestations/extension-build/v1"
	StatementType = "https://in-toto.io/Statement/v1"
)

type Predicate struct {
	Source   BuildSource `json:"source"`
	Workflow Workflow    `json:"workflow"`
	SDK      SDK         `json:"sdk"`
	ABI      string      `json:"abi"`
	Targets  []Target    `json:"targets"`
	Report   TestReport  `json:"report"`
}

type BuildSource struct {
	Repository string `json:"repository"`
	Commit     string `json:"commit"`
	Ref        string `json:"ref"`
}

type Workflow struct {
	Ref      string `json:"ref"`
	Revision string `json:"revision"`
}

type SDK struct {
	Image  string `json:"image"`
	Digest string `json:"digest"`
}

type Target struct {
	ID           string `json:"id"`
	Architecture string `json:"architecture"`
	FactsDigest  string `json:"factsDigest"`
	Tiers        []Tier `json:"tiers"`
}

type Tier struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	Result   string `json:"result"`
}

type TestReport struct {
	Digest string `json:"digest"`
}

type Statement struct {
	Type          string    `json:"_type"`
	Subject       []Subject `json:"subject"`
	PredicateType string    `json:"predicateType"`
	Predicate     Predicate `json:"predicate"`
}

type Subject struct {
	Name   string        `json:"name"`
	Digest SubjectDigest `json:"digest"`
}

type SubjectDigest struct {
	SHA256 string `json:"sha256"`
}

// DecodePredicate reads the JSON passed as predicate-path to actions/attest.
// validateRepository supplies the caller's canonical OCI name validation.
func DecodePredicate(data []byte, validateRepository func(string) error) (Predicate, error) {
	predicate, err := decode[Predicate](data)
	if err == nil {
		err = predicate.Validate(validateRepository)
	}
	return predicate, err
}

// DecodeStatement reads the in-toto payload of a Katl build attestation.
func DecodeStatement(data []byte, validateRepository func(string) error) (Statement, error) {
	statement, err := decode[Statement](data)
	if err == nil {
		err = statement.Validate(validateRepository)
	}
	return statement, err
}

func (s Statement) Validate(validateRepository func(string) error) error {
	if s.Type != StatementType || s.PredicateType != PredicateType {
		return errors.New("expected an in-toto v1 statement with Katl's extension build predicate")
	}
	if len(s.Subject) != 1 || !validSHA256(s.Subject[0].Digest.SHA256) {
		return errors.New("subject must contain one OCI repository and its SHA-256 manifest digest")
	}
	if err := validateOCIName("subject[0].name", s.Subject[0].Name, validateRepository); err != nil {
		return err
	}
	return s.Predicate.Validate(validateRepository)
}

func (p Predicate) Validate(validateRepository func(string) error) error {
	if !validGitHubRepository(p.Source.Repository) {
		return errors.New("source.repository must be a GitHub repository URI")
	}
	if !validHex(p.Source.Commit, 20) {
		return errors.New("source.commit must be a 40-character hexadecimal commit")
	}
	if !validSourceRef(p.Source.Ref) {
		return errors.New("source.ref must name a Git branch or tag")
	}
	if !fullURI(p.Workflow.Ref) || !validHex(p.Workflow.Revision, 20) {
		return errors.New("workflow requires a full ref URI and a 40-character hexadecimal revision")
	}
	if err := validateOCIName("sdk.image", p.SDK.Image, validateRepository); err != nil {
		return err
	}
	if !validDigest(p.SDK.Digest) || !validDigest(p.Report.Digest) {
		return errors.New("sdk.digest and report.digest must be SHA-256 digests")
	}
	if strings.TrimSpace(p.ABI) == "" || len(p.Targets) == 0 {
		return errors.New("predicate requires an ABI and at least one target")
	}
	for i, target := range p.Targets {
		if strings.TrimSpace(target.ID) == "" || strings.TrimSpace(target.Architecture) == "" || !validDigest(target.FactsDigest) || len(target.Tiers) == 0 {
			return fmt.Errorf("targets[%d] requires an id, architecture, facts digest and at least one tier", i)
		}
		if i > 0 {
			previous := p.Targets[i-1]
			if target.ID < previous.ID || target.ID == previous.ID && target.Architecture <= previous.Architecture {
				return fmt.Errorf("targets[%d] must be ordered by unique id and architecture", i)
			}
		}
		tierNames := make(map[string]bool, len(target.Tiers))
		for j, tier := range target.Tiers {
			if tier.Name != "static" && tier.Name != "guest" {
				return fmt.Errorf("targets[%d].tiers[%d] has unknown name %q", i, j, tier.Name)
			}
			if tierNames[tier.Name] {
				return fmt.Errorf("targets[%d].tiers[%d] repeats tier %q", i, j, tier.Name)
			}
			tierNames[tier.Name] = true
			switch tier.Result {
			case "passed":
			case "not-run", "failed":
				if tier.Required || tier.Result == "failed" {
					return fmt.Errorf("targets[%d].tiers[%d] %s tier result is %s", i, j, tier.Name, tier.Result)
				}
			default:
				return fmt.Errorf("targets[%d].tiers[%d] has unknown result %q", i, j, tier.Result)
			}
		}
	}
	return nil
}

func validGitHubRepository(value string) bool {
	repository, ok := strings.CutPrefix(value, githubRepositoryPrefix)
	return ok && githubRepository.MatchString(repository)
}

func validSourceRef(value string) bool {
	if ref, ok := strings.CutPrefix(value, "refs/heads/"); ok {
		return ref != "" && !strings.ContainsAny(ref, " \t\r\n")
	}
	ref, ok := strings.CutPrefix(value, "refs/tags/")
	return ok && ref != "" && !strings.ContainsAny(ref, " \t\r\n")
}

func fullURI(value string) bool {
	uri, err := url.Parse(value)
	return err == nil && uri.IsAbs() && uri.Host != ""
}

func validDigest(value string) bool {
	digest, ok := strings.CutPrefix(value, "sha256:")
	return ok && validSHA256(digest)
}

func validSHA256(value string) bool {
	return value == strings.ToLower(value) && validHex(value, sha256.Size)
}

func sha256Digest(data []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data))
}

func validHex(value string, size int) bool {
	if len(value) != hex.EncodedLen(size) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validateOCIName(field, value string, validateRepository func(string) error) error {
	if validateRepository == nil {
		return errors.New("canonical OCI repository validator is required")
	}
	if err := validateRepository(value); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	return nil
}
