package sourcefetch_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/katl-dev/katl/internal/retry"
	"github.com/katl-dev/katl/internal/sourcefetch"
)

// The transport reports a canceled transfer differently for each protocol.
var protocols = []struct {
	name   string
	enable func(*http.Protocols, bool)
}{
	{name: "HTTP/1", enable: (*http.Protocols).SetHTTP1},
	{name: "HTTP/2", enable: (*http.Protocols).SetUnencryptedHTTP2},
}

func TestFetchRetriesStalledTransfer(t *testing.T) {
	for _, protocol := range protocols {
		for _, test := range []struct{ name, sent string }{
			{name: "before the response"},
			{name: "partway through the body", sent: "a"},
		} {
			t.Run(protocol.name+" "+test.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var requests atomic.Int32
					client := pipeClient(t, protocol.enable, func(w http.ResponseWriter, r *http.Request) {
						if requests.Add(1) > 1 {
							fmt.Fprint(w, "abc")
							return
						}
						if test.sent != "" {
							w.Header().Set("Content-Length", "3")
							fmt.Fprint(w, test.sent)
							w.(http.Flusher).Flush()
						}
						<-r.Context().Done()
					})
					ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
					defer cancel()
					destination := filepath.Join(t.TempDir(), "source")

					start := time.Now()
					if err := sourcefetch.Fetch(ctx, client, "http://source.invalid/", destination, abcSHA256, 3); err != nil {
						t.Fatal(err)
					}

					if elapsed := time.Since(start); elapsed < retry.IdleLimit || elapsed >= 2*retry.IdleLimit {
						t.Fatalf("fetch took %s, want one stall of %s", elapsed, retry.IdleLimit)
					}
					if got := requests.Load(); got != 2 {
						t.Fatalf("made %d requests, want 2", got)
					}
					data, err := os.ReadFile(destination)
					if err != nil || string(data) != "abc" {
						t.Fatalf("source after retry = %q, %v; want abc", data, err)
					}
				})
			})
		}
	}
}

func TestFetchAllowsSlowProgress(t *testing.T) {
	for _, protocol := range protocols {
		t.Run(protocol.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var requests atomic.Int32
				client := pipeClient(t, protocol.enable, func(w http.ResponseWriter, _ *http.Request) {
					requests.Add(1)
					for _, part := range []string{"a", "b", "c"} {
						time.Sleep(retry.IdleLimit - time.Second)
						fmt.Fprint(w, part)
						w.(http.Flusher).Flush()
					}
				})
				destination := filepath.Join(t.TempDir(), "source")

				if err := sourcefetch.FetchUnpinned(t.Context(), client, "http://source.invalid/", destination, 3); err != nil {
					t.Fatal(err)
				}

				data, err := os.ReadFile(destination)
				if err != nil || string(data) != "abc" || requests.Load() != 1 {
					t.Fatalf("source = %q, %v after %d requests; want abc after one", data, err, requests.Load())
				}
			})
		})
	}
}

func TestDigestReportsPersistentStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		client := pipeClient(t, (*http.Protocols).SetHTTP1, func(_ http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			<-r.Context().Done()
		})

		digest, err := sourcefetch.Store(t.Context(), client, "http://source.invalid/", t.TempDir(), 3)

		if !errors.Is(err, retry.ErrIdle) || digest != "" {
			t.Fatalf("Store = %q, %v; want the stall", digest, err)
		}
		if got := requests.Load(); got != 3 {
			t.Fatalf("made %d requests, want 3", got)
		}
	})
}

// A transport or proxy layer may report a stall of its own that carries no
// timeout error.
func TestFetchRetriesIdleError(t *testing.T) {
	var requests int
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		requests++
		if requests == 1 {
			return nil, fmt.Errorf("relay: %w", retry.ErrIdle)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("abc"))}, nil
	})}

	digest, err := sourcefetch.Store(t.Context(), client, "http://source.invalid/", t.TempDir(), 3)

	if err != nil || digest != abcSHA256 || requests != 2 {
		t.Fatalf("Store = %q, %v after %d requests; want a retry", digest, err, requests)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// pipeClient serves handler over in-memory connections, so that a synctest
// bubble can pass the idle limit without waiting for it.
func pipeClient(t *testing.T, protocol func(*http.Protocols, bool), handler http.HandlerFunc) *http.Client {
	protocols := new(http.Protocols)
	protocol(protocols, true)
	listener := &pipeListener{connections: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: handler, Protocols: protocols}
	go server.Serve(listener)
	transport := &http.Transport{Protocols: protocols, DialContext: listener.dial}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		server.Close()
	})
	return &http.Client{Transport: transport}
}

type pipeListener struct {
	connections chan net.Conn
	closed      chan struct{}
	once        sync.Once
}

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.connections <- server:
		return client, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case connection := <-l.connections:
		return connection, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "pipe"} }
