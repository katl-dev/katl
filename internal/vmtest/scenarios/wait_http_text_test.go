package scenarios

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitForHTTPTextOutlastsNotReadyResponses(t *testing.T) {
	// A single-shot request fails on the gateway that serves 503, then a
	// response without the fixture header, before the real one.
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			http.Error(w, "not ready", http.StatusServiceUnavailable)
		case 2:
			_, _ = w.Write([]byte("echo-abc"))
		default:
			w.Header().Set("X-Katl-VMTest-Gateway", "envoy-gateway-fixture")
			_, _ = w.Write([]byte("echo-abc\n"))
		}
	}))
	defer server.Close()

	got, err := waitForHTTPText(context.Background(), server.URL, time.Minute)
	if err != nil || !strings.Contains(got, "echo-abc") || calls.Load() != 3 {
		t.Fatalf("waitForHTTPText = %q, %v after %d requests, want the third response", got, err, calls.Load())
	}
}

func TestWaitForHTTPTextNamesLastFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	_, err := waitForHTTPText(context.Background(), server.URL, 300*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("waitForHTTPText = %v, want an error naming the last status", err)
	}
}
