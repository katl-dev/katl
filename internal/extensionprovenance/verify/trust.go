package verify

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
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
	if err := retryLookup(ctx, func(ctx context.Context) error {
		var err error
		material, err = refreshTrustRoot(ctx, cacheDir, cachePath, mirror, anchor, client)
		return err
	}); err == nil {
		return TrustRoot{Material: material, Current: true}
	}

	if cachePath != "" {
		data, err := os.ReadFile(cachePath)
		var cached cachedTrustRoot
		if err == nil && json.Unmarshal(data, &cached) == nil {
			if material, err := root.NewTrustedRootFromJSON(cached.Target); err == nil {
				return TrustRoot{Material: material, Current: time.Now().Before(cached.Expires)}
			}
		}
	}
	material, err := root.NewTrustedRootFromJSON(embeddedTrustedRoot)
	if err != nil {
		return TrustRoot{}
	}
	return TrustRoot{Material: material}
}

func refreshTrustRoot(ctx context.Context, cacheDir, cachePath, mirror string, anchor []byte, client *http.Client) (*root.TrustedRoot, error) {
	cfg, err := config.New(mirror, anchor)
	if err != nil {
		return nil, err
	}
	cfg.DisableLocalCache = cacheDir == ""
	if !cfg.DisableLocalCache {
		cfg.LocalMetadataDir = filepath.Join(cacheDir, "tuf", tuf.URLToPath(mirror))
		cfg.LocalTargetsDir = filepath.Join(cfg.LocalMetadataDir, "targets")
	}
	downloader := fetcher.NewDefaultFetcher()
	downloader.SetHTTPClient(tufHTTPClient{ctx, client})
	cfg.Fetcher = downloader

	tufClient, err := updater.New(cfg)
	if err != nil {
		return nil, err
	}
	if err := tufClient.Refresh(); err != nil {
		return nil, err
	}
	target, err := tufClient.GetTargetInfo(trustedRootTarget)
	if err != nil {
		return nil, err
	}
	cached, data, err := tufClient.FindCachedTarget(target, "")
	if err != nil {
		return nil, err
	}
	if cached == "" {
		_, data, err = tufClient.DownloadTarget(target, "", "")
		if err != nil {
			return nil, err
		}
	}
	material, err := root.NewTrustedRootFromJSON(data)
	if err != nil {
		return nil, err
	}

	if cachePath != "" {
		// Publish the verified target and its signed timestamp expiry together.
		// A partial refresh cannot extend the lifetime of an older target.
		cache := cachedTrustRoot{Expires: tufClient.GetTrustedMetadataSet().Timestamp.Signed.Expires, Target: data}
		if encoded, err := json.Marshal(cache); err == nil {
			_ = persistedrecord.WriteFileAtomic(cachePath, encoded, 0o600)
		}
	}
	return material, nil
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
	return backoff.DoAttempts(ctx, 3, read, func(err error) bool {
		var response *metadata.ErrDownloadHTTP
		if errors.As(err, &response) {
			return response.StatusCode >= 500 && response.StatusCode < 600
		}
		var status httpStatusError
		if errors.As(err, &status) {
			return status >= 500 && status < 600
		}
		var transport net.Error
		return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
			errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
			(errors.As(err, &transport) && transport.Timeout())
	})
}
