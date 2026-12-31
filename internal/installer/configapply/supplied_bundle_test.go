package configapply

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"gopkg.in/yaml.v3"
)

func unreachableRegistry(t *testing.T) func(context.Context, systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
	return func(_ context.Context, request systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
		t.Errorf("preparation asked the registry for %q", request.Reference)
		return systemextensionbundle.Resolved{}, fmt.Errorf("unreachable")
	}
}

func TestPrepareUsesSuppliedBundle(t *testing.T) {
	base, _ := retainedExtensionBase(t, systemextensionbundle.SysextRole)
	bundle := suppliedDriver(t)
	input := suppliedDocument(t, []string{"bundle: " + bundle.Reference}, bundle)

	prepared, err := PrepareNodeConfigurationChange(context.Background(), input, base, unreachableRegistry(t))
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(prepared.Document), "systemExtensionBundles") {
		t.Fatal("frozen document keeps the supplied bundle")
	}
	if len(prepared.Request.SystemExtensionPayloads) != 1 || string(prepared.Request.SystemExtensionPayloads[0].Data) != "supplied driver image" {
		t.Fatalf("payloads = %+v", prepared.Request.SystemExtensionPayloads)
	}
	// The handoff prepares the original again, and every other path executes
	// the frozen document. Both must reach the same candidate.
	for name, again := range map[string]string{"original": input, "frozen": string(prepared.Document)} {
		replayed, err := PrepareNodeConfigurationChange(context.Background(), again, base, unreachableRegistry(t))
		if err != nil || !bytes.Equal(replayed.Document, prepared.Document) || !sameRequest(replayed.Request, prepared.Request) {
			t.Fatalf("%s document prepared differently: %v", name, err)
		}
	}
	if _, err := DecodeNodeConfigurationChange(strings.NewReader(input), base); err == nil {
		t.Fatal("decode accepted a document with selections and bundles")
	}
}

func TestPrepareSuppliedRetainedBundle(t *testing.T) {
	base, _ := retainedExtensionBase(t, systemextensionbundle.SysextRole)
	bundle := suppliedDriver(t)
	selection := []string{"bundle: " + bundle.Reference}
	installed, err := PrepareNodeConfigurationChange(context.Background(), suppliedDocument(t, selection, bundle), base, unreachableRegistry(t))
	if err != nil {
		t.Fatal(err)
	}
	desired, err := DesiredManifest(installed.Request)
	if err != nil {
		t.Fatal(err)
	}
	retain(t, &base, desired.Node.SystemExtensions[0], installed.Request.SystemExtensionPayloads[0])
	reused, err := PrepareNodeConfigurationChange(context.Background(), suppliedDocument(t, selection), base, unreachableRegistry(t))
	if err != nil {
		t.Fatal(err)
	}

	supplied, err := PrepareNodeConfigurationChange(context.Background(), suppliedDocument(t, selection, bundle), base, unreachableRegistry(t))

	if err != nil || !bytes.Equal(supplied.Document, reused.Document) || !sameRequest(supplied.Request, reused.Request) {
		t.Fatalf("supplied preparation differs from reuse: %v\n%s\n%s", err, supplied.Document, reused.Document)
	}
	bundle.Blobs[1].Data = payloadData("tampered")
	if _, err := PrepareNodeConfigurationChange(context.Background(), suppliedDocument(t, selection, bundle), base, unreachableRegistry(t)); err == nil {
		t.Fatal("retained pin accepted a corrupt supplied bundle")
	}
}

func TestPrepareRefusesSuppliedBundle(t *testing.T) {
	bundle := suppliedDriver(t)
	repository, pin, _ := strings.Cut(bundle.Reference, "@")
	with := func(change func(*suppliedExtensionBundle)) suppliedExtensionBundle {
		changed := bundle
		changed.Blobs = slices.Clone(bundle.Blobs)
		change(&changed)
		return changed
	}
	selected := []string{"bundle: " + bundle.Reference}
	for _, test := range []struct {
		name      string
		selection []string
		bundles   []suppliedExtensionBundle
		want      string
	}{
		{"no digest", selected, []suppliedExtensionBundle{with(func(b *suppliedExtensionBundle) { b.Reference = repository + ":1" })}, "requires a manifest digest pin"},
		{"unpinned selection", []string{"bundle: " + repository + ":1"}, []suppliedExtensionBundle{with(func(b *suppliedExtensionBundle) { b.Reference = repository + ":1" })}, "requires a manifest digest pin"},
		{"other tag", []string{"bundle: " + repository + ":1@" + pin}, []suppliedExtensionBundle{with(func(b *suppliedExtensionBundle) { b.Reference = repository + ":2@" + pin })}, "is not selected"},
		{"absent selection", []string{"bundle: " + bundle.Reference + "\n      state: absent"}, []suppliedExtensionBundle{bundle}, "is not selected"},
		{"two entries", selected, []suppliedExtensionBundle{bundle, bundle}, "supplied more than once"},
		{"two blobs", selected, []suppliedExtensionBundle{with(func(b *suppliedExtensionBundle) { b.Blobs = append(b.Blobs, b.Blobs[0]) })}, "more than once"},
		{"missing blob", selected, []suppliedExtensionBundle{with(func(b *suppliedExtensionBundle) { b.Blobs = b.Blobs[:1] })}, "not found"},
		{"digest mismatch", selected, []suppliedExtensionBundle{with(func(b *suppliedExtensionBundle) { b.Blobs[1].Data = payloadData("supplied driver imagf") })}, bundle.Blobs[1].Digest},
		{"resolved form", nil, []suppliedExtensionBundle{bundle}, "require extension selections"},
	} {
		t.Run(test.name, func(t *testing.T) {
			base, _ := retainedExtensionBase(t, systemextensionbundle.SysextRole)
			_, err := PrepareNodeConfigurationChange(context.Background(), suppliedDocument(t, test.selection, test.bundles...), base, unreachableRegistry(t))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestPrepareSuppliedBesideReleaseSelection(t *testing.T) {
	base, _ := retainedExtensionBase(t, systemextensionbundle.SysextRole)
	target := base.CurrentRecord.ExtensionRelease.Target
	releasePin := "sha256:" + strings.Repeat("b", 64)
	base.CurrentRecord.ExtensionRelease.Extensions["registry.example/driver"] = "registry.example/driver@" + releasePin
	bundle := suppliedDriver(t)
	image := []byte("release driver image")
	input := suppliedDocument(t, []string{"release: registry.example/driver", "bundle: " + bundle.Reference}, bundle)

	prepared, err := PrepareNodeConfigurationChange(context.Background(), input, base, func(_ context.Context, request systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
		if request.Reference != "registry.example/driver@"+releasePin {
			return systemextensionbundle.Resolved{}, fmt.Errorf("unexpected acquisition %q", request.Reference)
		}
		return systemextensionbundle.Resolved{
			OCIManifestDigest:    releasePin,
			BundleManifestDigest: "sha256:" + strings.Repeat("d", 64),
			Bundle: systemextensionbundle.Bundle{
				ArtifactVersion:            "2",
				PayloadVersion:             "2",
				Architecture:               target.Architecture,
				SupportedRuntimeInterfaces: []string{target.RuntimeInterface},
			},
			Payloads: []systemextensionbundle.Payload{{
				Descriptor: systemextensionbundle.Descriptor{
					FileName:  "release.raw",
					Role:      systemextensionbundle.SysextRole,
					MediaType: systemextensionbundle.SysextMediaType,
					Digest:    digestPayload(image),
					SizeBytes: int64(len(image)),
				},
				Data: image,
			}},
		}, nil
	})

	if err != nil || len(prepared.Request.SystemExtensionPayloads) != 2 {
		t.Fatalf("prepared = %+v, %v", prepared.Request.SystemExtensionPayloads, err)
	}
}

// sameRequest ignores the host functions, which DeepEqual never matches.
func sameRequest(a, b TrustedBundleRequest) bool {
	a.Chown, a.Now, b.Chown, b.Now = nil, nil, nil, nil
	return reflect.DeepEqual(a, b)
}

func suppliedDriver(t *testing.T) suppliedExtensionBundle {
	t.Helper()
	image := filepath.Join(t.TempDir(), "supplied.raw")
	if err := os.WriteFile(image, []byte("supplied driver image"), 0o644); err != nil {
		t.Fatal(err)
	}
	layout := t.TempDir()
	packed, _, err := systemextensionbundle.Export(t.Context(), layout, systemextensionbundle.BuildRequest{
		Name:                       "supplied",
		ArtifactVersion:            "1",
		PayloadVersion:             "1",
		Architecture:               "x86_64",
		SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		CreatedAt:                  time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
		Payloads:                   []systemextensionbundle.Input{{Path: image, Role: systemextensionbundle.SysextRole}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ref := "registry.example/supplied@" + packed.ManifestDigest
	fetched, err := payloadbundle.Fetch(t.Context(), payloadbundle.FetchRequest{LayoutDir: layout, Reference: ref, ArtifactType: systemextensionbundle.ArtifactType, ConfigMediaType: systemextensionbundle.ConfigMediaType})
	if err != nil {
		t.Fatal(err)
	}
	bundle := suppliedExtensionBundle{
		Reference: ref,
		Manifest:  fetched.ManifestBytes,
		Blobs:     []suppliedBlob{{Digest: fetched.Manifest.Config.Digest.String(), Data: fetched.Config}},
	}
	for _, key := range slices.Sorted(maps.Keys(fetched.Layers)) {
		bundle.Blobs = append(bundle.Blobs, suppliedBlob{Digest: key, Data: fetched.Layers[key]})
	}
	return bundle
}

// suppliedDocument renders selections, or the resolved form when there are
// none, followed by the supplied bundles.
func suppliedDocument(t *testing.T, selections []string, bundles ...suppliedExtensionBundle) string {
	t.Helper()
	document := selectionDocument(strings.Join(selections, "\n    - "))
	if selections == nil {
		document, _, _ = strings.Cut(document, "  systemExtensionSelections:")
		document = strings.Replace(document, "spec:\n", "spec:\n  clusterDefaults: {}\n", 1)
	}
	if len(bundles) != 0 {
		data, err := yaml.Marshal(map[string]any{"systemExtensionBundles": bundles})
		if err != nil {
			t.Fatal(err)
		}
		document += "  " + strings.ReplaceAll(strings.TrimSpace(string(data)), "\n", "\n  ") + "\n"
	}
	return document
}

// retain makes selection and its payload the node's installed extension.
func retain(t *testing.T, base *TrustedBundleRequest, selection manifest.SystemExtension, payload SystemExtensionPayload) {
	t.Helper()
	const path = "var/lib/katl/generations/0/sysext/supplied.raw"
	if err := os.MkdirAll(filepath.Join(base.Root, filepath.Dir(path)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base.Root, path), payload.Data, 0o644); err != nil {
		t.Fatal(err)
	}
	base.CurrentManifest.Node.SystemExtensions = []manifest.SystemExtension{selection}
	base.CurrentRecord.Sysexts = append(base.CurrentRecord.Sysexts, generation.ExtensionRef{
		Name:   selection.PayloadID(payload.Ref.Name),
		Path:   "/" + path,
		SHA256: strings.TrimPrefix(payload.Ref.Digest, "sha256:"),
	})
}
