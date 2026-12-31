package verify

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/katl-dev/katl/internal/persistedrecord"
	"github.com/katl-dev/katl/internal/retry"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/theupdateframework/go-tuf/v2/metadata"
	"github.com/theupdateframework/go-tuf/v2/metadata/config"
	"github.com/theupdateframework/go-tuf/v2/metadata/fetcher"
	"github.com/theupdateframework/go-tuf/v2/metadata/updater"
)

const trustedRootTarget = "trusted_root.json"

// The public-good target shipped by github.com/sigstore/sigstore v1.10.8.
// sigstore-go supplies the separate TUF bootstrap root via tuf.DefaultRoot.
//
//go:embed trusted_root.json
var embeddedTrustedRoot []byte

type cachedTrustRoot struct {
	Expires time.Time       `json:"expires"`
	Target  json.RawMessage `json:"target"`
}

func loadTrustRoot(ctx context.Context, cacheDir, mirror string, anchor []byte, client *http.Client) TrustRoot {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()

	cachePath := ""
	if cacheDir != "" {
		cachePath = filepath.Join(cacheDir, "sigstore-"+tuf.URLToPath(mirror)+".json")
	}
	var material *root.TrustedRoot
	var saveErr error
	refreshErr := retryLookup(ctx, func(ctx context.Context) error {
		var err error
		material, saveErr, err = refreshTrustRoot(ctx, cacheDir, cachePath, mirror, anchor, client)
		return err
	})
	if refreshErr == nil {
		return TrustRoot{Material: material, Current: true, cacheErr: cacheFailure(cacheDir, saveErr)}
	}

	cacheErr := cacheFailure(cacheDir, refreshErr)
	if cachePath != "" {
		data, err := os.ReadFile(cachePath)
		var cached cachedTrustRoot
		if err == nil && json.Unmarshal(data, &cached) == nil {
			if material, err := root.NewTrustedRootFromJSON(cached.Target); err == nil {
				return TrustRoot{Material: material, Current: time.Now().Before(cached.Expires), cacheErr: cacheErr}
			}
		}
	}
	material, err := root.NewTrustedRootFromJSON(embeddedTrustedRoot)
	if err != nil {
		return TrustRoot{cacheErr: cacheErr}
	}
	return TrustRoot{Material: material, cacheErr: cacheErr}
}

// CacheWarning reports that the trust root cache could not be created or
// written, or nil.
func (t TrustRoot) CacheWarning() error { return t.cacheErr }

// cacheFailure returns the error to report when err shows that the cache could
// not be created or written, and nil otherwise. A refresh touches the
// filesystem only through the cache.
func cacheFailure(cacheDir string, err error) error {
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	if !errors.As(err, &pathErr) && !errors.As(err, &linkErr) {
		return nil
	}
	return fmt.Errorf("cannot create or write the extension cache directory %s; make it a writable directory and retry: %w", cacheDir, err)
}

// refreshTrustRoot returns a saveErr when it verified the trust root but could
// not cache it for later use.
func refreshTrustRoot(ctx context.Context, cacheDir, cachePath, mirror string, anchor []byte, client *http.Client) (material *root.TrustedRoot, saveErr, err error) {
	cfg, err := config.New(mirror, anchor)
	if err != nil {
		return nil, nil, err
	}
	cfg.DisableLocalCache = cacheDir == ""
	if !cfg.DisableLocalCache {
		cfg.LocalMetadataDir = filepath.Join(cacheDir, "tuf", tuf.URLToPath(mirror))
		cfg.LocalTargetsDir = filepath.Join(cfg.LocalMetadataDir, "targets")
	}
	downloader := fetcher.NewDefaultFetcher()
	downloader.SetHTTPClient(tufHTTPClient{ctx, retry.Client(client)})
	cfg.Fetcher = downloader

	tufClient, err := updater.New(cfg)
	if err != nil {
		return nil, nil, err
	}
	if err := tufClient.Refresh(); err != nil {
		return nil, nil, err
	}
	target, err := tufClient.GetTargetInfo(trustedRootTarget)
	if err != nil {
		return nil, nil, err
	}
	cached, data, err := tufClient.FindCachedTarget(target, "")
	if err != nil {
		return nil, nil, err
	}
	if cached == "" {
		_, data, err = tufClient.DownloadTarget(target, "", "")
		if err != nil {
			return nil, nil, err
		}
	}
	material, err = root.NewTrustedRootFromJSON(data)
	if err != nil {
		return nil, nil, err
	}

	if cachePath != "" {
		// Publish the verified target and its signed timestamp expiry together.
		// A partial refresh cannot extend the lifetime of an older target.
		cache := cachedTrustRoot{Expires: tufClient.GetTrustedMetadataSet().Timestamp.Signed.Expires, Target: data}
		if encoded, err := json.Marshal(cache); err == nil {
			saveErr = persistedrecord.WriteFileAtomic(cachePath, encoded, 0o600)
		}
	}
	return material, saveErr, nil
}

// The upstream fetcher enforces TUF's download limits and makes one attempt.
// Supply the retry attempt's context to every request it builds.
type tufHTTPClient struct {
	ctx    context.Context
	client *http.Client
}

func (c tufHTTPClient) Do(req *http.Request) (*http.Response, error) {
	return c.client.Do(req.WithContext(c.ctx))
}

const lookupTimeout = 30 * time.Second

func retryLookup(ctx context.Context, read func(context.Context) error) error {
	backoff := retry.NewBackoff(500*time.Millisecond, 2*time.Second)
	return backoff.DoAttempts(ctx, 3, read, retryableLookup)
}

// retryableLookup adds the statuses of a TUF download and a GitHub listing to
// the shared transport classification.
func retryableLookup(err error) bool {
	var response *metadata.ErrDownloadHTTP
	if errors.As(err, &response) {
		return retry.TransientStatus(response.StatusCode)
	}
	var status httpStatusError
	if errors.As(err, &status) {
		return retry.TransientStatus(int(status))
	}
	return retry.TransientAttempt(err)
}
