package verify

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func TestReleasedTagsRetries(t *testing.T) {
	_, timeout := (&net.Dialer{Deadline: time.Unix(1, 0)}).Dial("tcp", "127.0.0.1:9")
	if timeout == nil {
		t.Fatal("expired dial succeeded")
	}
	status := func(code int) func() (*http.Response, error) {
		return func() (*http.Response, error) {
			return &http.Response{StatusCode: code, Body: http.NoBody}, nil
		}
	}

	for name, test := range map[string]struct {
		first func() (*http.Response, error)
		retry bool
	}{
		"server failure":  {first: status(http.StatusServiceUnavailable), retry: true},
		"missing":         {first: status(http.StatusNotFound)},
		"refused":         {first: status(http.StatusForbidden)},
		"rate limited":    {first: status(http.StatusTooManyRequests)},
		"attempt timeout": {first: func() (*http.Response, error) { return nil, timeout }, retry: true},
		"interrupted body": {first: func() (*http.Response, error) {
			body := iotest.ErrReader(errors.New("stream reset"))
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
		}, retry: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 0
				client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					attempts++
					if attempts == 1 {
						return test.first()
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("[]"))}, nil
				})}

				_, err := releasedTags(t.Context(), client, "https://api.example/tags", "")

				want := 1
				if test.retry {
					want = 2
				}
				if attempts != want || (err == nil) != test.retry {
					t.Fatalf("releasedTags() error = %v after %d attempts, want %d", err, attempts, want)
				}
			})
		})
	}
}

func TestTrustRootRefreshRetries(t *testing.T) {
	anchor, files := signedRepository(t, time.Now().Add(time.Hour))
	for name, fail := range map[string]func(http.ResponseWriter){
		"server failure": func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) },
		"interrupted body": func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "{")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var failed atomic.Bool
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, ok := files[r.URL.Path]
				if !ok {
					http.NotFound(w, r)
					return
				}
				if failed.CompareAndSwap(false, true) {
					fail(w)
					return
				}
				_, _ = w.Write(data)
			}))
			// net/http reports an HTTP/2 stream reset as a private type.
			server.EnableHTTP2 = true
			server.StartTLS()
			t.Cleanup(server.Close)

			loaded := loadTrustRoot(t.Context(), t.TempDir(), server.URL, anchor, server.Client())

			if !failed.Load() || !loaded.Current {
				t.Fatalf("trust root after one failed read = %+v, want current", loaded)
			}
		})
	}
}
