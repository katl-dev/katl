package extensionprovenance

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

type Class string

const (
	OutOfScope    Class = "out-of-scope"
	Indeterminate Class = "indeterminate"
	Failed        Class = "failed"
	Valid         Class = "valid"
)

type Verdict string

const (
	Verified    Verdict = "verified"
	Invalid     Verdict = "invalid"
	Unavailable Verdict = "unavailable"
	Unsigned    Verdict = "unsigned"
	Inherited   Verdict = "inherited"
)

// Decide applies the same precedence under either policy, including when
// referrer discovery yielded only a partial list.
func Decide(classes []Class, listed bool) Verdict {
	switch {
	case slices.Contains(classes, Valid):
		return Verified
	case slices.Contains(classes, Failed):
		return Invalid
	case !listed || slices.Contains(classes, Indeterminate):
		return Unavailable
	default:
		return Unsigned
	}
}

type Provenance string

const (
	Report   Provenance = "report"
	Required Provenance = "required"
)

type Policy struct {
	Provenance Provenance `json:"provenance" yaml:"provenance,omitempty"`
	Sources    []Source   `json:"sources" yaml:"sources,omitempty"`
}

// Source maps an exact OCI repository or a subtree ending in /* to OWNER/REPO.
type Source struct {
	Repository string `json:"repository" yaml:"repository"`
	GitHub     string `json:"github" yaml:"github"`
}

const githubRepositoryPrefix = "https://github.com/"

var githubRepository = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

// Refusal reports why a selection admitted with record must not be used, or nil
// if the policy accepts it. An invalid record is a proven failure, so every
// policy refuses it; a required policy accepts only a verified one.
func (p Policy) Refusal(record Record) error {
	if record.Verdict == Invalid {
		return fmt.Errorf("system extension %s@%s failed provenance verification: %s", record.Repository, record.OCIManifestDigest, record.ReasonLine())
	}
	if p.Provenance != Required || record.Verdict == Verified {
		return nil
	}
	refusal := fmt.Sprintf("system extension %s@%s is %s, and systemExtensionPolicy requires verified provenance", record.Repository, record.OCIManifestDigest, record.Verdict)
	if reason := record.ReasonLine(); reason != "" {
		refusal += ": " + reason
	}
	return errors.New(refusal)
}

// IsZero reports whether p is the effective default policy, report with no
// source overrides. Documents omit such a policy, so configuration that does
// not use the field stays readable by releases that predate it.
func (p Policy) IsZero() bool {
	return (p.Provenance == "" || p.Provenance == Report) && len(p.Sources) == 0
}

// Validate checks the provenance mode and each source pattern using the
// caller's canonical OCI repository validator.
func (p Policy) Validate(validateRepository func(string) error) error {
	if p.Provenance != "" && p.Provenance != Report && p.Provenance != Required {
		return fmt.Errorf("unknown provenance policy %q", p.Provenance)
	}
	for i, source := range p.Sources {
		repository, _, err := parseSourcePattern(source.Repository)
		if err != nil {
			return fmt.Errorf("sources[%d].repository: %w", i, err)
		}
		if err := validateOCIName(fmt.Sprintf("sources[%d].repository", i), repository, validateRepository); err != nil {
			return err
		}
		if !validGitHubRepository(githubRepositoryPrefix + source.GitHub) {
			return fmt.Errorf("sources[%d].github must be OWNER/REPO, got %q", i, source.GitHub)
		}
	}
	return nil
}

func parseSourcePattern(pattern string) (string, bool, error) {
	repository, subtree := strings.CutSuffix(strings.ToLower(pattern), "/*")
	if strings.Contains(repository, "*") {
		return "", false, fmt.Errorf("invalid wildcard")
	}
	if subtree && !strings.Contains(repository, "/") {
		return "", false, fmt.Errorf("%q matches a whole registry; name a repository subtree instead, such as %s/team/*", pattern, repository)
	}
	return repository, subtree, nil
}

// Digest binds the effective policy, independent of case, source order, or
// repeated entries. The zero policy means report with no source overrides.
func (p Policy) Digest(validateRepository func(string) error) (string, error) {
	if err := p.Validate(validateRepository); err != nil {
		return "", err
	}
	if p.Provenance == "" {
		p.Provenance = Report
	}
	sources := make([]Source, 0, len(p.Sources))
	for _, source := range p.Sources {
		sources = append(sources, Source{Repository: strings.ToLower(source.Repository), GitHub: strings.ToLower(source.GitHub)})
	}
	slices.SortFunc(sources, func(a, b Source) int {
		return cmp.Or(strings.Compare(a.Repository, b.Repository), strings.Compare(a.GitHub, b.GitHub))
	})
	p.Sources = slices.Compact(sources)
	data, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return sha256Digest(data), nil
}

// AllowedSources returns lower-case certificate repository URIs for a canonical
// OCI repository name. The caller owns OCI reference parsing.
func (p Policy) AllowedSources(repository string) []string {
	repository = strings.ToLower(repository)
	var allowed []string
	for _, source := range p.Sources {
		prefix, subtree, err := parseSourcePattern(source.Repository)
		if err != nil {
			continue
		}
		if !subtree && repository == prefix || subtree && strings.HasPrefix(repository, prefix+"/") {
			allowed = append(allowed, githubRepositoryPrefix+strings.ToLower(source.GitHub))
		}
	}
	if len(allowed) != 0 {
		slices.Sort(allowed)
		return slices.Compact(allowed)
	}
	if path, ok := strings.CutPrefix(repository, "ghcr.io/"); ok {
		parts := strings.SplitN(path, "/", 3)
		if len(parts) >= 2 {
			source := parts[0] + "/" + parts[1]
			if githubRepository.MatchString(source) {
				return []string{githubRepositoryPrefix + source}
			}
		}
	}
	return nil
}

// SourceDecision is the result of the source-binding step, after the preceding
// attestation checks pass. Hint gives the policy entry that enables binding.
type SourceDecision struct {
	Class Class
	Hint  *Source
}

func (p Policy) BindSource(repository, sourceRepository string) SourceDecision {
	sourceRepository = strings.ToLower(sourceRepository)
	allowed := p.AllowedSources(repository)
	if slices.Contains(allowed, sourceRepository) {
		return SourceDecision{Class: Valid}
	}
	if len(allowed) == 0 {
		github, ok := strings.CutPrefix(sourceRepository, githubRepositoryPrefix)
		if ok && githubRepository.MatchString(github) {
			return SourceDecision{Class: OutOfScope, Hint: &Source{Repository: strings.ToLower(repository), GitHub: github}}
		}
	}
	return SourceDecision{Class: Failed}
}
