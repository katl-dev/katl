package configapply

import (
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/kernelmodule"
)

func TestReleaseAuthority(t *testing.T) {
	root := generation.RootSelection{
		RuntimeVersion:        "1",
		Architecture:          "x86_64",
		Flavour:               "standard",
		RuntimeInterface:      "katl-runtime-1",
		RuntimeArtifactSHA256: strings.Repeat("a", 64),
	}
	target := extensionrelease.Target{
		Version:          "1",
		Architecture:     "x86_64",
		Flavour:          "standard",
		RuntimeInterface: "katl-runtime-1",
		Kernel: kernelmodule.Target{
			Release:       "6.12.0",
			RuntimeSHA256: root.RuntimeArtifactSHA256,
		},
	}
	pin := "sha256:" + strings.Repeat("b", 64)
	ref := "registry.example/driver@" + pin
	release := extensionrelease.Manifest{
		Target:     target,
		Extensions: map[string]string{"registry.example/driver": ref},
	}
	data := []byte("driver image")
	payload := manifest.SystemExtensionPayloadRef{
		Name:      "driver.raw",
		Role:      "systemd-sysext",
		MediaType: "application/vnd.katl.systemd-sysext.v1+raw",
		Digest:    digestPayload(data),
		SizeBytes: int64(len(data)),
	}
	desired := manifest.SystemExtension{
		Release:                    "registry.example/driver",
		ReleaseTarget:              &target,
		ResolvedBundle:             ref,
		OCIManifestDigest:          pin,
		BundleManifestDigest:       "sha256:" + strings.Repeat("c", 64),
		ArtifactVersion:            "v1",
		PayloadVersion:             "v1",
		Architecture:               "x86_64",
		SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		Payloads:                   []manifest.SystemExtensionPayloadRef{payload},
	}
	materials := []SystemExtensionPayload{{
		Ref:  payload,
		Data: data,
	}}
	if err := ValidateSystemExtensionMaterials(root, &release, []manifest.SystemExtension{desired}, materials); err != nil {
		t.Fatal(err)
	}

	// Internally consistent caller metadata cannot override the node's release.
	for _, authoritative := range []*extensionrelease.Manifest{nil, {
		Target:     target,
		Extensions: map[string]string{"registry.example/driver": "registry.example/driver@sha256:" + strings.Repeat("d", 64)},
	}} {
		if err := ValidateSystemExtensionMaterials(root, authoritative, []manifest.SystemExtension{desired}, materials); err == nil {
			t.Fatal("accepted selection not advertised by the runtime")
		}
	}
}

func TestLegacyConfextOrder(t *testing.T) {
	root := generation.RootSelection{Architecture: "x86_64", RuntimeInterface: "katl-runtime-1"}
	for _, tc := range []struct {
		name   string
		refuse bool
	}{
		{"zzzz-a.raw", false},
		{"9tools.raw", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payloads []manifest.SystemExtensionPayloadRef
			var materials []SystemExtensionPayload
			for _, spec := range []struct{ name, role string }{
				{"tools.raw", "systemd-sysext"},
				{tc.name, "systemd-confext"},
			} {
				data := []byte(spec.name)
				ref := manifest.SystemExtensionPayloadRef{
					Name: spec.name, Role: spec.role, MediaType: "application/octet-stream",
					Digest: digestPayload(data), SizeBytes: int64(len(data)),
				}
				payloads = append(payloads, ref)
				materials = append(materials, SystemExtensionPayload{Ref: ref, Data: data})
			}
			pin := "sha256:" + strings.Repeat("b", 64)
			desired := manifest.SystemExtension{
				Bundle: "registry.example/tools:v1", ResolvedBundle: "registry.example/tools@" + pin,
				OCIManifestDigest: pin, BundleManifestDigest: "sha256:" + strings.Repeat("c", 64),
				Architecture: "x86_64", ArtifactVersion: "v1", PayloadVersion: "v1",
				SupportedRuntimeInterfaces: []string{"katl-runtime-1"}, Payloads: payloads,
			}
			_, confexts, err := PlanSystemExtensions("1", root, nil, []manifest.SystemExtension{desired}, materials)
			if tc.refuse {
				if err == nil {
					t.Fatal("accepted legacy confext ordered above the generated layer")
				}
				msg := err.Error()
				if !strings.Contains(msg, `"registry.example/tools"`) || !strings.Contains(msg, `"9tools"`) ||
					!strings.Contains(msg, "rename the confext image") || !strings.Contains(msg, "republish the bundle") {
					t.Fatalf("expected order rejection for legacy confext, got %v", err)
				}
			} else if err != nil || len(confexts) != 1 || !strings.HasSuffix(confexts[0].ActivationPath, "/"+tc.name) {
				t.Fatalf("expected legacy confext activation, got %v, %v", confexts, err)
			}
		})
	}
}
