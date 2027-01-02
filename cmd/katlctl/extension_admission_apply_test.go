package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	fixture "github.com/katl-dev/katl/internal/extensionprovenance/provenancetest"
	"github.com/katl-dev/katl/internal/extensionprovenance/verify"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// extensionRegistry serves fixture.Repository, whose tag "stable" is
// fixture.ManifestDigest, with at most one attestation.
type extensionRegistry struct {
	bundle    []byte
	referrers atomic.Int32
}

func (registry *extensionRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const mediaType = "application/vnd.dev.sigstore.bundle.v0.3+json"
	_, name, _ := strings.Cut(fixture.Repository, "/")
	prefix := "/v2/" + name + "/"
	version := specs.Versioned{SchemaVersion: 2}
	subject := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.Digest(fixture.ManifestDigest)}
	blob := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(registry.bundle), Size: int64(len(registry.bundle))}
	manifest := mustMarshal(ocispec.Manifest{
		Versioned: version, MediaType: ocispec.MediaTypeImageManifest, ArtifactType: mediaType,
		Subject: &subject, Config: ocispec.DescriptorEmptyJSON, Layers: []ocispec.Descriptor{blob},
	})
	referrer := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, ArtifactType: mediaType, Digest: digest.FromBytes(manifest), Size: int64(len(manifest))}
	switch r.URL.Path {
	case prefix + "manifests/stable":
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", fixture.ManifestDigest)
		w.Header().Set("Content-Length", strconv.Itoa(2))
	case prefix + "referrers/" + fixture.ManifestDigest:
		registry.referrers.Add(1)
		index := ocispec.Index{Versioned: version, MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{}}
		if registry.bundle != nil {
			index.Manifests = append(index.Manifests, referrer)
		}
		w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
		_, _ = w.Write(mustMarshal(index))
	case prefix + "manifests/" + referrer.Digest.String():
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		_, _ = w.Write(manifest)
	case prefix + "blobs/" + blob.Digest.String():
		_, _ = w.Write(registry.bundle)
	default:
		http.NotFound(w, r)
	}
}

func serveExtensionRegistry(t *testing.T, registry *extensionRegistry) {
	t.Helper()
	serveRegistry(t, registry)
}

// serveRegistry answers every registry request with registry.
func serveRegistry(t *testing.T, registry http.Handler) {
	t.Helper()
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	server := httptest.NewTLSServer(registry)
	t.Cleanup(server.Close)
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.InsecureSkipVerify = true
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	previous := extensionRegistryClient
	extensionRegistryClient = &http.Client{Transport: transport}
	t.Cleanup(func() { extensionRegistryClient = previous })
}

// withExtensionSelection selects the registry's extension on every node.
func withExtensionSelection(t *testing.T, source string) string {
	t.Helper()
	const defaults = "  defaults:\n"
	if !strings.Contains(source, defaults) {
		t.Fatalf("configuration has no defaults:\n%s", source)
	}
	return strings.Replace(source, defaults, defaults+"    systemExtensions:\n      - bundle: "+fixture.Repository+":stable\n", 1)
}

func writeExtensionClusterConfig(t *testing.T) string {
	t.Helper()
	path := writeClusterConfig(t)
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(withExtensionSelection(t, string(source))), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClusterApplyAdmitsExtensions(t *testing.T) {
	const tagged = fixture.Repository + ":stable"
	released := []string{}
	admitting := []string{"extension-admission/v1"}
	unsigned := func(t *testing.T) extensionprovenance.Record {
		record, _, err := verify.Admit(verify.TrustRoot{}, verify.Request{Repository: fixture.Repository, ManifestDigest: fixture.ManifestDigest, ReleasedTags: releasedFixtureTags},
			nil, true, extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "v2026.11.10"})
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
	for _, test := range []struct {
		name      string
		bundle    string
		kinds     []string
		held      bool
		running   string
		wantError string
		output    []string
		sent      string
		lists     int32
		required  bool
		holds     []extensionprovenance.Record
	}{
		{name: "invalid changes nothing", bundle: "bad-signature", kinds: admitting, wantError: "no node was changed", lists: 1},
		{name: "first apply pins", kinds: admitting, output: []string{"EXTENSIONS", "unsigned", fixture.ManifestDigest}, sent: tagged + "@" + fixture.ManifestDigest, lists: 1},
		{name: "repeat keeps what the node holds", kinds: admitting, held: true, running: tagged, output: []string{"unsigned (re-verified)"}, sent: tagged},
		// Tightening the policy judges the evidence the node retained again
		// and downloads no attestations.
		{name: "required admits retained verified evidence", kinds: admitting, required: true, holds: []extensionprovenance.Record{admitted(t, extensionprovenance.Policy{}, "valid")}, running: tagged, output: []string{"verified"}, sent: tagged},
		{name: "required refuses a retained unsigned verdict", kinds: admitting, required: true, holds: []extensionprovenance.Record{unsigned(t)}, running: tagged, wantError: "requires verified provenance", lists: 1},
		{name: "released agent is sent no records", kinds: released, output: []string{"not recorded: cp-1 runs a release without extension admission"}, sent: tagged + "@" + fixture.ManifestDigest, lists: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixtureLookups(t)
			registry := &extensionRegistry{}
			if test.bundle != "" {
				registry.bundle = admissionFixture(t, test.bundle)
			}
			serveExtensionRegistry(t, registry)
			fake := &fakeKatlcAgentClient{
				nodeStatus:     &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "generation-1", SupportedOperationKinds: test.kinds},
				validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live"},
				generation:     &agentapi.Generation{GenerationId: "generation-1", CommitState: "committed", HealthState: "healthy"},
				admissions:     &agentapi.ExtensionAdmissions{GenerationId: "generation-1", Records: admissionRecords(t)},
			}
			if test.held {
				fake.admissions.Records = admissionRecords(t, unsigned(t))
			}
			if test.holds != nil {
				fake.admissions.Records = admissionRecords(t, test.holds...)
			}
			if test.running != "" {
				fake.nodeStatus.SystemExtensions = []*agentapi.SystemExtensionStatus{{SubmittedReference: test.running, OciManifestDigest: fixture.ManifestDigest}}
			}
			installKatlcDial(t, nil, fake)

			var stdout bytes.Buffer
			config := writeExtensionClusterConfig(t)
			if test.required {
				requireProvenance(t, config)
			}
			err := run(context.Background(), []string{"cluster", "apply", "--config", config, "--plan"}, &stdout, io.Discard)
			if got := registry.referrers.Load(); got != test.lists {
				t.Errorf("referrers were listed %d times, want %d", got, test.lists)
			}
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("error = %v, want %q", err, test.wantError)
				}
				if fake.validateRequest != nil || len(fake.submitRequests) != 0 {
					t.Fatal("a refused selection reached the node")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range test.output {
				if !strings.Contains(stdout.String(), want) {
					t.Fatalf("output lacks %q:\n%s", want, &stdout)
				}
			}
			document := fake.validateRequest.GetConfigYaml()
			if !strings.Contains(document, "bundle: "+test.sent+"\n") {
				t.Fatalf("node is not sent %s:\n%s", test.sent, document)
			}
			if test.required && !strings.Contains(document, `"verdict": "verified"`) {
				t.Fatalf("node is not sent a verified record:\n%s", document)
			}
			if got := strings.Contains(document, "systemExtensionAdmissions"); got != (test.sent != "" && len(test.kinds) != 0) {
				t.Fatalf("records sent = %v:\n%s", got, document)
			}
		})
	}
}

// Inspection commits nothing to a node, so a required policy does not refuse a
// selection it has not admitted.
func TestConfigInspectionUnderRequiredProvenance(t *testing.T) {
	serveRegistry(t, exportedBundle(t, "driver"))
	config := writeExtensionClusterConfig(t)
	requireProvenance(t, config)

	for _, args := range [][]string{{"config", "resolve", config}, {"config", "diff", config, config}} {
		if err := run(t.Context(), args, io.Discard, io.Discard); err != nil {
			t.Errorf("%s %s error = %v", args[0], args[1], err)
		}
	}
}

// A bundle compiled before the policy was enforced is inventory to a command
// that sends nothing, and refused by one that does.
func TestBundleInputUnderRequiredProvenance(t *testing.T) {
	serveRegistry(t, exportedBundle(t, "driver"))
	config := writeExtensionClusterConfig(t)
	requireProvenance(t, config)
	archive, _, err := configbundle.BuildArchive(configbundle.BuildRequest{SourcePath: config, ResolveSystemExtension: fetchExtension})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "cluster.katlcfg")
	if err := os.WriteFile(path, archive, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := loadNodeConfiguration(t.Context(), path, configbundle.PlanningInputs{}, nil); err != nil {
		t.Fatalf("inventory read error = %v", err)
	}
	_, err = loadNodeConfiguration(t.Context(), path, configbundle.PlanningInputs{}, newExtensionAdmitter(t.Context(), io.Discard, nil))
	if err == nil || !strings.Contains(err.Error(), "requires verified provenance") {
		t.Fatalf("send error = %v, want a refusal", err)
	}
}

func requireProvenance(t *testing.T, path string) {
	t.Helper()
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const defaults = "  defaults:\n"
	required := strings.Replace(string(source), defaults, "  systemExtensionPolicy:\n    provenance: required\n"+defaults, 1)
	if err := os.WriteFile(path, []byte(required), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustMarshal(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}

func TestNodeUpgradeRefusesInvalidExtensionBeforeStaging(t *testing.T) {
	fixtureLookups(t)
	serveExtensionRegistry(t, &extensionRegistry{bundle: admissionFixture(t, "bad-signature")})
	fake := readyHostUpgradeClient()
	fake.nodeStatus.InventoryNodeName = "cp-1"
	fake.nodeStatus.SupportedOperationKinds = append(fake.nodeStatus.SupportedOperationKinds, "host-upgrade-handoff")
	installKatlcDial(t, nil, fake)

	err := run(context.Background(), []string{
		"node", "upgrade", "cp-1", "--version", "2026.7.0-dev.13",
		"--config", writeExtensionClusterConfig(t), "--apply-config",
	}, io.Discard, io.Discard)

	if err == nil || !strings.Contains(err.Error(), "no node was changed") {
		t.Fatalf("error = %v, want a refusal", err)
	}
	if len(fake.submitRequests) != 0 || len(fake.stageArtifact) != 0 {
		t.Fatalf("a refused upgrade reached the node: %d operations", len(fake.submitRequests))
	}
}
