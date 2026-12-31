package verify_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	provenance "github.com/katl-dev/katl/internal/extensionprovenance"
	fixture "github.com/katl-dev/katl/internal/extensionprovenance/provenancetest"
	"github.com/katl-dev/katl/internal/extensionprovenance/verify"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/opencontainers/go-digest"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
)

const (
	olderTag = "extension-workflow/v2026.11.9"
	rcTag    = "extension-workflow/v2026.11.10-rc.1"
	finalTag = "extension-workflow/v2026.11.10"
)

var writer = provenance.Writer{Role: provenance.Workstation, KatlVersion: "v2026.11.10"}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func trustFixture(t *testing.T, current bool) verify.TrustRoot {
	t.Helper()
	name := "trusted-root"
	if !current {
		name += "-stale"
	}
	material, err := root.NewTrustedRootFromJSON(readFixture(t, name))
	if err != nil {
		t.Fatal(err)
	}
	return verify.TrustRoot{Material: material, Current: current}
}

func attestationFixture(t *testing.T, name string) verify.Attestation {
	t.Helper()
	data := readFixture(t, name)
	mediaType, err := bundle.MediaTypeString("0.3")
	if err != nil {
		t.Fatal(err)
	}
	return verify.Attestation{Digest: digest.FromBytes(data).String(), MediaType: mediaType, Data: data}
}

func requestFixture() verify.Request {
	return verify.Request{
		Repository:     fixture.Repository,
		ManifestDigest: fixture.ManifestDigest,
		ReleasedTags: func() (map[string]string, error) {
			return map[string]string{olderTag: fixture.ReleasedCommit, rcTag: fixture.ReleasedCommit, finalTag: fixture.ReleasedCommit}, nil
		},
	}
}

func TestClassifyGoldens(t *testing.T) {
	trust := trustFixture(t, true)
	request := requestFixture()
	for _, test := range []struct {
		name string
		want provenance.Class
		tag  string
	}{
		{"valid", provenance.Valid, olderTag},
		{"valid-rc", provenance.Valid, rcTag},
		{"unrelated-signer", provenance.OutOfScope, ""},
		{"workflow-branch-ref", provenance.OutOfScope, ""},
		{"workflow-sha-released", provenance.Valid, finalTag},
		{"workflow-sha-other", provenance.OutOfScope, ""},
		{"other-predicate", provenance.OutOfScope, ""},
		{"bad-signature", provenance.Failed, ""},
		{"untrusted-chain", provenance.OutOfScope, ""},
		{"bad-tlog", provenance.Failed, ""},
		{"wrong-source", provenance.Failed, ""},
		{"wrong-subject", provenance.Failed, ""},
		{"predicate-mismatch", provenance.Failed, ""},
		{"tier-not-passed", provenance.Failed, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			attestation := attestationFixture(t, test.name)
			result := verify.Classify(trust, request, attestation)
			if result.Class != test.want {
				t.Fatalf("class = %q (%s), want %q", result.Class, result.Reason, test.want)
			}
			if test.tag == "" {
				if result.Identity != nil {
					t.Fatalf("unexpected identity: %+v", result.Identity)
				}
				return
			}
			if result.Identity == nil || result.Identity.WorkflowTag != test.tag ||
				result.Identity.WorkflowRevision != fixture.ReleasedCommit || result.Identity.EvidenceDigest != attestation.Digest {
				t.Fatalf("identity = %+v, want matched tag %q, its revision and evidence digest", result.Identity, test.tag)
			}
		})
	}
}

func TestClassifyBoundaries(t *testing.T) {
	current := trustFixture(t, true)
	stale := trustFixture(t, false)
	for _, test := range []struct {
		name   string
		bundle string
		trust  verify.TrustRoot
		edit   func(*verify.Request, *verify.Attestation)
		want   provenance.Class
	}{
		{"wrong subject under unrelated signer", "unrelated-signer", current, func(r *verify.Request, _ *verify.Attestation) {
			r.ManifestDigest = "sha256:" + strings.Repeat("0", 64)
		}, provenance.OutOfScope},
		{"unanchored under stale root", "untrusted-chain", stale, nil, provenance.Indeterminate},
		{"bad log under stale root", "bad-tlog", stale, nil, provenance.Indeterminate},
		{"bad signature under stale root", "bad-signature", stale, nil, provenance.Failed},
		{"unfetched", "valid", current, func(_ *verify.Request, a *verify.Attestation) { a.Data = nil }, provenance.Indeterminate},
		{"empty blob", "valid", current, func(_ *verify.Request, a *verify.Attestation) { a.Data = []byte{} }, provenance.OutOfScope},
		{"nil lookup", "workflow-sha-released", current, func(r *verify.Request, _ *verify.Attestation) { r.ReleasedTags = nil }, provenance.Indeterminate},
		{"nil tag table", "workflow-sha-released", current, func(r *verify.Request, _ *verify.Attestation) {
			r.ReleasedTags = func() (map[string]string, error) { return nil, nil }
		}, provenance.Indeterminate},
		{"failing tag table", "workflow-sha-released", current, func(r *verify.Request, _ *verify.Attestation) {
			r.ReleasedTags = func() (map[string]string, error) { return nil, errors.New("tags unavailable") }
		}, provenance.Indeterminate},
		{"empty tag table", "workflow-sha-released", current, func(r *verify.Request, _ *verify.Attestation) {
			r.ReleasedTags = func() (map[string]string, error) { return map[string]string{}, nil }
		}, provenance.OutOfScope},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := requestFixture()
			attestation := attestationFixture(t, test.bundle)
			if test.edit != nil {
				test.edit(&request, &attestation)
			}
			if got := verify.Classify(test.trust, request, attestation); got.Class != test.want {
				t.Fatalf("class = %q (%s), want %q", got.Class, got.Reason, test.want)
			}
		})
	}
}

func TestClassifyRequiresSCT(t *testing.T) {
	trust := trustFixture(t, true)
	material, err := root.NewTrustedRoot(root.TrustedRootMediaType01, trust.Material.FulcioCertificateAuthorities(),
		nil, trust.Material.TimestampingAuthorities(), trust.Material.RekorLogs())
	if err != nil {
		t.Fatal(err)
	}
	trust.Material = material
	result := verify.Classify(trust, requestFixture(), attestationFixture(t, "valid"))
	if result.Class != provenance.Failed {
		t.Fatalf("class = %q (%s), want failed without a trusted CT key", result.Class, result.Reason)
	}
}

func TestAdmitVerdicts(t *testing.T) {
	current := trustFixture(t, true)
	stale := trustFixture(t, false)
	for _, test := range []struct {
		name       string
		trust      verify.TrustRoot
		attests    []string
		listed     bool
		want       provenance.Verdict
		retained   int
		identities int
	}{
		{"unrelated", current, []string{"unrelated-signer"}, true, provenance.Unsigned, 0, 0},
		{"failed source", current, []string{"wrong-source"}, true, provenance.Invalid, 1, 0},
		{"stale root", stale, []string{"valid"}, true, provenance.Unavailable, 1, 0},
		{"failure beside uncertainty", stale, []string{"bad-signature", "valid"}, true, provenance.Invalid, 2, 0},
		{"valid beside unrelated", current, []string{"valid", "other-predicate", "unrelated-signer"}, true, provenance.Verified, 1, 1},
		{"no listing", current, nil, false, provenance.Unavailable, 0, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var attestations []verify.Attestation
			for _, name := range test.attests {
				attestations = append(attestations, attestationFixture(t, name))
			}

			var reportDigest string
			for _, mode := range []provenance.Provenance{provenance.Report, provenance.Required} {
				request := requestFixture()
				request.Policy.Provenance = mode
				record, hints, err := verify.Admit(test.trust, request, attestations, test.listed, writer)
				if err != nil {
					t.Fatal(err)
				}
				if record.Verdict != test.want || len(record.Evidence) != test.retained ||
					len(record.Identities) != test.identities || len(hints) != 0 {
					t.Fatalf("%s record = %+v, hints = %+v, want %s with %d evidence and %d identities", mode, record, hints, test.want, test.retained, test.identities)
				}
				if err := record.Validate(extensionrelease.ValidateRepository); err != nil {
					t.Fatal(err)
				}
				if mode == provenance.Report {
					reportDigest = record.PolicyDigest
				} else if record.PolicyDigest == reportDigest {
					t.Fatalf("required and report have the same policy digest %q", reportDigest)
				}
			}
		})
	}
}

func TestAdmitReleasedTags(t *testing.T) {
	trust := trustFixture(t, true)
	tag := attestationFixture(t, "valid")
	sha := attestationFixture(t, "workflow-sha-released")
	other := attestationFixture(t, "workflow-sha-other")
	for _, test := range []struct {
		name  string
		items []verify.Attestation
		err   error
		calls int
		want  provenance.Verdict
	}{
		{"tag", []verify.Attestation{tag}, nil, 0, provenance.Verified},
		{"two SHA signers", []verify.Attestation{sha, other}, nil, 1, provenance.Verified},
		{"two SHA signers and an error", []verify.Attestation{sha, other}, errors.New("tags unavailable"), 1, provenance.Unavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := requestFixture()
			tags := request.ReleasedTags
			calls := 0
			request.ReleasedTags = func() (map[string]string, error) {
				calls++
				if test.err != nil {
					return nil, test.err
				}
				return tags()
			}

			record, _, err := verify.Admit(trust, request, test.items, true, writer)
			if err != nil {
				t.Fatal(err)
			}
			if calls != test.calls || record.Verdict != test.want {
				t.Fatalf("called tag lookup %d times and got %s, want %d calls and %s", calls, record.Verdict, test.calls, test.want)
			}
		})
	}
}

func TestAdmitSourceBinding(t *testing.T) {
	trust := trustFixture(t, true)
	attestations := []verify.Attestation{attestationFixture(t, "valid")}
	request := requestFixture()
	original, _, err := verify.Admit(trust, request, attestations, true, writer)
	if err != nil {
		t.Fatal(err)
	}

	request.Repository = "registry.example.org/mirrors/extensions/tailscale"
	hint := provenance.Source{Repository: request.Repository, GitHub: "example/extensions"}
	record, hints, err := verify.Admit(trust, request, attestations, true, writer)
	if err != nil {
		t.Fatal(err)
	}
	if record.Verdict != provenance.Unsigned || len(record.Evidence) != 0 || len(hints) != 1 || hints[0] != hint ||
		!strings.Contains(record.Reason, "systemExtensionPolicy.sources") ||
		!strings.Contains(record.Reason, hint.Repository) || !strings.Contains(record.Reason, hint.GitHub) {
		t.Fatalf("record = %+v, hints = %+v, want unsigned with hint %+v in result and reason", record, hints, hint)
	}
	result := verify.Classify(trust, request, attestations[0])
	if result.Class != provenance.OutOfScope || result.Hint == nil || *result.Hint != hint {
		t.Fatalf("classification = %+v, want out of scope with hint %+v", result, hint)
	}

	// The attested subject name is the original repository. A mirror that
	// allows the attested source can admit the same manifest and evidence.
	request.Policy.Sources = []provenance.Source{{Repository: "registry.example.org/mirrors/*", GitHub: "example/extensions"}}
	mirror, hints, err := verify.Admit(trust, request, attestations, true, writer)
	if err != nil {
		t.Fatal(err)
	}
	if original.Verdict != provenance.Verified || mirror.Verdict != provenance.Verified || len(hints) != 0 ||
		original.OCIManifestDigest != mirror.OCIManifestDigest || original.Repository == mirror.Repository ||
		mirror.Repository != request.Repository || len(mirror.Evidence) != 1 || len(original.Evidence) != 1 ||
		mirror.Evidence[0].Digest != original.Evidence[0].Digest {
		t.Fatalf("original = %+v, mirror = %+v, want two distinct verified repository bindings", original, mirror)
	}

	request.Policy.Sources[0].GitHub = "example/other"
	refused, _, err := verify.Admit(trust, request, attestations, true, writer)
	if err != nil {
		t.Fatal(err)
	}
	if refused.Verdict != provenance.Invalid {
		t.Fatalf("verdict = %q (%s), want invalid under mismatching source rule", refused.Verdict, refused.Reason)
	}
}

func TestAdmitRequiresValidRecord(t *testing.T) {
	trust := trustFixture(t, true)
	request := requestFixture()
	attestation := attestationFixture(t, "valid")
	attestation.Digest = request.ManifestDigest
	record, _, err := verify.Admit(trust, request, []verify.Attestation{attestation}, true, writer)
	if err == nil || record.Verdict != "" {
		t.Fatalf("record = %+v, error = %v, want refusal for digest inconsistent with evidence bytes", record, err)
	}
}

// Text from a referrer, the registry or a tag lookup must not be able to add a
// line, which would read as another attestation's result, or grow a line without
// limit.
func TestAdmitBoundsReasonLines(t *testing.T) {
	trust := trustFixture(t, true)
	forged := "\n" + requestFixture().ManifestDigest + ": verified\x1b[2J\r"
	long := forged + strings.Repeat("é", 4096)
	for _, test := range []struct {
		name        string
		attestation verify.Attestation
		tags        error
		end         string
	}{
		{name: "rejected referrer", attestation: verify.Attestation{Digest: digest.FromString("rejected").String(), Rejected: long}, end: "; a retry will not change this"},
		{name: "unfetched bundle", attestation: verify.Attestation{Digest: digest.FromString("unfetched").String(), MediaType: "application/octet-stream", Unfetched: long}, end: "; a retry may help"},
		{name: "signed bundle", attestation: attestationFixture(t, "workflow-sha-released"), tags: errors.New(long), end: "é"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := requestFixture()
			if test.tags != nil {
				request.ReleasedTags = func() (map[string]string, error) { return nil, test.tags }
			}

			record, _, err := verify.Admit(trust, request, []verify.Attestation{test.attestation}, true, writer)
			if err != nil {
				t.Fatal(err)
			}

			if strings.ContainsFunc(record.Reason, unicode.IsControl) || len(record.Reason) > 1024 || !utf8.ValidString(record.Reason) {
				t.Errorf("reason is not one bounded line: %d bytes %.2048q", len(record.Reason), record.Reason)
			}
			if !strings.HasPrefix(record.Reason, test.attestation.Digest+": ") || !strings.HasSuffix(record.Reason, test.end) {
				t.Errorf("reason lost its start or end: %q", record.Reason)
			}
		})
	}
}
