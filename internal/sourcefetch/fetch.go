// Package sourcefetch acquires build sources pinned by SHA-256.
package sourcefetch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/katl-dev/katl/internal/retry"
)

// Fetch reuses a verified destination or atomically replaces it with bytes
// matching the lowercase hex digest and within the caller's byte limit.
// The caller sets the overall deadline on ctx and any per-attempt timeout
// on client.
func Fetch(ctx context.Context, client *http.Client, url, destination, digest string, limit int64) error {
	if limit <= 0 || limit == math.MaxInt64 {
		return fmt.Errorf("invalid source size limit %d", limit)
	}
	if cached(destination, digest, limit) {
		return nil
	}

	backoff := retry.NewBackoff(500*time.Millisecond, 2*time.Second)
	if err := backoff.DoAttempts(ctx, 3, func(ctx context.Context) error {
		return fetch(ctx, client, url, destination, digest, limit)
	}, transient); err != nil {
		return fmt.Errorf("fetch source %s: %w", url, err)
	}
	return nil
}

func cached(path, digest string, limit int64) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	return copyVerified(io.Discard, file, digest, limit) == nil
}

type httpError struct {
	code   int
	status string
}

func (e httpError) Error() string { return e.status }

func transient(err error) bool {
	var response httpError
	if errors.As(err, &response) {
		return response.code >= 500 && response.code < 600
	}
	var transport net.Error
	return errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		(errors.As(err, &transport) && transport.Timeout())
}

func fetch(ctx context.Context, client *http.Client, url, destination, digest string, limit int64) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return httpError{code: response.StatusCode, status: response.Status}
	}

	file, err := os.CreateTemp(filepath.Dir(destination), ".source-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	verifyErr := copyVerified(file, response.Body, digest, limit)
	closeErr := file.Close()
	if verifyErr != nil {
		return verifyErr
	}
	if closeErr != nil {
		return closeErr
	}
	// Publish only verified bytes so concurrent builds never see a partial source.
	return os.Rename(file.Name(), destination)
}

func copyVerified(dst io.Writer, src io.Reader, digest string, limit int64) error {
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(src, limit+1))
	if err != nil {
		return err
	}
	if size > limit {
		return fmt.Errorf("source exceeds %d bytes", limit)
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		return errors.New("failed SHA-256 verification")
	}
	return nil
}
