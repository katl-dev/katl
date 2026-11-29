package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

func releasedFixtureTags() (map[string]string, error) {
	return map[string]string{"extension-workflow/v2026.11.9": fixture.ReleasedCommit}, nil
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
			TrustRoot:    func() verify.TrustRoot { return verify.TrustRoot{Material: material, Current: true} },
			ReleasedTags: releasedFixtureTags,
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
	request := verify.Request{Repository: fixture.Repository, ManifestDigest: fixture.ManifestDigest, Policy: policy, ReleasedTags: releasedFixtureTags}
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

// inheritedRecord is the record a node writes for a bundle it carries over from
// the installed release.
func inheritedRecord(policyDigest string) extensionprovenance.Record {
	return extensionprovenance.Record{
		Repository: fixture.Repository, OCIManifestDigest: fixture.ManifestDigest, PolicyDigest: policyDigest,
		Verdict:    extensionprovenance.Inherited,
		Writer:     extensionprovenance.Writer{Role: extensionprovenance.Node, KatlVersion: "v2026.11.10"},
		Identities: []extensionprovenance.Identity{}, Evidence: []extensionprovenance.Evidence{},
	}
}

func tailscaleStatus() *agentapi.NodeStatus {
	return &agentapi.NodeStatus{
		CurrentGenerationId: "generation-3",
		SystemExtensions: []*agentapi.SystemExtensionStatus{
			{Name: "tailscale", ActivationState: "active", SubmittedReference: fixture.Repository + ":1.80.0", OciManifestDigest: fixture.ManifestDigest, ObservedGenerationId: "generation-3", DesiredGenerationId: "generation-3"},
			{Name: "release-owned", ActivationState: "active", ObservedGenerationId: "generation-3", DesiredGenerationId: "generation-3"},
		},
	}
}

// writeExtensionPolicyConfig writes a ClusterConfig whose extension policy has
// the given provenance requirement, and returns its path.
func writeExtensionPolicyConfig(t *testing.T, provenance extensionprovenance.Provenance) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(path, []byte(strings.Join([]string{
		"apiVersion: config.katl.dev/v1alpha1", "kind: ClusterConfig", "metadata:", "  name: lab", "spec:",
		"  managementAuthentication: trusted-network", "  systemExtensionPolicy:", "    provenance: " + string(provenance),
		"  kubernetes:", "    version: v1.36.1", "  defaults:", "    install:", "      systemDisk:", "        minSizeMiB: 32768",
		"  nodes:", "    - name: cp-1", "      controlPlane: true", "      management:", "        address: 10.0.0.11",
		"      install:", "        systemDisk:", "          byID: /dev/disk/by-id/ata-cp-1", "",
	}, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSystemExtensionStatusReverifiesAdmissions(t *testing.T) {
	fixtureLookups(t)
	good := admitted(t, extensionprovenance.Policy{}, "valid")
	if good.Verdict != extensionprovenance.Verified {
		t.Fatalf("fixture verdict = %s, want verified", good.Verdict)
	}
	required := extensionprovenance.Policy{Provenance: extensionprovenance.Required}
	requiredConfig := writeExtensionPolicyConfig(t, extensionprovenance.Required)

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
			want:    []string{"verified", "re-verified on this workstation", "Extension policy: no --config was given, so the default policy was assumed"},
			notWant: []string{"does not re-verify"},
		},
		{
			name: "changed policy digest", records: admissionRecords(t, otherPolicy),
			want:    []string{"verified", "does not re-verify", "admitted under policy " + otherPolicy.PolicyDigest, "Extension policy: no --config", "; no --config was given"},
			notWant: []string{"re-verified on this workstation"},
		},
		{
			name: "changed evidence", records: admissionRecords(t, swapped),
			want:    []string{"does not re-verify", "now gives verdict invalid", "Extension policy: no --config"},
			notWant: []string{"re-verified on this workstation", "; no --config was given"},
		},
		{
			name: "policy from config", records: admissionRecords(t, admitted(t, required, "valid")),
			args:    []string{"--config", requiredConfig},
			want:    []string{"re-verified on this workstation"},
			notWant: []string{"does not re-verify", "no --config"},
		},
		{
			name: "default policy against a required-policy record", records: admissionRecords(t, admitted(t, required, "valid")),
			want:    []string{"does not re-verify", "; no --config was given"},
			notWant: []string{"re-verified on this workstation"},
		},
		{
			name: "inherited record", records: admissionRecords(t, inheritedRecord(good.PolicyDigest)),
			want:    []string{"inherited from the installed release"},
			notWant: []string{"does not re-verify", "re-verified on this workstation", "no --config"},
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
	config := writeExtensionPolicyConfig(t, extensionprovenance.Report)
	for _, test := range []struct {
		name       string
		record     extensionprovenance.Record
		args       []string
		reverified bool
		assumed    bool
	}{
		{name: "verifies", record: good, reverified: true, assumed: true},
		{name: "does not verify", record: tampered, assumed: true},
		{name: "policy from config", record: good, args: []string{"--config", config}, reverified: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			installKatlcDial(t, nil, &fakeKatlcAgentClient{nodeStatus: tailscaleStatus(), admissions: &agentapi.ExtensionAdmissions{Records: admissionRecords(t, test.record)}})
			var out bytes.Buffer
			args := append([]string{"system-extension", "status", "--endpoint", "192.0.2.1", "--output", "json"}, test.args...)
			if err := run(context.Background(), args, &out, io.Discard); err != nil {
				t.Fatal(err)
			}
			var report struct {
				DefaultPolicyAssumed bool
				Admissions           map[string]struct {
					Verdict    string
					Reverified bool
					Reason     string
				}
			}
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			if report.DefaultPolicyAssumed != test.assumed {
				t.Errorf("defaultPolicyAssumed = %t, want %t", report.DefaultPolicyAssumed, test.assumed)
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
			// The note explains every missing admission; without one, each row does.
			if explained := strings.Contains(out.String(), "none; current generation generation-3 has no record"); explained != (test.note == "") {
				t.Errorf("missing admission explained per row = %t, want %t:\n%s", explained, test.note == "", &out)
			}
			if strings.Contains(out.String(), "Extension policy:") {
				t.Errorf("output names an assumed policy although nothing was re-verified:\n%s", &out)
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

func TestSystemExtensionStatusExplainsMissingAdmission(t *testing.T) {
	fixtureLookups(t)
	good := admitted(t, extensionprovenance.Policy{}, "valid")
	unrecorded := "sha256:" + strings.Repeat("e", 64)
	for _, test := range []struct {
		name      string
		extension *agentapi.SystemExtensionStatus
		want      string
	}{
		{
			name: "bundle changed in the staged generation",
			extension: &agentapi.SystemExtensionStatus{
				SubmittedReference: fixture.Repository + ":1.82.0", OciManifestDigest: unrecorded,
				ObservedGenerationId: "generation-3", DesiredGenerationId: "generation-4", RebootRequired: true,
			},
			want: "none; current generation generation-3 has no record for the staged bundle; status shows the records of generation generation-4 once the node boots it",
		},
		{
			name:      "removed in the staged generation",
			extension: &agentapi.SystemExtensionStatus{ObservedGenerationId: "generation-3", DesiredGenerationId: "generation-4", RebootRequired: true},
			want:      "none; staged generation generation-4 does not select this extension",
		},
		{
			name: "current generation without a record",
			extension: &agentapi.SystemExtensionStatus{
				SubmittedReference: fixture.Repository + ":1.82.0", OciManifestDigest: unrecorded,
				ObservedGenerationId: "generation-3", DesiredGenerationId: "generation-3",
			},
			want: "none; current generation generation-3 has no record for this extension",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			status := tailscaleStatus()
			test.extension.Name = "netbird"
			status.SystemExtensions = []*agentapi.SystemExtensionStatus{status.SystemExtensions[0], test.extension}
			installKatlcDial(t, nil, &fakeKatlcAgentClient{nodeStatus: status, admissions: &agentapi.ExtensionAdmissions{GenerationId: "generation-3", Records: admissionRecords(t, good)}})
			var out bytes.Buffer
			if err := run(context.Background(), []string{"system-extension", "status", "--endpoint", "192.0.2.1"}, &out, io.Discard); err != nil {
				t.Fatal(err)
			}
			if strings.Count(out.String(), "none;") != 1 || !strings.Contains(out.String(), test.want) {
				t.Fatalf("output = %s, want only netbird explained as %q", &out, test.want)
			}
		})
	}
}

func TestSystemExtensionStatusFailOnReverificationFailure(t *testing.T) {
	fixtureLookups(t)
	good := admitted(t, extensionprovenance.Policy{}, "valid")
	stale := good
	stale.PolicyDigest = "sha256:" + strings.Repeat("0", 64)
	// Records are ordered by repository, so this one sorts after tailscale's.
	otherStale := stale
	otherStale.Repository = fixture.Repository + "-netbird"
	netbird := &agentapi.SystemExtensionStatus{
		Name: "netbird", ActivationState: "active", SubmittedReference: otherStale.Repository + ":1.82.0", OciManifestDigest: otherStale.OCIManifestDigest,
		ObservedGenerationId: "generation-3", DesiredGenerationId: "generation-3",
	}
	for _, test := range []struct {
		name    string
		records []byte
		err     error
		// failure is what the command's error says; empty means it succeeds.
		failure string
		unnamed string
	}{
		{name: "re-verifies", records: admissionRecords(t, good)},
		{name: "does not re-verify", records: admissionRecords(t, stale), failure: "do not re-verify for tailscale;"},
		{name: "one of two does not re-verify", records: admissionRecords(t, good, otherStale), failure: "do not re-verify for netbird;", unnamed: "tailscale"},
		{name: "inherited", records: admissionRecords(t, inheritedRecord(good.PolicyDigest))},
		{name: "no records", records: []byte(`{"records":[]}`)},
		{name: "damaged records", err: grpcstatus.Error(codes.DataLoss, "extensions.json is missing"), failure: "were not re-verified: node 192.0.2.1:9443's stored admission records cannot be re-verified: extensions.json is missing"},
		{name: "older node", err: grpcstatus.Error(codes.Unimplemented, "unknown method"), failure: "were not re-verified: node 192.0.2.1:9443's release does not report extension admissions"},
		{name: "unreadable answer", records: []byte(`{}`), failure: "were not re-verified: node 192.0.2.1:9443 returned extension admission records that cannot be read"},
	} {
		for _, output := range []string{"text", "json"} {
			t.Run(test.name+" "+output, func(t *testing.T) {
				status := tailscaleStatus()
				status.SystemExtensions = append(status.SystemExtensions, netbird)
				client := &fakeKatlcAgentClient{nodeStatus: status, admissionsErr: test.err}
				if test.records != nil {
					client.admissions = &agentapi.ExtensionAdmissions{GenerationId: "generation-3", Records: test.records}
				}
				installKatlcDial(t, nil, client)
				var out bytes.Buffer
				err := run(context.Background(), []string{"system-extension", "status", "--endpoint", "192.0.2.1", "--fail-on-reverification-failure", "--output", output}, &out, io.Discard)

				if test.failure == "" {
					if err != nil {
						t.Fatalf("status = %v, want success", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), test.failure) || test.unnamed != "" && strings.Contains(err.Error(), test.unnamed) {
					t.Fatalf("status error = %v, want %q without %q", err, test.failure, test.unnamed)
				}
				// The report is complete whether or not the command fails.
				if output == "json" && !json.Valid(out.Bytes()) {
					t.Fatalf("output is not a JSON document:\n%s", &out)
				}
				if !strings.Contains(out.String(), "netbird") {
					t.Fatalf("output has no report:\n%s", &out)
				}
			})
		}
	}
}

func TestSystemExtensionStatusLooksUpTrustOncePerRun(t *testing.T) {
	// Its signer is named by commit, so verifying it needs both lookups.
	good := admitted(t, extensionprovenance.Policy{}, "workflow-sha-released")
	if good.Verdict != extensionprovenance.Verified {
		t.Fatalf("fixture verdict = %s, want verified", good.Verdict)
	}
	material, err := root.NewTrustedRootFromJSON(admissionFixture(t, "trusted-root"))
	if err != nil {
		t.Fatal(err)
	}
	// Two extensions whose records each need verifying.
	status := tailscaleStatus()
	status.SystemExtensions = append(status.SystemExtensions, &agentapi.SystemExtensionStatus{
		Name: "tailscale-too", SubmittedReference: fixture.Repository + ":1.80.0", OciManifestDigest: fixture.ManifestDigest,
		ObservedGenerationId: "generation-3", DesiredGenerationId: "generation-3",
	})
	for _, test := range []struct {
		name    string
		record  extensionprovenance.Record
		tagsErr error
		lookups int
		outcome string
	}{
		{name: "reachable", record: good, lookups: 1, outcome: "re-verified on this workstation"},
		{name: "release tags unreachable", record: good, tagsErr: errors.New("no route to host"), lookups: 1, outcome: "does not re-verify"},
		{name: "nothing to verify", record: inheritedRecord(good.PolicyDigest), outcome: "inherited from the installed release"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var trustRoots, releasedTags int
			previous := extensionAdmissionLookups
			extensionAdmissionLookups = func(context.Context) verify.Lookups {
				return verify.Lookups{
					TrustRoot: func() verify.TrustRoot {
						trustRoots++
						return verify.TrustRoot{Material: material, Current: true}
					},
					ReleasedTags: func() (map[string]string, error) {
						releasedTags++
						if test.tagsErr != nil {
							return nil, test.tagsErr
						}
						return releasedFixtureTags()
					},
				}
			}
			t.Cleanup(func() { extensionAdmissionLookups = previous })
			installKatlcDial(t, nil, &fakeKatlcAgentClient{nodeStatus: status, admissions: &agentapi.ExtensionAdmissions{GenerationId: "generation-3", Records: admissionRecords(t, test.record)}})

			// A later run looks them up again.
			for runs := 1; runs <= 2; runs++ {
				var out bytes.Buffer
				if err := run(context.Background(), []string{"system-extension", "status", "--endpoint", "192.0.2.1"}, &out, io.Discard); err != nil {
					t.Fatal(err)
				}
				if got := strings.Count(out.String(), test.outcome); got != 2 {
					t.Fatalf("%d admissions report %q, want 2:\n%s", got, test.outcome, &out)
				}
				if trustRoots != runs*test.lookups || releasedTags != runs*test.lookups {
					t.Fatalf("after %d runs: trust root looked up %d times and release tags %d times, want %d each", runs, trustRoots, releasedTags, runs*test.lookups)
				}
			}
		})
	}
}
