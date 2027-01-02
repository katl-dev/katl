package sourcefetch_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/sourcefetch"
)

const abcSHA256 = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"

func TestFetchReusesVerifiedSource(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, "abc")
	}))
	defer server.Close()

	destination := filepath.Join(t.TempDir(), "source")
	if err := os.WriteFile(destination, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := sourcefetch.Fetch(t.Context(), server.Client(), server.URL, destination, abcSHA256, 3); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(destination)
		if err != nil || string(data) != "abc" {
			t.Fatalf("source = %q, %v; want abc", data, err)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("made %d requests, want one download", got)
	}
}

func TestFetchRejectsUnverifiedSource(t *testing.T) {
	for _, test := range []struct {
		name, body string
		status     int
		limit      int64
		wantError  string
	}{
		{name: "digest mismatch", body: "abd", status: http.StatusOK, limit: 3, wantError: "SHA-256"},
		{name: "oversized body with correct digest", body: "abc", status: http.StatusOK, limit: 2, wantError: "exceeds 2 bytes"},
		{name: "not found", status: http.StatusNotFound, limit: 3, wantError: "404"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(test.status)
				fmt.Fprint(w, test.body)
			}))
			defer server.Close()

			dir := t.TempDir()
			destination := filepath.Join(dir, "source")
			if err := os.WriteFile(destination, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}

			err := sourcefetch.Fetch(t.Context(), server.Client(), server.URL, destination, abcSHA256, test.limit)
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("fetch = %v, want %q", err, test.wantError)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("made %d requests after permanent failure, want 1", got)
			}
			data, err := os.ReadFile(destination)
			if err != nil || string(data) != "old" {
				t.Fatalf("source after failed fetch = %q, %v; want old", data, err)
			}
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 1 {
				t.Fatalf("directory after failed fetch = %v, %v; want only the original source", files, err)
			}
		})
	}
}

func TestFetchRetriesTransientFailure(t *testing.T) {
	for _, test := range []struct {
		name string
		fail http.HandlerFunc
	}{
		{name: "server error", fail: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}},
		{name: "short body", fail: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "3")
			fmt.Fprint(w, "ab")
		}},
		{name: "attempt timeout", fail: func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					test.fail(w, r)
					return
				}
				fmt.Fprint(w, "abc")
			}))
			defer server.Close()

			client := server.Client()
			client.Timeout = time.Second
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			destination := filepath.Join(t.TempDir(), "source")
			if err := sourcefetch.Fetch(ctx, client, server.URL, destination, abcSHA256, 3); err != nil {
				t.Fatal(err)
			}
			if got := requests.Load(); got != 2 {
				t.Fatalf("made %d requests, want 2", got)
			}
			data, err := os.ReadFile(destination)
			if err != nil || string(data) != "abc" {
				t.Fatalf("source after retry = %q, %v; want abc", data, err)
			}
		})
	}
}

func TestDigestHashesWithinLimitAndRetries(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, "abc")
	}))
	defer server.Close()

	got, err := sourcefetch.Store(t.Context(), server.Client(), server.URL, t.TempDir(), 3)
	if err != nil || got != abcSHA256 {
		t.Fatalf("Store = %q, %v; want %s", got, err, abcSHA256)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("made %d requests, want a retry after the transient failure", got)
	}

	if _, err := sourcefetch.Store(t.Context(), server.Client(), server.URL, t.TempDir(), 2); err == nil || !strings.Contains(err.Error(), "exceeds 2 bytes") {
		t.Fatalf("oversized Store error = %v, want the size limit", err)
	}
}

func TestFetchUnpinnedReplacesDestinationOnlyWithAWholeBody(t *testing.T) {
	for _, test := range []struct {
		name         string
		body         string
		status       int
		length       string
		limit        int64
		want         string
		wantError    string
		wantRequests int32
	}{
		{name: "new bytes", body: "abc", status: http.StatusOK, limit: 3, want: "abc", wantRequests: 1},
		{name: "oversized body", body: "abc", status: http.StatusOK, limit: 2, want: "old", wantError: "exceeds 2 bytes", wantRequests: 1},
		{name: "not found", status: http.StatusNotFound, limit: 3, want: "old", wantError: "404", wantRequests: 1},
		{name: "truncated body", body: "ab", status: http.StatusOK, length: "3", limit: 3, want: "old", wantError: "unexpected EOF", wantRequests: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				if test.length != "" {
					w.Header().Set("Content-Length", test.length)
				}
				w.WriteHeader(test.status)
				fmt.Fprint(w, test.body)
			}))
			defer server.Close()

			dir := t.TempDir()
			destination := filepath.Join(dir, "source")
			if err := os.WriteFile(destination, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}

			err := sourcefetch.FetchUnpinned(t.Context(), server.Client(), server.URL, destination, test.limit)
			if (err == nil) != (test.wantError == "") || err != nil && !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("fetch = %v, want %q", err, test.wantError)
			}
			if got := requests.Load(); got != test.wantRequests {
				t.Fatalf("made %d requests, want %d", got, test.wantRequests)
			}
			data, err := os.ReadFile(destination)
			if err != nil || string(data) != test.want {
				t.Fatalf("source = %q, %v; want %s", data, err, test.want)
			}
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 1 {
				t.Fatalf("directory = %v, %v; want only the source", files, err)
			}
		})
	}
}
