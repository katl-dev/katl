package systemextensionbundle

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPublishRejectsBundleOverSharedLayerLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "katl-bird.raw")
	if err := os.WriteFile(path, []byte("bird sysext"), 0o644); err != nil {
		t.Fatal(err)
	}
	build := BuildRequest{
		Name: "bird", ArtifactVersion: "v1", PayloadVersion: "v1", Architecture: "x86_64",
		SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		CreatedAt:                  time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC),
		Payloads:                   []Input{{Path: path, Role: SysextRole}},
	}
	for i := range 64 {
		name := fmt.Sprintf("metadata-%d.json", i)
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(fmt.Sprint(i)), 0o644); err != nil {
			t.Fatal(err)
		}
		build.Metadata = append(build.Metadata, Input{Path: path, Role: "metadata", MediaType: "application/json"})
	}

	const ref = "registry.example.test/katl/bird:test"
	_, _, err := Publish(t.Context(), PublishRequest{Reference: ref, Build: build})
	want := "OCI bundle " + ref + " exceeds what Katl accepts (layer count: declared 65, limit 16). Rebuild it smaller or split it into multiple bundles"
	if err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Fatalf("Publish() error = %v, want %q", err, want)
	}
}

func TestBuildUsesCommonDescriptorsAndCanonicalIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "katl-bird.raw")
	if err := os.WriteFile(path, []byte("bird sysext"), 0o644); err != nil {
		t.Fatal(err)
	}
	built, err := Build(BuildRequest{
		Name: "bird", ArtifactVersion: "v3.1.2-katl.1", PayloadVersion: "v3.1.2",
		Architecture: "x86_64", SupportedRuntimeInterfaces: []string{"katl-runtime-1", "katl-runtime-1"},
		CreatedAt: time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC),
		Payloads:  []Input{{Path: path, Role: SysextRole}},
	})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"apiVersion":"payload.katl.dev/v1alpha1","kind":"SystemExtensionBundle","name":"bird","artifactKind":"katl.system-extension.v1","artifactVersion":"v3.1.2-katl.1","payloadVersion":"v3.1.2","architecture":"x86_64","payloads":[{"role":"systemd-sysext","mediaType":"application/vnd.katl.sysext.raw.v1","digest":"sha256:89feb10b330329a764de9cb73bd303b3837db019de0102de9fd88fd9846049e1","sizeBytes":11,"fileName":"katl-bird.raw","annotations":{"dev.katl.bundle.role":"systemd-sysext","org.opencontainers.image.title":"payload/katl-bird.raw"}}],"supportedRuntimeInterfaces":["katl-runtime-1"],"createdAt":"2026-07-25T12:00:00Z"}`
	if string(built.Manifest) != want {
		t.Fatalf("v1 manifest = %s, want %s", built.Manifest, want)
	}
	if built.Bundle.APIVersion != APIVersion || built.Bundle.ArtifactKind != ArtifactKind ||
		len(built.Bundle.Payloads) != 1 || built.Bundle.Payloads[0].MediaType != SysextMediaType ||
		built.Bundle.Payloads[0].FileName != "katl-bird.raw" ||
		len(built.Bundle.SupportedRuntimeInterfaces) != 1 ||
		built.ManifestHash != digestBytes(built.Manifest) {
		t.Fatalf("built bundle = %#v", built)
	}
}

func TestBuildRejectsBundleWithoutSysext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bird.confext.raw")
	if err := os.WriteFile(path, []byte("confext"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Build(BuildRequest{
		Name: "bird", ArtifactVersion: "v1", PayloadVersion: "v1", Architecture: "x86_64",
		SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		CreatedAt:                  time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC),
		Payloads:                   []Input{{Path: path, Role: ConfextRole}},
	})
	if err == nil || !strings.Contains(err.Error(), "at least one systemd-sysext") {
		t.Fatalf("Build() error = %v", err)
	}
}
