package verify_test

import (
	"strings"
	"testing"

	provenance "github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionprovenance/verify"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/opencontainers/go-digest"
)

func lookupsFixture(t *testing.T, current bool) verify.Lookups {
	t.Helper()
	trust := trustFixture(t, current)
	return verify.Lookups{
		TrustRoot:    func() verify.TrustRoot { return trust },
		ReleasedTags: requestFixture().ReleasedTags,
	}
}

func admitFixtures(t *testing.T, names ...string) provenance.Record {
	t.Helper()
	attestations := make([]verify.Attestation, 0, len(names))
	for _, name := range names {
		attestations = append(attestations, attestationFixture(t, name))
	}
	record, _, err := verify.Admit(trustFixture(t, true), requestFixture(), attestations, true, writer)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func TestReverify(t *testing.T) {
	verified := admitFixtures(t, "valid", "other-predicate", "unrelated-signer")
	if verified.Verdict != provenance.Verified {
		t.Fatalf("setup verdict = %s, want verified", verified.Verdict)
	}
	failed := admitFixtures(t, "bad-signature")
	if failed.Verdict != provenance.Invalid {
		t.Fatalf("setup verdict = %s, want invalid", failed.Verdict)
	}
	unsigned := admitFixtures(t)

	tamper := func(base provenance.Record, change func(*provenance.Record)) provenance.Record {
		record := base
		record.Identities = append([]provenance.Identity(nil), base.Identities...)
		record.Evidence = append([]provenance.Evidence(nil), base.Evidence...)
		change(&record)
		return record
	}
	// A different attestation under a digest that matches its bytes passes the
	// record's own consistency checks, so only classification can reject it.
	swapEvidence := func(name string) func(*provenance.Record) {
		return func(record *provenance.Record) {
			other := attestationFixture(t, name)
			record.Evidence[0].Data = other.Data
			record.Evidence[0].Digest = digest.FromBytes(other.Data).String()
			record.Identities[0].EvidenceDigest = record.Evidence[0].Digest
		}
	}

	for _, test := range []struct {
		name    string
		record  provenance.Record
		policy  provenance.Policy
		current bool
		want    string // empty means the record re-verifies
	}{
		{name: "verified", record: verified, current: true},
		{name: "invalid", record: failed, current: true},
		{name: "unsigned", record: unsigned, current: true},
		{
			name: "policy other than the record's", record: verified, current: true,
			policy: provenance.Policy{Provenance: provenance.Required},
			want:   "admitted under policy",
		},
		{
			name: "changed policy digest",
			record: tamper(verified, func(r *provenance.Record) {
				r.PolicyDigest = "sha256:" + strings.Repeat("0", 64)
			}),
			current: true, want: "admitted under policy",
		},
		{
			name:    "evidence replaced by one that fails",
			record:  tamper(verified, swapEvidence("bad-signature")),
			current: true, want: "now gives verdict invalid",
		},
		{
			name: "evidence dropped",
			record: tamper(verified, func(r *provenance.Record) {
				r.Evidence, r.Identities = []provenance.Evidence{}, []provenance.Identity{}
			}),
			current: true, want: "verdict",
		},
		{
			name: "changed identity",
			record: tamper(verified, func(r *provenance.Record) {
				r.Identities[0].SourceCommit = strings.Repeat("1", 40)
			}),
			current: true, want: "different identities",
		},
		{
			name:    "changed manifest digest",
			record:  tamper(verified, func(r *provenance.Record) { r.OCIManifestDigest = "sha256:" + strings.Repeat("2", 64) }),
			current: true, want: "now gives verdict invalid",
		},
		{name: "stale trust root", record: verified, current: false, want: "now gives verdict unavailable"},
		{
			name:    "node-written record",
			record:  provenance.Record{Repository: verified.Repository, OCIManifestDigest: verified.OCIManifestDigest, PolicyDigest: verified.PolicyDigest, Verdict: provenance.Inherited, Writer: provenance.Writer{Role: provenance.Node, KatlVersion: "v2026.11.10"}, Identities: []provenance.Identity{}, Evidence: []provenance.Evidence{}},
			current: true, want: "carries no evidence",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := verify.Reverify(test.record, test.policy, lookupsFixture(t, test.current))
			if got.Verified != (test.want == "") || !strings.Contains(got.Reason, test.want) {
				t.Fatalf("Reverify = %+v, want verified=%t with reason containing %q", got, test.want == "", test.want)
			}
		})
	}
}

// A changed policy is judged on retained evidence, and only a verdict that the
// evidence still proves becomes a record of the new policy.
func TestReadmit(t *testing.T) {
	verified := admitFixtures(t, "valid")
	required := provenance.Policy{Provenance: provenance.Required}
	policyDigest, err := required.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		stored  provenance.Record
		current bool
		want    bool
	}{
		{name: "verified evidence", stored: verified, current: true, want: true},
		{name: "no evidence", stored: admitFixtures(t), current: true},
		{name: "failed evidence", stored: admitFixtures(t, "bad-signature"), current: true},
		{name: "stale trust root", stored: verified},
	} {
		t.Run(test.name, func(t *testing.T) {
			record, ok := verify.Readmit(test.stored, required, lookupsFixture(t, test.current), writer)
			if ok != test.want {
				t.Fatalf("Readmit = %+v, %t; want %t", record, ok, test.want)
			}
			if ok && (record.Verdict != provenance.Verified || record.PolicyDigest != policyDigest || record.Validate(extensionrelease.ValidateRepository) != nil) {
				t.Fatalf("readmitted record = %+v", record)
			}
		})
	}
}
