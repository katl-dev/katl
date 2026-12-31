package systemextensionbundle_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	. "github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/kernelmodule"
)

func TestSuppliedBundleResolvesAsFromLayout(t *testing.T) {
	image := filepath.Join(t.TempDir(), "drbd.raw")
	if err := os.WriteFile(image, []byte("driver image"), 0o644); err != nil {
		t.Fatal(err)
	}
	kernel := kernelmodule.Target{Release: "6.12", RuntimeSHA256: strings.Repeat("b", 64)}
	layout := t.TempDir()
	packed, _, err := Export(t.Context(), layout, BuildRequest{
		Name:                       "drbd9",
		ArtifactVersion:            "1",
		PayloadVersion:             "1",
		Architecture:               "x86_64",
		SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		CreatedAt:                  time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
		Kernel: &kernelmodule.Contract{
			Target:  kernel,
			Modules: []kernelmodule.Module{{Name: "drbd", Path: "usr/lib/modules/6.12/extra/drbd.ko", SHA256: strings.Repeat("e", 64)}},
		},
		Payloads: []Input{{Path: image, Role: SysextRole}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ref := "registry.example/drbd9@" + packed.ManifestDigest
	fetched, err := payloadbundle.Fetch(t.Context(), payloadbundle.FetchRequest{LayoutDir: layout, Reference: ref, ArtifactType: ArtifactType, ConfigMediaType: ConfigMediaType})
	if err != nil {
		t.Fatal(err)
	}
	blobs := map[string][]byte{fetched.Manifest.Config.Digest.String(): fetched.Config}
	for key, data := range fetched.Layers {
		blobs[key] = data
	}
	supplied := &payloadbundle.Supplied{Manifest: fetched.ManifestBytes, Blobs: blobs}
	request := ResolveRequest{Reference: ref, Architecture: "x86_64", RuntimeInterface: "katl-runtime-1", RuntimeSHA256: kernel.RuntimeSHA256}
	fromLayout := func(ctx context.Context, r ResolveRequest) (Resolved, error) {
		r.LayoutDir = layout
		return Resolve(ctx, r)
	}
	fromRequest := func(ctx context.Context, r ResolveRequest) (Resolved, error) {
		r.Supplied = supplied
		return Resolve(ctx, r)
	}

	want, err := fromLayout(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	got, err := fromRequest(t.Context(), request)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("supplied = %+v, %v, layout = %+v", got, err, want)
	}

	source := manifest.SystemExtension{Bundle: ref, State: manifest.SystemExtensionPresent}
	for _, test := range []struct {
		name   string
		change func(*extensionrelease.Target)
	}{
		{"architecture", func(target *extensionrelease.Target) { target.Architecture = "aarch64" }},
		{"kernel", func(target *extensionrelease.Target) { target.Kernel.RuntimeSHA256 = strings.Repeat("f", 64) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			target := extensionrelease.Target{Architecture: "x86_64", RuntimeInterface: "katl-runtime-1", Kernel: kernel}
			test.change(&target)
			_, _, layoutErr := ResolveSelection(t.Context(), target, nil, source, fromLayout)

			_, _, err := ResolveSelection(t.Context(), target, nil, source, fromRequest)

			if err == nil || layoutErr == nil || err.Error() != layoutErr.Error() {
				t.Fatalf("supplied error = %v, layout error = %v", err, layoutErr)
			}
		})
	}
}
