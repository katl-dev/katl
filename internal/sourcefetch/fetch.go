// Package sourcefetch downloads build sources, verifying those pinned by
// SHA-256.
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
//
// The caller sets the overall deadline on ctx and any per-attempt timeout on
// client. An attempt that receives no body bytes for retry.IdleLimit is
// aborted and retried; a slower transfer that keeps receiving them is not.
func Fetch(ctx context.Context, client *http.Client, url, destination, digest string, limit int64) error {
	if err := checkLimit(limit); err != nil {
		return err
	}
	if Verified(destination, digest, limit) {
		return nil
	}
	return read(ctx, client, url, func(body io.Reader) error {
		return publish(destination, func(file io.Writer) error {
			return copyVerified(file, body, digest, limit)
		})
	})
}

// FetchUnpinned atomically replaces destination with the body at url, which
// must stay within the caller's byte limit. It does not verify the bytes, so
// the caller must establish their authenticity before using them. Retries and
// time bounds behave as in Fetch.
func FetchUnpinned(ctx context.Context, client *http.Client, url, destination string, limit int64) error {
	if err := checkLimit(limit); err != nil {
		return err
	}
	return read(ctx, client, url, func(body io.Reader) error {
		return publish(destination, func(file io.Writer) error {
			_, err := copyHashed(file, body, limit)
			return err
		})
	})
}

// Digest returns the lowercase hex SHA-256 of the body at url, which must stay
// within the caller's byte limit. It is how a source is first pinned, and
// Fetch then verifies later downloads against the digest it returned. Retries
// and time bounds behave as in Fetch.
func Digest(ctx context.Context, client *http.Client, url string, limit int64) (string, error) {
	if err := checkLimit(limit); err != nil {
		return "", err
	}
	var digest string
	err := read(ctx, client, url, func(body io.Reader) error {
		var err error
		digest, err = copyHashed(io.Discard, body, limit)
		return err
	})
	if err != nil {
		return "", err
	}
	return digest, nil
}

func checkLimit(limit int64) error {
	if limit <= 0 || limit == math.MaxInt64 {
		return fmt.Errorf("invalid source size limit %d", limit)
	}
	return nil
}

// read gives consume the body at url, again from the start after each
// transient failure.
func read(ctx context.Context, client *http.Client, url string, consume func(io.Reader) error) error {
	backoff := retry.NewBackoff(500*time.Millisecond, 2*time.Second)
	if err := backoff.DoAttempts(ctx, 3, func(ctx context.Context) error {
		return retry.AbortIdle(ctx, retry.IdleLimit, func(ctx context.Context, progress func()) error {
			response, err := get(ctx, client, url)
			if err != nil {
				return err
			}
			defer response.Body.Close()
			return consume(progressReader{response.Body, progress})
		}, interrupted)
	}, transient); err != nil {
		return fmt.Errorf("fetch source %s: %w", url, err)
	}
	return nil
}

type progressReader struct {
	body     io.Reader
	progress func()
}

func (r progressReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if n > 0 {
		r.progress()
	}
	return n, err
}

// publish replaces destination with what write produces, only once write has
// succeeded, so concurrent builds never see a partial or rejected source.
func publish(destination string, write func(io.Writer) error) error {
	file, err := os.CreateTemp(filepath.Dir(destination), ".source-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	writeErr := write(file)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), destination)
}

// Verified reports whether path is a regular file within limit whose bytes
// match the lowercase hex digest, which is what Fetch leaves at a destination.
func Verified(path, digest string, limit int64) bool {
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

// interrupted reports whether a failed attempt may have failed because its
// context was canceled, rather than on the response or the local file.
func interrupted(err error) bool {
	return errors.Is(err, context.Canceled) || transient(err)
}

func transient(err error) bool {
	var response httpError
	if errors.As(err, &response) {
		return response.code >= 500 && response.code < 600
	}
	var transport net.Error
	return errors.Is(err, retry.ErrIdle) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		(errors.As(err, &transport) && transport.Timeout())
}

func get(ctx context.Context, client *http.Client, url string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, httpError{code: response.StatusCode, status: response.Status}
	}
	return response, nil
}

func copyVerified(dst io.Writer, src io.Reader, digest string, limit int64) error {
	got, err := copyHashed(dst, src, limit)
	if err != nil {
		return err
	}
	if got != digest {
		return errors.New("failed SHA-256 verification")
	}
	return nil
}

func copyHashed(dst io.Writer, src io.Reader, limit int64) (string, error) {
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(src, limit+1))
	if err != nil {
		return "", err
	}
	if size > limit {
		return "", fmt.Errorf("source exceeds %d bytes", limit)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
