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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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
	return admitWithLimits(t, address, client, defaultLimits, current, tags)
}

func admitWithLimits(t *testing.T, address string, client *http.Client, limits collectLimits, current bool, tags func() (map[string]string, error)) extensionprovenance.Record {
	t.Helper()
	repository, err := payloadbundle.NewRepository(address+"/owner/extension", client, false)
	if err != nil {
		t.Fatal(err)
	}
	repository.PlainHTTP = true
	request := Request{Repository: fixture.Repository, ManifestDigest: fixture.ManifestDigest, ReleasedTags: tags}
	writer := extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "v2026.11.10"}
	record, _, err := collectAndAdmit(t.Context(), repository, request, writer, limits, func() TrustRoot {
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
		name       string
		referrers  int
		blobSize   int
		limits     collectLimits
		wantReason string
		maxFetches int32
	}{
		{name: "referrers", referrers: 3 * maxReferrers, blobSize: 16, limits: defaultLimits, wantReason: "referrer cap", maxFetches: maxReferrers},
		{name: "evidence bytes", referrers: 10, blobSize: 1000, limits: collectLimits{referrers: maxReferrers, evidenceBytes: 2500}, wantReason: "evidence byte cap", maxFetches: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := newManyReferrers(t, test.referrers, test.blobSize)
			server := httptest.NewServer(registry)
			defer server.Close()

			record := admitWithLimits(t, strings.TrimPrefix(server.URL, "http://"), server.Client(), test.limits, true, nil)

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
		{name: "over the cap", manifestSizes: []int{manifestCap + 1}, want: extensionprovenance.Unavailable},
		{name: "over the cap before a small one", manifestSizes: []int{manifestCap + 1, 0}, want: extensionprovenance.Verified, manifestFetches: 1, blobFetches: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := newManyReferrers(t, 0, 0)
			for i, size := range test.manifestSizes {
				// Trailing space keeps each bundle valid with its own digest.
				registry.add(t, append(jsonFixture(t, "valid"), strings.Repeat(" ", i)...), size)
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
			if test.want == extensionprovenance.Unavailable {
				for _, want := range []string{"referrer manifest cap", "65536 bytes"} {
					if !strings.Contains(record.Reason, want) {
						t.Errorf("reason %q does not name %q", record.Reason, want)
					}
				}
			}
		})
	}
}

// A sender that keeps making progress must not hold a referrer manifest read
// open past the metadata deadline, which an idle timeout alone would allow.
func TestReferrerManifestSlowSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry := newManyReferrers(t, 1, 16)
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			response := httptest.NewRecorder()
			registry.ServeHTTP(response, r)
			result := response.Result()
			result.Request = r
			result.ContentLength = int64(response.Body.Len())
			if strings.Contains(r.URL.Path, "/manifests/") {
				result.Body = &trickle{ctx: r.Context(), data: result.Body, interval: 59 * time.Second}
			}
			return result, nil
		})}

		start := time.Now()
		record := admitFromRegistry(t, "registry.example", client, true, nil)

		if elapsed := time.Since(start); record.Verdict != extensionprovenance.Unavailable || elapsed > payloadbundle.MetadataReadTimeout {
			t.Fatalf("verdict = %s after %s, want unavailable within %s: %s", record.Verdict, elapsed, payloadbundle.MetadataReadTimeout, record.Reason)
		}
		if manifests, blobs := registry.manifestReads.Load(), registry.blobReads.Load(); manifests == 0 || blobs != 0 {
			t.Fatalf("fetched %d referrer manifests and %d bundles, want an abandoned manifest read only", manifests, blobs)
		}
	})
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

// manyReferrers serves count bundle-typed referrers of the fixture manifest,
// each carrying a distinct unparseable blob, in pages of manyReferrersPage.
type manyReferrers struct {
	manifests     []ocispec.Descriptor
	content       map[string][]byte
	pages         atomic.Int32
	manifestReads atomic.Int32
	blobReads     atomic.Int32
}

func newManyReferrers(t *testing.T, count, blobSize int) *manyReferrers {
	t.Helper()
	registry := &manyReferrers{content: make(map[string][]byte)}
	for i := range count {
		registry.add(t, []byte(fmt.Sprintf("%0*d", blobSize, i)), 0)
	}
	return registry
}

// add lists one more referrer carrying blob. A non-zero manifestSize pads the
// referrer manifest to exactly that many bytes.
func (registry *manyReferrers) add(t *testing.T, blob []byte, manifestSize int) {
	t.Helper()
	subject := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.Digest(fixture.ManifestDigest)}
	layer := ocispec.Descriptor{MediaType: bundleArtifactType, Digest: digest.FromBytes(blob), Size: int64(len(blob))}
	document := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, ArtifactType: bundleArtifactType,
		Subject: &subject, Config: ocispec.DescriptorEmptyJSON, Layers: []ocispec.Descriptor{layer},
	}
	marshal := func() []byte {
		manifest, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		return manifest
	}
	manifest := marshal()
	if manifestSize != 0 {
		document.Annotations = map[string]string{"padding": "x"}
		document.Annotations["padding"] = strings.Repeat("x", 1+manifestSize-len(marshal()))
		if manifest = marshal(); len(manifest) != manifestSize {
			t.Fatalf("padded referrer manifest is %d bytes, want %d", len(manifest), manifestSize)
		}
	}
	referrer := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, ArtifactType: bundleArtifactType, Digest: digest.FromBytes(manifest), Size: int64(len(manifest))}
	registry.manifests = append(registry.manifests, referrer)
	registry.content["manifests/"+referrer.Digest.String()] = manifest
	registry.content["blobs/"+layer.Digest.String()] = blob
}

func (registry *manyReferrers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const prefix = "/v2/owner/extension/"
	if r.URL.Path == prefix+"referrers/"+fixture.ManifestDigest {
		registry.pages.Add(1)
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
	_, _ = w.Write(data)
}

func TestAdmitReleasesOutOfScopeBytes(t *testing.T) {
	noise := Attestation{Digest: digest.FromString("noise").String(), MediaType: bundleArtifactType, Data: []byte("not a bundle")}
	attestations := []Attestation{noise}
	request := Request{Repository: fixture.Repository, ManifestDigest: fixture.ManifestDigest}
	writer := extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "v2026.11.10"}

	record, _, err := admit(TrustRoot{Current: true}, request, attestations, true, writer)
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
	cacheDir, mirror, admit := worldAdmission(t, anchor, files)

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
			cacheDir, mirror, admit := worldAdmission(t, anchor, files)
			if test.prepare != nil {
				test.prepare(t, cacheDir, mirror, admit)
			}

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
			for _, want := range []string{cacheDir, test.cause} {
				if !strings.Contains(record.Reason, want) {
					t.Errorf("reason does not report %q: %s", want, record.Reason)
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
func worldAdmission(t *testing.T, anchor []byte, files map[string][]byte) (cacheDir, mirrorURL string, admit func() extensionprovenance.Record) {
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
		record, _, err := collectAndAdmitFrom(t.Context(), services, ref, fixture.ManifestDigest, policy, writer, registry.Client(), false)
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
}
