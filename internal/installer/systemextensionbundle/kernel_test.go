package systemextensionbundle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/kernelmodule"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestKernelBundleContract(t *testing.T) {
	file := filepath.Join(t.TempDir(), "drbd.raw")
	if err := os.WriteFile(file, []byte("fixture payload"), 0600); err != nil {
		t.Fatal(err)
	}
	built, err := Build(BuildRequest{
		Name:                       "drbd9",
		ArtifactVersion:            "2026.9.1",
		PayloadVersion:             "9.3.0",
		Architecture:               "x86_64",
		SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		CreatedAt:                  time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC),
		Payloads: []Input{{
			Path: file,
			Role: SysextRole,
		}},
		Kernel: &kernelmodule.Contract{
			Target: kernelmodule.Target{
				Release:       "6.12",
				RuntimeSHA256: strings.Repeat("a", 64),
			},
			Modules: []kernelmodule.Module{{
				Name:   "drbd",
				Path:   "usr/lib/modules/6.12/extra/drbd.ko",
				SHA256: strings.Repeat("b", 64),
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"kernel":{"target":{"release":"6.12","runtimeSHA256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"modules":[{"name":"drbd","path":"usr/lib/modules/6.12/extra/drbd.ko","sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]},"apiVersion":"payload.katl.dev/v1alpha1","kind":"SystemExtensionBundle","name":"drbd9","artifactKind":"katl.system-extension.v2","artifactVersion":"2026.9.1","payloadVersion":"9.3.0","architecture":"x86_64","payloads":[{"role":"systemd-sysext","mediaType":"application/vnd.katl.sysext.raw.v1","digest":"sha256:c51d9cab89aec430d3274a51bbb930e124935ca08ab6f20d46e1c44651f46497","sizeBytes":15,"fileName":"drbd.raw","annotations":{"dev.katl.bundle.role":"systemd-sysext","org.opencontainers.image.title":"payload/drbd.raw"}}],"supportedRuntimeInterfaces":["katl-runtime-1"],"createdAt":"2026-09-22T00:00:00Z"}`
	if string(built.Manifest) != want {
		t.Fatalf("v2 manifest = %s, want %s", built.Manifest, want)
	}
	if built.Bundle.ArtifactKind != "katl.system-extension.v2" {
		t.Fatal("kernel bundle can be accepted by a v1 consumer")
	}
	manifest := ocispec.Manifest{Layers: []ocispec.Descriptor{ociDescriptor(built.Blobs[0].Descriptor)}}
	if err := validateBundle(built.Bundle, manifest, ResolveRequest{RuntimeSHA256: strings.Repeat("c", 64)}); err == nil {
		t.Fatal("accepted another kernel build")
	}
	if err := validateBundle(built.Bundle, manifest, ResolveRequest{RuntimeSHA256: strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}

	mixed := strings.TrimSuffix(string(built.Manifest), "}") + `,"requires":[{"kind":"abi","comparison":"equals","operand":"katl-extension-1"}]}`
	assertManifestRejected(t, mixed, built.Blobs, "requirements and claims require the v3")

	built.Bundle.ArtifactKind = ArtifactKind
	if err := validateBundle(built.Bundle, manifest, ResolveRequest{}); err == nil {
		t.Fatal("accepted kernel constraints in a v1 artifact")
	}
}
