package verify

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore/pkg/signature"
	"github.com/theupdateframework/go-tuf/v2/metadata"
)

func TestTrustRootRefreshAndExpiry(t *testing.T) {
	expires := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	anchor, files := signedRepository(t, expires)
	var offline atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if data, ok := files[r.URL.Path]; ok {
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	cacheDir := t.TempDir()
	load := func() TrustRoot { return loadTrustRoot(t.Context(), cacheDir, server.URL, anchor, server.Client()) }
	refreshed := load()
	if !refreshed.Current || refreshed.Material == nil || len(refreshed.Material.FulcioCertificateAuthorities()) != 1 {
		t.Fatalf("online refresh did not load the signed target: %+v", refreshed)
	}

	offline.Store(true)
	if cached := load(); !cached.Current || cached.Material == nil {
		t.Fatalf("refresh failure discarded live cache: %+v", cached)
	}

	cachePath := filepath.Join(cacheDir, "sigstore-"+tuf.URLToPath(server.URL)+".json")
	data, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var cached cachedTrustRoot
	if err := json.Unmarshal(data, &cached); err != nil {
		t.Fatal(err)
	}
	if !cached.Expires.Equal(expires) {
		t.Fatalf("cached expiry = %s, want signed timestamp expiry %s", cached.Expires, expires)
	}
	expireCachedRoot(t, cachePath)
	if stale := load(); stale.Current || stale.Material == nil {
		t.Fatalf("expired cache after failed refresh = %+v", stale)
	}
	if embedded := loadTrustRoot(t.Context(), t.TempDir(), server.URL, anchor, server.Client()); embedded.Current ||
		embedded.Material == nil || len(embedded.Material.RekorLogs()) == 0 {
		t.Fatalf("embedded root after failed refresh = %+v", embedded)
	}
}

func expireCachedRoot(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cached cachedTrustRoot
	if err := json.Unmarshal(data, &cached); err != nil {
		t.Fatal(err)
	}
	cached.Expires = time.Now().Add(-time.Hour)
	data, err = json.Marshal(cached)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func signedRepository(t *testing.T, expires time.Time) ([]byte, map[string][]byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := signature.LoadSigner(key, crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	tufKey, err := metadata.KeyFromPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	root := metadata.Root(expires.Add(time.Hour))
	root.Signed.ConsistentSnapshot = false
	for role := range root.Signed.Roles {
		if err := root.Signed.AddKey(tufKey, role); err != nil {
			t.Fatal(err)
		}
	}
	data := jsonFixture(t, "trusted-root")
	target, err := metadata.TargetFile().FromBytes(trustedRootTarget, data, "sha256")
	if err != nil {
		t.Fatal(err)
	}
	targets := metadata.Targets(expires.Add(time.Hour))
	targets.Signed.Targets[trustedRootTarget] = target

	return signMetadata(t, signer, root), map[string][]byte{
		"/timestamp.json":               signMetadata(t, signer, metadata.Timestamp(expires)),
		"/snapshot.json":                signMetadata(t, signer, metadata.Snapshot(expires.Add(time.Hour))),
		"/targets.json":                 signMetadata(t, signer, targets),
		"/targets/" + trustedRootTarget: data,
	}
}

func signMetadata[T metadata.Roles](t *testing.T, signer signature.Signer, role *metadata.Metadata[T]) []byte {
	t.Helper()
	if _, err := role.Sign(signer); err != nil {
		t.Fatal(err)
	}
	data, err := role.ToBytes(false)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
