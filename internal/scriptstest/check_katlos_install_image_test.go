package scriptstest

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCheckKatlOSInstallImageKernelCommandLine(t *testing.T) {
	t.Parallel()
	type testCase struct {
		name    string
		command []string
		wantErr bool
	}
	required := []string{
		"rootfstype=squashfs",
		"ro",
		"console=ttyS0,115200n8",
		"console=tty3",
		"systemd.getty_auto=no",
	}
	cases := []testCase{
		{
			name: "required semantics in any order with additions",
			command: []string{
				"console=tty3",
				"quiet",
				"ro",
				"console=ttyS0,115200n8",
				"systemd.getty_auto=no",
				"rootfstype=squashfs",
			},
		},
	}
	for _, missing := range required {
		cases = append(cases, testCase{
			name:    "missing " + missing,
			command: slices.DeleteFunc(slices.Clone(required), func(arg string) bool { return arg == missing }),
			wantErr: true,
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			artifact, fakeBin, squashfsRoot := writeKatlOSImageCheckFixture(t, tc.command)
			cmd := exec.Command(filepath.Join(repoRoot(t), "scripts", "check-katlos-install-image"), artifact)
			cmd.Dir = repoRoot(t)
			cmd.Env = append(
				os.Environ(),
				"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"KATL_FAKE_SQUASHFS_ROOT="+squashfsRoot,
			)
			output, err := cmd.CombinedOutput()
			if tc.wantErr {
				if err == nil || !strings.Contains(string(output), "runtime UKI component metadata is incomplete") {
					t.Fatalf("check-katlos-install-image error = %v, output = %q", err, output)
				}
				return
			}
			if err != nil {
				t.Fatalf("check-katlos-install-image failed: %v\n%s", err, output)
			}
		})
	}
}

func writeKatlOSImageCheckFixture(t *testing.T, commandLine []string) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	artifact := writeArtifact(t, dir, "katlos-install.squashfs", "katlos image")
	writeChecksum(t, artifact)
	runtimeIdentity := fileSHA256(t, writeArtifact(t, dir, "runtime-fixture", "runtime root"))
	release := map[string]any{"target": map[string]any{
		"version": "0.1.0", "architecture": "x86_64", "flavour": "standard", "runtimeInterface": "katl-runtime-1",
		"kernel": map[string]string{"release": "6.12.0", "runtimeSHA256": runtimeIdentity},
	}}
	writeJSONFile(t, artifact+".json", map[string]any{
		"apiVersion":        "katl.dev/v1alpha1",
		"kind":              "KatlOSImageArtifact",
		"imageRole":         "install",
		"format":            "squashfs",
		"path":              filepath.Base(artifact),
		"checksumPath":      filepath.Base(artifact) + ".sha256",
		"sizeBytes":         int64(len("katlos image")),
		"sha256":            fileSHA256(t, artifact),
		"embeddedIndexPath": "katlos/image.json",
		"extensionRelease":  release,
		"version":           "0.1.0",
		"architecture":      "x86_64",
		"runtimeInterface":  "katl-runtime-1",
		"buildID":           "fixture",
		"createdAt":         "2026-06-06T00:00:00Z",
	})

	squashfsRoot := filepath.Join(dir, "squashfs")
	for _, path := range []string{
		"katlos",
		"components/runtime",
		"components/boot",
		"components/sysext",
		"components/metadata",
	} {
		if err := os.MkdirAll(filepath.Join(squashfsRoot, path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s) error = %v", path, err)
		}
	}
	runtimeRoot := writeArtifact(t, filepath.Join(squashfsRoot, "components", "runtime"), "root.squashfs", "runtime root")
	runtimeUKI := writeArtifact(t, filepath.Join(squashfsRoot, "components", "boot"), "katl.efi", "runtime uki")
	endpointAdvertiser := writeArtifact(t, filepath.Join(squashfsRoot, "components", "sysext"), "endpoint-advertiser.raw", "endpoint advertiser")
	facts := map[string]any{
		"schemaVersion": 1,
		"architecture":  "x86_64",
		"kernel":        map[string]string{"release": "6.12.0", "flavour": "standard"},
	}
	writeJSONFile(t, filepath.Join(squashfsRoot, "packed-runtime-facts.json"), facts)
	writeJSONFile(t, filepath.Join(squashfsRoot, "components", "metadata", "runtime-root.json"), map[string]any{
		"kind": "runtime-root", "sha256": runtimeIdentity, "targetFacts": facts,
	})
	writeJSONFile(t, filepath.Join(squashfsRoot, "components", "metadata", "runtime-uki.json"), map[string]any{"kind": "runtime-uki"})
	writeJSONFile(t, filepath.Join(squashfsRoot, "components", "metadata", "endpoint-advertiser.json"), map[string]any{"kind": "sysext"})
	writeArtifact(t, filepath.Join(squashfsRoot, "components", "metadata"), "runtime-root.sha256", fileSHA256(t, runtimeRoot)+"  ../runtime/root.squashfs")
	writeArtifact(t, filepath.Join(squashfsRoot, "components", "metadata"), "runtime-uki.sha256", fileSHA256(t, runtimeUKI)+"  ../boot/katl.efi")
	writeJSONFile(t, filepath.Join(squashfsRoot, "katlos", "image.json"), map[string]any{
		"apiVersion":       "katl.dev/v1alpha1",
		"kind":             "KatlOSImage",
		"imageRole":        "install",
		"format":           "squashfs",
		"runtimeInterface": "katl-runtime-1",
		"components": []map[string]any{
			{
				"role":      "runtime-root",
				"path":      "components/runtime/root.squashfs",
				"sizeBytes": int64(len("runtime root")),
				"sha256":    fileSHA256(t, runtimeRoot),
				"compatibility": map[string]any{
					"runtimeInterface": "katl-runtime-1",
				},
				"installTarget": map[string]any{
					"kind":       "root-slot",
					"filesystem": "squashfs",
				},
			},
			{
				"role":      "runtime-uki",
				"path":      "components/boot/katl.efi",
				"sizeBytes": int64(len("runtime uki")),
				"sha256":    fileSHA256(t, runtimeUKI),
				"compatibility": map[string]any{
					"runtimeInterface":  "katl-runtime-1",
					"kernelCommandLine": commandLine,
				},
				"installTarget": map[string]any{
					"kind": "esp-or-xbootldr",
				},
			},
			{
				"role":      "endpoint-advertiser-sysext",
				"path":      "components/sysext/endpoint-advertiser.raw",
				"sizeBytes": int64(len("endpoint advertiser")),
				"sha256":    fileSHA256(t, endpointAdvertiser),
				"compatibility": map[string]any{
					"runtimeInterface": "katl-runtime-1",
				},
				"installTarget": map[string]any{
					"kind": "generation-sysext",
					"name": "endpoint-advertiser",
				},
			},
		},
	})
	writeJSONFile(t, filepath.Join(squashfsRoot, "katlos", "extension-release.json"), release)

	fakeBin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", fakeBin, err)
	}
	writeFakeExecutable(t, fakeBin, "unsquashfs", `
if [[ "$1" != "-cat" ]]; then
  printf 'unexpected unsquashfs arguments: %s\n' "$*" >&2
  exit 2
fi
if [[ "$2" == */runtime-root && "$3" == usr/lib/katl/target-facts.json ]]; then
  exec cat "$KATL_FAKE_SQUASHFS_ROOT/packed-runtime-facts.json"
fi
command cat "$KATL_FAKE_SQUASHFS_ROOT/$3"
`)
	return artifact, fakeBin, squashfsRoot
}
