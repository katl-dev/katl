package verify

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	fixture "github.com/katl-dev/katl/internal/extensionprovenance/provenancetest"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sigstore/sigstore-go/pkg/root"
)

func TestCollectAndAdmitUsesResolvedDigest(t *testing.T) {
	registry := &referrerRegistry{}
	server := httptest.NewTLSServer(registry)
	defer server.Close()

	ref, err := payloadbundle.ParseReference(strings.TrimPrefix(server.URL, "https://") + "/owner/extension:latest")
	if err != nil {
		t.Fatal(err)
	}
	writer := extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "v2026.11.10"}
	record, _, err := CollectAndAdmit(t.Context(), ref, fixture.ManifestDigest, extensionprovenance.Policy{}, writer, server.Client(), false)
	if err != nil {
		t.Fatal(err)
	}
	if record.Repository != ref.Name() || record.OCIManifestDigest != fixture.ManifestDigest ||
		record.Verdict != extensionprovenance.Unsigned || registry.listReads.Load() != 1 {
		t.Fatalf("admission for resolved reference = %+v, listing requests %d", record, registry.listReads.Load())
	}
}

func TestCollectedAttestations(t *testing.T) {
	for _, test := range []struct {
		name       string
		listStatus int
		refusal    bool
		artifact   string
		bundle     string
		blobStatus int
		want       extensionprovenance.Verdict
		listed     bool
	}{
		{name: "no referrers", want: extensionprovenance.Unsigned, listed: true},
		{name: "registry failure", listStatus: http.StatusServiceUnavailable, want: extensionprovenance.Unavailable},
		{name: "unauthorized", listStatus: http.StatusUnauthorized, want: extensionprovenance.Unavailable},
		{name: "refused connection", refusal: true, want: extensionprovenance.Unavailable},
		{name: "missing bundle", artifact: bundleArtifactType, bundle: "valid", blobStatus: http.StatusNotFound, want: extensionprovenance.Unavailable, listed: true},
		{name: "unrelated artifact", artifact: "application/spdx+json", want: extensionprovenance.Unsigned, listed: true},
		{name: "mislabelled predicate", artifact: bundleArtifactType, bundle: "valid", want: extensionprovenance.Verified, listed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var data []byte
			if test.bundle != "" {
				data = jsonFixture(t, test.bundle)
			}
			registry := &referrerRegistry{artifact: test.artifact, bundle: data, listStatus: test.listStatus, blobStatus: test.blobStatus}
			server := httptest.NewServer(registry)
			defer server.Close()
			address := strings.TrimPrefix(server.URL, "http://")
			if test.refusal {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				address = listener.Addr().String()
				listener.Close()
			}
			record := admitFromRegistry(t, address, server.Client(), true, nil)
			if record.Verdict != test.want || record.AttestationsListed != test.listed {
				t.Fatalf("verdict/listed = %s/%t, want %s/%t (%s)", record.Verdict, record.AttestationsListed, test.want, test.listed, record.Reason)
			}
			if test.artifact != bundleArtifactType && registry.blobReads.Load()+registry.manifestReads.Load() != 0 {
				t.Fatal("fetched an unrelated artifact")
			}
			if test.blobStatus != 0 && (len(record.Evidence) != 1 ||
				record.Evidence[0].Data != nil || record.Evidence[0].Digest != digest.FromBytes(data).String()) {
				t.Fatalf("unavailable blob did not retain its descriptor: %+v", record.Evidence)
			}
			if test.listStatus == http.StatusServiceUnavailable && registry.listReads.Load() < 2 {
				t.Fatal("transient listing failure was not retried")
			}
		})
	}
}

func TestCollectedSignerTags(t *testing.T) {
	for _, test := range []struct {
		name, bundle string
		status       int
		objectType   string
		wantReads    int32
		want         extensionprovenance.Verdict
	}{
		{"tag pin", "valid", http.StatusForbidden, "", 0, extensionprovenance.Verified},
		{"released SHA pin", "workflow-sha-released", http.StatusOK, "commit", 1, extensionprovenance.Verified},
		{"annotated tag", "workflow-sha-released", http.StatusOK, "tag", 1, extensionprovenance.Unavailable},
		{"forbidden", "workflow-sha-released", http.StatusForbidden, "", 1, extensionprovenance.Unavailable},
		{"rate limited", "workflow-sha-released", http.StatusTooManyRequests, "", 1, extensionprovenance.Unavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := httptest.NewServer(&referrerRegistry{artifact: bundleArtifactType, bundle: jsonFixture(t, test.bundle)})
			defer registry.Close()
			var reads atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				w.WriteHeader(test.status)
				if test.status == http.StatusOK {
					fmt.Fprintf(w, `[{"ref":"refs/tags/extension-workflow/v2026.11.10","object":{"type":%q,"sha":%q}}]`, test.objectType, fixture.ReleasedCommit)
				}
			}))
			defer api.Close()
			cache := t.TempDir()
			address := strings.TrimPrefix(registry.URL, "http://")
			record := admitFromRegistry(t, address, registry.Client(), true, func() (map[string]string, error) {
				return releasedTags(t.Context(), api.Client(), api.URL+strings.TrimPrefix(githubTagsURL, "https://api.github.com"), cache)
			})
			if record.Verdict != test.want || reads.Load() != test.wantReads {
				t.Fatalf("verdict/tag requests = %s/%d, want %s/%d (%s)", record.Verdict, reads.Load(), test.want, test.wantReads, record.Reason)
			}
			if test.want != extensionprovenance.Verified {
				entries, err := os.ReadDir(cache)
				if err != nil || len(entries) != 0 {
					t.Fatalf("failed lookup populated cache: %v, %v", entries, err)
				}
			}
		})
	}
}

func TestCollectedAttestationWithStaleRoot(t *testing.T) {
	registry := httptest.NewServer(&referrerRegistry{artifact: bundleArtifactType, bundle: jsonFixture(t, "valid")})
	defer registry.Close()
	record := admitFromRegistry(t, strings.TrimPrefix(registry.URL, "http://"), registry.Client(), false, nil)
	if record.Verdict != extensionprovenance.Unavailable {
		t.Fatalf("verdict = %s, want unavailable (%s)", record.Verdict, record.Reason)
	}
}

func admitFromRegistry(t *testing.T, address string, client *http.Client, current bool, tags func() (map[string]string, error)) extensionprovenance.Record {
	t.Helper()
	repository, err := payloadbundle.NewRepository(address+"/owner/extension", client, false)
	if err != nil {
		t.Fatal(err)
	}
	repository.PlainHTTP = true
	request := Request{Repository: fixture.Repository, ManifestDigest: fixture.ManifestDigest, ReleasedTags: tags}
	writer := extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "v2026.11.10"}
	record, _, err := collectAndAdmit(t.Context(), repository, request, writer, func() TrustRoot {
		material, err := root.NewTrustedRootFromJSON(jsonFixture(t, "trusted-root"))
		if err != nil {
			t.Fatal(err)
		}
		return TrustRoot{Material: material, Current: current}
	})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func jsonFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

type referrerRegistry struct {
	artifact      string
	bundle        []byte
	listStatus    int
	blobStatus    int
	listReads     atomic.Int32
	manifestReads atomic.Int32
	blobReads     atomic.Int32
}

func (registry *referrerRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const prefix = "/v2/owner/extension/"
	version := specs.Versioned{SchemaVersion: 2}
	subject := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.Digest(fixture.ManifestDigest)}
	blob := ocispec.Descriptor{MediaType: bundleArtifactType, Digest: digest.FromBytes(registry.bundle), Size: int64(len(registry.bundle))}
	annotations := map[string]string{"dev.sigstore.bundle.predicateType": "https://example.com/unrelated"}
	manifest, _ := json.Marshal(ocispec.Manifest{
		Versioned: version, MediaType: ocispec.MediaTypeImageManifest, ArtifactType: registry.artifact,
		Subject: &subject, Config: ocispec.DescriptorEmptyJSON, Layers: []ocispec.Descriptor{blob},
		Annotations: annotations,
	})
	referrer := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest, ArtifactType: registry.artifact,
		Digest: digest.FromBytes(manifest), Size: int64(len(manifest)), Annotations: annotations,
	}
	switch r.URL.Path {
	case prefix + "referrers/" + fixture.ManifestDigest:
		registry.listReads.Add(1)
		if registry.listStatus != 0 {
			w.WriteHeader(registry.listStatus)
			return
		}
		w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
		index := ocispec.Index{Versioned: version, MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{}}
		if registry.artifact != "" {
			index.Manifests = append(index.Manifests, referrer)
		}
		_ = json.NewEncoder(w).Encode(index)
	case prefix + "manifests/" + referrer.Digest.String():
		registry.manifestReads.Add(1)
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		_, _ = w.Write(manifest)
	case prefix + "blobs/" + blob.Digest.String():
		registry.blobReads.Add(1)
		if registry.blobStatus != 0 {
			w.WriteHeader(registry.blobStatus)
			return
		}
		_, _ = w.Write(registry.bundle)
	default:
		http.NotFound(w, r)
	}
}
