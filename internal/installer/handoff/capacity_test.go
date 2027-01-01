package handoff

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestConfigBundleCapacity(t *testing.T) {
	archive, result := validConfigBundle(t)
	large := padArchive(t, archive, 65<<20)
	for _, test := range []struct {
		name     string
		capacity uint64
		chunked  bool
		status   int
	}{
		{name: "fits", capacity: uint64(len(large)), status: http.StatusOK},
		{name: "declared size too large", capacity: uint64(len(large)) - 1, status: http.StatusRequestEntityTooLarge},
		{name: "undeclared size", capacity: uint64(len(large)), chunked: true, status: http.StatusLengthRequired},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newTestHandoffServer(t)
			server.bundleCapacity = func() (uint64, error) { return test.capacity, nil }
			httpServer := httptest.NewServer(server.Handler())
			defer httpServer.Close()

			var body io.Reader = bytes.NewReader(large)
			if test.chunked {
				body = io.MultiReader(body)
			}
			response, err := http.Post(httpServer.URL+"/v1/config-bundle?node=cp-1&digest="+result.Digest, "application/octet-stream", body)
			if err != nil {
				t.Fatalf("POST error = %v", err)
			}
			defer response.Body.Close()
			message, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("read response: %v", err)
			}
			if response.StatusCode != test.status {
				t.Fatalf("status = %d, want %d: %s", response.StatusCode, test.status, message)
			}

			accepted := server.Bundle().Data
			if test.status == http.StatusOK {
				if !bytes.Equal(accepted, large) {
					t.Fatalf("accepted %d bytes, want the %d posted", len(accepted), len(large))
				}
				return
			}
			if test.status == http.StatusRequestEntityTooLarge && !strings.Contains(string(message), "not enough installer memory") {
				t.Fatalf("refusal = %q, want it to name installer memory", message)
			}
			if len(accepted) != 0 || server.Status().State != HandoffWaiting {
				t.Fatalf("refused bundle changed state to %s", server.Status().State)
			}
		})
	}
}

// padArchive adds a member that the bundle reader ignores, to make a valid
// bundle of at least size bytes.
func padArchive(t *testing.T, archive []byte, size int) []byte {
	t.Helper()
	var out bytes.Buffer
	writer := tar.NewWriter(&out)
	reader := tar.NewReader(bytes.NewReader(archive))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(writer, reader); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.WriteHeader(&tar.Header{Name: "padding", Mode: 0o600, Size: int64(size)}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(make([]byte, size)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}
