package generation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage/extensionimagetest"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/pathinventory"
)

func layerRef(name, fileName, sha string) ExtensionRef {
	return ExtensionRef{
		Name:           name,
		Path:           "/var/lib/katl/generations/next/sysext/" + fileName,
		ActivationPath: "/run/extensions/" + fileName,
		SHA256:         sha,
	}
}

func testLayer(sha, fileName string, paths pathinventory.Inventory) LayerEntry {
	entry := LayerEntry{SHA256: sha}
	entry.Image.FileName = fileName
	entry.Image.Class = extensionrecord.Sysext
	entry.Image.Paths = paths
	entry.Image.ReleaseRecord = extensionrecord.Record{extensionrecord.ID: "katlos", "SYSEXT_ID": "katl-kubernetes"}
	return entry
}

// writeLayerFile stages data at the ref's path under root and returns the ref
// bound to its digest.
func writeLayerFile(t *testing.T, root string, ref ExtensionRef, data []byte) ExtensionRef {
	t.Helper()
	path := filepath.Join(root, ref.Path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	ref.SHA256 = hex.EncodeToString(sum[:])
	return ref
}

func kubeletPaths() pathinventory.Inventory {
	return pathinventory.Inventory{
		"usr":                         {Type: "directory"},
		"usr/bin":                     {Type: "directory"},
		"usr/bin/kubelet":             {Type: "file"},
		"usr/lib":                     {Type: "directory"},
		"usr/lib/extension-release.d": {Type: "directory"},
		"usr/lib/extension-release.d/extension-release.katl-kubernetes": {Type: "file"},
	}
}

func refuseGeneratedMeasure(t *testing.T) func(string, string, string) (extensionfacts.Image, error) {
	return func(path, _, _ string) (extensionfacts.Image, error) {
		t.Errorf("measured %s as a generated layer", path)
		return extensionfacts.Image{}, errors.New("unexpected measurement")
	}
}

func TestExtensionRecordsLayersRoundTrip(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	root := t.TempDir()
	kubernetes := testLayer(strings.Repeat("a", 64), "katl-kubernetes.raw", kubeletPaths())
	advertiser := testLayer(strings.Repeat("b", 64), "katl-endpoint-advertiser.raw", pathinventory.Inventory{"usr/bin/advertise": {Type: "symlink", Target: "bird"}})

	writeTestGeneration(t, root, "layers", &ExtensionRecords{Layers: []LayerEntry{kubernetes, advertiser}})
	got, err := ReadExtensionRecords(root, "layers")
	if err != nil {
		t.Fatalf("ReadExtensionRecords() error = %v", err)
	}

	if want := []LayerEntry{advertiser, kubernetes}; !reflect.DeepEqual(got.Layers, want) {
		t.Fatalf("Layers = %+v, want %+v sorted by file name", got.Layers, want)
	}
}

func TestExtensionRecordsRefuseInvalidLayers(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	layer := testLayer(strings.Repeat("a", 64), "katl-kubernetes.raw", kubeletPaths())
	for name, layers := range map[string][]LayerEntry{
		"two layers with one file name": {layer, testLayer(strings.Repeat("b", 64), "katl-kubernetes.raw", kubeletPaths())},
		"no file name":                  {testLayer(strings.Repeat("a", 64), "", kubeletPaths())},
		"no digest":                     {testLayer("", "katl-kubernetes.raw", kubeletPaths())},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			spec := SpecFromRecord(abRecord(t, "refused", "root-a", "11111111-2222-3333-4444-555555555555", "0.1.0", "v1.36.1", time.Date(2026, 6, 10, 8, 0, 0, 0, time.UTC)))
			status, err := NewGenerationStatus(spec, CommitStateCommitted, BootStateGood, HealthStateHealthy, time.Date(2026, 6, 10, 8, 5, 0, 0, time.UTC))
			if err != nil {
				t.Fatalf("NewGenerationStatus() error = %v", err)
			}

			if err := WriteGeneration(root, spec, status, &ExtensionRecords{Layers: layers}); err == nil {
				t.Fatal("WriteGeneration() accepted the layers")
			}
		})
	}
}

func TestKatlLayerClassifies(t *testing.T) {
	for name, want := range map[string]LayerSource{
		"kubernetes":               LayerImage,
		"endpoint-advertiser":      LayerImage,
		"zzzz-katl-module-indexes": LayerGenerated,
	} {
		if source, ok := KatlLayer(layerRef(name, name+".raw", "")); !ok || source != want {
			t.Errorf("KatlLayer(%s) = %v, %v; want %v", name, source, ok, want)
		}
	}

	// A bundle payload is named for its repository and file, whatever its
	// bundle's form. RecordLayers must neither inventory one nor fail on an
	// image that the reader refuses.
	root := t.TempDir()
	var bundles []ExtensionRef
	for _, ref := range []ExtensionRef{
		layerRef("ghcr.io/katl-dev/extensions/drbd#drbd.raw", "drbd.raw", ""),
		layerRef("registry.example/ext/bird#bird.raw", "bird.raw", ""),
		layerRef("registry.example/ext/v3#kubernetes.raw", "kubernetes.raw", ""),
	} {
		ref = writeLayerFile(t, root, ref, []byte("not an image: "+ref.Name))
		if source, ok := KatlLayer(ref); ok {
			t.Errorf("KatlLayer(%s) = %v, want no layer", ref.Name, source)
		}
		bundles = append(bundles, ref)
	}
	layers, err := RecordLayers(root, bundles, nil, nil, refuseGeneratedMeasure(t))
	if err != nil || len(layers) != 0 {
		t.Fatalf("RecordLayers(bundle payloads) = %+v, %v; want none", layers, err)
	}
}

func TestRecordLayersMeasuresChangedImage(t *testing.T) {
	root := t.TempDir()
	ref := writeLayerFile(t, root, layerRef("kubernetes", "katl-kubernetes.raw", ""), extensionimagetest.KatlSysext(t, "katl-kubernetes"))
	previous := &ExtensionRecords{Layers: []LayerEntry{
		testLayer(strings.Repeat("a", 64), "katl-kubernetes.raw", pathinventory.Inventory{"usr/bin/replaced": {Type: "file"}}),
	}}

	got, err := RecordLayers(root, []ExtensionRef{ref}, previous, nil, refuseGeneratedMeasure(t))
	if err != nil {
		t.Fatalf("RecordLayers() error = %v", err)
	}

	if want := []LayerEntry{testLayer(ref.SHA256, "katl-kubernetes.raw", kubeletPaths())}; !reflect.DeepEqual(got, want) {
		t.Fatalf("RecordLayers() = %+v, want %+v", got, want)
	}
}

func TestRecordLayersMeasuresRenamedImage(t *testing.T) {
	root := t.TempDir()
	ref := writeLayerFile(t, root, layerRef("kubernetes", "katl-kubernetes.raw", ""), extensionimagetest.KatlSysext(t, "katl-kubernetes"))
	recorded := testLayer(ref.SHA256, "katl-kubernetes-v1.36.1.raw", kubeletPaths())
	recorded.Image.ReleaseRecord["SYSEXT_ID"] = "other"
	previous := &ExtensionRecords{Layers: []LayerEntry{recorded}}

	got, err := RecordLayers(root, []ExtensionRef{ref}, previous, nil, refuseGeneratedMeasure(t))
	if err != nil {
		t.Fatalf("RecordLayers() error = %v", err)
	}

	if want := []LayerEntry{testLayer(ref.SHA256, "katl-kubernetes.raw", kubeletPaths())}; !reflect.DeepEqual(got, want) {
		t.Fatalf("RecordLayers() = %+v, want %+v", got, want)
	}
}

func TestRecordLayersRejectsDigestMismatch(t *testing.T) {
	root := t.TempDir()
	ref := writeLayerFile(t, root, layerRef("kubernetes", "katl-kubernetes.raw", ""), extensionimagetest.KatlSysext(t, "katl-kubernetes"))
	staged := ref.SHA256
	ref.SHA256 = strings.Repeat("a", 64)

	got, err := RecordLayers(root, []ExtensionRef{ref}, nil, nil, refuseGeneratedMeasure(t))

	want := "inventory kubernetes: digest " + staged + " does not match the recorded " + ref.SHA256
	if err == nil || err.Error() != want || got != nil {
		t.Fatalf("RecordLayers() = %+v, %v; want error %q", got, err, want)
	}
}

func TestRecordLayersRejectsUnreadableImage(t *testing.T) {
	root := t.TempDir()
	ref := writeLayerFile(t, root, layerRef("endpoint-advertiser", "katl-endpoint-advertiser.raw", ""), []byte("not an image"))

	got, err := RecordLayers(root, []ExtensionRef{ref}, nil, nil, refuseGeneratedMeasure(t))

	if err == nil || !strings.HasPrefix(err.Error(), "inventory endpoint-advertiser: ") || !strings.HasSuffix(err.Error(), ". Rebuild the image") || got != nil {
		t.Fatalf("RecordLayers() = %+v, %v; want a refusal that says to rebuild the image", got, err)
	}
}

func TestRecordLayersPrefersGenerated(t *testing.T) {
	ref := layerRef("zzzz-katl-module-indexes", "zzzz-katl-module-indexes.raw", strings.Repeat("a", 64))
	paths := pathinventory.Inventory{"usr/lib/modules/6.12.0/modules.dep": {Type: "file"}}

	prepared := testLayer(ref.SHA256, "zzzz-katl-module-indexes.raw", paths)
	got, err := RecordLayers(t.TempDir(), []ExtensionRef{ref}, nil, map[string]extensionfacts.Image{ref.SHA256: prepared.Image}, refuseGeneratedMeasure(t))
	if err != nil {
		t.Fatalf("RecordLayers() error = %v", err)
	}

	if want := []LayerEntry{testLayer(ref.SHA256, "zzzz-katl-module-indexes.raw", paths)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("RecordLayers() = %+v, want %+v", got, want)
	}
}

func TestRecordLayersMeasuresInheritedIndex(t *testing.T) {
	root := t.TempDir()
	ref := layerRef("zzzz-katl-module-indexes", "zzzz-katl-module-indexes.raw", strings.Repeat("a", 64))
	paths := pathinventory.Inventory{"usr/lib/modules/6.12.0/modules.dep": {Type: "file"}}
	measure := func(path, sha, fileName string) (extensionfacts.Image, error) {
		if path != filepath.Join(root, ref.Path) || sha != ref.SHA256 || fileName != "zzzz-katl-module-indexes.raw" {
			return extensionfacts.Image{}, errors.New("measured " + path + " with digest " + sha)
		}
		return testLayer(sha, fileName, paths).Image, nil
	}

	got, err := RecordLayers(root, []ExtensionRef{ref}, nil, nil, measure)
	if err != nil {
		t.Fatalf("RecordLayers() error = %v", err)
	}

	if want := []LayerEntry{testLayer(ref.SHA256, "zzzz-katl-module-indexes.raw", paths)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("RecordLayers() = %+v, want %+v", got, want)
	}
}

func TestRecordLayersDamagedPreviousMeasures(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	root := t.TempDir()
	ref := writeLayerFile(t, root, layerRef("kubernetes", "katl-kubernetes.raw", ""), extensionimagetest.KatlSysext(t, "katl-kubernetes"))
	_, dir := writeTestGeneration(t, root, "previous", &ExtensionRecords{Layers: []LayerEntry{
		testLayer(ref.SHA256, "katl-kubernetes.raw", pathinventory.Inventory{"usr/bin/recorded": {Type: "file"}}),
	}})
	rewriteAttachment(t, dir, func(attachment map[string]any) {
		layer := attachment["layers"].([]any)[0].(map[string]any)
		delete(layer["image"].(map[string]any), "paths")
	})
	previous, err := ReadExtensionRecords(root, "previous")
	if !errors.Is(err, ErrExtensionRecordsDamaged) {
		t.Fatalf("ReadExtensionRecords() error = %v, want damaged", err)
	}

	got, err := RecordLayers(root, []ExtensionRef{ref}, previous, nil, refuseGeneratedMeasure(t))
	if err != nil {
		t.Fatalf("RecordLayers() error = %v", err)
	}

	if want := []LayerEntry{testLayer(ref.SHA256, "katl-kubernetes.raw", kubeletPaths())}; !reflect.DeepEqual(got, want) {
		t.Fatalf("RecordLayers() = %+v, want the measured %+v", got, want)
	}
}

func TestAttachLayers(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	for _, tc := range []struct {
		name    string
		damage  bool
		staged  bool
		want    pathinventory.Inventory
		wantErr bool
	}{
		// The previous generation's inventory differs from the image's, so
		// each row shows which of the two was read.
		{name: "reuses the previous generation", want: pathinventory.Inventory{"usr/bin/previous": {Type: "file"}}},
		{name: "measures when the previous records are damaged", damage: true, staged: true, want: kubeletPaths()},
		{name: "fails without the image", damage: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			image := extensionimagetest.KatlSysext(t, "katl-kubernetes")
			ref := writeLayerFile(t, root, layerRef(KubernetesExtensionName, "katl-kubernetes.raw", ""), image)
			if !tc.staged {
				if err := os.Remove(filepath.Join(root, ref.Path)); err != nil {
					t.Fatal(err)
				}
			}
			writeTestGeneration(t, root, "previous", &ExtensionRecords{Layers: []LayerEntry{
				testLayer(ref.SHA256, "katl-kubernetes.raw", pathinventory.Inventory{"usr/bin/previous": {Type: "file"}}),
			}})
			if tc.damage {
				dir, err := GenerationDir(root, "previous")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, extensionRecordsFile), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			spec := GenerationSpec{GenerationID: "next", PreviousGenerationID: "previous", Sysexts: []ExtensionRef{ref}}
			held := &ExtensionRecords{Admissions: make([]extensionprovenance.Record, 1)}

			got, err := AttachLayers(t.Context(), root, spec, held, nil)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("AttachLayers() = %+v, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("AttachLayers() error = %v", err)
			}

			if len(got.Admissions) != 1 {
				t.Fatalf("AttachLayers() dropped the records it was given: %+v", got)
			}
			if len(got.Layers) != 1 || !reflect.DeepEqual(got.Layers[0].Image.Paths, tc.want) {
				t.Fatalf("Layers = %+v, want paths %+v", got.Layers, tc.want)
			}
			if held.Layers != nil {
				t.Fatalf("AttachLayers() changed its input: %+v", held)
			}
		})
	}
}

func TestAttachLayersWithoutKatlSysexts(t *testing.T) {
	spec := GenerationSpec{GenerationID: "next", Sysexts: []ExtensionRef{layerRef("registry.example/driver#driver", "driver.raw", strings.Repeat("a", 64))}}

	got, err := AttachLayers(t.Context(), t.TempDir(), spec, nil, nil)
	if err != nil || got != nil {
		t.Fatalf("AttachLayers() = %+v, %v, want no records", got, err)
	}
}
