package verify

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	fixture "github.com/katl-dev/katl/internal/extensionprovenance/provenancetest"
)

func TestReleasedTagsFollowsLink(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected method or credentials: %s", r.Method)
		}
		switch r.URL.RequestURI() {
		case "/matching-refs?per_page=100":
			w.Header().Set("Link", `</matching-refs?cursor=opaque>; rel="next", </matching-refs?page=3>; rel="last"`)
			fmt.Fprint(w, "[]")
		case "/matching-refs?cursor=opaque":
			fmt.Fprintf(w, `[{"ref":"refs/tags/extension-workflow/v2026.11.10","object":{"type":"commit","sha":%q}}]`, fixture.ReleasedCommit)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	tags, err := releasedTags(t.Context(), server.Client(), server.URL+"/matching-refs?per_page=100", t.TempDir())
	if err != nil || len(tags) != 1 || tags["extension-workflow/v2026.11.10"] != fixture.ReleasedCommit || reads.Load() != 2 {
		t.Fatalf("released tags = %v, err %v, requests %d", tags, err, reads.Load())
	}
}

func TestReleasedTagsRevalidatesCache(t *testing.T) {
	const tag = "extension-workflow/v2026.11.10"
	var denied atomic.Bool
	var conditional atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if denied.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("If-None-Match") == `"stable"` {
			conditional.Store(true)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"stable"`)
		fmt.Fprintf(w, `[{"ref":%q,"object":{"type":"commit","sha":%q}}]`, "refs/tags/"+tag, fixture.ReleasedCommit)
	}))
	defer server.Close()

	cache := t.TempDir()
	read := func() (map[string]string, error) {
		return releasedTags(t.Context(), server.Client(), server.URL, cache)
	}
	if tags, err := read(); err != nil || tags[tag] != fixture.ReleasedCommit {
		t.Fatalf("initial lookup = %v, %v", tags, err)
	}
	if tags, err := read(); err != nil || tags[tag] != fixture.ReleasedCommit || !conditional.Load() {
		t.Fatalf("cache revalidation = %v, %v, conditional %t", tags, err, conditional.Load())
	}

	denied.Store(true)
	if tags, err := read(); err == nil || tags != nil {
		t.Fatalf("failed refresh returned cached evidence: %v, %v", tags, err)
	}
	if _, err := os.Stat(filepath.Join(cache, "extension-workflow-tags.json")); err != nil {
		t.Fatal(err)
	}
}

func TestReleasedTagsFullPageCanGainNextPage(t *testing.T) {
	var grew atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			fmt.Fprintf(w, `[{"ref":"refs/tags/extension-workflow/v2026.11.100","object":{"type":"tag","sha":%q}}]`, fixture.ReleasedCommit)
			return
		}
		if r.Header.Get("If-None-Match") == `"first-page"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"first-page"`)
		if grew.Load() {
			w.Header().Set("Link", `<?per_page=100&page=2>; rel="next"`)
		}
		refs := make([]gitRef, 100)
		for i := range refs {
			refs[i].Ref = fmt.Sprintf("refs/tags/extension-workflow/v2026.11.%d", i)
			refs[i].Object.Type = "commit"
			refs[i].Object.SHA = fixture.ReleasedCommit
		}
		_ = json.NewEncoder(w).Encode(refs)
	}))
	defer server.Close()

	cache := t.TempDir()
	if tags, err := releasedTags(t.Context(), server.Client(), server.URL, cache); err != nil || len(tags) != 100 {
		t.Fatalf("initial tag table has %d tags, %v", len(tags), err)
	}
	grew.Store(true)
	if tags, err := releasedTags(t.Context(), server.Client(), server.URL, cache); err == nil || tags != nil {
		t.Fatalf("annotated tag on a new page did not invalidate the listing: %d tags, %v", len(tags), err)
	}
}
