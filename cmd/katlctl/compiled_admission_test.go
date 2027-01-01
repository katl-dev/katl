package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fixture "github.com/katl-dev/katl/internal/extensionprovenance/provenancetest"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/handoff"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/kernelmodule"
)

// loggedRegistry records the order of the requests registry answers.
type loggedRegistry struct {
	registry http.Handler
	mu       sync.Mutex
	paths    []string
}

func (logged *loggedRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	logged.mu.Lock()
	logged.paths = append(logged.paths, r.URL.Path)
	logged.mu.Unlock()
	logged.registry.ServeHTTP(w, r)
}

// first returns the position of the first request containing part, or -1.
func (logged *loggedRegistry) first(part string) int {
	logged.mu.Lock()
	defer logged.mu.Unlock()
	return slices.IndexFunc(logged.paths, func(path string) bool { return strings.Contains(path, part) })
}

// exportedBundle is an unsigned extension that compiles into a config bundle.
func exportedBundle(t *testing.T, payload string) *bundleRegistry {
	t.Helper()
	directory := t.TempDir()
	image := filepath.Join(t.TempDir(), "driver.raw")
	if err := os.WriteFile(image, []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}
	packed, _, err := systemextensionbundle.Export(t.Context(), directory, systemextensionbundle.BuildRequest{
		Name:                       "driver",
		ArtifactVersion:            "1.0.0",
		PayloadVersion:             "1.0.0",
		Architecture:               "x86_64",
		SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		CreatedAt:                  time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC),
		Payloads:                   []systemextensionbundle.Input{{Path: image, Role: systemextensionbundle.SysextRole}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	blob := func(digest string) []byte {
		data, err := os.ReadFile(filepath.Join(directory, "blobs/sha256", strings.TrimPrefix(digest, "sha256:")))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	registry := &bundleRegistry{manifest: blob(packed.ManifestDigest), digest: packed.ManifestDigest, blobs: map[string][]byte{}}
	var packedManifest struct {
		Config struct{ Digest string }
		Layers []struct{ Digest string }
	}
	if err := json.Unmarshal(registry.manifest, &packedManifest); err != nil {
		t.Fatal(err)
	}
	registry.blobs[packedManifest.Config.Digest] = blob(packedManifest.Config.Digest)
	for _, layer := range packedManifest.Layers {
		registry.blobs[layer.Digest] = blob(layer.Digest)
	}
	return registry
}

// movingTag serves judged under the tag until it has been resolved once, and
// moved afterwards.
type movingTag struct {
	judged, moved *bundleRegistry
	resolved      atomic.Bool
}

func (registry *movingTag) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/manifests/stable"):
		if registry.resolved.Swap(true) {
			registry.moved.ServeHTTP(w, r)
			return
		}
		registry.judged.ServeHTTP(w, r)
	case strings.HasSuffix(r.URL.Path, registry.moved.digest):
		registry.moved.ServeHTTP(w, r)
	default:
		registry.judged.ServeHTTP(w, r)
	}
}

// compiledSelection checks that archive carries the extension judged at digest
// under the reference as written, with its record.
func compiledSelection(t *testing.T, archive []byte, image manifest.KatlosImage, digest string) {
	t.Helper()
	selected, err := configbundle.ReadSelectedNode(bytes.NewReader(archive), configbundle.ReadOptions{
		NodeName: "cp-1", DefaultKatlosImage: image, AllowMissingKatlosImage: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	extensions := selected.InstallManifest.Node.SystemExtensions
	if len(extensions) != 1 || extensions[0].Bundle != fixture.Repository+":stable" || extensions[0].OCIManifestDigest != digest {
		t.Fatalf("selection = %+v, want the written tag at %s", extensions, digest)
	}
	records := selected.Node.SystemExtensionAdmissions
	if len(records) != 1 || records[0].OCIManifestDigest != digest || records[0].Verdict != "unsigned" {
		t.Fatalf("admission records = %+v, want unsigned for %s", records, digest)
	}
}

func TestConfigBundleAdmitsExtensionsBeforeFetching(t *testing.T) {
	fixtureLookups(t)
	registry := &movingTag{judged: exportedBundle(t, "judged driver"), moved: exportedBundle(t, "moved driver")}
	logged := &loggedRegistry{registry: registry}
	serveRegistry(t, logged)
	output := filepath.Join(t.TempDir(), "cluster.katlcfg")

	var stdout, stderr bytes.Buffer
	if err := run(t.Context(), []string{"config", "bundle", writeExtensionClusterConfig(t), "--output", output}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}

	if admitted, fetched := logged.first("/referrers/"), logged.first("/blobs/"); admitted < 0 || fetched < admitted {
		t.Fatalf("content was fetched before the admission: %q", logged.paths)
	}
	var report configBundleReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Extensions) != 1 || report.Extensions[0].Verdict != "unsigned" || report.Extensions[0].Digest != registry.judged.digest || report.Extensions[0].Recorded != nil {
		t.Fatalf("reported extensions = %+v", report.Extensions)
	}
	if !strings.Contains(stderr.String(), "EXTENSIONS") {
		t.Fatalf("stderr lacks the verdict table:\n%s", &stderr)
	}
	archive, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	compiledSelection(t, archive, manifest.KatlosImage{}, registry.judged.digest)
}

func TestConfigBundleRefusesInvalidExtensionBeforeFetching(t *testing.T) {
	fixtureLookups(t)
	logged := &loggedRegistry{registry: &extensionRegistry{bundle: admissionFixture(t, "bad-signature")}}
	serveRegistry(t, logged)
	output := filepath.Join(t.TempDir(), "cluster.katlcfg")

	err := run(t.Context(), []string{"config", "bundle", writeExtensionClusterConfig(t), "--output", output}, io.Discard, io.Discard)

	if err == nil || !strings.Contains(err.Error(), "failed provenance verification") || !strings.Contains(err.Error(), "no node was changed") {
		t.Fatalf("error = %v, want a refusal", err)
	}
	if logged.first("/manifests/"+fixture.ManifestDigest) >= 0 {
		t.Fatalf("the refused bundle was fetched: %q", logged.paths)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("a refused selection wrote a bundle: %v", err)
	}
}

func TestInstallApplyAdmitsExtensions(t *testing.T) {
	image := manifest.KatlosImage{
		LocalRef: "images/katlos.squashfs", SHA256: strings.Repeat("a", 64), SizeBytes: 1,
		Version: "2026.9.2", Architecture: "x86_64", RuntimeInterface: "katl-runtime-1", Role: "install",
		ExtensionRelease: &extensionrelease.Manifest{Target: extensionrelease.Target{
			Version: "2026.9.2", Architecture: "x86_64", Flavour: "standard", RuntimeInterface: "katl-runtime-1",
			Kernel: kernelmodule.Target{Release: "6.12.0", RuntimeSHA256: strings.Repeat("b", 64)},
		}},
	}
	install := func(t *testing.T, server *handoff.HandoffServer) (string, error) {
		t.Helper()
		var contacted atomic.Int32
		handler := server.Handler()
		installer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			contacted.Add(1)
			handler.ServeHTTP(w, r)
		}))
		defer installer.Close()
		var stderr bytes.Buffer
		err := run(context.Background(), []string{"install", "apply", "--config", writeExtensionClusterConfig(t), "--endpoint", installer.URL, "--no-wait"}, io.Discard, &stderr)
		if err != nil && contacted.Load() != 0 {
			t.Fatalf("the installer was contacted %d times before: %v", contacted.Load(), err)
		}
		return stderr.String(), err
	}

	t.Run("invalid", func(t *testing.T) {
		fixtureLookups(t)
		serveRegistry(t, &extensionRegistry{bundle: admissionFixture(t, "bad-signature")})

		_, err := install(t, handoff.NewHandoffServerWithDefaultImage(nil, image))

		if err == nil || !strings.Contains(err.Error(), "no node was changed") {
			t.Fatalf("error = %v, want a refusal", err)
		}
	})

	t.Run("plan", func(t *testing.T) {
		fixtureLookups(t)
		registry := exportedBundle(t, "judged driver")
		serveRegistry(t, registry)

		var stdout bytes.Buffer
		err := run(t.Context(), []string{"install", "apply", "--config", writeExtensionClusterConfig(t), "--endpoint", "http://127.0.0.1:1", "--plan", "--output", "json"}, &stdout, io.Discard)

		if err != nil {
			t.Fatal(err)
		}
		var report struct{ Extensions []extensionPlanEntry }
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if len(report.Extensions) != 1 || report.Extensions[0].Verdict != "unsigned" || report.Extensions[0].Digest != registry.digest {
			t.Fatalf("reported extensions = %+v", report.Extensions)
		}
		if downloads := registry.downloads.Load(); downloads != 0 {
			t.Fatalf("a plan downloaded %d blobs", downloads)
		}
	})

	// An installer of an earlier release would install it.
	t.Run("unverified bundle under required", func(t *testing.T) {
		serveRegistry(t, exportedBundle(t, "driver"))
		source := writeExtensionClusterConfig(t)
		requireProvenance(t, source)
		archive, _, err := configbundle.BuildArchive(configbundle.BuildRequest{
			SourcePath: source, Planning: configbundle.PlanningInputs{KatlosImage: image}, ResolveSystemExtension: fetchExtension,
		})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "cluster.katlcfg")
		if err := os.WriteFile(path, archive, 0o600); err != nil {
			t.Fatal(err)
		}
		server := handoff.NewHandoffServerWithDefaultImage(nil, image)
		installer := httptest.NewServer(server.Handler())
		defer installer.Close()

		err = run(t.Context(), []string{"install", "apply", "--config", path, "--endpoint", installer.URL, "--no-wait"}, io.Discard, io.Discard)

		if err == nil || !strings.Contains(err.Error(), "requires verified provenance") {
			t.Fatalf("error = %v, want a refusal", err)
		}
		if len(server.Bundle().Data) != 0 {
			t.Fatal("the refused bundle reached the installer")
		}
	})

	t.Run("unsigned", func(t *testing.T) {
		fixtureLookups(t)
		registry := &movingTag{judged: exportedBundle(t, "judged driver"), moved: exportedBundle(t, "moved driver")}
		logged := &loggedRegistry{registry: registry}
		serveRegistry(t, logged)
		server := handoff.NewHandoffServerWithDefaultImage(nil, image)

		stderr, err := install(t, server)
		if err != nil {
			t.Fatal(err)
		}

		if got := strings.Count(stderr, "status=started"); got != 1 {
			t.Fatalf("admissions = %d, want one for the command:\n%s", got, stderr)
		}
		if !strings.Contains(stderr, "EXTENSIONS") {
			t.Fatalf("output lacks the verdict table:\n%s", stderr)
		}
		compiledSelection(t, server.Bundle().Data, server.Status().Image, registry.judged.digest)
	})
}
