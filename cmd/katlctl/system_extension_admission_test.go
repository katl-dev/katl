package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	fixture "github.com/katl-dev/katl/internal/extensionprovenance/provenancetest"
	"github.com/katl-dev/katl/internal/extensionprovenance/verify"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/opencontainers/go-digest"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const admissionFixtureDir = "../../internal/extensionprovenance/verify/testdata"

func admissionFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(admissionFixtureDir, name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func fixtureLookups(t *testing.T) {
	t.Helper()
	material, err := root.NewTrustedRootFromJSON(admissionFixture(t, "trusted-root"))
	if err != nil {
		t.Fatal(err)
	}
	previous := extensionAdmissionLookups
	extensionAdmissionLookups = func(context.Context) verify.Lookups {
		return verify.Lookups{
			TrustRoot: func() verify.TrustRoot { return verify.TrustRoot{Material: material, Current: true} },
			ReleasedTags: func() (map[string]string, error) {
				return map[string]string{"extension-workflow/v2026.11.9": fixture.ReleasedCommit}, nil
			},
		}
	}
	t.Cleanup(func() { extensionAdmissionLookups = previous })
}

// admitted classifies a fixture attestation the way the workstation does when
// it admits an extension.
func admitted(t *testing.T, policy extensionprovenance.Policy, name string) extensionprovenance.Record {
	t.Helper()
	material, err := root.NewTrustedRootFromJSON(admissionFixture(t, "trusted-root"))
	if err != nil {
		t.Fatal(err)
	}
	data := admissionFixture(t, name)
	mediaType, err := bundle.MediaTypeString("0.3")
	if err != nil {
		t.Fatal(err)
	}
	request := verify.Request{Repository: fixture.Repository, ManifestDigest: fixture.ManifestDigest, Policy: policy}
	record, _, err := verify.Admit(verify.TrustRoot{Material: material, Current: true}, request,
		[]verify.Attestation{{Digest: digest.FromBytes(data).String(), MediaType: mediaType, Data: data}}, true,
		extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "v2026.11.10"})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func admissionRecords(t *testing.T, records ...extensionprovenance.Record) []byte {
	t.Helper()
	data, err := json.Marshal(extensionprovenance.NewRecords(records))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func tailscaleStatus() *agentapi.NodeStatus {
	return &agentapi.NodeStatus{
		CurrentGenerationId: "generation-3",
		SystemExtensions: []*agentapi.SystemExtensionStatus{
			{Name: "tailscale", ActivationState: "active", SubmittedReference: fixture.Repository + ":1.80.0", OciManifestDigest: fixture.ManifestDigest},
			{Name: "release-owned", ActivationState: "active"},
		},
	}
}

func TestSystemExtensionStatusReverifiesAdmissions(t *testing.T) {
	fixtureLookups(t)
	good := admitted(t, extensionprovenance.Policy{}, "valid")
	if good.Verdict != extensionprovenance.Verified {
		t.Fatalf("fixture verdict = %s, want verified", good.Verdict)
	}
	required := extensionprovenance.Policy{Provenance: extensionprovenance.Required}
	requiredConfig := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(requiredConfig, []byte(strings.Join([]string{
		"apiVersion: config.katl.dev/v1alpha1", "kind: ClusterConfig", "metadata:", "  name: lab", "spec:",
		"  managementAuthentication: trusted-network", "  systemExtensionPolicy:", "    provenance: required",
		"  kubernetes:", "    version: v1.36.1", "  defaults:", "    install:", "      systemDisk:", "        minSizeMiB: 32768",
		"  nodes:", "    - name: cp-1", "      controlPlane: true", "      management:", "        address: 10.0.0.11",
		"      install:", "        systemDisk:", "          byID: /dev/disk/by-id/ata-cp-1", "",
	}, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}

	policyDigest := func(t *testing.T) string {
		t.Helper()
		got, err := required.Digest(func(string) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// A bundle the node stores under another policy digest.
	otherPolicy := good
	otherPolicy.PolicyDigest = policyDigest(t)
	// Evidence replaced by an attestation that fails verification, under a
	// digest that matches its bytes, so the record is internally consistent.
	badEvidence := admissionFixture(t, "bad-signature")
	swapped := good
	swapped.Evidence = []extensionprovenance.Evidence{{Digest: digest.FromBytes(badEvidence).String(), MediaType: good.Evidence[0].MediaType, Class: extensionprovenance.Valid, Data: badEvidence}}
	swapped.Identities = []extensionprovenance.Identity{good.Identities[0]}
	swapped.Identities[0].EvidenceDigest = swapped.Evidence[0].Digest

	for _, test := range []struct {
		name    string
		records []byte
		args    []string
		want    []string
		notWant []string
	}{
		{
			name: "good record", records: admissionRecords(t, good),
			want:    []string{"verified", "re-verified on this workstation"},
			notWant: []string{"does not re-verify"},
		},
		{
			name: "changed policy digest", records: admissionRecords(t, otherPolicy),
			want:    []string{"verified", "does not re-verify", "admitted under policy " + otherPolicy.PolicyDigest, "no --config was given"},
			notWant: []string{"re-verified on this workstation"},
		},
		{
			name: "changed evidence", records: admissionRecords(t, swapped),
			want:    []string{"does not re-verify", "now gives verdict invalid"},
			notWant: []string{"re-verified on this workstation", "no --config was given"},
		},
		{
			name: "policy from config", records: admissionRecords(t, admitted(t, required, "valid")),
			args:    []string{"--config", requiredConfig},
			want:    []string{"re-verified on this workstation"},
			notWant: []string{"does not re-verify"},
		},
		{
			name: "default policy against a required-policy record", records: admissionRecords(t, admitted(t, required, "valid")),
			want:    []string{"does not re-verify", "no --config was given"},
			notWant: []string{"re-verified on this workstation"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeKatlcAgentClient{nodeStatus: tailscaleStatus(), admissions: &agentapi.ExtensionAdmissions{GenerationId: "generation-3", Records: test.records}}
			installKatlcDial(t, nil, client)
			var out bytes.Buffer
			args := append([]string{"system-extension", "status", "--endpoint", "192.0.2.1"}, test.args...)
			if err := run(context.Background(), args, &out, io.Discard); err != nil {
				t.Fatalf("status = %v, want success: %s", err, &out)
			}
			for _, want := range test.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output missing %q:\n%s", want, &out)
				}
			}
			for _, unwanted := range test.notWant {
				if strings.Contains(out.String(), unwanted) {
					t.Errorf("output has %q:\n%s", unwanted, &out)
				}
			}
			if got := client.admissionsRequest.GetGenerationId(); got != "generation-3" {
				t.Errorf("admissions requested for generation %q, want the node's current generation-3", got)
			}
		})
	}
}

func TestSystemExtensionStatusAdmissionJSON(t *testing.T) {
	fixtureLookups(t)
	good := admitted(t, extensionprovenance.Policy{}, "valid")
	tampered := good
	tampered.PolicyDigest = "sha256:" + strings.Repeat("0", 64)
	for _, test := range []struct {
		name       string
		record     extensionprovenance.Record
		reverified bool
	}{{"verifies", good, true}, {"does not verify", tampered, false}} {
		t.Run(test.name, func(t *testing.T) {
			installKatlcDial(t, nil, &fakeKatlcAgentClient{nodeStatus: tailscaleStatus(), admissions: &agentapi.ExtensionAdmissions{Records: admissionRecords(t, test.record)}})
			var out bytes.Buffer
			if err := run(context.Background(), []string{"system-extension", "status", "--endpoint", "192.0.2.1", "--output", "json"}, &out, io.Discard); err != nil {
				t.Fatal(err)
			}
			var report struct {
				Admissions map[string]struct {
					Verdict    string
					Reverified bool
					Reason     string
				}
			}
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			got, ok := report.Admissions["tailscale"]
			if !ok || len(report.Admissions) != 1 || got.Verdict != "verified" || got.Reverified != test.reverified || (got.Reason == "") == !test.reverified {
				t.Fatalf("admissions = %+v, want only tailscale, verdict verified, reverified %t", report.Admissions, test.reverified)
			}
		})
	}
}

func TestSystemExtensionStatusWithoutAdmissions(t *testing.T) {
	for _, test := range []struct {
		name    string
		records string
		err     error
		// note is what status says about the node's records; empty means nothing.
		note  string
		fails bool
	}{
		{name: "empty records", records: `{"records":[]}`},
		{name: "older node", err: grpcstatus.Error(codes.Unimplemented, "unknown method"), note: "does not report extension admissions; upgrade"},
		{name: "damaged records", err: grpcstatus.Error(codes.DataLoss, "extensions.json is missing"), note: "stored admission records cannot be re-verified: extensions.json is missing"},
		{name: "records from a newer release", err: grpcstatus.Error(codes.FailedPrecondition, "a newer release wrote the records"), note: "stored admission records cannot be re-verified: a newer release wrote the records"},
		{name: "unreadable answer", records: `{}`, note: "returned extension admission records that cannot be read"},
		{name: "missing generation", err: grpcstatus.Error(codes.NotFound, "generation generation-3 does not exist"), fails: true},
		{name: "rejected request", err: grpcstatus.Error(codes.InvalidArgument, "bad generation id"), fails: true},
		{name: "node failure", err: grpcstatus.Error(codes.Internal, "disk failure"), fails: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeKatlcAgentClient{nodeStatus: tailscaleStatus(), admissionsErr: test.err}
			if test.records != "" {
				client.admissions = &agentapi.ExtensionAdmissions{GenerationId: "generation-3", Records: []byte(test.records)}
			}
			installKatlcDial(t, nil, client)
			var out bytes.Buffer
			err := run(context.Background(), []string{"system-extension", "status", "--endpoint", "192.0.2.1"}, &out, io.Discard)

			if test.fails {
				if err == nil || !strings.Contains(err.Error(), "read extension admissions") {
					t.Fatalf("status error = %v, want a read failure", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("status = %v, want success without admissions", err)
			}
			if noted := strings.Contains(out.String(), "Extension admissions:"); noted != (test.note != "") || !strings.Contains(out.String(), test.note) {
				t.Fatalf("output = %s, want note %q", &out, test.note)
			}
			var row []string
			for _, line := range strings.Split(out.String(), "\n") {
				if fields := strings.Fields(line); len(fields) > 0 && fields[0] == "tailscale" {
					row = fields
				}
			}
			if !slices.Contains(row, "-") {
				t.Fatalf("output = %s, want tailscale with admission -", &out)
			}
		})
	}
}
