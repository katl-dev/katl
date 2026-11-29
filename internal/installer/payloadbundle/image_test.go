package payloadbundle

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func exportedImage(t *testing.T, content string) (string, Packed) {
	t.Helper()
	directory := t.TempDir()
	packed, err := Export(t.Context(), directory, PackRequest{
		ArtifactType:    "application/vnd.katl.test.v1",
		ConfigMediaType: "application/vnd.katl.test.config.v1+json",
		Config:          []byte(`{}`),
		Blobs:           []Blob{DescribeBytes([]byte(content), "payload", "application/vnd.katl.test.blob", "payload.bin")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return directory, packed
}

func TestImageLayoutDigestNamesTheOneManifest(t *testing.T) {
	directory, packed := exportedImage(t, "one")
	got, err := ImageLayoutDigest(directory)
	if err != nil || got != packed.ManifestDigest {
		t.Fatalf("ImageLayoutDigest = %q, %v; want %s", got, err, packed.ManifestDigest)
	}

	// An index naming two images has no single digest to attest and publish.
	var index ocispec.Index
	path := filepath.Join(directory, ocispec.ImageIndexFile)
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	index.Manifests = append(index.Manifests, index.Manifests[0])
	data, _ = json.Marshal(index)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := ImageLayoutDigest(directory); err == nil {
		t.Errorf("ImageLayoutDigest accepted two manifests: %s", got)
	}
}

// memoryRegistry stores what is pushed and serves it back by tag or digest.
func memoryRegistry(t *testing.T) (*http.Client, func(tag string) string) {
	t.Helper()
	var mu sync.Mutex
	objects := map[string][]byte{}
	tags := map[string]string{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/v2/katl/image/")
		switch {
		case r.Method == http.MethodPost && path == "blobs/uploads/":
			w.Header().Set("Location", "/v2/katl/image/blobs/uploads/u")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut && path == "blobs/uploads/u":
			data, _ := io.ReadAll(r.Body)
			objects[r.URL.Query().Get("digest")] = data
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && strings.HasPrefix(path, "manifests/"):
			data, _ := io.ReadAll(r.Body)
			pin := digest.FromBytes(data).String()
			objects[pin] = data
			tags[strings.TrimPrefix(path, "manifests/")] = pin
			w.Header().Set("Docker-Content-Digest", pin)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet || r.Method == http.MethodHead:
			pin := strings.TrimPrefix(strings.TrimPrefix(path, "manifests/"), "blobs/")
			if tagged, ok := tags[pin]; ok {
				pin = tagged
			}
			data, ok := objects[pin]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", pin)
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(data)
			}
		default:
			t.Errorf("unexpected registry request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	return &http.Client{Transport: registryTransport{handler}}, func(tag string) string {
		mu.Lock()
		defer mu.Unlock()
		return tags[tag]
	}
}

func TestPublishImagePublishesTheLayoutManifestUnderAnImmutableTag(t *testing.T) {
	client, tagged := memoryRegistry(t)
	directory, packed := exportedImage(t, "first")
	const target = "registry.example.test/katl/image:2026.11.9"

	published, err := PublishImage(t.Context(), directory, target, client, false)
	if err != nil || published.ManifestDigest != packed.ManifestDigest || published.Existing {
		t.Fatalf("PublishImage = %+v, %v", published, err)
	}
	if got := tagged("2026.11.9"); got != packed.ManifestDigest {
		t.Errorf("registry tag resolves to %q, want the layout's manifest %s", got, packed.ManifestDigest)
	}
	if again, err := PublishImage(t.Context(), directory, target, client, false); err != nil || !again.Existing {
		t.Errorf("repeated PublishImage = %+v, %v; want the existing publication", again, err)
	}

	// A rebuilt image under the same version would change what the tag means.
	other, _ := exportedImage(t, "second")
	if _, err := PublishImage(t.Context(), other, target, client, false); err == nil || !strings.Contains(err.Error(), "refusing to replace") {
		t.Errorf("PublishImage of different bytes under a used tag = %v, want a refusal", err)
	}
	if got := tagged("2026.11.9"); got != packed.ManifestDigest {
		t.Errorf("tag moved to %s", got)
	}
}

func TestPublishImageRequiresATagOnly(t *testing.T) {
	directory, packed := exportedImage(t, "first")
	for _, ref := range []string{
		"registry.example.test/katl/image",
		"registry.example.test/katl/image@" + packed.ManifestDigest,
	} {
		if _, err := PublishImage(t.Context(), directory, ref, nil, false); err == nil {
			t.Errorf("PublishImage accepted %q", ref)
		}
	}
}

func TestResolveTagReturnsTheDigestTheTagNames(t *testing.T) {
	client, _ := memoryRegistry(t)
	directory, packed := exportedImage(t, "first")
	const target = "registry.example.test/katl/image:2026.11.9"
	if _, err := PublishImage(t.Context(), directory, target, client, false); err != nil {
		t.Fatal(err)
	}

	got, err := ResolveTag(t.Context(), target, client)
	if err != nil || got != packed.ManifestDigest {
		t.Errorf("ResolveTag = %q, %v; want %s", got, err, packed.ManifestDigest)
	}
	if got, err := ResolveTag(t.Context(), "registry.example.test/katl/image:2026.11.10", client); err == nil {
		t.Errorf("ResolveTag of an unpublished tag = %q", got)
	}
	if got, err := ResolveTag(t.Context(), "registry.example.test/katl/image@"+packed.ManifestDigest, client); err == nil {
		t.Errorf("ResolveTag accepted a digest reference: %q", got)
	}
}
