package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/handoff"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

// The bytes allocated while a bundle is received or downloaded, stored and read
// back bound the memory it can take at any moment, whatever the collector does.
// With the file in the run directory, which is also memory, they must stay
// within the copies that the capacity check admits.
func TestConfigBundleMemory(t *testing.T) {
	const size = 64 << 20
	archive, digest := paddedConfigBundle(t, size)
	image := manifest.KatlosImage{
		LocalRef: "images/katlos-install-test-x86_64.squashfs", SHA256: strings.Repeat("a", 64), SizeBytes: 1,
		Version: "test", Architecture: "x86_64", RuntimeInterface: "katl-runtime-1", Role: "install",
	}
	options := configbundle.ReadOptions{NodeName: "cp-1", ExpectedDigest: digest, DefaultKatlosImage: image}

	t.Run("handoff", func(t *testing.T) {
		server := handoff.NewHandoffServerWithDefaultImage(nil, image)
		httpServer := httptest.NewServer(server.Handler())
		defer httpServer.Close()

		start := allocated()
		response, err := http.Post(httpServer.URL+"/v1/config-bundle?node=cp-1&digest="+digest, "application/octet-stream", bytes.NewReader(archive))
		if err != nil {
			t.Fatalf("POST error = %v", err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			message, _ := io.ReadAll(response.Body)
			t.Fatalf("status = %s: %s", response.Status, message)
		}
		bundle := server.Bundle()
		path, err := storeHandoffBundle(server, &bundle, t.TempDir())
		if err != nil {
			t.Fatalf("storeHandoffBundle() error = %v", err)
		}
		if _, err := configbundle.ReadSelectedNodeFile(path, options); err != nil {
			t.Fatalf("ReadSelectedNodeFile() error = %v", err)
		}
		checkHeld(t, allocated()-start, size)
		if len(server.Bundle().Data) != 0 || !server.Status().BundleAccepted {
			t.Fatal("stored bundle is still held, or no longer reported as accepted")
		}
	})

	t.Run("URL", func(t *testing.T) {
		httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// Flushing first leaves the length undeclared.
			w.(http.Flusher).Flush()
			_, _ = w.Write(archive)
		}))
		defer httpServer.Close()

		start := allocated()
		path, err := fetchBundleURL(context.Background(), httpServer.URL+"/cluster.katlcfg", "", t.TempDir())
		if err != nil {
			t.Fatalf("fetchBundleURL() error = %v", err)
		}
		if _, err := configbundle.ReadSelectedNodeFile(path, options); err != nil {
			t.Fatalf("ReadSelectedNodeFile() error = %v", err)
		}
		checkHeld(t, allocated()-start, size)
	})
}

func allocated() uint64 {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.TotalAlloc
}

func checkHeld(t *testing.T, heap, size uint64) {
	t.Helper()
	// One copy of the bundle is the file in the run directory.
	if budget := (configBundleCopies-1)*size + size/4; heap > budget {
		t.Fatalf("allocated %d MiB for a %d MiB bundle, want at most %d MiB", heap>>20, size>>20, budget>>20)
	}
}

// paddedConfigBundle is a valid bundle with an extra member of size bytes,
// which the reader ignores.
func paddedConfigBundle(t *testing.T, size int) ([]byte, string) {
	t.Helper()
	source := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(source, []byte(`apiVersion: config.katl.dev/v1alpha1
kind: ClusterConfig
metadata:
  name: lab
spec:
  managementAuthentication: trusted-network
  controlPlaneEndpoint:
    host: api.katl.test
    port: 6443
  kubernetes:
    version: v1.36.1
  defaults:
    access:
      ssh:
        authorizedKeys:
          - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl@example
  nodes:
    - name: cp-1
      controlPlane: true
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-root
`), 0o600); err != nil {
		t.Fatal(err)
	}
	archive, result, err := configbundle.BuildArchive(configbundle.BuildRequest{SourcePath: source})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}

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
	return out.Bytes(), result.Digest
}
