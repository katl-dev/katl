package kernelmodule

import (
	"bytes"
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestImageComposition(t *testing.T) {
	requireImageMounts(t)

	prepared, err := PrepareImages(context.Background(), compositionRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	data, err := exec.Command("unsquashfs", "-cat", prepared.Path, "usr/lib/modules/6.12.1/modules.dep").CombinedOutput()
	if err != nil || string(data) != "extra/example.ko:\n" {
		t.Fatalf("packaged module index = %q, %v", data, err)
	}
	data, err = exec.Command("unsquashfs", "-cat", prepared.Path, "usr/lib/extension-release.d/extension-release."+IndexExtensionName).CombinedOutput()
	if err != nil || string(data) != "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\nARCHITECTURE=x86-64\n" {
		t.Fatalf("packaged extension compatibility = %q, %v", data, err)
	}
	data, err = os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), prepared.directory) {
		t.Fatal("preparation left its source images mounted")
	}
	if err := verifyImage(Image{
		Path:   prepared.Path,
		SHA256: prepared.SHA256,
	}, false); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareImagesInventoriesPackedLayer(t *testing.T) {
	workstationtest.Tool(t, "mksquashfs")
	workstationtest.Tool(t, "unsquashfs")
	request := compositionRequest(t)
	mounts := useFakeMounts(t)

	prepared, err := PrepareImages(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()

	for _, path := range []string{
		"usr/lib/modules/6.12.1/modules.dep",
		"usr/lib/extension-release.d/extension-release." + IndexExtensionName,
	} {
		if got := prepared.Inventory[path].Type; got != pathinventory.File {
			t.Errorf("inventory type of %s = %q, want a file", path, got)
		}
	}
	// The composition tree's lib link and the module payload are not packed.
	for _, path := range []string{"lib", "usr/lib/modules/6.12.1/extra/example.ko"} {
		if _, ok := prepared.Inventory[path]; ok {
			t.Errorf("inventory lists %s", path)
		}
	}
	packed, err := ReadIndexFacts(context.Background(), prepared.Path, prepared.SHA256, IndexExtensionName+".raw")
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(packed.Paths, prepared.Inventory) || !maps.Equal(packed.ReleaseRecord, prepared.ReleaseRecord) {
		t.Fatalf("packed image inventory = %v, prepared %v", packed, prepared.Inventory)
	}
	if len(mounts.mounted) != 0 {
		t.Fatalf("images left mounted: %v", mounts.mounted)
	}
}

func TestIndexInventoryMatchesPrepared(t *testing.T) {
	requireImageMounts(t)
	prepared, err := PrepareImages(context.Background(), compositionRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()

	mounted, err := ReadIndexFacts(context.Background(), prepared.Path, prepared.SHA256, IndexExtensionName+".raw")
	if err != nil {
		t.Fatal(err)
	}

	if !maps.Equal(mounted.Paths, prepared.Inventory) || !maps.Equal(mounted.ReleaseRecord, prepared.ReleaseRecord) {
		t.Fatalf("mounted image inventory = %v, prepared %v", mounted, prepared.Inventory)
	}
}

func TestImageCompositionFailureReleasesInputs(t *testing.T) {
	requireImageMounts(t)
	_, selection := compositionFixture(t)
	writeModuleFile(t, selection.Roots[0], "usr/lib/extension-release.d/extension-release.example", "ID=other-os\nSYSEXT_LEVEL=other-interface\n")
	extension := squashImage(t, selection.Roots[0])
	extension.Name = "example.raw"
	before, err := os.ReadFile(extension.Path)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	_, err = PrepareImages(context.Background(), ImageRequest{
		Target: selection.Contract.Target, RuntimeInterface: "katl-runtime-1", Architecture: "x86_64", WorkDir: work,
		Bundles: []BundleImages{{Name: selection.Name, Images: []Image{extension}, Contract: selection.Contract}},
	})
	if err == nil || !strings.Contains(err.Error(), "extension") {
		t.Fatalf("incompatible mounted extension was accepted: %v", err)
	}
	after, err := os.ReadFile(extension.Path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("failed preparation damaged borrowed image: %v", err)
	}
	entries, err := os.ReadDir(work)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed preparation retained scratch: %v, %v", entries, err)
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil || strings.Contains(string(data), work) {
		t.Fatalf("failed preparation retained a native source mount: %v", err)
	}
}

func requireImageMounts(t *testing.T) {
	t.Helper()
	if os.Getenv("KATL_TEST_IMAGE_MOUNTS") != "1" {
		t.Skip("set KATL_TEST_IMAGE_MOUNTS=1 with image-mount privileges")
	}
}

// compositionRequest selects one compatible extension that supplies a module
// absent from the runtime.
func compositionRequest(t *testing.T) ImageRequest {
	t.Helper()
	base, selection := compositionFixture(t)
	writeModuleFile(t, base, "usr/lib/os-release", "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\n")
	writeModuleFile(t, selection.Roots[0], "usr/lib/extension-release.d/extension-release.example", "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\n")
	runtime := squashImage(t, base)
	extension := squashImage(t, selection.Roots[0])
	extension.Name = "example.raw"
	selection.Contract.Target.RuntimeSHA256 = runtime.SHA256
	return ImageRequest{
		Target:           selection.Contract.Target,
		Runtime:          runtime,
		RuntimeInterface: "katl-runtime-1",
		Architecture:     "x86_64",
		WorkDir:          t.TempDir(),
		Bundles: []BundleImages{{
			Name:     selection.Name,
			Images:   []Image{extension},
			Contract: selection.Contract,
		}},
	}
}

func squashImage(t *testing.T, tree string) Image {
	t.Helper()
	path := filepath.Join(t.TempDir(), "image.raw")
	output, err := exec.Command("mksquashfs", tree, path, "-noappend", "-all-root", "-no-xattrs", "-processors", "1").CombinedOutput()
	if err != nil {
		t.Fatalf("build image fixture: %v: %s", err, output)
	}
	digest, err := fileDigest(path)
	if err != nil {
		t.Fatal(err)
	}
	return Image{
		Path:   path,
		SHA256: digest,
	}
}
