package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestConfigBundleNamesImageFlagsForUnknownTargetVersion(t *testing.T) {
	dir := t.TempDir()
	manifestDigest, registry := abiExtensionRegistry(t)
	serveRegistry(t, registry)
	// Bundle compilation reads the registry with the default HTTP client.
	previous := http.DefaultTransport
	http.DefaultTransport = extensionRegistryClient.Transport
	t.Cleanup(func() { http.DefaultTransport = previous })

	source := filepath.Join(dir, "cluster.yaml")
	config := strings.Replace(configBundleSource(), "  defaults:\n", "  defaults:\n    systemExtensions:\n      - bundle: registry.example/chrony@"+manifestDigest+"\n", 1)
	if err := os.WriteFile(source, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	createTestManagementSecrets(t, source)

	bundle := func(version string) error {
		args := []string{"config", "bundle", source, "--output", filepath.Join(t.TempDir(), "cluster.katlcfg")}
		if version != "" {
			metadata := filepath.Join(t.TempDir(), "image.json")
			if err := os.WriteFile(metadata, []byte(`{"apiVersion":"katl.dev/v1alpha1","kind":"KatlOSImageArtifact","imageRole":"install","format":"squashfs","version":"`+version+`","architecture":"x86_64","runtimeInterface":"katl-runtime-1","sizeBytes":1234,"sha256":"`+strings.Repeat("a", 64)+`"}`), 0o644); err != nil {
				t.Fatal(err)
			}
			args = append(args, "--katlos-image-url", "https://boot.example.test/katlos-install.squashfs", "--katlos-image-metadata", metadata)
		}
		return run(context.Background(), args, io.Discard, io.Discard)
	}

	err := bundle("")
	if err == nil || !strings.Contains(err.Error(), "--katlos-image-url") || !strings.Contains(err.Error(), "--katlos-image-metadata") || strings.Contains(err.Error(), "target advertises") {
		t.Fatalf("config bundle without an image = %v, want a refusal that names the image flags", err)
	}

	// A known target that lacks the ABI is a different refusal.
	err = bundle("2027.1.1")
	if err == nil || !strings.Contains(err.Error(), "target advertises") || strings.Contains(err.Error(), "--katlos-image") {
		t.Fatalf("config bundle for a release without the ABI = %v, want an unsatisfied requirement", err)
	}

	if err := bundle("2027.1.2-dev.1"); err != nil {
		t.Fatalf("config bundle for a development build = %v", err)
	}
}

// abiExtensionRegistry serves a v3 extension under any repository and under the
// tag "stable".
func abiExtensionRegistry(t *testing.T) (string, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	layout := filepath.Join(dir, "layout")
	payload := filepath.Join(dir, "chrony.raw")
	if err := os.WriteFile(payload, []byte("sysext bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	packed, _, err := systemextensionbundle.Export(t.Context(), layout, systemextensionbundle.BuildRequest{
		Name: "chrony", ArtifactVersion: "1", PayloadVersion: "1",
		Architecture: "x86_64", SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		CreatedAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		Payloads:  []systemextensionbundle.Input{{Path: payload, Role: systemextensionbundle.SysextRole}},
		Requires:  []extensionfacts.Requirement{{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"katl-extension-1"`)}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return packed.ManifestDigest, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := path.Base(r.URL.Path)
		if name == "stable" {
			name = packed.ManifestDigest
		}
		data, err := os.ReadFile(filepath.Join(layout, "blobs", "sha256", strings.TrimPrefix(name, "sha256:")))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(r.URL.Path, "/manifests/") {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", name)
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(string(data)))
	})
}
