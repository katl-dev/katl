package scriptstest

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/gittest"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/targetfacts"
)

const releaseImageRuntime = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// writeReleaseRuntime makes the KatlOS images in dir name one runtime, and
// writes that runtime's metadata with its target facts.
func writeReleaseRuntime(t *testing.T, dir, kernelFlavour string) {
	t.Helper()
	facts := releaseTargetFacts(kernelFlavour)
	for _, role := range []string{"install", "upgrade"} {
		name := "katlos-" + role + "-2026.7.0-rc.0-x86_64.squashfs"
		image := mustReadFile(t, filepath.Join(dir, name))
		writeJSONFile(t, filepath.Join(dir, name+".json"), katlosimage.ArtifactMetadata{
			ExtensionRelease: &extensionrelease.Manifest{
				Target: extensionrelease.Target{
					Version: "2026.7.0-rc.0", Architecture: "x86_64", Flavour: kernelFlavour, RuntimeInterface: "katl-runtime-1",
					Kernel: kernelmodule.Target{Release: facts.Facts.Kernel.Release, RuntimeSHA256: releaseImageRuntime},
				},
				Extensions: map[string]string{},
			},
			Flavour: kernelFlavour, APIVersion: katlosimage.APIVersion, Kind: katlosimage.ArtifactMetadataKind,
			ImageRole: role, Format: katlosimage.FormatSquashFS, Version: "2026.7.0-rc.0", BuildID: "test",
			Architecture: "x86_64", RuntimeInterface: "katl-runtime-1", Path: name, SizeBytes: int64(len(image)),
			SHA256: fmt.Sprintf("%x", sha256.Sum256(image)), ChecksumPath: name + ".sha256",
			EmbeddedIndexPath: "katlos/image.json", CreatedAt: "2026-07-01T00:00:00Z",
		})
	}
	writeJSONFile(t, filepath.Join(dir, "katl-runtime-root.squashfs.json"), map[string]any{
		"sha256": facts.RuntimeSHA256, "targetFacts": facts.Facts,
	})
}

func releaseTargetFacts(kernelFlavour string) katlosimage.RuntimeTargetFacts {
	release := "6.19.1-1.fc44.x86_64"
	if kernelFlavour == "lts" {
		release = "6.18.1-1.fc44.x86_64"
	}
	return katlosimage.RuntimeTargetFacts{
		RuntimeSHA256: releaseImageRuntime,
		Facts: targetfacts.Facts{
			SchemaVersion: 2, Architecture: "x86_64",
			Kernel: targetfacts.Kernel{Release: release, Flavour: kernelFlavour},
		},
	}
}

// requirePublishedTargetFacts checks a release's facts asset the way a reader
// of the release does: against the published metadata of the flavour's images.
func requirePublishedTargetFacts(t *testing.T, dir string, flavours ...string) {
	t.Helper()
	const version = "2026.7.0-rc.0"
	document, err := katlosimage.DecodeReleaseTargetFacts(mustReadFile(t, filepath.Join(dir, "katlos-target-facts-"+version+".json")), version)
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(document.Flavours)); !slices.Equal(got, flavours) {
		t.Fatalf("target facts flavours = %v, want %v", got, flavours)
	}
	for _, name := range flavours {
		var compact bytes.Buffer
		data, err := json.Marshal(releaseTargetFacts(name).Facts)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Compact(&compact, data); err != nil {
			t.Fatal(err)
		}
		if got, want := document.Flavours[name].FactsDigest, fmt.Sprintf("sha256:%x", sha256.Sum256(compact.Bytes())); got != want {
			t.Fatalf("%s facts digest = %s, want %s", name, got, want)
		}
		prefix := "katlos-"
		if name == "lts" {
			prefix += "lts-"
		}
		for _, role := range []string{"install", "upgrade"} {
			metadata, err := katlosimage.ReadArtifactMetadata(filepath.Join(dir, prefix+role+"-"+version+"-x86_64.squashfs.json"), role)
			if err != nil {
				t.Fatal(err)
			}
			if err := metadata.ValidateTargetFacts(document.Flavours[name].RuntimeTargetFacts); err != nil {
				t.Fatalf("%s %s: %v", name, role, err)
			}
		}
	}
}

func TestKatlReleaseArtifactStageRejectsForeignTargetFacts(t *testing.T) {
	t.Parallel()
	const other = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	replace := func(t *testing.T, path, old, value string) {
		t.Helper()
		data := strings.Replace(string(mustReadFile(t, path)), old, value, 1)
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, file, old, new, want string
	}{
		{"facts of another image", "katl-runtime-root.squashfs.json", releaseImageRuntime, other, "does not match the image"},
		{"upgrade image of another runtime", "katlos-upgrade-2026.7.0-rc.0-x86_64.squashfs.json", releaseImageRuntime, other, "does not match the image"},
		{"facts of another kernel", "katl-runtime-root.squashfs.json", "6.19.1", "6.19.2", "kernel release does not match"},
		{"runtime without facts", "katl-runtime-root.squashfs.json", `"targetFacts"`, `"unmeasured"`, "no target facts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			buildDir := t.TempDir()
			writeStageInputs(t, buildDir)
			replace(t, filepath.Join(buildDir, tc.file), tc.old, tc.new)

			history := stageHistory(t)
			cmd := exec.Command(filepath.Join(repoRoot(t), "scripts", "katl-release-artifacts"), "stage", "2026.7.0-rc.0", filepath.Join(t.TempDir(), "dist"))
			cmd.Dir = history
			cmd.Env = append(gittest.Env(environmentWithout("KATL_RELEASE_TARGET"), history), "KATL_MKOSI_BUILD_DIR="+buildDir, "KATL_ARCHITECTURE=x86_64")
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), tc.want) {
				t.Fatalf("stage = %v, output = %q, want failure naming %q", err, out, tc.want)
			}
		})
	}
}

// writeStageInputs writes a standard build directory that stage accepts and
// returns the names of its artifacts.
func writeStageInputs(t *testing.T, dir string) []string {
	t.Helper()
	names := writeRequiredReleaseArtifacts(t, dir)
	for _, name := range []string{"katl-installer.packages.tsv", "katl-runtime.packages.tsv"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("kernel-core\t0:6.19.1-1.fc44.x86_64\nsystemd\t0:259.9-1.fc44.x86_64\ncontainerd\t0:2.2.0-1.fc44.x86_64\ncrun\t0:1.26-1.fc44.x86_64\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeReleaseExtensionInventory(t, dir, "standard")
	writeReleaseRuntime(t, dir, "standard")
	if err := os.WriteFile(filepath.Join(dir, "katl-release-build-inputs.json"), []byte("{\"kind\":\"ResourceTestManifest\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return names
}
