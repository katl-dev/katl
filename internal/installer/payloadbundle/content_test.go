package payloadbundle

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestReadContentSize(t *testing.T) {
	for _, test := range []struct {
		name       string
		size       int64
		wantUnread int
	}{
		{
			name:       "negative",
			size:       -1,
			wantUnread: len("payload"),
		},
		{
			name: "oversized claim",
			size: math.MaxInt64,
		},
		{
			name:       "trailing data",
			size:       3,
			wantUnread: len("oad"),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := contentSource{strings.NewReader("payload")}
			_, err := ReadContent(context.Background(), source, ocispec.Descriptor{
				Digest: digest.FromString("payload"),
				Size:   test.size,
			})
			if err == nil {
				t.Fatal("accepted content that does not match its declared size")
			}
			if got := source.Len(); got != test.wantUnread {
				t.Errorf("unread bytes = %d, want %d", got, test.wantUnread)
			}
		})
	}

	data, err := ReadContent(context.Background(), contentSource{strings.NewReader("data")}, ocispec.Descriptor{
		Digest: digest.FromString("data"),
		Size:   4,
	})
	if err != nil || string(data) != "data" {
		t.Fatalf("valid content = %q, %v", data, err)
	}
}

func TestReadContentRestartsAfterInterruptedBody(t *testing.T) {
	for _, test := range []struct {
		name         string
		interruption error
	}{
		{name: "connection reset", interruption: syscall.ECONNRESET},
		{name: "premature body close", interruption: io.ErrUnexpectedEOF},
		{name: "unknown transport failure", interruption: errors.New("server closed the connection")},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 0
				source := fetchContentFunc(func(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
					attempts++
					if attempts == 1 {
						body := io.MultiReader(strings.NewReader("pay"), readFunc(func([]byte) (int, error) {
							return 0, test.interruption
						}))
						return io.NopCloser(body), nil
					}
					return io.NopCloser(strings.NewReader("payload")), nil
				})

				data, err := ReadContent(t.Context(), source, ocispec.Descriptor{Digest: digest.FromString("payload"), Size: 7})
				if err != nil || string(data) != "payload" || attempts != 2 {
					t.Fatalf("ReadContent = %q, %v after %d attempts, want payload after two attempts", data, err, attempts)
				}
			})
		})
	}
}

func TestReadContentRetriesNetHTTPStreamReset(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "7")
		if attempts.Add(1) == 1 {
			_, _ = io.WriteString(w, "pay")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, "payload")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	source := fetchContentFunc(func(ctx context.Context, _ ocispec.Descriptor) (io.ReadCloser, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			return nil, err
		}
		response, err := server.Client().Do(request)
		if err != nil {
			return nil, err
		}
		if response.ProtoMajor != 2 {
			t.Errorf("response used %s, want HTTP/2", response.Proto)
		}
		return response.Body, nil
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	data, err := ReadContent(ctx, source, ocispec.Descriptor{Digest: digest.FromString("payload"), Size: 7})
	if err != nil || string(data) != "payload" || attempts.Load() != 2 {
		t.Fatalf("ReadContent = %q, %v after %d attempts, want payload after two attempts", data, err, attempts.Load())
	}
}

func TestListReferrersRestartsAfterInterruptedListing(t *testing.T) {
	const listing = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			attempts++
			body := io.Reader(strings.NewReader(listing))
			if attempts == 1 {
				body = io.MultiReader(strings.NewReader(listing[:9]), iotest.ErrReader(errors.New("server closed the connection")))
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {ocispec.MediaTypeImageIndex}},
				Body:       io.NopCloser(body),
				Request:    request,
			}, nil
		})}
		repository, err := NewRepository("registry.example/katl/bundle", client, false)
		if err != nil {
			t.Fatal(err)
		}

		_, err = ListReferrers(t.Context(), repository, digest.FromString("subject"), "", 10)

		if err != nil || attempts != 2 {
			t.Fatalf("ListReferrers = %v after %d attempts, want success after two attempts", err, attempts)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestLayerReadAllowsSlowProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const payload = "slowly arriving payload"
		source := fetchContentFunc(func(ctx context.Context, _ ocispec.Descriptor) (io.ReadCloser, error) {
			data := strings.NewReader(payload)
			return io.NopCloser(readFunc(func(p []byte) (int, error) {
				if data.Len() == 0 {
					return 0, io.EOF
				}
				select {
				case <-ctx.Done():
					return 0, ctx.Err()
				case <-time.After(30 * time.Second):
					return data.Read(p[:1])
				}
			})), nil
		})

		start := time.Now()
		got, err := ReadContent(t.Context(), source, ocispec.Descriptor{Digest: digest.FromString(payload), Size: int64(len(payload))})
		if err != nil || string(got) != payload || time.Since(start) <= 10*time.Minute {
			t.Fatalf("ReadContent = %q, %v after %s, want complete payload after ten minutes", got, err, time.Since(start))
		}
	})
}

func TestLayerReadTimesOutWithoutProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		source := fetchContentFunc(func(ctx context.Context, _ ocispec.Descriptor) (io.ReadCloser, error) {
			attempts++
			body := io.MultiReader(strings.NewReader("pay"), readFunc(func([]byte) (int, error) {
				<-ctx.Done()
				return 0, ctx.Err()
			}))
			return io.NopCloser(body), nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		pin := digest.FromString("payload")

		got, err := ReadContent(ctx, source, ocispec.Descriptor{Digest: pin, Size: 7})
		if got != nil || !errors.Is(err, context.DeadlineExceeded) || attempts != 3 {
			t.Fatalf("ReadContent = %q, %v after %d attempts, want a timeout after three attempts", got, err, attempts)
		}
		for _, want := range []string{pin.String(), "timed out", "3 of 7 bytes received"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("timeout %q does not contain %q", err, want)
			}
		}
	})
}

type fetchContentFunc func(context.Context, ocispec.Descriptor) (io.ReadCloser, error)

func (fetch fetchContentFunc) Fetch(ctx context.Context, descriptor ocispec.Descriptor) (io.ReadCloser, error) {
	return fetch(ctx, descriptor)
}

type readFunc func([]byte) (int, error)

func (read readFunc) Read(p []byte) (int, error) { return read(p) }

type contentSource struct{ *strings.Reader }

func (source contentSource) Fetch(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
	return io.NopCloser(source.Reader), nil
}

func TestCopyContentKeepsDestinationFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		source := contentSource{strings.NewReader("payload")}

		err := CopyContent(t.Context(), source, ocispec.Descriptor{Digest: digest.FromString("payload"), Size: 7}, func() (io.Writer, error) {
			attempts++
			// The destination's own failure has the type of a transport failure.
			return writeFunc(func([]byte) (int, error) { return 0, syscall.EPIPE }), nil
		})

		if !errors.Is(err, syscall.EPIPE) || attempts != 1 {
			t.Fatalf("CopyContent() = %v after %d attempts, want one broken pipe", err, attempts)
		}
	})
}

func TestReadContentRetriesAttemptTimeout(t *testing.T) {
	_, timeout := (&net.Dialer{Deadline: time.Unix(1, 0)}).Dial("tcp", "127.0.0.1:9")
	if timeout == nil {
		t.Fatal("expired dial succeeded")
	}
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		source := fetchContentFunc(func(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
			attempts++
			if attempts == 1 {
				return nil, timeout
			}
			return io.NopCloser(strings.NewReader("payload")), nil
		})

		data, err := ReadContent(t.Context(), source, ocispec.Descriptor{Digest: digest.FromString("payload"), Size: 7})

		if err != nil || string(data) != "payload" || attempts != 2 {
			t.Fatalf("ReadContent() = %q, %v after %d attempts, want payload after two", data, err, attempts)
		}
	})
}

type writeFunc func([]byte) (int, error)

func (write writeFunc) Write(p []byte) (int, error) { return write(p) }
