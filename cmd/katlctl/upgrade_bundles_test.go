package main

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	fixture "github.com/katl-dev/katl/internal/extensionprovenance/provenancetest"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"gopkg.in/yaml.v3"
)

// bundleRegistry serves one unsigned extension bundle under the tag "stable".
type bundleRegistry struct {
	manifest  []byte
	digest    string
	blobs     map[string][]byte
	downloads atomic.Int32
}

func newBundleRegistry(t *testing.T) *bundleRegistry {
	t.Helper()
	config, layer := []byte(`{"name":"driver"}`), []byte("driver image bytes")
	descriptor := payloadbundle.Descriptor{
		Role: "sysext", MediaType: "application/octet-stream", Digest: digest.FromBytes(layer).String(),
		SizeBytes: int64(len(layer)), FileName: "driver.raw",
	}
	packed, err := payloadbundle.Pack(t.Context(), payloadbundle.PackRequest{
		ArtifactType:    systemextensionbundle.ArtifactType,
		ConfigMediaType: systemextensionbundle.ConfigMediaType,
		Config:          config,
		Blobs:           []payloadbundle.Blob{{Descriptor: descriptor, Data: layer}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &bundleRegistry{
		manifest: packed.Manifest,
		digest:   packed.ManifestDigest,
		blobs:    map[string][]byte{digest.FromBytes(config).String(): config, descriptor.Digest: layer},
	}
}

func (registry *bundleRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, name, _ := strings.Cut(fixture.Repository, "/")
	prefix := "/v2/" + name + "/"
	switch path := strings.TrimPrefix(r.URL.Path, prefix); {
	case path == "manifests/stable" || path == "manifests/"+registry.digest:
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", registry.digest)
		w.Header().Set("Content-Length", strconv.Itoa(len(registry.manifest)))
		_, _ = w.Write(registry.manifest)
	case path == "referrers/"+registry.digest:
		w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
		_, _ = io.WriteString(w, `{"schemaVersion":2,"mediaType":"`+ocispec.MediaTypeImageIndex+`","manifests":[]}`)
	case registry.blobs[strings.TrimPrefix(path, "blobs/")] != nil:
		data := registry.blobs[strings.TrimPrefix(path, "blobs/")]
		registry.downloads.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	default:
		http.NotFound(w, r)
	}
}

// sentBundles is the wire form of spec.systemExtensionBundles.
func sentBundles(t *testing.T, document string) map[string]payloadbundle.Supplied {
	t.Helper()
	var change struct {
		Spec struct {
			Bundles []struct {
				Reference string
				Manifest  string
				Blobs     []struct{ Digest, Data string }
			} `yaml:"systemExtensionBundles"`
		}
	}
	if err := yaml.Unmarshal([]byte(document), &change); err != nil {
		t.Fatal(err)
	}
	decode := func(value string) []byte {
		data, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	sent := map[string]payloadbundle.Supplied{}
	for _, bundle := range change.Spec.Bundles {
		blobs := map[string][]byte{}
		for _, blob := range bundle.Blobs {
			blobs[blob.Digest] = decode(blob.Data)
		}
		sent[bundle.Reference] = payloadbundle.Supplied{Manifest: decode(bundle.Manifest), Blobs: blobs}
	}
	return sent
}

func upgradeWithBundle(t *testing.T, fake *fakeKatlcAgentClient, args ...string) error {
	t.Helper()
	fake.nodeStatus.InventoryNodeName = "cp-1"
	fake.nodeStatus.SupportedOperationKinds = append(fake.nodeStatus.SupportedOperationKinds, "host-upgrade-handoff")
	installKatlcDial(t, nil, fake)

	path := writeExtensionClusterConfig(t)
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A release selection is resolved from the target image and never sent.
	withRelease := strings.Replace(string(source), "    systemExtensions:\n", "    systemExtensions:\n      - release: ghcr.io/katl-dev/extensions/drbd9\n", 1)
	if err := os.WriteFile(path, []byte(withRelease), 0o600); err != nil {
		t.Fatal(err)
	}
	return run(context.Background(), append([]string{
		"node", "upgrade", "cp-1", "--version", "2026.7.0-dev.13", "--config", path, "--apply-config",
	}, args...), io.Discard, io.Discard)
}

func TestNodeUpgradeSendsBundlesTheNodeDoesNotHold(t *testing.T) {
	other := "sha256:" + strings.Repeat("0", 64)
	for _, test := range []struct {
		name string
		// held returns what the node reports for a selection now at digest.
		held func(digest string) (reference, manifestDigest string)
		sent bool
	}{
		{name: "changed pin", held: func(string) (string, string) { return fixture.Repository + ":stable", other }, sent: true},
		{name: "held pin", held: func(d string) (string, string) { return fixture.Repository + ":previous", d }},
		{name: "same digest of another repository", held: func(d string) (string, string) { return "ghcr.io/example/other:stable", d }, sent: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixtureLookups(t)
			registry := newBundleRegistry(t)
			serveRegistry(t, registry)
			fake := readyHostUpgradeClient()
			reference, manifestDigest := test.held(registry.digest)
			fake.nodeStatus.SystemExtensions = []*agentapi.SystemExtensionStatus{{SubmittedReference: reference, OciManifestDigest: manifestDigest}}

			if err := upgradeWithBundle(t, fake, "--plan"); err != nil {
				t.Fatal(err)
			}

			sent := sentBundles(t, fake.submitRequest.GetHostUpgrade().GetConfigYaml())
			if !test.sent {
				if len(sent) != 0 || registry.downloads.Load() != 0 {
					t.Fatalf("sent %d bundles after %d downloads, want the node to reuse what it holds", len(sent), registry.downloads.Load())
				}
				return
			}
			pinned := fixture.Repository + ":stable@" + registry.digest
			content, ok := sent[pinned]
			if !ok || len(sent) != 1 {
				t.Fatalf("sent bundles = %d, want only %s", len(sent), pinned)
			}
			// The target verifies the content against the pin without a registry.
			if _, err := payloadbundle.Fetch(t.Context(), payloadbundle.FetchRequest{
				Reference: pinned, Supplied: &content,
				ArtifactType: systemextensionbundle.ArtifactType, ConfigMediaType: systemextensionbundle.ConfigMediaType,
			}); err != nil {
				t.Fatalf("the target would refuse the sent bundle: %v", err)
			}
		})
	}
}

func TestNodeUpgradeRefusesOversizedBundlesBeforeUpload(t *testing.T) {
	fixtureLookups(t)
	serveRegistry(t, newBundleRegistry(t))
	previous := maxUpgradeConfigBytes
	maxUpgradeConfigBytes = 64
	t.Cleanup(func() { maxUpgradeConfigBytes = previous })
	fake := readyHostUpgradeClient()

	err := upgradeWithBundle(t, fake)

	if err == nil || !strings.Contains(err.Error(), "upgrade without --apply-config, then run 'katlctl cluster apply --config CLUSTER.yaml'") {
		t.Fatalf("error = %v, want the commands to run instead", err)
	}
	if len(fake.submitRequests) != 0 || len(fake.stageArtifact) != 0 {
		t.Fatalf("an oversized upgrade reached the node: %d operations", len(fake.submitRequests))
	}
}

func TestNodeUpgradeExplainsTargetWithoutBundleSupport(t *testing.T) {
	fixtureLookups(t)
	serveRegistry(t, newBundleRegistry(t))
	fake := readyHostUpgradeClient()
	const refusal = "decode node configuration change: yaml: unmarshal errors:\n  line 9: field systemExtensionBundles not found in type configapply.nodeConfigurationChangeSpec"
	fake.submitError = func(*agentapi.SubmitOperationRequest) error {
		return grpcstatus.Error(codes.Unknown, refusal)
	}

	err := upgradeWithBundle(t, fake)

	if err == nil || !strings.Contains(err.Error(), "cannot receive extension bundles") || !strings.Contains(err.Error(), "katlctl config bundle cluster.yaml") {
		t.Fatalf("error = %v, want the commands to run instead", err)
	}
	if slices.ContainsFunc(fake.submitRequests, func(request *agentapi.SubmitOperationRequest) bool { return !request.DryRun }) {
		t.Fatal("a refused upgrade was submitted")
	}
}
