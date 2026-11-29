package kubernetesrelease

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiscover(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			w.Header().Set("Link", `<https://example.invalid/releases?page=2>; rel="next"`)
			fmt.Fprint(w, `[{"tag_name":"v1.40.0-rc.1"},{"tag_name":"v1.39.0","prerelease":true},{"tag_name":"v1.38.0","draft":true},{"tag_name":"v1.37.0"},{"tag_name":"v1.36.9"}]`)
		} else {
			fmt.Fprint(w, `[{"tag_name":"v1.36.10"},{"tag_name":"v1.35.12"},{"tag_name":"v1.34.20"},{"tag_name":"v1.37.0"}]`)
		}
	}))
	defer server.Close()

	got, err := Discover(context.Background(), server.Client(), server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"v1.37.0", "v1.36.10", "v1.35.12"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("releases = %v, want %v", got, want)
	}
}

func TestDiscoverFailure(t *testing.T) {
	for _, response := range []struct {
		name, body string
		status     int
	}{
		{"unavailable", `[]`, 503}, {"empty", `[]`, 200}, {"malformed", `{}`, 200},
	} {
		t.Run(response.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(response.status)
				fmt.Fprint(w, response.body)
			}))
			defer server.Close()
			if _, err := Discover(context.Background(), server.Client(), server.URL, ""); err == nil {
				t.Fatal("invalid upstream response accepted")
			}
		})
	}
}

func TestDiscoverIncompleteHistory(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			w.Header().Set("Link", `<`+"http://"+r.Host+`?page=2>; rel="next"`)
			fmt.Fprint(w, `[{"tag_name":"v1.37.0"}]`)
			return
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	releases, err := Discover(context.Background(), server.Client(), server.URL, "")
	if err == nil || len(releases) != 0 {
		t.Fatalf("incomplete history returned releases %v, error %v", releases, err)
	}
}

// A transient failure of a later page is retried until the history is
// complete. The stalled cases end only through the client's per-attempt
// timeout.
func TestDiscoverRetriesTransientFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail http.HandlerFunc
	}{
		{"server error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }},
		{"rate limit", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }},
		{"dropped connection", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
		{"truncated body", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			fmt.Fprint(w, `[{"tag_name":`)
		}},
		{"no response", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }},
		{"stalled body", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `[{"tag_name":`)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var failed atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "1" {
					w.Header().Set("Link", `<https://example.invalid/releases?page=2>; rel="next"`)
					fmt.Fprint(w, `[{"tag_name":"v1.37.0"}]`)
					return
				}
				if failed.CompareAndSwap(false, true) {
					tc.fail(w, r)
					return
				}
				fmt.Fprint(w, `[{"tag_name":"v1.36.10"}]`)
			}))
			defer server.Close()
			// On a reused connection net/http repeats a dropped request itself.
			server.Config.SetKeepAlivesEnabled(false)
			client := server.Client()
			client.Timeout = time.Second
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			got, err := Discover(ctx, client, server.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"v1.37.0", "v1.36.10"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("releases = %v, want %v", got, want)
			}
		})
	}
}

// A refusal is reported at once; repeating it cannot change the answer.
func TestDiscoverDoesNotRepeatRefusal(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	_, err := Discover(context.Background(), server.Client(), server.URL, "")
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("error = %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
}
