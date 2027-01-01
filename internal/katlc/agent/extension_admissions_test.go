package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/generation/generationtest"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestGetExtensionAdmissions(t *testing.T) {
	// The evidence is neither text nor compact JSON, so any re-encoding of it shows.
	evidence := []byte("{ \"bundle\": 1 }\n\x00\xff")
	admissions := []extensionprovenance.Record{
		{
			Repository:         "ghcr.io/example/extensions/netbird",
			OCIManifestDigest:  "sha256:" + strings.Repeat("c", 64),
			PolicyDigest:       "sha256:" + strings.Repeat("b", 64),
			Verdict:            extensionprovenance.Unavailable,
			Writer:             extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "2026.11.10"},
			AttestationsListed: true,
			Identities:         []extensionprovenance.Identity{},
			Evidence: []extensionprovenance.Evidence{{
				Digest:    "sha256:" + testSHA(evidence),
				MediaType: "application/vnd.dev.sigstore.bundle.v0.3+json",
				Class:     extensionprovenance.Indeterminate,
				Data:      evidence,
			}},
			Reason: "the signature could not be checked",
		},
		{
			Repository:        "ghcr.io/example/extensions/tailscale",
			OCIManifestDigest: "sha256:" + strings.Repeat("a", 64),
			PolicyDigest:      "sha256:" + strings.Repeat("b", 64),
			Verdict:           extensionprovenance.Inherited,
			Writer:            extensionprovenance.Writer{Role: extensionprovenance.Node, KatlVersion: "2026.11.10"},
			Identities:        []extensionprovenance.Identity{},
			Evidence:          []extensionprovenance.Evidence{},
		},
	}
	withAdmissions := &generation.ExtensionRecords{Admissions: admissions}

	for _, test := range []struct {
		name string
		// records is what generation-0 is written with; nil is a writer that
		// predates extension records.
		records *generation.ExtensionRecords
		damage  func(t *testing.T, root, dir string)
		id      string
		want    []extensionprovenance.Record
		code    codes.Code
		message string
	}{
		{name: "current generation", records: withAdmissions, want: admissions},
		{name: "named generation", records: withAdmissions, id: "generation-0", want: admissions},
		{name: "writer predates extension records", id: "generation-0"},
		{name: "extension records without admissions", records: &generation.ExtensionRecords{}, id: "generation-0"},
		{name: "missing generation", records: withAdmissions, id: "generation-9", code: codes.NotFound, message: "does not exist"},
		{
			name: "removed extension records", records: withAdmissions, id: "generation-0", code: codes.DataLoss, message: "extensions.json is missing",
			damage: func(t *testing.T, _, dir string) {
				if err := os.Remove(filepath.Join(dir, "extensions.json")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "extension records of another spec", records: withAdmissions, id: "generation-0", code: codes.DataLoss, message: "specDigest",
			damage: func(t *testing.T, _, dir string) {
				editExtensionRecords(t, dir, func(envelope map[string]any) {
					envelope["payload"].(map[string]any)["specDigest"] = "sha256:" + strings.Repeat("d", 64)
				})
			},
		},
		{
			name: "extension records from a newer release", records: withAdmissions, id: "generation-0", code: codes.FailedPrecondition, message: "newer release",
			damage: func(t *testing.T, _, dir string) {
				editExtensionRecords(t, dir, func(envelope map[string]any) { envelope["recordVersion"] = 3 })
			},
		},
		{
			name: "unreadable spec", records: withAdmissions, id: "generation-0", code: codes.Internal, message: "read extension records",
			damage: func(t *testing.T, _, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "spec.json"), []byte("{"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unresolved current generation", records: withAdmissions, code: codes.FailedPrecondition, message: "resolve current generation",
			damage: func(t *testing.T, root, _ string) {
				path, err := generation.BootSelectionPath(root)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			},
		},
		{name: "parent id", id: "../generation-0", code: codes.InvalidArgument},
		{name: "nested id", id: "generation-0/x", code: codes.InvalidArgument},
		{name: "directory id", id: ".", code: codes.InvalidArgument},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newTestServer(t)
			writeCleanGenerationZeroState(t, server.Root)
			dir := rewriteGenerationZero(t, server.Root, test.records)
			if test.damage != nil {
				test.damage(t, server.Root, dir)
			}

			got, err := server.GetExtensionAdmissions(t.Context(), &agentapi.GetExtensionAdmissionsRequest{GenerationId: test.id})

			if test.code != codes.OK {
				if status.Code(err) != test.code || !strings.Contains(status.Convert(err).Message(), test.message) {
					t.Fatalf("error = %v, want %s containing %q", err, test.code, test.message)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.GetGenerationId() != "generation-0" {
				t.Fatalf("generation = %q, want generation-0", got.GetGenerationId())
			}
			records, err := extensionprovenance.DecodeRecords(got.GetRecords(), extensionrelease.ValidateRepository)
			if err != nil {
				t.Fatalf("decode %s: %v", got.GetRecords(), err)
			}
			if len(records.Records) != len(test.want) || len(test.want) > 0 && !reflect.DeepEqual(records.Records, test.want) {
				t.Fatalf("records = %+v, want %+v", records.Records, test.want)
			}
		})
	}
}

// rewriteGenerationZero replaces generation-0 with one holding the given
// extension records, since a published generation cannot gain them, and returns
// its directory.
func rewriteGenerationZero(t *testing.T, root string, records *generation.ExtensionRecords) string {
	t.Helper()
	spec, state, err := generation.ReadGeneration(root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := generation.GenerationDir(root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	var written generation.ExtensionRecords
	if records != nil {
		written = *records
	}
	if err := generation.WriteGeneration(root, spec, state, written); err != nil {
		t.Fatal(err)
	}
	if records == nil {
		generationtest.PredateAttachments(t, dir)
	}
	return dir
}

func editExtensionRecords(t *testing.T, dir string, edit func(envelope map[string]any)) {
	t.Helper()
	path := filepath.Join(dir, "extensions.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatal(err)
	}
	edit(envelope)
	if data, err = json.Marshal(envelope); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
