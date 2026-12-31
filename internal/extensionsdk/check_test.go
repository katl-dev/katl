package extensionsdk

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionbuild"
	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/targetfacts"
	"github.com/katl-dev/katl/internal/workstationtest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	criPlugin    = "io.containerd.cri.v1.runtime"
	legacyPlugin = "io.containerd.grpc.v1.cri"
)

// target is what a KatlOS image fixture says about itself. A nil facts packs an
// image that carries none.
type target struct {
	index katlosimage.Index
	facts *targetfacts.Facts
}

func targetImage(t *testing.T, edit func(*target)) string {
	t.Helper()
	runtime := strings.Repeat("a", 64)
	fixture := target{
		index: katlosimage.Index{
			APIVersion: katlosimage.APIVersion, Kind: katlosimage.Kind, ImageRole: katlosimage.RoleInstall,
			Format: katlosimage.FormatSquashFS, Version: "2026.11.9", Architecture: "x86_64", RuntimeInterface: "katl-runtime-1",
			Components: []katlosimage.Component{{Name: "runtime-root", Role: katlosimage.ComponentRuntimeRoot, SHA256: runtime}},
		},
		facts: &targetfacts.Facts{
			SchemaVersion: 1, Architecture: "x86_64", Policy: targetfacts.ExtensionPolicy(),
			Kernel:     targetfacts.Kernel{Flavour: "standard", Release: "6.12.0"},
			Interfaces: targetfacts.Interfaces{Systemd: 262, ContainerdConfig: 3, ContainerdRuntimePlugin: criPlugin},
		},
	}
	if edit != nil {
		edit(&fixture)
	}

	root := t.TempDir()
	writeJSON := func(name string, value any) {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeJSON(katlosimage.IndexPath, fixture.index)
	if fixture.facts != nil {
		writeJSON(katlosimage.RuntimeMetadataPath, map[string]any{"sha256": runtime, "targetFacts": fixture.facts})
	}

	workstationtest.Tool(t, "unsquashfs")
	image := filepath.Join(t.TempDir(), "katlos.squashfs")
	output, err := exec.Command(workstationtest.Tool(t, "mksquashfs"), root, image, "-noappend", "-quiet", "-no-progress", "-processors", "1").CombinedOutput()
	if err != nil {
		t.Fatalf("mksquashfs: %v: %s", err, output)
	}
	return image
}

// testExtension runs `test demo` with args against image in the current
// workspace.
func testExtension(t *testing.T, image string, args ...string) (string, error) {
	t.Helper()
	command, err := Parse(append([]string{"test", "demo"}, args...))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = check(t.Context(), filepath.Join("extensions", command.Name), buildDirectory, image, command, &out)
	if strings.Contains(out.String(), layoutRepository) {
		t.Errorf("the report names the repository a local layout is resolved under:\n%s", out.String())
	}
	return out.String(), err
}

// staticErrors returns the static tier's errors from a JSON report of a refused
// extension.
func staticErrors(t *testing.T, image string) string {
	t.Helper()
	output, err := testExtension(t, image, "--output", "json")
	if !errors.Is(err, errStaticTier) {
		t.Fatalf("test = %v, want a static tier failure\n%s", err, output)
	}
	var report checkReport
	if err := json.Unmarshal([]byte(output), &report); err != nil {
		t.Fatalf("report %q: %v", output, err)
	}
	if len(report.Tiers) != 2 || report.Tiers[0].Result != "failed" || report.Tiers[1].Result != "not run" {
		t.Fatalf("tiers = %+v", report.Tiers)
	}
	return strings.Join(report.Tiers[0].Errors, "\n")
}

func TestCheckBuiltExtension(t *testing.T) {
	workstationtest.Tool(t, "mkfs.erofs")
	scaffold(t)
	for _, args := range [][]string{{"pin", "demo", "1.0.0"}, {"fetch", "demo"}, {"build", "demo"}} {
		if output, err := runCommand(t, args...); err != nil {
			t.Fatalf("%v = %q, %v", args, output, err)
		}
	}
	image := targetImage(t, nil)

	// No target advertises an extension ABI or a path class yet, so a built
	// extension is refused for both, each with what to do about it.
	text, err := testExtension(t, image)
	if !errors.Is(err, errStaticTier) || err.Error() != "demo 1.0.0-katl.1 failed the static tier on KatlOS 2026.11.9 standard" {
		t.Fatalf("test = %v", err)
	}
	const wantText = `tested demo 1.0.0-katl.1
  target        KatlOS 2026.11.9 standard x86_64
  static        failed
    requirement abi equals "katl-extension-1" is unsatisfied (target advertises []). Select a bundle supported by this release or use a target that advertises the required ABI
    requirement path-class provided "core" is unsatisfied (target advertises []). Use a target that provides this path class or rebuild without the content that needs it
    requirement path-class provided "systemd.units" is unsatisfied (target advertises []). Use a target that provides this path class or rebuild without the content that needs it
  guest         not run; no guest runner
`
	if text != wantText {
		t.Errorf("text report =\n%s\nwant\n%s", text, wantText)
	}

	output, err := testExtension(t, image, "1.0.0", "--output", "json")
	if !errors.Is(err, errStaticTier) {
		t.Fatalf("test = %v", err)
	}
	const wantJSON = `{
  "name": "demo",
  "tag": "1.0.0-katl.1",
  "target": {
    "version": "2026.11.9",
    "flavour": "standard",
    "architecture": "x86_64"
  },
  "tiers": [
    {
      "name": "static",
      "result": "failed",
      "errors": [
        "requirement abi equals \"katl-extension-1\" is unsatisfied (target advertises []). Select a bundle supported by this release or use a target that advertises the required ABI",
        "requirement path-class provided \"core\" is unsatisfied (target advertises []). Use a target that provides this path class or rebuild without the content that needs it",
        "requirement path-class provided \"systemd.units\" is unsatisfied (target advertises []). Use a target that provides this path class or rebuild without the content that needs it"
      ]
    },
    {
      "name": "guest",
      "result": "not run"
    }
  ]
}
`
	if output != wantJSON {
		t.Errorf("JSON report =\n%s\nwant\n%s", output, wantJSON)
	}

	// The image's own policy decides which ids are reserved.
	reserved := `"demo" is a reserved integration name`
	if got := staticErrors(t, image); strings.Contains(got, reserved) {
		t.Errorf("errors for a target that does not reserve demo:\n%s", got)
	}
	reserving := targetImage(t, func(f *target) {
		f.facts.Policy.ReservedExtensionIDs = append(f.facts.Policy.ReservedExtensionIDs, "demo")
	})
	if got := staticErrors(t, reserving); !strings.Contains(got, reserved) {
		t.Errorf("errors for a target that reserves demo lack %q:\n%s", reserved, got)
	}
}

// exportLayout writes a bundle that `build` cannot produce to the layout `test`
// reads for demo 1.0.0.
func exportLayout(t *testing.T, requires []extensionfacts.Requirement, payloads ...systemextensionbundle.Input) {
	t.Helper()
	layout := demoLayout(t)
	// A layout is read only with an SBOM attached, whose contents no check reads.
	attachSBOM(t, layout, exportBundle(t, layout, requires, payloads...), "{}")
}

// demoLayout is the layout `test` reads for demo 1.0.0.
func demoLayout(t *testing.T) string {
	t.Helper()
	_, entry, err := extensionbuild.ReadEntry(filepath.Join("extensions", "demo"), "")
	if err != nil {
		t.Fatal(err)
	}
	return extensionbuild.LayoutDirectory(buildDirectory, "demo", entry)
}

// exportBundle writes a demo bundle to layout and returns its manifest digest.
func exportBundle(t *testing.T, layout string, requires []extensionfacts.Requirement, payloads ...systemextensionbundle.Input) string {
	t.Helper()
	packed, _, err := systemextensionbundle.Export(t.Context(), layout, systemextensionbundle.BuildRequest{
		Name: "demo", ArtifactVersion: "1.0.0", PayloadVersion: "1.0.0", Architecture: "x86_64",
		SupportedRuntimeInterfaces: []string{"katl-runtime-1"}, CreatedAt: time.Unix(0, 0),
		Requires: requires, Payloads: payloads,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return packed.ManifestDigest
}

// attachSBOM attaches document to the bundle subject as its SBOM.
func attachSBOM(t *testing.T, layout, subject, document string) {
	t.Helper()
	sbom := payloadbundle.DescribeBytes([]byte(document), "sbom", extensionbuild.SBOMMediaType, "demo.spdx.json")
	if _, err := payloadbundle.ExportReferrer(t.Context(), layout, subject, extensionbuild.SBOMMediaType, sbom, time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
}

// unlist removes the manifest named digest from the layout's index.
func unlist(t *testing.T, layout, digest string) {
	t.Helper()
	file := filepath.Join(layout, "index.json")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var index ocispec.Index
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	listed := len(index.Manifests)
	index.Manifests = slices.DeleteFunc(index.Manifests, func(d ocispec.Descriptor) bool { return d.Digest.String() == digest })
	if len(index.Manifests) != listed-1 {
		t.Fatalf("index does not list %s once", digest)
	}
	if data, err = json.Marshal(index); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A layout without exactly one SBOM of its own bundle is not checked, whatever
// the target.
func TestCheckRefusesLayoutWithoutItsSBOM(t *testing.T) {
	for _, test := range []struct {
		name string
		// write fills layout and returns what the refusal says.
		write func(t *testing.T, layout string) string
	}{
		{"no SBOM", func(t *testing.T, layout string) string {
			exportBundle(t, layout, nil, sysextInput(t, []byte("sysext")))
			return "must hold one bundle and one SBOM, and holds 1 and 0"
		}},
		{"two SBOMs", func(t *testing.T, layout string) string {
			bundle := exportBundle(t, layout, nil, sysextInput(t, []byte("sysext")))
			attachSBOM(t, layout, bundle, `{}`)
			attachSBOM(t, layout, bundle, `{"spdxVersion":"SPDX-2.3"}`)
			return "must hold one bundle and one SBOM, and holds 1 and 2"
		}},
		{"SBOM of another bundle", func(t *testing.T, layout string) string {
			other := exportBundle(t, layout, nil, sysextInput(t, []byte("other sysext")))
			attachSBOM(t, layout, other, `{}`)
			bundle := exportBundle(t, layout, nil, sysextInput(t, []byte("sysext")))
			unlist(t, layout, other)
			return "does not name the bundle " + bundle + " as its subject"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if output, err := runCommand(t, "new", "demo"); err != nil {
				t.Fatalf("new = %q, %v", output, err)
			}
			want := test.write(t, demoLayout(t))

			output, err := testExtension(t, "no-image")
			if err == nil || errors.Is(err, errStaticTier) || output != "" ||
				!strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "run katlctl system-extension build demo again") {
				t.Errorf("test = %q, %v; want no report, %q and the command to rebuild", output, err, want)
			}
		})
	}
}

func sysextInput(t *testing.T, data []byte) systemextensionbundle.Input {
	t.Helper()
	file := filepath.Join(t.TempDir(), "demo.raw")
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return systemextensionbundle.Input{Path: file, Role: systemextensionbundle.SysextRole, MediaType: systemextensionbundle.SysextMediaType, FileName: "demo.raw"}
}

// extensionImage builds an EROFS extension image that holds files.
func extensionImage(t *testing.T, files map[string]string) []byte {
	t.Helper()
	directories := make(map[string]bool)
	for name := range files {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			directories[parent] = true
		}
	}
	var entries bytes.Buffer
	writer := tar.NewWriter(&entries)
	for _, name := range slices.Sorted(maps.Keys(directories)) {
		if err := writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(files[name]))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, files[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(t.TempDir(), "extension.raw")
	if err := extensionimage.MakeImage(t.Context(), workstationtest.Tool(t, "mkfs.erofs"), image, &entries); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(image)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Inspection reads containerd handler tables as the target's containerd does, so
// the same bundle gets different answers from targets that differ only in the
// plugin that holds those tables.
func TestCheckInspectsAgainstTargetInterfaces(t *testing.T) {
	t.Chdir(t.TempDir())
	if output, err := runCommand(t, "new", "demo"); err != nil {
		t.Fatalf("new = %q, %v", output, err)
	}
	release := "ID=katlos\nARCHITECTURE=x86-64\nKATL_EXTENSION_ABI=katl-extension-1\n"
	sysext := sysextInput(t, extensionImage(t, map[string]string{
		"usr/lib/extension-release.d/extension-release.demo": release + "SYSEXT_LEVEL=katl-runtime-1\nSYSEXT_SCOPE=system\n",
	}))
	confextData := extensionImage(t, map[string]string{
		"etc/extension-release.d/extension-release.demo-conf": release + "CONFEXT_LEVEL=1\nCONFEXT_SCOPE=system\n",
		"etc/containerd/conf.d/50-demo.toml":                  "version=3\n[plugins.'" + criPlugin + "'.containerd.runtimes.runsc]\nruntime_type='io.containerd.runsc.v1'\n",
	})
	confextFile := filepath.Join(t.TempDir(), "demo-conf.raw")
	if err := os.WriteFile(confextFile, confextData, 0o644); err != nil {
		t.Fatal(err)
	}
	exportLayout(t, []extensionfacts.Requirement{{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"katl-extension-1"`)}}, sysext,
		systemextensionbundle.Input{Path: confextFile, Role: systemextensionbundle.ConfextRole, MediaType: systemextensionbundle.ConfextMediaType, FileName: "demo-conf.raw"})

	const unread = "Declare only runtime handler tables the target's containerd reads"
	if got := staticErrors(t, targetImage(t, nil)); strings.Contains(got, unread) {
		t.Errorf("errors for a target that reads the handler table:\n%s", got)
	}
	other := targetImage(t, func(f *target) { f.facts.Interfaces.ContainerdRuntimePlugin = legacyPlugin })
	if got := staticErrors(t, other); !strings.Contains(got, unread) {
		t.Errorf("errors for a target that reads another plugin lack %q:\n%s", unread, got)
	}
}

// A bundle that inspection refuses outright declares no requirement to
// evaluate, and must not pass for that reason.
func TestCheckFailsUninspectableBundle(t *testing.T) {
	t.Chdir(t.TempDir())
	if output, err := runCommand(t, "new", "demo"); err != nil {
		t.Fatalf("new = %q, %v", output, err)
	}
	exportLayout(t, nil, sysextInput(t, []byte("sysext")))

	if got := staticErrors(t, targetImage(t, nil)); got != "image inspection requires a katl.system-extension.v3 bundle" {
		t.Errorf("errors = %q", got)
	}
	other := targetImage(t, func(f *target) { f.index.Architecture, f.facts.Architecture = "aarch64", "aarch64" })
	if got := staticErrors(t, other); !strings.Contains(got, `architecture "x86_64" is incompatible with runtime architecture "aarch64"`) {
		t.Errorf("errors for another architecture = %q", got)
	}
}

// A check that cannot run says why and reports no result.
func TestCheckCannotRun(t *testing.T) {
	t.Chdir(t.TempDir())
	if output, err := runCommand(t, "new", "demo"); err != nil {
		t.Fatalf("new = %q, %v", output, err)
	}
	image := targetImage(t, nil)
	refused := func(t *testing.T, image string, want string, args ...string) {
		t.Helper()
		output, err := testExtension(t, image, args...)
		if err == nil || errors.Is(err, errStaticTier) || !strings.Contains(err.Error(), want) || output != "" {
			t.Errorf("test %v = %q, %v; want no report and %q", args, output, err, want)
		}
	}

	refused(t, image, "no built layout for demo 1.0.0-katl.1; run katlctl system-extension build demo first")
	refused(t, image, "no built layout for demo 1.0.0-katl.1; run katlctl system-extension build demo 1.0.0 first", "1.0.0")
	refused(t, image, `has no version "2.0.0"`, "2.0.0")

	exportLayout(t, nil, sysextInput(t, bytes.Repeat([]byte("sysext"), 4096)))
	refused(t, targetImage(t, func(f *target) { f.facts = nil }),
		"the KatlOS image at --target carries no target facts. Use a KatlOS image from a newer release")
	const useTargetRelease = "Use the katlctl and extension SDK of that image's KatlOS release"
	newer := targetImage(t, func(f *target) { f.facts.SchemaVersion = 3 })
	refused(t, newer, "schema version 3 is newer than this program")
	refused(t, newer, useTargetRelease)
	// Malformed facts do not call for another release's tools.
	malformed := targetImage(t, func(f *target) { f.facts.SchemaVersion = 0 })
	if _, err := testExtension(t, malformed); err == nil || strings.Contains(err.Error(), useTargetRelease) {
		t.Errorf("test against malformed facts = %v", err)
	}
	notImage := filepath.Join(t.TempDir(), "image")
	if err := os.WriteFile(notImage, []byte("not an image"), 0o644); err != nil {
		t.Fatal(err)
	}
	refused(t, notImage, "read the KatlOS image at --target: ")

	// A blob that no longer matches its digest is never checked.
	blobs, err := filepath.Glob(filepath.Join(buildDirectory, "extensions", "demo", "1.0.0-katl.1", "blobs", "sha256", "*"))
	if err != nil {
		t.Fatal(err)
	}
	var payload string
	var size int64
	for _, blob := range blobs {
		info, err := os.Stat(blob)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > size {
			payload, size = blob, info.Size()
		}
	}
	if err := os.Chmod(payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(payload, bytes.Repeat([]byte("SYSEXT"), 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	refused(t, image, "read the built layout for demo 1.0.0-katl.1: ")
}
