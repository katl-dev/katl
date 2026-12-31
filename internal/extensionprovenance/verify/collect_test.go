package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	fixture "github.com/katl-dev/katl/internal/extensionprovenance/provenancetest"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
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
	record, _, err := CollectAndAdmit(t.Context(), ref, fixture.ManifestDigest, extensionprovenance.Policy{}, writer, WorkstationLookups(t.Context()), server.Client(), false)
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
	return admitWithLimits(t, t.Context(), address, client, defaultLimits, current, tags)
}

func admitWithLimits(t *testing.T, ctx context.Context, address string, client *http.Client, limits collectLimits, current bool, tags func() (map[string]string, error)) extensionprovenance.Record {
	t.Helper()
	repository, err := payloadbundle.NewRepository(address+"/owner/extension", client, false)
	if err != nil {
		t.Fatal(err)
	}
	repository.PlainHTTP = true
	request := Request{Repository: fixture.Repository, ManifestDigest: fixture.ManifestDigest, ReleasedTags: tags}
	writer := extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "v2026.11.10"}
	record, _, err := collectAndAdmit(ctx, repository, request, writer, limits, func() TrustRoot {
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

func TestCollectionCaps(t *testing.T) {
	for _, test := range []struct {
		name          string
		referrers     int
		blobSize      int
		evidenceBytes int64
		wantReason    string
		maxFetches    int32
	}{
		{name: "referrers", referrers: 3 * maxReferrers, blobSize: 16, evidenceBytes: maxEvidenceBytes, wantReason: "referrer cap", maxFetches: maxReferrers},
		{name: "evidence bytes", referrers: 10, blobSize: 1000, evidenceBytes: 2500, wantReason: "evidence byte cap", maxFetches: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := newManyReferrers(t, test.referrers, test.blobSize)
			server := httptest.NewServer(registry)
			defer server.Close()

			limits := defaultLimits
			limits.evidenceBytes = test.evidenceBytes

			record := admitWithLimits(t, t.Context(), strings.TrimPrefix(server.URL, "http://"), server.Client(), limits, true, nil)

			if record.Verdict != extensionprovenance.Unavailable || record.AttestationsListed || !strings.Contains(record.Reason, test.wantReason) {
				t.Fatalf("verdict/listed = %s/%t, want unavailable/false naming %q: %s", record.Verdict, record.AttestationsListed, test.wantReason, record.Reason)
			}
			if got := registry.blobReads.Load(); got > test.maxFetches || got == 0 {
				t.Fatalf("fetched %d bundles, want 1 to %d", got, test.maxFetches)
			}
			if got := registry.manifestReads.Load(); got > test.maxFetches+1 {
				t.Fatalf("fetched %d referrer manifests, want at most %d", got, test.maxFetches+1)
			}
			if pages := registry.pages.Load(); test.name == "referrers" && pages >= int32(test.referrers/manyReferrersPage) {
				t.Fatalf("listed %d pages, want paging to stop before the last", pages)
			}
			for _, evidence := range record.Evidence {
				if evidence.Class == extensionprovenance.OutOfScope || len(evidence.Data) != 0 {
					t.Fatalf("retained out-of-scope evidence %+v", evidence)
				}
			}
		})
	}
}

// The manifest cap is 64 KiB, far below the bundle cap: only the descriptor
// size decides whether a referrer manifest is fetched, and an oversized one
// must not hide the attestations listed after it.
func TestReferrerManifestCap(t *testing.T) {
	const manifestCap = 64 << 10
	for _, test := range []struct {
		name                         string
		manifestSizes                []int
		want                         extensionprovenance.Verdict
		manifestFetches, blobFetches int32
	}{
		{name: "at the cap", manifestSizes: []int{manifestCap}, want: extensionprovenance.Verified, manifestFetches: 1, blobFetches: 1},
		{name: "over the cap", manifestSizes: []int{manifestCap + 1}, want: extensionprovenance.Unsigned},
		{name: "over the cap before a small one", manifestSizes: []int{manifestCap + 1, 0}, want: extensionprovenance.Verified, manifestFetches: 1, blobFetches: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := newManyReferrers(t, 0, 0)
			for i, size := range test.manifestSizes {
				// Trailing space keeps each bundle valid with its own digest.
				var edits []func(*ocispec.Manifest)
				if size != 0 {
					edits = append(edits, padTo(t, size))
				}
				registry.add(t, append(jsonFixture(t, "valid"), strings.Repeat(" ", i)...), edits...)
			}
			server := httptest.NewServer(registry)
			defer server.Close()

			record := admitFromRegistry(t, strings.TrimPrefix(server.URL, "http://"), server.Client(), true, nil)

			if record.Verdict != test.want || !record.AttestationsListed {
				t.Fatalf("verdict/listed = %s/%t, want %s/true: %s", record.Verdict, record.AttestationsListed, test.want, record.Reason)
			}
			if manifests, blobs := registry.manifestReads.Load(), registry.blobReads.Load(); manifests != test.manifestFetches || blobs != test.blobFetches {
				t.Fatalf("fetched %d referrer manifests and %d bundles, want %d and %d", manifests, blobs, test.manifestFetches, test.blobFetches)
			}
			if test.want == extensionprovenance.Unsigned {
				for _, want := range []string{"referrer manifest cap", "65536 bytes"} {
					if !strings.Contains(record.Reason, want) {
						t.Errorf("reason %q does not name %q", record.Reason, want)
					}
				}
			}
		})
	}
}

// A referrer that the registry serves as its digest names it, but that cannot
// hold a Katl bundle attestation, says nothing about the selection, and asking
// again cannot change that.
func TestRejectedReferrers(t *testing.T) {
	const bundleCap = 32 << 20
	otherSubject := digest.FromString("another selection")
	for _, test := range []struct {
		name     string
		manifest func(*ocispec.Manifest)
		raw      string // served as the referrer manifest instead
		listing  func(*ocispec.Descriptor)
		ofLayer  bool // the reason line names the bundle layer, not the referrer
		want     string
	}{
		{
			name:    "index descriptor",
			listing: func(d *ocispec.Descriptor) { d.MediaType = ocispec.MediaTypeImageIndex },
			want:    `referrer has media type "application/vnd.oci.image.index.v1+json", not an OCI image manifest`,
		},
		{
			name:     "manifest over the cap",
			manifest: padTo(t, 64<<10+1),
			want:     "referrer manifest cap of 65536 bytes exceeded (declared 65537 bytes)",
		},
		{name: "unparsable manifest", raw: "{", want: "referrer manifest does not parse: "},
		{
			name:     "other artifact type",
			manifest: func(m *ocispec.Manifest) { m.ArtifactType = "application/spdx+json" },
			want:     `referrer manifest has artifact type "application/spdx+json"`,
		},
		{
			name: "oversized artifact type with a line break",
			manifest: func(m *ocispec.Manifest) {
				m.ArtifactType = "spdx\n" + fixture.ManifestDigest + ": verified" + strings.Repeat("x", 32<<10)
			},
			want: `referrer manifest has artifact type "spdx\n`,
		},
		{
			name:     "other subject",
			manifest: func(m *ocispec.Manifest) { m.Subject.Digest = otherSubject },
			want:     fmt.Sprintf("referrer manifest names subject %q, not this selection", otherSubject),
		},
		{name: "no subject", manifest: func(m *ocispec.Manifest) { m.Subject = nil }, want: "referrer manifest names no subject"},
		{name: "no layers", manifest: func(m *ocispec.Manifest) { m.Layers = []ocispec.Descriptor{} }, want: "referrer manifest has 0 layers"},
		{
			name:     "two layers",
			manifest: func(m *ocispec.Manifest) { m.Layers = append(m.Layers, m.Layers[0]) },
			want:     "referrer manifest has 2 layers",
		},
		{
			name:     "layer media type",
			manifest: func(m *ocispec.Manifest) { m.Layers[0].MediaType = "application/octet-stream" },
			want:     `bundle layer has media type "application/octet-stream"`,
		},
		{
			name:     "SHA-512 layer digest",
			manifest: func(m *ocispec.Manifest) { m.Layers[0].Digest = digest.SHA512.FromString("bundle") },
			want:     "is not a SHA-256 digest",
		},
		{name: "empty layer", manifest: func(m *ocispec.Manifest) { m.Layers[0].Size = 0 }, ofLayer: true, want: "bundle layer is empty"},
		{
			name:     "negative layer size",
			manifest: func(m *ocispec.Manifest) { m.Layers[0].Size = -1 },
			ofLayer:  true,
			want:     "bundle layer declares a negative size (-1 bytes)",
		},
		{
			name:     "layer over the cap",
			manifest: func(m *ocispec.Manifest) { m.Layers[0].Size = bundleCap + 1 },
			ofLayer:  true,
			want:     "bundle layer cap of 33554432 bytes exceeded (declared 33554433 bytes)",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := newManyReferrers(t, 0, 0)
			bundle := jsonFixture(t, "valid")
			var referrer ocispec.Descriptor
			switch {
			case test.raw != "":
				referrer = registry.list([]byte(test.raw))
			case test.manifest != nil:
				referrer = registry.add(t, bundle, test.manifest)
			default:
				referrer = registry.add(t, bundle)
			}
			if test.listing != nil {
				test.listing(&registry.manifests[0])
			}
			server := httptest.NewServer(registry)
			defer server.Close()

			record := admitFromRegistry(t, strings.TrimPrefix(server.URL, "http://"), server.Client(), true, nil)

			if record.Verdict != extensionprovenance.Unsigned || !record.AttestationsListed || len(record.Evidence) != 0 {
				t.Fatalf("verdict/listed/evidence = %s/%t/%d, want unsigned/true/0: %s", record.Verdict, record.AttestationsListed, len(record.Evidence), record.Reason)
			}
			named := referrer.Digest
			if test.ofLayer {
				named = digest.FromBytes(bundle)
			}
			if !strings.HasPrefix(record.Reason, named.String()+": ") || !strings.Contains(record.Reason, test.want) ||
				!strings.HasSuffix(record.Reason, "; a retry will not change this") {
				t.Errorf("reason for %s does not say %q and that a retry will not help: %s", named, test.want, record.Reason)
			}
			if strings.ContainsFunc(record.Reason, unicode.IsControl) || len(record.Reason) > 1024 {
				t.Errorf("reason is not one bounded line: %d bytes %.2048q", len(record.Reason), record.Reason)
			}
			if got := registry.blobReads.Load(); got != 0 {
				t.Errorf("fetched %d bundles of a rejected referrer", got)
			}
			if got := Reverify(record, extensionprovenance.Policy{}, Lookups{}); !got.Verified {
				t.Errorf("record does not re-verify: %s", got.Reason)
			}
		})
	}
}

func TestRejectedReferrerBesideEvidence(t *testing.T) {
	for _, test := range []struct {
		name, bundle   string
		manifestStatus int
		want           extensionprovenance.Verdict
		class          extensionprovenance.Class
	}{
		{name: "valid", bundle: "valid", want: extensionprovenance.Verified, class: extensionprovenance.Valid},
		{name: "failed", bundle: "bad-signature", want: extensionprovenance.Invalid, class: extensionprovenance.Failed},
		{name: "indeterminate", bundle: "valid", manifestStatus: http.StatusServiceUnavailable, want: extensionprovenance.Unavailable, class: extensionprovenance.Indeterminate},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := newManyReferrers(t, 0, 0)
			rejected := registry.add(t, []byte("unused"), func(m *ocispec.Manifest) { m.Layers = append(m.Layers, m.Layers[0]) })
			other := registry.add(t, jsonFixture(t, test.bundle))
			if test.manifestStatus != 0 {
				registry.refusals["manifests/"+other.Digest.String()] = refusal{status: test.manifestStatus}
			}
			server := httptest.NewServer(registry)
			defer server.Close()

			record := admitFromRegistry(t, strings.TrimPrefix(server.URL, "http://"), server.Client(), true, nil)

			if record.Verdict != test.want || !record.AttestationsListed {
				t.Fatalf("verdict/listed = %s/%t, want %s/true: %s", record.Verdict, record.AttestationsListed, test.want, record.Reason)
			}
			if want := rejected.Digest.String() + ": referrer manifest has 2 layers"; !strings.Contains(record.Reason, want) {
				t.Errorf("reason does not report %q: %s", want, record.Reason)
			}
			if len(record.Evidence) != 1 || record.Evidence[0].Class != test.class {
				t.Errorf("evidence = %+v, want only the %s attestation", record.Evidence, test.class)
			}
		})
	}
}

// A fetch that fails, including one answered with other bytes than the digest
// names, may succeed later and must stay unavailable.
func TestUnfetchedReferrers(t *testing.T) {
	const manifestFetch, blobFetch = "referrer manifest could not be fetched: ", "attestation blob could not be fetched: "
	for _, test := range []struct {
		name    string
		blob    bool // the fault is in the bundle blob, not the referrer manifest
		refusal refusal
		altered bool // serve other bytes of the same length
		want    []string
	}{
		{name: "manifest unavailable", refusal: refusal{status: http.StatusServiceUnavailable}, want: []string{manifestFetch, "503"}},
		{name: "manifest altered", altered: true, want: []string{manifestFetch, "mismatch"}},
		{
			name: "manifest refused with a forged line",
			refusal: refusal{
				status: http.StatusForbidden,
				body: `{"errors":[{"code":"DENIED","message":"no\n` + fixture.ManifestDigest + `: verified\u001b[2J` +
					strings.Repeat("x", 4096) + `"}]}`,
			},
			want: []string{manifestFetch, "403", "denied"},
		},
		{name: "bundle missing", blob: true, refusal: refusal{status: http.StatusNotFound}, want: []string{blobFetch, "not found"}},
		{name: "bundle altered", blob: true, altered: true, want: []string{blobFetch, "mismatch"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := newManyReferrers(t, 0, 0)
			bundle := jsonFixture(t, "valid")
			referrer := registry.add(t, bundle)
			evidence, key := referrer.Digest, "manifests/"+referrer.Digest.String()
			if test.blob {
				evidence = digest.FromBytes(bundle)
				key = "blobs/" + evidence.String()
			}
			if test.refusal.status != 0 {
				registry.refusals[key] = test.refusal
			}
			if test.altered {
				registry.content[key] = []byte(strings.Repeat("x", len(registry.content[key])))
			}
			server := httptest.NewServer(registry)
			defer server.Close()

			record := admitFromRegistry(t, strings.TrimPrefix(server.URL, "http://"), server.Client(), true, nil)

			if record.Verdict != extensionprovenance.Unavailable || !record.AttestationsListed {
				t.Fatalf("verdict/listed = %s/%t, want unavailable/true: %s", record.Verdict, record.AttestationsListed, record.Reason)
			}
			for _, want := range append(test.want, evidence.String()+": ") {
				if !strings.Contains(record.Reason, want) {
					t.Errorf("reason does not report %q: %s", want, record.Reason)
				}
			}
			if !strings.HasSuffix(record.Reason, "; a retry may help") {
				t.Errorf("reason does not say a retry may help: %s", record.Reason)
			}
			if strings.ContainsFunc(record.Reason, unicode.IsControl) || len(record.Reason) > 1024 {
				t.Errorf("reason is not one bounded line: %d bytes %.2048q", len(record.Reason), record.Reason)
			}
			if len(record.Evidence) != 1 || record.Evidence[0].Digest != evidence.String() ||
				record.Evidence[0].Data != nil || record.Evidence[0].Class != extensionprovenance.Indeterminate {
				t.Errorf("unfetched attestation did not retain its descriptor: %+v", record.Evidence)
			}
		})
	}
}

// The operator needs the cause of a failed listing to judge whether a retry or a
// change of credentials will help.
func TestFailedReferrerListing(t *testing.T) {
	for _, test := range []struct {
		name    string
		refusal refusal
		entry   digest.Digest // listed in place of a referrer digest
		want    []string
	}{
		{name: "unavailable", refusal: refusal{status: http.StatusServiceUnavailable}, want: []string{"referrer listing failed: ", "503", "; a retry may help"}},
		{
			name: "refused with a forged line",
			refusal: refusal{
				status: http.StatusForbidden,
				body: `{"errors":[{"code":"DENIED","message":"no\n` + fixture.ManifestDigest + `: verified\u001b[2J` +
					strings.Repeat("x", 4096) + `"}]}`,
			},
			want: []string{"referrer listing failed: ", "403", "denied"},
		},
		{name: "unusable entry", entry: "sha256:short", want: []string{`referrer listing has an entry with digest "sha256:short"`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := newManyReferrers(t, 1, 16)
			if test.refusal.status != 0 {
				registry.refusals["referrers"] = test.refusal
			}
			if test.entry != "" {
				registry.manifests[0].Digest = test.entry
			}
			server := httptest.NewServer(registry)
			defer server.Close()

			record := admitFromRegistry(t, strings.TrimPrefix(server.URL, "http://"), server.Client(), true, nil)

			if record.Verdict != extensionprovenance.Unavailable || record.AttestationsListed {
				t.Fatalf("verdict/listed = %s/%t, want unavailable/false: %s", record.Verdict, record.AttestationsListed, record.Reason)
			}
			for _, want := range test.want {
				if !strings.Contains(record.Reason, want) {
					t.Errorf("reason does not report %q: %s", want, record.Reason)
				}
			}
			if strings.Count(record.Reason, "\n") != 1 || strings.ContainsFunc(strings.ReplaceAll(record.Reason, "\n", ""), unicode.IsControl) || len(record.Reason) > 1024 {
				t.Errorf("registry text is not one bounded line: %d bytes %.2048q", len(record.Reason), record.Reason)
			}
		})
	}
}

// A sender that keeps making progress must not hold a referrer manifest read
// open past the metadata deadline, which an idle timeout alone would allow.
func TestReferrerManifestSlowSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry := newManyReferrers(t, 1, 16)
		client := slowClient(registry, 0, "/manifests/")
		limits := defaultLimits
		limits.deadline = 2 * payloadbundle.MetadataReadTimeout

		start := time.Now()
		record := admitWithLimits(t, t.Context(), "registry.example", client, limits, true, nil)

		if elapsed := time.Since(start); record.Verdict != extensionprovenance.Unavailable || elapsed > payloadbundle.MetadataReadTimeout {
			t.Fatalf("verdict = %s after %s, want unavailable within %s: %s", record.Verdict, elapsed, payloadbundle.MetadataReadTimeout, record.Reason)
		}
		if manifests, blobs := registry.manifestReads.Load(), registry.blobReads.Load(); manifests == 0 || blobs != 0 {
			t.Fatalf("fetched %d referrer manifests and %d bundles, want an abandoned manifest read only", manifests, blobs)
		}
	})
}

// Reads that keep making progress, or that each end within their own bounds,
// must not hold collection open past its deadline. What was collected before the
// deadline decides the verdict as it does for any incomplete listing.
func TestCollectionDeadline(t *testing.T) {
	const valid, failed, indeterminate = extensionprovenance.Valid, extensionprovenance.Failed, extensionprovenance.Indeterminate
	for _, test := range []struct {
		name    string
		bundles []string      // fixtures in listing order; empty is an unrelated blob
		trickle string        // which read of the last referrer never ends
		pace    time.Duration // delay before every response
		want    extensionprovenance.Verdict
		classes []extensionprovenance.Class // retained evidence, sorted
	}{
		{name: "listing", bundles: []string{"valid"}, trickle: "referrers", want: extensionprovenance.Unavailable},
		{name: "referrer manifest", bundles: []string{"valid"}, trickle: "manifests", want: extensionprovenance.Unavailable, classes: []extensionprovenance.Class{indeterminate}},
		{name: "bundle", bundles: []string{"valid"}, trickle: "blobs", want: extensionprovenance.Unavailable, classes: []extensionprovenance.Class{indeterminate}},
		{name: "after a valid attestation", bundles: []string{"valid", "valid"}, trickle: "blobs", want: extensionprovenance.Verified, classes: []extensionprovenance.Class{indeterminate, valid}},
		{name: "after a failed attestation", bundles: []string{"bad-signature", "valid"}, trickle: "blobs", want: extensionprovenance.Invalid, classes: []extensionprovenance.Class{failed, indeterminate}},
		{name: "after an unrelated attestation", bundles: []string{"", "valid"}, trickle: "manifests", want: extensionprovenance.Unavailable, classes: []extensionprovenance.Class{indeterminate}},
		{name: "reads that each finish", bundles: []string{"valid", "valid", "valid"}, pace: collectionDeadline * 2 / 5, want: extensionprovenance.Unavailable, classes: []extensionprovenance.Class{indeterminate}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				registry := newManyReferrers(t, 0, 0)
				last := make(map[string]string)
				for i, name := range test.bundles {
					// Trailing space gives each copy of a bundle its own digest.
					blob := []byte("unrelated")
					if name != "" {
						blob = append(jsonFixture(t, name), strings.Repeat(" ", i)...)
					}
					last["manifests"] = registry.add(t, blob).Digest.String()
					last["blobs"] = digest.FromBytes(blob).String()
				}
				trickled := ""
				if test.trickle != "" {
					trickled = "/" + test.trickle + "/" + last[test.trickle]
				}

				start := time.Now()
				record := admitFromRegistry(t, "registry.example", slowClient(registry, test.pace, trickled), true, nil)

				if elapsed := time.Since(start); elapsed > collectionDeadline {
					t.Errorf("collection took %s, want at most %s", elapsed, collectionDeadline)
				}
				if record.Verdict != test.want || record.AttestationsListed {
					t.Fatalf("verdict/listed = %s/%t, want %s/false: %s", record.Verdict, record.AttestationsListed, test.want, record.Reason)
				}
				if want := "collection deadline of 5m0s exceeded; a retry may help"; !strings.HasSuffix(record.Reason, "\n"+want) {
					t.Errorf("reason does not end with %q: %s", want, record.Reason)
				}
				var classes []extensionprovenance.Class
				for _, evidence := range record.Evidence {
					classes = append(classes, evidence.Class)
				}
				slices.Sort(classes)
				if !slices.Equal(classes, test.classes) {
					t.Errorf("evidence classes = %v, want %v", classes, test.classes)
				}
			})
		})
	}
}

func TestCollectionEndedByCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry := newManyReferrers(t, 1, 16)
		ctx, cancel := context.WithTimeout(t.Context(), collectionDeadline/5)
		defer cancel()

		start := time.Now()
		record := admitWithLimits(t, ctx, "registry.example", slowClient(registry, 0, "/blobs/"), defaultLimits, true, nil)

		if elapsed := time.Since(start); elapsed > collectionDeadline/5 || record.Verdict != extensionprovenance.Unavailable {
			t.Fatalf("verdict = %s after %s, want unavailable when the caller's context ends: %s", record.Verdict, elapsed, record.Reason)
		}
		if strings.Contains(record.Reason, "collection deadline") {
			t.Fatalf("reason blames the collection deadline for the caller's: %s", record.Reason)
		}
	})
}

// slowClient serves registry in process, so that a test's bubble owns every
// timer. Each response waits for pace, and the body of a request whose path
// contains trickled then arrives a byte at a time.
func slowClient(registry http.Handler, pace time.Duration, trickled string) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(pace):
		}
		response := httptest.NewRecorder()
		registry.ServeHTTP(response, r)
		result := response.Result()
		result.Request = r
		result.ContentLength = int64(response.Body.Len())
		if trickled != "" && strings.Contains(r.URL.Path, trickled) {
			// Under the layer idle timeout, so only a deadline ends the read.
			result.Body = &trickle{ctx: r.Context(), data: result.Body, interval: 59 * time.Second}
		}
		return result, nil
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (send roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return send(r) }

// trickle delivers one byte of data per interval until its request ends.
type trickle struct {
	ctx      context.Context
	data     io.ReadCloser
	interval time.Duration
}

func (body *trickle) Read(p []byte) (int, error) {
	select {
	case <-body.ctx.Done():
		return 0, body.ctx.Err()
	case <-time.After(body.interval):
		return body.data.Read(p[:1])
	}
}

func (body *trickle) Close() error { return body.data.Close() }

const manyReferrersPage = 16

// manyReferrers serves bundle-typed referrers of the fixture manifest in pages
// of manyReferrersPage.
type manyReferrers struct {
	manifests     []ocispec.Descriptor
	content       map[string][]byte
	refusals      map[string]refusal // by content key, served instead of content
	pages         atomic.Int32
	manifestReads atomic.Int32
	blobReads     atomic.Int32
}

type refusal struct {
	status int
	body   string
}

func (refused refusal) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(refused.status)
	_, _ = io.WriteString(w, refused.body)
}

// newManyReferrers lists count referrers, each carrying a distinct unparseable
// blob.
func newManyReferrers(t *testing.T, count, blobSize int) *manyReferrers {
	t.Helper()
	registry := &manyReferrers{content: make(map[string][]byte), refusals: make(map[string]refusal)}
	for i := range count {
		registry.add(t, []byte(fmt.Sprintf("%0*d", blobSize, i)))
	}
	return registry
}

// add lists one more referrer carrying blob, after any edits to its manifest.
func (registry *manyReferrers) add(t *testing.T, blob []byte, edits ...func(*ocispec.Manifest)) ocispec.Descriptor {
	t.Helper()
	subject := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.Digest(fixture.ManifestDigest)}
	layer := ocispec.Descriptor{MediaType: bundleArtifactType, Digest: digest.FromBytes(blob), Size: int64(len(blob))}
	document := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, ArtifactType: bundleArtifactType,
		Subject: &subject, Config: ocispec.DescriptorEmptyJSON, Layers: []ocispec.Descriptor{layer},
	}
	for _, edit := range edits {
		edit(&document)
	}
	registry.content["blobs/"+layer.Digest.String()] = blob
	return registry.list(marshalManifest(t, document))
}

// list lists manifest as one more referrer.
func (registry *manyReferrers) list(manifest []byte) ocispec.Descriptor {
	referrer := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, ArtifactType: bundleArtifactType, Digest: digest.FromBytes(manifest), Size: int64(len(manifest))}
	registry.manifests = append(registry.manifests, referrer)
	registry.content["manifests/"+referrer.Digest.String()] = manifest
	return referrer
}

// padTo grows a referrer manifest to exactly size bytes.
func padTo(t *testing.T, size int) func(*ocispec.Manifest) {
	return func(manifest *ocispec.Manifest) {
		t.Helper()
		manifest.Annotations = map[string]string{"padding": "x"}
		manifest.Annotations["padding"] = strings.Repeat("x", 1+size-len(marshalManifest(t, *manifest)))
		if got := len(marshalManifest(t, *manifest)); got != size {
			t.Fatalf("padded referrer manifest is %d bytes, want %d", got, size)
		}
	}
}

func marshalManifest(t *testing.T, manifest ocispec.Manifest) []byte {
	t.Helper()
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (registry *manyReferrers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const prefix = "/v2/owner/extension/"
	if r.URL.Path == prefix+"referrers/"+fixture.ManifestDigest {
		registry.pages.Add(1)
		if refused, ok := registry.refusals["referrers"]; ok {
			refused.write(w)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		start := min(page*manyReferrersPage, len(registry.manifests))
		end := min(start+manyReferrersPage, len(registry.manifests))
		if end < len(registry.manifests) {
			w.Header().Set("Link", fmt.Sprintf(`<%s?page=%d>; rel="next"`, r.URL.Path, page+1))
		}
		w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
		_ = json.NewEncoder(w).Encode(ocispec.Index{
			Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
			Manifests: registry.manifests[start:end],
		})
		return
	}
	key := strings.TrimPrefix(r.URL.Path, prefix)
	data, ok := registry.content[key]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if strings.HasPrefix(key, "blobs/") {
		registry.blobReads.Add(1)
	} else {
		registry.manifestReads.Add(1)
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
	}
	if refused, ok := registry.refusals[key]; ok {
		refused.write(w)
		return
	}
	_, _ = w.Write(data)
}

func TestAdmitReleasesOutOfScopeBytes(t *testing.T) {
	noise := Attestation{Digest: digest.FromString("noise").String(), MediaType: bundleArtifactType, Data: []byte("not a bundle")}
	attestations := []Attestation{noise}
	request := Request{Repository: fixture.Repository, ManifestDigest: fixture.ManifestDigest}
	writer := extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "v2026.11.10"}

	record, _, err := admit(TrustRoot{Current: true}, request, attestations, true, "", writer)
	if err != nil {
		t.Fatal(err)
	}

	if attestations[0].Data != nil || len(record.Evidence) != 0 {
		t.Fatalf("out-of-scope bytes held = %t, evidence retained = %d", attestations[0].Data != nil, len(record.Evidence))
	}
}

func TestCollectAndAdmitCachesInWorld(t *testing.T) {
	outside := t.TempDir()
	t.Setenv("HOME", outside)
	t.Setenv("XDG_CACHE_HOME", outside)
	t.Setenv("XDG_CONFIG_HOME", outside)
	anchor, files := signedRepository(t, time.Now().Add(time.Hour))
	cacheDir, mirror, admit := worldAdmission(t, anchor, files, new([]error))

	if record := admit(); record.Verdict != extensionprovenance.Verified {
		t.Fatalf("verdict = %s (%s)", record.Verdict, record.Reason)
	}

	// The run must have reached both caches for the check below to mean anything.
	for _, name := range []string{"extension-workflow-tags.json", "sigstore-" + tuf.URLToPath(mirror) + ".json"} {
		if _, err := os.Stat(filepath.Join(cacheDir, name)); err != nil {
			t.Errorf("world cache is missing %s: %v", name, err)
		}
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("admission wrote outside the world: %v, %v", entries, err)
	}
}

func TestCollectAndAdmitReportsUnusableCache(t *testing.T) {
	// A directory in place of cached TUF metadata makes the write fail for any user.
	blockWrites := func(t *testing.T, cacheDir, mirror string) {
		path := filepath.Join(cacheDir, "tuf", tuf.URLToPath(mirror), "root.json")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name    string
		offline bool
		prepare func(t *testing.T, cacheDir, mirror string, admit func() extensionprovenance.Record)
		want    extensionprovenance.Verdict
		cause   string // empty when the cache is usable
	}{
		{
			name: "uncreatable",
			prepare: func(t *testing.T, cacheDir, _ string, _ func() extensionprovenance.Record) {
				if err := os.WriteFile(cacheDir, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want:  extensionprovenance.Unavailable,
			cause: "not a directory",
		},
		{
			name: "trust root cannot be saved",
			prepare: func(t *testing.T, cacheDir, mirror string, _ func() extensionprovenance.Record) {
				if err := os.MkdirAll(filepath.Join(cacheDir, "sigstore-"+tuf.URLToPath(mirror)+".json"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			want:  extensionprovenance.Verified,
			cause: "sigstore-",
		},
		{
			name: "unwritable with a live trust root",
			prepare: func(t *testing.T, cacheDir, mirror string, admit func() extensionprovenance.Record) {
				admit()
				blockWrites(t, cacheDir, mirror)
			},
			want:  extensionprovenance.Verified,
			cause: "root.json",
		},
		{
			name: "unwritable with an expired trust root",
			prepare: func(t *testing.T, cacheDir, mirror string, admit func() extensionprovenance.Record) {
				admit()
				blockWrites(t, cacheDir, mirror)
				expireCachedRoot(t, filepath.Join(cacheDir, "sigstore-"+tuf.URLToPath(mirror)+".json"))
			},
			want:  extensionprovenance.Unavailable,
			cause: "root.json",
		},
		{name: "usable cache with a failing mirror", offline: true, want: extensionprovenance.Unavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			anchor, files := signedRepository(t, time.Now().Add(time.Hour))
			if test.offline {
				files = nil
			}
			var warnings []error
			cacheDir, mirror, admit := worldAdmission(t, anchor, files, &warnings)
			if test.prepare != nil {
				test.prepare(t, cacheDir, mirror, admit)
			}

			warnings = nil
			record := admit()
			if record.Verdict != test.want {
				t.Fatalf("verdict = %s, want %s (%s)", record.Verdict, test.want, record.Reason)
			}
			if test.cause == "" {
				if !strings.Contains(record.Reason, "Sigstore trust root is stale") || strings.Contains(record.Reason, cacheDir) {
					t.Fatalf("reason blames the cache for a mirror failure: %s", record.Reason)
				}
				return
			}
			// The operator is always told. The record carries the cache failure only
			// when it decided the verdict.
			for _, want := range []string{cacheDir, test.cause} {
				if len(warnings) != 1 || !strings.Contains(warnings[0].Error(), want) {
					t.Errorf("warnings do not report %q: %v", want, warnings)
				}
				if got := strings.Contains(record.Reason, want); got != (test.want == extensionprovenance.Unavailable) {
					t.Errorf("reason reports %q = %v under verdict %s: %s", want, got, record.Verdict, record.Reason)
				}
			}
			if strings.Contains(record.Reason, "Sigstore trust root is stale") {
				t.Errorf("reason reports a stale trust root: %s", record.Reason)
			}
		})
	}
}

// worldAdmission points the workstation configuration, and so the cache, at a
// fresh directory. admit evaluates an allowed, released attestation against
// local registry, tag and TUF services.
func worldAdmission(t *testing.T, anchor []byte, files map[string][]byte, warnings *[]error) (cacheDir, mirrorURL string, admit func() extensionprovenance.Record) {
	t.Helper()
	world := t.TempDir()
	t.Setenv("KATLCTL_CONFIG", filepath.Join(world, "katlctl.yaml"))
	t.Setenv("KATLCTL_CONFIG_DIR", "")

	registry := httptest.NewTLSServer(&referrerRegistry{artifact: bundleArtifactType, bundle: jsonFixture(t, "workflow-sha-released")})
	t.Cleanup(registry.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"ref":"refs/tags/extension-workflow/v2026.11.10","object":{"type":"commit","sha":%q}}]`, fixture.ReleasedCommit)
	}))
	t.Cleanup(api.Close)
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if data, ok := files[r.URL.Path]; ok {
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(mirror.Close)

	ref, err := payloadbundle.ParseReference(strings.TrimPrefix(registry.URL, "https://") + "/owner/extension:latest")
	if err != nil {
		t.Fatal(err)
	}
	policy := extensionprovenance.Policy{Sources: []extensionprovenance.Source{{Repository: ref.Name(), GitHub: "example/extensions"}}}
	services := admissionServices{
		tagsURL:   api.URL + strings.TrimPrefix(githubTagsURL, "https://api.github.com"),
		tufMirror: mirror.URL, tufRoot: anchor, client: http.DefaultClient,
	}
	writer := extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "v2026.11.10"}
	return filepath.Join(world, "cache"), mirror.URL, func() extensionprovenance.Record {
		t.Helper()
		lookups := services.lookups(t.Context())
		trustRoot := lookups.TrustRoot
		lookups.TrustRoot = func() TrustRoot {
			trust := trustRoot()
			if warning := trust.CacheWarning(); warning != nil {
				*warnings = append(*warnings, warning)
			}
			return trust
		}
		record, _, err := CollectAndAdmit(t.Context(), ref, fixture.ManifestDigest, policy, writer, lookups, registry.Client(), false)
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
}
