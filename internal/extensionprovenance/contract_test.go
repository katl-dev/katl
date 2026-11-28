package extensionprovenance_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestGolden(t *testing.T) {
	for _, tt := range []struct {
		name   string
		decode func([]byte) (any, error)
	}{
		{"predicate", func(data []byte) (any, error) {
			return extensionprovenance.DecodePredicate(data, extensionrelease.ValidateRepository)
		}},
		{"record", func(data []byte) (any, error) {
			return extensionprovenance.DecodeRecord(data, extensionrelease.ValidateRepository)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want := fixture(t, tt.name)
			value, err := tt.decode(want)
			if err != nil {
				t.Fatal(err)
			}
			var got bytes.Buffer
			encoder := json.NewEncoder(&got)
			encoder.SetIndent("", "  ")
			if err := encoder.Encode(value); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Bytes(), want) {
				t.Fatalf("fixture did not round-trip:\n%s", &got)
			}
		})
	}
}

func TestDecodePredicate(t *testing.T) {
	for _, tt := range []struct {
		name, old, replacement, want string
	}{
		{"unknown nested field", `"name": "guest",`, `"name": "guest", "extra": false,`, `unknown field "extra"`},
		{"case-sensitive key", `"required": false,`, `"Required": false,`, `unknown field "Required"`},
		{"duplicate field", `"required": false,`, `"required": true, "required": false,`, `duplicate field "required"`},
		{"missing bool", `"required": false,`, ``, `missing field "required"`},
		{"null bool", `"required": false,`, `"required": null,`, `null is not allowed`},
		{"required not run", `"result": "passed"`, `"result": "not-run"`, `static tier result is not-run`},
		{"optional failed", `"result": "not-run"`, `"result": "failed"`, `guest tier result is failed`},
		{"tagged SDK", `"ghcr.io/katl-dev/extension-sdk"`, `"ghcr.io/katl-dev/extension-sdk:latest"`, `sdk.image`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := bytes.Replace(fixture(t, "predicate"), []byte(tt.old), []byte(tt.replacement), 1)
			_, err := extensionprovenance.DecodePredicate(data, extensionrelease.ValidateRepository)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DecodePredicate error = %v, want %s", err, tt.want)
			}
		})
	}
}

func TestPredicateTargets(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*extensionprovenance.Predicate)
		want string
	}{
		{"same ID, different architecture", func(p *extensionprovenance.Predicate) {
			second := p.Targets[0]
			p.Targets[0].Architecture = "arm64"
			p.Targets = append(p.Targets[:1], second)
		}, ""},
		{"duplicate target", func(p *extensionprovenance.Predicate) {
			p.Targets = append(p.Targets[:1], p.Targets[0])
		}, "ordered by unique id and architecture"},
		{"duplicate tier", func(p *extensionprovenance.Predicate) {
			p.Targets[0].Tiers = append(p.Targets[0].Tiers, p.Targets[0].Tiers[0])
		}, "repeats tier"},
		{"empty tiers", func(p *extensionprovenance.Predicate) {
			p.Targets[0].Tiers = []extensionprovenance.Tier{}
		}, "at least one tier"},
		{"uppercase facts digest", func(p *extensionprovenance.Predicate) {
			p.Targets[0].FactsDigest = "sha256:" + strings.Repeat("A", 64)
		}, "facts digest"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			predicate, err := extensionprovenance.DecodePredicate(fixture(t, "predicate"), extensionrelease.ValidateRepository)
			if err != nil {
				t.Fatal(err)
			}
			tt.edit(&predicate)
			err = predicate.Validate(extensionrelease.ValidateRepository)
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("Validate() = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestDecodeStatement(t *testing.T) {
	predicate := bytes.TrimSpace(fixture(t, "predicate"))
	subject := `{"name":"ghcr.io/example/extensions/tailscale","digest":{"sha256":"05b3abf2579a5eb66403cd78be557fd860633a1fe2103c7642030defe32c657f"}}`
	for _, tt := range []struct {
		name, subjects, old, replacement string
		valid                            bool
	}{
		{"one manifest", subject, "", "", true},
		{"no subject", "", "", "", false},
		{"two subjects", subject + "," + subject, "", "", false},
		{"tagged subject", subject, `tailscale"`, `tailscale:latest"`, false},
		{"wrong statement type", subject, "Statement/v1", "Statement/v0.1", false},
		{"wrong predicate type", subject, "extension-build/v1", "extension-build/v2", false},
		{"uppercase subject digest", subject, "05b3", "05B3", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := `{"_type":"https://in-toto.io/Statement/v1","subject":[` + tt.subjects +
				`],"predicateType":"https://katl.dev/attestations/extension-build/v1","predicate":` + string(predicate) + "}"
			if tt.old != "" {
				data = strings.Replace(data, tt.old, tt.replacement, 1)
			}
			_, err := extensionprovenance.DecodeStatement([]byte(data), extensionrelease.ValidateRepository)
			if (err == nil) != tt.valid {
				t.Fatalf("DecodeStatement error = %v, want valid = %t", err, tt.valid)
			}
		})
	}
}

func TestDecodeRecord(t *testing.T) {
	for _, tt := range []struct {
		name, old, replacement, want string
	}{
		{"unknown field", `"role":"workstation",`, `"role":"workstation","unknown":false,`, `unknown field "unknown"`},
		{"duplicate key", `"role":"workstation",`, `"role":"workstation","role":"workstation",`, `duplicate field "role"`},
		{"missing tag", `,"workflowTag":"extension-workflow/v2026.11.9"`, ``, `missing field "workflowTag"`},
		{"missing bool", `"attestationsListed":true,`, ``, `missing field "attestationsListed"`},
		{"base64 required", `"eyJidW5kbGUiOiJleGFtcGxlIn0="`, `[1,2]`, `expected base64`},
		{"base64 pad bits", `In0="`, `In1="`, `expected canonical base64`},
		{"base64 newline", `In0="`, `In0=\n"`, `expected canonical base64`},
		{"out of scope omitted", `"class":"valid"`, `"class":"out-of-scope"`, `unsupported retained class`},
		{"trailing JSON", `"reason":"The extension build attestation verified."}`, `"reason":""}{}`, `unexpected data`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var compact bytes.Buffer
			if err := json.Compact(&compact, fixture(t, "record")); err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(compact.Bytes(), []byte(tt.old)) {
				t.Fatalf("fixture is missing %s", tt.old)
			}
			data := bytes.Replace(compact.Bytes(), []byte(tt.old), []byte(tt.replacement), 1)
			_, err := extensionprovenance.DecodeRecord(data, extensionrelease.ValidateRepository)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DecodeRecord error = %v, want %s", err, tt.want)
			}
		})
	}
}

func TestRecordEvidence(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*extensionprovenance.Record)
		want string
	}{
		{"verified without evidence", func(r *extensionprovenance.Record) {
			r.Evidence, r.Identities = r.Evidence[:0], r.Identities[:0]
		}, `expected "unsigned"`},
		{"unsigned with valid evidence", func(r *extensionprovenance.Record) {
			r.Verdict = extensionprovenance.Unsigned
		}, `expected "verified"`},
		{"unsigned without listing", func(r *extensionprovenance.Record) {
			r.Verdict, r.AttestationsListed = extensionprovenance.Unsigned, false
			r.Evidence, r.Identities = r.Evidence[:0], r.Identities[:0]
		}, `expected "unavailable"`},
		{"verified without identities", func(r *extensionprovenance.Record) {
			r.Identities = r.Identities[:0]
		}, "must have an identity"},
		{"identity without corresponding evidence", func(r *extensionprovenance.Record) {
			r.Identities[0].EvidenceDigest = r.PolicyDigest
		}, "requires corresponding valid evidence"},
		{"digest does not match data", func(r *extensionprovenance.Record) {
			r.Evidence[0].Data = []byte(`{"bundle":"different"}`)
		}, "digest does not match bundle data"},
		{"uppercase policy digest", func(r *extensionprovenance.Record) {
			r.PolicyDigest = "sha256:" + strings.Repeat("A", 64)
		}, "policyDigest"},
		{"valid evidence without data", func(r *extensionprovenance.Record) {
			r.Evidence[0].Data = nil
		}, "missing bundle data"},
		{"indeterminate evidence without data", func(r *extensionprovenance.Record) {
			r.Evidence[0].Class, r.Evidence[0].Data = extensionprovenance.Indeterminate, nil
			r.Verdict, r.Identities = extensionprovenance.Unavailable, r.Identities[:0]
		}, ""},
		{"wrong issuer", func(r *extensionprovenance.Record) {
			r.Identities[0].Issuer = "https://example.com"
		}, "released workflow signer"},
		{"wrong workflow ref", func(r *extensionprovenance.Record) {
			r.Identities[0].WorkflowRef = "https://example.com"
		}, "released workflow signer"},
		{"SHA pin disagrees with workflow revision", func(r *extensionprovenance.Record) {
			r.Identities[0].WorkflowRevision = strings.Repeat("a", 40)
		}, "released workflow signer"},
		{"tag pin agrees with workflow tag", func(r *extensionprovenance.Record) {
			identity := &r.Identities[0]
			base, _, _ := strings.Cut(identity.CertificateIdentity, "@")
			identity.CertificateIdentity = base + "@refs/tags/" + identity.WorkflowTag
			identity.WorkflowRef = identity.CertificateIdentity
		}, ""},
		{"tag pin disagrees with workflow tag", func(r *extensionprovenance.Record) {
			identity := &r.Identities[0]
			base, _, _ := strings.Cut(identity.CertificateIdentity, "@")
			identity.CertificateIdentity = base + "@refs/tags/extension-workflow/v2026.11.10"
			identity.WorkflowRef = identity.CertificateIdentity
		}, "released workflow signer"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			record, err := extensionprovenance.DecodeRecord(fixture(t, "record"), extensionrelease.ValidateRepository)
			if err != nil {
				t.Fatal(err)
			}
			tt.edit(&record)
			data, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			_, err = extensionprovenance.DecodeRecord(data, extensionrelease.ValidateRepository)
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("DecodeRecord() = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestRecordsOrdering(t *testing.T) {
	first, err := extensionprovenance.DecodeRecord(fixture(t, "record"), extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	second := first
	second.Repository = "ghcr.io/example/extensions/wireguard"

	for _, tt := range []struct {
		name    string
		records []extensionprovenance.Record
		valid   bool
	}{
		{"sorted", []extensionprovenance.Record{first, second}, true},
		{"reversed", []extensionprovenance.Record{second, first}, false},
		{"duplicate", []extensionprovenance.Record{first, first}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(extensionprovenance.Records{Records: tt.records})
			if err != nil {
				t.Fatal(err)
			}
			_, err = extensionprovenance.DecodeRecords(data, extensionrelease.ValidateRepository)
			if tt.valid && err != nil || !tt.valid && (err == nil || !strings.Contains(err.Error(), "ordered by unique repository")) {
				t.Fatalf("DecodeRecords() = %v, want valid = %t", err, tt.valid)
			}
		})
	}
}

func TestInherited(t *testing.T) {
	workstation, err := extensionprovenance.DecodeRecord(fixture(t, "record"), extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	if err := workstation.ValidateForAdmission(extensionrelease.ValidateRepository); err != nil {
		t.Fatal(err)
	}
	inherited := workstation
	inherited.Verdict, inherited.Writer.Role = extensionprovenance.Inherited, extensionprovenance.Node
	inherited.Evidence, inherited.Identities = inherited.Evidence[:0], inherited.Identities[:0]
	inherited.AttestationsListed = false

	data, err := json.Marshal(inherited)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := extensionprovenance.DecodeRecords(append(append([]byte(`{"records":[`), data...), []byte(`]}`)...), extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	if err := stored.Records[0].ValidateForAdmission(extensionrelease.ValidateRepository); err == nil {
		t.Fatal("accepted an inherited record in admission input")
	}

	for _, tt := range []struct {
		name string
		edit func(*extensionprovenance.Record)
	}{
		{"workstation inherited", func(r *extensionprovenance.Record) { r.Writer.Role = extensionprovenance.Workstation }},
		{"node verified", func(r *extensionprovenance.Record) { r.Verdict = extensionprovenance.Verified }},
		{"inherited evidence", func(r *extensionprovenance.Record) { r.Evidence = workstation.Evidence }},
		{"inherited identities", func(r *extensionprovenance.Record) { r.Identities = workstation.Identities }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			record := inherited
			tt.edit(&record)
			if err := record.Validate(extensionrelease.ValidateRepository); err == nil {
				t.Fatal("accepted an invalid inherited record")
			}
		})
	}
}
