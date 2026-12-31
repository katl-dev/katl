package kubernetescompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/sysextcatalog"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/memory"
)

func TestPublishedSelection(t *testing.T) {
	for _, test := range []struct {
		name, version, runtime string
		missing                string
		mutate                 func(*sysextcatalog.KubernetesPayloadBundle)
		wantError              string
	}{
		{name: "new release", version: "v1.37.0", runtime: "katl-runtime-1"},
		{name: "wrong version", version: "v1.36.4", runtime: "katl-runtime-1", wantError: "does not match requested"},
		{name: "wrong runtime", version: "v1.37.0", runtime: "katl-runtime-2", wantError: "does not support"},
		{name: "missing payload", missing: "systemd-sysext", wantError: "missing Kubernetes payload"},
		{name: "missing metadata", missing: "sysext-metadata", wantError: "missing Kubernetes payload"},
		{name: "missing provenance", missing: "package-provenance", wantError: "missing Kubernetes payload"},
		{name: "missing catalog", missing: "catalog-fragment", wantError: "missing Kubernetes payload"},
		{name: "wrong API", mutate: func(b *sysextcatalog.KubernetesPayloadBundle) { b.APIVersion = "other/v1" }, wantError: "identity"},
		{name: "wrong kind", mutate: func(b *sysextcatalog.KubernetesPayloadBundle) { b.Kind = "SystemExtensionBundle" }, wantError: "identity"},
		{name: "wrong name", mutate: func(b *sysextcatalog.KubernetesPayloadBundle) { b.Name = "bird" }, wantError: "identity"},
		{name: "wrong artifact kind", mutate: func(b *sysextcatalog.KubernetesPayloadBundle) { b.ArtifactKind = "katl.system-extension.v1" }, wantError: "identity"},
		{name: "wrong architecture", mutate: func(b *sysextcatalog.KubernetesPayloadBundle) { b.Architecture = "aarch64" }, wantError: "does not support"},
		{name: "unknown role", mutate: func(b *sysextcatalog.KubernetesPayloadBundle) { b.Metadata[0].Role = "unknown" }, wantError: "unexpected or duplicate"},
		{name: "duplicate role", mutate: func(b *sysextcatalog.KubernetesPayloadBundle) { b.Metadata[0].Role = "systemd-sysext" }, wantError: "unexpected or duplicate"},
		{name: "wrong digest", mutate: func(b *sysextcatalog.KubernetesPayloadBundle) {
			b.Payloads[0].Digest = digest.FromString("different").String()
		}, wantError: "0 layers"},
		{name: "wrong size", mutate: func(b *sysextcatalog.KubernetesPayloadBundle) { b.Payloads[0].SizeBytes++ }, wantError: "does not match"},
		{name: "wrong media type", mutate: func(b *sysextcatalog.KubernetesPayloadBundle) { b.Payloads[0].MediaType = "text/plain" }, wantError: "does not match"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.version == "" {
				test.version = "v1.37.0"
			}
			if test.runtime == "" {
				test.runtime = "katl-runtime-1"
			}
			ctx := context.Background()
			store := memory.New()
			bundle := sysextcatalog.KubernetesPayloadBundle{
				APIVersion: "payload.katl.dev/v1alpha1", Kind: "KubernetesPayloadBundle", Name: "katl-kubernetes", ArtifactKind: "katl.kubernetes-payload.v1",
				PayloadVersion: test.version, ArtifactVersion: test.version + "-katl.1", Architecture: "x86_64", SupportedRuntimeInterfaces: []string{test.runtime},
			}
			var layers []ocispec.Descriptor
			for _, role := range []string{"systemd-sysext", "sysext-metadata", "package-provenance", "catalog-fragment"} {
				if test.missing == role {
					continue
				}
				// Payload bytes are deliberately absent: selection must only fetch metadata.
				d := digest.FromString(role)
				layers = append(layers, ocispec.Descriptor{MediaType: "application/octet-stream", Digest: d, Size: int64(len(role))})
				descriptor := payloadbundle.Descriptor{Role: role, MediaType: "application/octet-stream", Digest: d.String(), SizeBytes: int64(len(role)), FileName: role}
				if role == "systemd-sysext" {
					bundle.Payloads = append(bundle.Payloads, descriptor)
				} else {
					bundle.Metadata = append(bundle.Metadata, descriptor)
				}
			}
			if test.mutate != nil {
				test.mutate(&bundle)
			}
			data, err := json.Marshal(bundle)
			if err != nil {
				t.Fatal(err)
			}
			config, err := oras.PushBytes(ctx, store, sysextcatalog.KubernetesBundleConfigType, data)
			if err != nil {
				t.Fatal(err)
			}
			manifest, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, sysextcatalog.KubernetesBundleArtifactType, oras.PackManifestOptions{ConfigDescriptor: &config, Layers: layers})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Tag(ctx, manifest, "compatible-v1.37.0-x86_64-katl-runtime-1"); err != nil {
				t.Fatal(err)
			}
			if err := store.Tag(ctx, manifest, manifest.Digest.String()); err != nil {
				t.Fatal(err)
			}

			entry, err := ResolveTarget(ctx, store, Repository, "compatible-v1.37.0-x86_64-katl-runtime-1", Request{KubernetesVersion: "v1.37.0"})
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("error = %v, want %q", err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := Repository + "@" + manifest.Digest.String()
			if entry.Bundle != want {
				t.Fatalf("bundle = %s, want %s", entry.Bundle, want)
			}
			// Moving the alias after selection must not redirect the recorded digest.
			replacement, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, sysextcatalog.KubernetesBundleArtifactType, oras.PackManifestOptions{ConfigDescriptor: &config, Layers: layers, ManifestAnnotations: map[string]string{"test": "replacement"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Tag(ctx, replacement, "compatible-v1.37.0-x86_64-katl-runtime-1"); err != nil {
				t.Fatal(err)
			}
			pinned, err := ResolveTarget(ctx, store, Repository, manifest.Digest.String(), Request{KubernetesVersion: "v1.37.0"})
			if err != nil || pinned.Bundle != want {
				t.Fatalf("digest selection = %v, %v", pinned, err)
			}
		})
	}
}

func TestAvailableSelectionReadsOnlyThePointer(t *testing.T) {
	const version = "v1.99.0"
	const pointer = "compatible-" + version + "-x86_64-katl-runtime-1"
	for _, test := range []struct {
		name string
		bare bool
	}{
		{name: "no bare tag"},
		{name: "bare tag names another build", bare: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Each tag or digest a registry serves, mapped to its bytes.
			content := map[string][]byte{}
			build := func(artifactVersion string, tags ...string) string {
				bundle := sysextcatalog.KubernetesPayloadBundle{
					APIVersion: "payload.katl.dev/v1alpha1", Kind: "KubernetesPayloadBundle", Name: "katl-kubernetes", ArtifactKind: "katl.kubernetes-payload.v1",
					PayloadVersion: version, ArtifactVersion: artifactVersion, Architecture: "x86_64", SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
				}
				var blobs []payloadbundle.Blob
				for _, role := range []string{"systemd-sysext", "sysext-metadata", "package-provenance", "catalog-fragment"} {
					blob := payloadbundle.DescribeBytes([]byte(role), role, "application/octet-stream", role)
					blobs = append(blobs, blob)
					bundle.Payloads = append(bundle.Payloads, blob.Descriptor)
				}
				config, err := json.Marshal(bundle)
				if err != nil {
					t.Fatal(err)
				}
				packed, err := payloadbundle.Pack(context.Background(), payloadbundle.PackRequest{ArtifactType: sysextcatalog.KubernetesBundleArtifactType, ConfigMediaType: sysextcatalog.KubernetesBundleConfigType, Config: config, Blobs: blobs})
				if err != nil {
					t.Fatal(err)
				}
				content[digest.FromBytes(config).String()] = config
				for _, reference := range append(tags, packed.ManifestDigest) {
					content[reference] = packed.Manifest
				}
				return packed.ManifestDigest
			}
			promoted := build(version+"-2", pointer)
			if test.bare {
				build(version+"-1", version)
			}
			serveRegistry(t, content)

			entry, err := ResolveAvailable(context.Background(), Request{KubernetesVersion: version})
			if err != nil {
				t.Fatal(err)
			}
			if want := Repository + "@" + promoted; entry.Bundle != want {
				t.Fatalf("bundle = %s, want %s", entry.Bundle, want)
			}
		})
	}
}

// serveRegistry answers every HTTPS request from content, so that a resolver of
// the public repository reads this test's bundles.
func serveRegistry(t *testing.T, content map[string][]byte) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, found := content[path.Base(r.URL.Path)]
		if !found {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(r.URL.Path, "/manifests/") {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		}
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(data).String())
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if r.Method != http.MethodHead {
			w.Write(data)
		}
	}))
	t.Cleanup(server.Close)
	transport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.URL.Host = server.Listener.Addr().String()
		return server.Client().Transport.RoundTrip(r)
	})
	t.Cleanup(func() { http.DefaultTransport = transport })
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOfflineSelection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	entry, err := ResolveAvailable(ctx, Request{KubernetesVersion: "v1.36.1"})
	if err != nil || !strings.Contains(entry.Bundle, "@sha256:") {
		t.Fatalf("offline selection = %v, %v", entry, err)
	}
}
