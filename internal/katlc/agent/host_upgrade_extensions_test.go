package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/kernelmodule"
)

func TestHostExtensionSelection(t *testing.T) {
	data := []byte("target driver image")
	bird := []byte("retained bird image")
	pin := "sha256:" + strings.Repeat("a", 64)
	target := extensionrelease.Target{
		Version:          "2026.9.2",
		Architecture:     "x86_64",
		Flavour:          "standard",
		RuntimeInterface: "katl-runtime-1",
		Kernel: kernelmodule.Target{
			Release:       "6.12",
			RuntimeSHA256: strings.Repeat("b", 64),
		},
	}
	payload := katlosimage.Payload{
		Index: katlosimage.Index{
			Version:          target.Version,
			Architecture:     target.Architecture,
			Flavour:          target.Flavour,
			RuntimeInterface: target.RuntimeInterface,
			ExtensionRelease: &extensionrelease.Manifest{
				Target:     target,
				Extensions: map[string]string{"registry.example/drbd9": "registry.example/drbd9@" + pin},
			},
		},
		Runtime: katlosimage.Component{SHA256: target.Kernel.RuntimeSHA256},
	}
	current := manifest.Manifest{}
	current.Node.SystemExtensions = []manifest.SystemExtension{
		{

			Release: "registry.example/drbd9",
			Payloads: []manifest.SystemExtensionPayloadRef{{
				Name: "old-drbd.raw",
				Role: "systemd-sysext",
			}},
		},
		{
			Bundle:                     "registry.example/bird:v1",
			OCIManifestDigest:          "sha256:" + strings.Repeat("c", 64),
			BundleManifestDigest:       "sha256:" + strings.Repeat("c", 64),
			ArtifactVersion:            "1",
			PayloadVersion:             "1",
			Architecture:               "x86_64",
			SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
			Payloads: []manifest.SystemExtensionPayloadRef{{
				Name: "bird.raw", Role: systemextensionbundle.SysextRole, MediaType: systemextensionbundle.SysextMediaType,
				Digest: "sha256:" + testSHA(bird), SizeBytes: int64(len(bird)),
			}},
		},
	}
	root, source := retainSelection(t, current.Node.SystemExtensions[1], bird)
	fetch := func(_ context.Context, request systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
		if request.Reference != "registry.example/drbd9@"+pin {
			t.Fatalf("unexpected acquisition %s", request.Reference)
		}
		return systemextensionbundle.Resolved{
			OCIManifestDigest:    pin,
			BundleManifestDigest: "sha256:" + strings.Repeat("d", 64),
			Bundle: systemextensionbundle.Bundle{
				ArtifactVersion:            "2026.9.2",
				PayloadVersion:             "9.3.0",
				Architecture:               "x86_64",
				SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
				Kernel: &kernelmodule.Contract{
					Target: target.Kernel,
					Modules: []kernelmodule.Module{{
						Name:   "drbd",
						Path:   "usr/lib/modules/6.12/extra/drbd.ko",
						SHA256: strings.Repeat("e", 64),
					}},
				},
			},
			Payloads: []systemextensionbundle.Payload{{
				Descriptor: systemextensionbundle.Descriptor{
					FileName:  "drbd.raw",
					Role:      "systemd-sysext",
					MediaType: systemextensionbundle.SysextMediaType,
					Digest:    "sha256:" + testSHA(data),
					SizeBytes: int64(len(data)),
				},
				Data: data,
			}},
		}, nil
	}
	plan, err := planHostExtensions(context.Background(), root, source, current, payload, "next", fetch)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.sysexts) != 2 || plan.sysexts[1].SHA256 != testSHA(data) || plan.sysexts[1].Compatibility.Kernel.Target != target.Kernel {
		t.Fatalf("candidate driver = %#v", plan.sysexts)
	}
	if !slices.Equal(plan.replace, []string{"registry.example/drbd9#old-drbd.raw", "registry.example/bird#bird.raw"}) {
		t.Fatalf("replaced = %v", plan.replace)
	}
	if plan.manifest.Node.SystemExtensions[0].Release != "registry.example/drbd9" || *plan.manifest.Node.SystemExtensions[0].ReleaseTarget != target {
		t.Fatal("lost selection intent or target identity")
	}
	if plan.manifest.Node.SystemExtensions[1].OCIManifestDigest != current.Node.SystemExtensions[1].OCIManifestDigest {
		t.Fatal("changed explicit userspace selection")
	}
	if current.Node.SystemExtensions[0].OCIManifestDigest != "" {
		t.Fatal("mutated active configuration")
	}

	// Production planning must work with only the future image's closure;
	// the original registry is deliberately unavailable.
	payload.Root = t.TempDir()
	imagePath := filepath.Join(t.TempDir(), "drbd.raw")
	if err := os.WriteFile(imagePath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	resolved, err := fetch(context.Background(), systemextensionbundle.ResolveRequest{Reference: "registry.example/drbd9@" + pin})
	if err != nil {
		t.Fatal(err)
	}
	packed, _, err := systemextensionbundle.Export(context.Background(), filepath.Join(payload.Root, katlosimage.ExtensionLayoutPath), systemextensionbundle.BuildRequest{
		Kernel:                     resolved.Bundle.Kernel,
		Name:                       "drbd9",
		ArtifactVersion:            target.Version,
		PayloadVersion:             "9.3.0",
		Architecture:               target.Architecture,
		SupportedRuntimeInterfaces: []string{target.RuntimeInterface},
		CreatedAt:                  time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC),
		Payloads: []systemextensionbundle.Input{{
			Path: imagePath,
			Role: systemextensionbundle.SysextRole,
		}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	payload.Index.ExtensionRelease.Extensions["registry.example/drbd9"] = "registry.example/drbd9@" + packed.ManifestDigest
	offline, err := planHostExtensions(context.Background(), root, source, current, payload, "offline", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(offline.materials) != 2 || string(offline.materials[0].Data) != "target driver image" || offline.desired[0].OCIManifestDigest != packed.ManifestDigest {
		t.Fatalf("offline upgrade selection = %+v", offline.desired)
	}

	payload.Index.ExtensionRelease.Extensions = nil
	if _, err := planHostExtensions(context.Background(), root, source, current, payload, "next", fetch); err == nil {
		t.Fatal("accepted a target without the selected extension")
	}
}

// retainSelection writes the payloads that a source generation holds for
// selection.
func retainSelection(t *testing.T, selection manifest.SystemExtension, data ...[]byte) (string, generation.GenerationSpec) {
	t.Helper()
	root := t.TempDir()
	source := generation.GenerationSpec{GenerationID: "gen0"}
	for i, payload := range selection.Payloads {
		path := "/var/lib/katl/generations/gen0/" + payload.Name
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, path), data[i], 0o644); err != nil {
			t.Fatal(err)
		}
		ref := generation.ExtensionRef{Name: selection.PayloadID(payload.Name), Path: path, SHA256: strings.TrimPrefix(payload.Digest, "sha256:")}
		if payload.Role == systemextensionbundle.ConfextRole {
			source.BundledConfexts = append(source.BundledConfexts, ref)
		} else {
			source.Sysexts = append(source.Sysexts, ref)
		}
	}
	return root, source
}

// A plain upgrade plans the selections that it keeps together with those that
// follow the target, from the bytes that the source retains.
func TestHostExtensionPlanChecksRetainedSelections(t *testing.T) {
	data := []byte("retained confext image")
	driver := []byte("retained sysext image")
	selection := func(name string) manifest.SystemExtension {
		return manifest.SystemExtension{
			Bundle:                     "registry.example/tools:v1",
			OCIManifestDigest:          "sha256:" + strings.Repeat("c", 64),
			BundleManifestDigest:       "sha256:" + strings.Repeat("c", 64),
			ArtifactVersion:            "1",
			PayloadVersion:             "1",
			Architecture:               "x86_64",
			SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
			Payloads: []manifest.SystemExtensionPayloadRef{{
				Name: name, Role: systemextensionbundle.ConfextRole, MediaType: systemextensionbundle.ConfextMediaType,
				Digest: "sha256:" + testSHA(data), SizeBytes: int64(len(data)),
			}, {
				Name: "tools.raw", Role: systemextensionbundle.SysextRole, MediaType: systemextensionbundle.SysextMediaType,
				Digest: "sha256:" + testSHA(driver), SizeBytes: int64(len(driver)),
			}},
		}
	}
	payload := katlosimage.Payload{Index: katlosimage.Index{
		Version: "2026.9.2", Architecture: "x86_64", Flavour: "standard", RuntimeInterface: "katl-runtime-1",
		ExtensionRelease: &extensionrelease.Manifest{Target: extensionrelease.Target{Version: "2026.9.2"}},
	}}
	for name, test := range map[string]struct {
		image   string
		corrupt bool
		want    string
	}{
		"confext above Katl's configuration": {image: "9tools.raw", want: "above Katl's generated configuration layer"},
		"retained bytes changed":             {image: "10-tools.raw", corrupt: true, want: "cannot be inspected"},
	} {
		t.Run(name, func(t *testing.T) {
			current := manifest.Manifest{}
			current.Node.SystemExtensions = []manifest.SystemExtension{selection(test.image)}
			retained := data
			if test.corrupt {
				retained = []byte("changed")
			}
			root, source := retainSelection(t, current.Node.SystemExtensions[0], retained, driver)

			_, err := planHostExtensions(context.Background(), root, source, current, payload, "next", nil)

			if err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "stopped before staging") {
				t.Fatalf("planHostExtensions() error = %v, want %q", err, test.want)
			}
		})
	}
}
