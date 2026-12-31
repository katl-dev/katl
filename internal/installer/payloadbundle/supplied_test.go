package payloadbundle

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/errdef"
)

const (
	suppliedArtifactType = "application/vnd.katl.test.bundle"
	suppliedConfigType   = "application/vnd.katl.test.config"
)

func TestSuppliedMatchesLayout(t *testing.T) {
	directory, supplied, pin := exportSupplied(t)
	ref := "registry.example/driver@" + pin

	fromLayout := fetchTest(t, FetchRequest{LayoutDir: directory, Reference: ref})
	got := fetchTest(t, FetchRequest{Supplied: &supplied, Reference: ref})

	if !reflect.DeepEqual(got, fromLayout) {
		t.Fatalf("supplied fetch = %+v, layout fetch = %+v", got, fromLayout)
	}
	if digest.FromBytes(got.ManifestBytes).String() != pin {
		t.Fatal("manifest bytes do not reproduce the pin")
	}
}

func TestSuppliedContentIsVerified(t *testing.T) {
	directory, supplied, pin := exportSupplied(t)
	fetched := fetchTest(t, FetchRequest{LayoutDir: directory, Reference: "registry.example/driver@" + pin})
	config := fetched.Manifest.Config.Digest.String()
	layer := fetched.Manifest.Layers[0].Digest.String()
	extra := []byte("unnamed")
	for _, test := range []struct {
		name   string
		change func(*FetchRequest)
		want   string
	}{
		{"altered manifest", func(r *FetchRequest) { r.Supplied.Manifest = append(r.Supplied.Manifest, ' ') }, "does not match reference"},
		{"unnamed blob", func(r *FetchRequest) { r.Supplied.Blobs[digest.FromBytes(extra).String()] = extra }, "is not named by manifest"},
		{"layer under another digest", func(r *FetchRequest) { r.Supplied.Blobs[layer] = []byte("driver imagf") }, layer},
		{"config under another digest", func(r *FetchRequest) { r.Supplied.Blobs[config] = []byte(`{"kind":"TestBundlf"}`) }, config},
		{"missing layer", func(r *FetchRequest) { delete(r.Supplied.Blobs, layer) }, layer},
		{"invalid key", func(r *FetchRequest) { r.Supplied.Blobs["latest"] = extra }, "SHA-256"},
		{"second source", func(r *FetchRequest) { r.LayoutDir = directory }, "select one OCI layout source"},
		{"tag only", func(r *FetchRequest) { r.Reference = "registry.example/driver:1" }, "digest pin"},
	} {
		t.Run(test.name, func(t *testing.T) {
			content := Supplied{Manifest: append([]byte(nil), supplied.Manifest...), Blobs: maps.Clone(supplied.Blobs)}
			request := FetchRequest{Supplied: &content, Reference: "registry.example/driver@" + pin, ArtifactType: suppliedArtifactType, ConfigMediaType: suppliedConfigType}
			test.change(&request)

			_, err := Fetch(context.Background(), request)

			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Fetch() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestSuppliedMissingContentIsPermanent(t *testing.T) {
	_, supplied, _ := exportSupplied(t)
	_, err := suppliedLayout(supplied).Fetch(context.Background(), ocispec.Descriptor{Digest: digest.FromString("absent")})
	if !errors.Is(err, errdef.ErrNotFound) || retryableBundleRead(err) {
		t.Fatalf("missing content error = %v, retryable %t", err, retryableBundleRead(err))
	}
}

func TestSuppliedLimitsMatchLayout(t *testing.T) {
	config := []byte("{}")
	layer := []byte("x")
	base := func() ocispec.Manifest {
		manifest := ocispec.Manifest{
			MediaType:    ocispec.MediaTypeImageManifest,
			ArtifactType: suppliedArtifactType,
			Config:       ocispec.Descriptor{MediaType: suppliedConfigType, Digest: digest.FromBytes(config), Size: int64(len(config))},
			Layers:       []ocispec.Descriptor{{MediaType: "application/octet-stream", Digest: digest.FromBytes(layer), Size: 1}},
		}
		manifest.SchemaVersion = 2
		return manifest
	}
	for _, test := range []struct {
		name   string
		change func(*ocispec.Manifest)
		pad    int
	}{
		{name: "manifest size", pad: MaxManifestBytes + 1},
		{name: "layer count", change: func(m *ocispec.Manifest) {
			for range maxLayers {
				m.Layers = append(m.Layers, m.Layers[0])
			}
		}},
		{name: "config size", change: func(m *ocispec.Manifest) { m.Config.Size = maxConfigBytes + 1 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			manifest := base()
			if test.change != nil {
				test.change(&manifest)
			}
			data, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if test.pad > len(data) {
				data = append(data, strings.Repeat(" ", test.pad-len(data))...)
			}
			pin := digest.FromBytes(data)
			directory := t.TempDir()
			writeLayout(t, directory, ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: pin, Size: int64(len(data))}, data, config, layer)
			request := FetchRequest{Reference: "registry.example/driver@" + pin.String(), ArtifactType: suppliedArtifactType, ConfigMediaType: suppliedConfigType}
			request.LayoutDir = directory
			_, layoutErr := Fetch(context.Background(), request)
			request.LayoutDir = ""
			request.Supplied = &Supplied{Manifest: data, Blobs: map[string][]byte{digest.FromBytes(config).String(): config, digest.FromBytes(layer).String(): layer}}

			_, err = Fetch(context.Background(), request)

			if err == nil || layoutErr == nil || err.Error() != layoutErr.Error() || !strings.Contains(err.Error(), "exceeds what Katl accepts") {
				t.Fatalf("supplied error = %v, layout error = %v", err, layoutErr)
			}
		})
	}
}

func fetchTest(t *testing.T, request FetchRequest) Fetched {
	t.Helper()
	request.ArtifactType, request.ConfigMediaType = suppliedArtifactType, suppliedConfigType
	fetched, err := Fetch(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	return fetched
}

func exportSupplied(t *testing.T) (string, Supplied, string) {
	t.Helper()
	directory := t.TempDir()
	config := []byte(`{"kind":"TestBundle"}`)
	blob := DescribeBytes([]byte("driver image"), "systemd-sysext", "application/vnd.katl.sysext.raw.v1", "driver.raw")
	packed, err := Export(context.Background(), directory, PackRequest{
		ArtifactType:    suppliedArtifactType,
		ConfigMediaType: suppliedConfigType,
		Config:          config,
		Blobs:           []Blob{blob},
	})
	if err != nil {
		t.Fatal(err)
	}
	return directory, Supplied{
		Manifest: packed.Manifest,
		Blobs: map[string][]byte{
			digest.FromBytes(config).String(): config,
			blob.Descriptor.Digest:            blob.Data,
		},
	}, packed.ManifestDigest
}

func writeLayout(t *testing.T, directory string, manifest ocispec.Descriptor, blobs ...[]byte) {
	t.Helper()
	index := ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{manifest}}
	index.SchemaVersion = 2
	data, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		ocispec.ImageIndexFile:  data,
		ocispec.ImageLayoutFile: []byte(`{"imageLayoutVersion":"1.0.0"}`),
	}
	for _, blob := range blobs {
		files[filepath.Join("blobs/sha256", digest.FromBytes(blob).Encoded())] = blob
	}
	for name, content := range files {
		path := filepath.Join(directory, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
