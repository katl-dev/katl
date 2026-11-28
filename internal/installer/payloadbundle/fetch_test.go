package payloadbundle

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"
)

func TestFetchRejectsBundleLimitsBeforeRequestingLayers(t *testing.T) {
	for _, test := range []struct {
		name         string
		oversize     func(*ocispec.Manifest)
		limit        string
		declared     func(int) string
		wantRequests []string
	}{
		{
			name: "manifest size",
			oversize: func(manifest *ocispec.Manifest) {
				manifest.Annotations = map[string]string{"padding": strings.Repeat("a", maxManifestBytes)}
			},
			limit:        "manifest size in bytes",
			declared:     func(manifestSize int) string { return fmt.Sprint(manifestSize) },
			wantRequests: []string{"HEAD tag"},
		},
		{
			name: "config size",
			oversize: func(manifest *ocispec.Manifest) {
				manifest.Config.Size = maxConfigBytes + 1
			},
			limit:        "configuration size in bytes",
			declared:     func(int) string { return "262145" },
			wantRequests: []string{"HEAD tag", "GET manifest"},
		},
		{
			name: "layer count",
			oversize: func(manifest *ocispec.Manifest) {
				manifest.Layers = slices.Repeat(manifest.Layers, maxLayers+1)
			},
			limit:        "layer count",
			declared:     func(int) string { return "17" },
			wantRequests: []string{"HEAD tag", "GET manifest"},
		},
		{
			name: "aggregate size",
			oversize: func(manifest *ocispec.Manifest) {
				manifest.Layers = slices.Repeat(manifest.Layers, 2)
				manifest.Layers[0].Size = 600 << 20
				manifest.Layers[1].Size = 600 << 20
				manifest.Layers[1].Digest = digest.FromString("second layer")
			},
			limit: "aggregate size in bytes",
			declared: func(manifestSize int) string {
				return fmt.Sprint(1200<<20 + len(fetchRegistryConfig) + manifestSize)
			},
			wantRequests: []string{"HEAD tag", "GET manifest"},
		},
		{
			name: "size overflow",
			oversize: func(manifest *ocispec.Manifest) {
				layer := manifest.Layers[0]
				layer.Size = math.MaxInt64
				layer.Digest = digest.FromString("second layer")
				manifest.Layers = append(manifest.Layers, layer)
			},
			limit: "aggregate size in bytes",
			declared: func(manifestSize int) string {
				return fmt.Sprint(uint64(math.MaxInt64) + uint64(manifestSize+len(fetchRegistryConfig)+len("payload")))
			},
			wantRequests: []string{"HEAD tag", "GET manifest"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := newFetchRegistry()
			test.oversize(&registry.manifest)

			_, err := registry.fetch(t)
			if err == nil {
				t.Fatal("Fetch() accepted an oversized bundle")
			}
			limits := map[string]int{
				"manifest size in bytes": 64 << 10, "configuration size in bytes": 256 << 10,
				"layer count": 16, "aggregate size in bytes": 1 << 30,
			}
			want := []string{fetchRegistryRef, "exceeds what Katl accepts", "Rebuild it smaller or split it", fmt.Sprintf("%s: declared %s, limit %d", test.limit, test.declared(len(registry.manifestBytes(t))), limits[test.limit])}
			for _, part := range want {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("Fetch() error = %v, want %q", err, part)
				}
			}
			if !slices.Equal(registry.requests, test.wantRequests) {
				t.Errorf("requests = %v, want %v", registry.requests, test.wantRequests)
			}
		})
	}
}

func TestFetchManifestAcceptsBundleLimits(t *testing.T) {
	const shippedPayload = 614 << 20
	for _, test := range []struct {
		name  string
		setup func(*testing.T, *fetchRegistry)
	}{
		{
			name: "64 KiB manifest",
			setup: func(t *testing.T, registry *fetchRegistry) {
				registry.manifest.Annotations = map[string]string{"padding": ""}
				registry.manifest.Annotations["padding"] = strings.Repeat("a", 64<<10-len(registry.manifestBytes(t)))
			},
		},
		{
			name: "256 KiB configuration",
			setup: func(_ *testing.T, registry *fetchRegistry) {
				registry.config += strings.Repeat(" ", 256<<10-len(registry.config))
				registry.manifest.Config.Size = int64(len(registry.config))
				registry.manifest.Config.Digest = digest.FromString(registry.config)
			},
		},
		{
			name: "16 layers",
			setup: func(_ *testing.T, registry *fetchRegistry) {
				registry.setLayerCount(16)
			},
		},
		{
			name: "1 GiB aggregate",
			setup: func(t *testing.T, registry *fetchRegistry) {
				// Both sizes have ten digits, so adjusting the declared layer
				// size leaves the encoded manifest length unchanged.
				registry.manifest.Layers[0].Size = 1 << 30
				registry.manifest.Layers[0].Size -= int64(len(registry.manifestBytes(t)) + len(registry.config))
				if total := registry.manifest.Layers[0].Size + int64(len(registry.manifestBytes(t))+len(registry.config)); total != 1<<30 {
					t.Fatalf("fixture declares %d bytes, want exactly 1 GiB", total)
				}
			},
		},
		{
			name: "shipped four-layer NVIDIA envelope",
			setup: func(_ *testing.T, registry *fetchRegistry) {
				registry.setLayerCount(4)
				for i := range registry.manifest.Layers {
					registry.manifest.Layers[i].Size = 2 << 10
				}
				registry.manifest.Layers[0].Size = shippedPayload
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := newFetchRegistry()
			test.setup(t, &registry)
			ref, err := ParseReference(fetchRegistryRef)
			if err != nil {
				t.Fatal(err)
			}
			repository, err := remote.NewRepository(ref.Name())
			if err != nil {
				t.Fatal(err)
			}
			repository.Client = registry.client(t)

			_, err = FetchTargetManifest(t.Context(), repository, Tag(ref), ref, registry.manifest.ArtifactType, registry.manifest.Config.MediaType)
			if err != nil {
				t.Fatalf("FetchTargetManifest() error = %v", err)
			}
			want := []string{"HEAD tag", "GET manifest", "GET config"}
			if !slices.Equal(registry.requests, want) {
				t.Errorf("requests = %v, want %v", registry.requests, want)
			}
		})
	}
}

func TestFetchDoesNotRetryLayerIntegrityFailures(t *testing.T) {
	for _, test := range []struct {
		name      string
		body      string
		wantError string
	}{
		{name: "short", body: "payloa", wantError: "OCI content ended at 6 bytes, want 7"},
		{name: "long", body: "payload plus trailing data", wantError: "trailing data"},
		{name: "digest", body: "corrupt", wantError: "mismatched digest"},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := newFetchRegistry()
			registry.layer = test.body

			_, err := registry.fetch(t)
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("Fetch() error = %v, want %q", err, test.wantError)
			}
			want := []string{"HEAD tag", "GET manifest", "GET config", "GET layer"}
			if !slices.Equal(registry.requests, want) {
				t.Errorf("requests = %v, want %v", registry.requests, want)
			}
		})
	}
}

func TestFetchRetriesTransientRegistryFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry := newFetchRegistry()
		registry.failures = map[string]int{
			"HEAD tag":     http.StatusServiceUnavailable,
			"GET manifest": http.StatusBadGateway,
			"GET config":   http.StatusTooManyRequests,
			"GET layer":    http.StatusServiceUnavailable,
		}

		fetched, err := registry.fetch(t)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(fetched.Layers[registry.manifest.Layers[0].Digest.String()]); got != "payload" {
			t.Errorf("layer = %q, want payload", got)
		}
		want := []string{"HEAD tag", "HEAD tag", "GET manifest", "GET manifest", "GET config", "GET config", "GET layer", "GET layer"}
		if !slices.Equal(registry.requests, want) {
			t.Errorf("requests = %v, want %v", registry.requests, want)
		}
	})
}

func TestFetchDoesNotRetryPermanentRegistryFailure(t *testing.T) {
	registry := newFetchRegistry()
	registry.failures = map[string]int{"GET layer": http.StatusForbidden}

	_, err := registry.fetch(t)
	if err == nil || !strings.Contains(err.Error(), "Forbidden") {
		t.Fatalf("Fetch() error = %v, want Forbidden", err)
	}
	want := []string{"HEAD tag", "GET manifest", "GET config", "GET layer"}
	if !slices.Equal(registry.requests, want) {
		t.Errorf("requests = %v, want %v", registry.requests, want)
	}
}

type fetchRegistry struct {
	manifest ocispec.Manifest
	config   string
	layer    string
	failures map[string]int
	requests []string
}

const (
	fetchRegistryConfig = `{"name":"test"}`
	fetchRegistryRef    = "registry.example.test/katl/test:test"
)

func newFetchRegistry() fetchRegistry {
	return fetchRegistry{
		manifest: ocispec.Manifest{
			Versioned:    specs.Versioned{SchemaVersion: 2},
			MediaType:    ocispec.MediaTypeImageManifest,
			ArtifactType: "application/vnd.katl.test.bundle",
			Config: ocispec.Descriptor{
				MediaType: "application/vnd.katl.test.config+json",
				Digest:    digest.FromString(fetchRegistryConfig),
				Size:      int64(len(fetchRegistryConfig)),
			},
			Layers: []ocispec.Descriptor{{
				MediaType: "application/vnd.katl.test.payload",
				Digest:    digest.FromString("payload"),
				Size:      7,
			}},
		},
		config: fetchRegistryConfig,
		layer:  "payload",
	}
}

func (registry *fetchRegistry) setLayerCount(count int) {
	registry.manifest.Layers = slices.Repeat(registry.manifest.Layers, count)
	for i := 1; i < count; i++ {
		registry.manifest.Layers[i].Digest = digest.FromString(fmt.Sprintf("layer %d", i))
	}
}

func (registry *fetchRegistry) manifestBytes(t *testing.T) []byte {
	t.Helper()
	manifest, err := json.Marshal(registry.manifest)
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

func (registry *fetchRegistry) client(t *testing.T) *http.Client {
	t.Helper()
	manifest := registry.manifestBytes(t)
	manifestPin := digest.FromBytes(manifest).String()
	configPin := registry.manifest.Config.Digest.String()
	layerPin := registry.manifest.Layers[0].Digest.String()
	const base = "/v2/katl/test/"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, body := "", ""
		switch r.URL.Path {
		case base + "manifests/test":
			name = "tag"
			w.Header().Set("Content-Length", fmt.Sprint(len(manifest)))
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", manifestPin)
		case base + "manifests/" + manifestPin:
			name, body = "manifest", string(manifest)
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		case base + "blobs/" + configPin:
			name, body = "config", registry.config
		case base + "blobs/" + layerPin:
			// Omit Content-Length so the reader must enforce the size in-stream.
			name, body = "layer", registry.layer
		default:
			t.Errorf("unexpected registry request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		request := r.Method + " " + name
		registry.requests = append(registry.requests, request)
		if status, ok := registry.failures[request]; ok {
			delete(registry.failures, request)
			w.WriteHeader(status)
			return
		}
		_, _ = io.WriteString(w, body)
	})
	return &http.Client{Transport: registryTransport{handler}}
}

func (registry *fetchRegistry) fetch(t *testing.T) (Fetched, error) {
	t.Helper()
	return Fetch(t.Context(), FetchRequest{
		Reference:       fetchRegistryRef,
		ArtifactType:    registry.manifest.ArtifactType,
		ConfigMediaType: registry.manifest.Config.MediaType,
		Client:          registry.client(t),
	})
}
