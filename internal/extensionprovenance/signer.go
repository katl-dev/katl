// Package extensionprovenance defines the shared build and admission wire contracts.
// Admission records omit out-of-scope attestations, including those that carry
// Katl's build predicate. Re-admitting those attestations requires fetching them again.
package extensionprovenance

import (
	"regexp"
	"strings"

	"github.com/katl-dev/katl/internal/releaseversion"
)

const (
	OIDCIssuer         = "https://token.actions.githubusercontent.com"
	RunnerEnvironment  = "github-hosted"
	WorkflowRepository = "katl-dev/katl"
	WorkflowTagPrefix  = "extension-workflow/"
	// SignerSANPattern selects candidates. MatchSigner applies the release rule.
	SignerSANPattern = `^https://github\.com/` + WorkflowRepository + `/\.github/workflows/extension-build\.yml@(refs/tags/` + WorkflowTagPrefix + `v[0-9]{4}\.([1-9]|1[0-2])\.(0|[1-9][0-9]*)(-rc\.(0|[1-9][0-9]*))?|[0-9a-fA-F]{40})$`
)

var signerSAN = regexp.MustCompile(SignerSANPattern)

// SignerSHA returns the commit from a SHA-form Katl workflow SAN, if present.
// The signer still needs to pass MatchSigner with a released tag table.
func SignerSHA(san string) string {
	ref := signerRef(san)
	if strings.HasPrefix(ref, "refs/tags/") {
		return ""
	}
	return ref
}

func signerRef(san string) string {
	match := signerSAN.FindStringSubmatch(san)
	if match == nil {
		return ""
	}
	return match[1]
}

// MatchSigner checks the certificate identity and returns the full workflow tag
// name. For a SHA pin, releasedTags maps workflow tag names to peeled commit
// SHAs. If several tags name the commit, the latest release version wins.
func MatchSigner(issuer, san, buildSignerURI, runnerEnvironment string, releasedTags map[string]string) (string, bool) {
	if issuer != OIDCIssuer || san != buildSignerURI || runnerEnvironment != RunnerEnvironment {
		return "", false
	}
	ref := signerRef(san)
	if ref == "" {
		return "", false
	}
	if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		if _, valid := workflowTagVersion(tag); valid {
			return tag, true
		}
		return "", false
	}

	var matched string
	var latest releaseversion.Version
	for tag, commit := range releasedTags {
		if !strings.EqualFold(commit, ref) {
			continue
		}
		version, ok := workflowTagVersion(tag)
		if ok && (matched == "" || version.Compare(latest) > 0) {
			matched, latest = tag, version
		}
	}
	return matched, matched != ""
}

func workflowTagVersion(tag string) (releaseversion.Version, bool) {
	suffix, ok := strings.CutPrefix(tag, WorkflowTagPrefix)
	if !ok {
		return releaseversion.Version{}, false
	}
	version, err := releaseversion.ParseTag(suffix)
	return version, err == nil && (version.Stage == releaseversion.Final || version.Stage == releaseversion.Candidate)
}
