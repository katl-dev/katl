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
)

func TestFetchRejectsBundleLimitsBeforeRequestingLayers(t *testing.T) {
	for _, test := range []struct {
		name         string
		oversize     func(*ocispec.Manifest)
		wantError    string
		wantRequests []string
	}{
		{
			name: "manifest size",
			oversize: func(manifest *ocispec.Manifest) {
				manifest.Annotations = map[string]string{"padding": strings.Repeat("a", maxManifestBytes)}
			},
			wantError:    "OCI manifest size",
			wantRequests: []string{"HEAD tag"},
		},
		{
			name: "config size",
			oversize: func(manifest *ocispec.Manifest) {
				manifest.Config.Size = maxConfigBytes + 1
			},
			wantError:    "OCI config size",
			wantRequests: []string{"HEAD tag", "GET manifest"},
		},
		{
			name: "layer count",
			oversize: func(manifest *ocispec.Manifest) {
				manifest.Layers = slices.Repeat(manifest.Layers, maxLayers+1)
			},
			wantError:    "layers, limit",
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
			wantError:    "OCI bundle size exceeds",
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
			wantError:    "OCI bundle size exceeds",
			wantRequests: []string{"HEAD tag", "GET manifest"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := newFetchRegistry()
			test.oversize(&registry.manifest)

			_, err := registry.fetch(t)
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("Fetch() error = %v, want %q", err, test.wantError)
			}
			if !slices.Equal(registry.requests, test.wantRequests) {
				t.Errorf("requests = %v, want %v", registry.requests, test.wantRequests)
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
	layer    string
	failures map[string]int
	requests []string
}

const fetchRegistryConfig = `{"name":"test"}`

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
		layer: "payload",
	}
}

func (registry *fetchRegistry) fetch(t *testing.T) (Fetched, error) {
	t.Helper()
	manifest, err := json.Marshal(registry.manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifestPin := digest.FromBytes(manifest).String()
	configPin := registry.manifest.Config.Digest.String()
	layerPin := registry.manifest.Layers[0].Digest.String()
	const repository = "registry.example.test/katl/test"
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
			name, body = "config", fetchRegistryConfig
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
	return Fetch(t.Context(), FetchRequest{
		Reference:       repository + ":test",
		ArtifactType:    registry.manifest.ArtifactType,
		ConfigMediaType: registry.manifest.Config.MediaType,
		Client:          &http.Client{Transport: registryTransport{handler}},
	})
}
