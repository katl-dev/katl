package scriptstest

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestReleaseBundleHandoff(t *testing.T) {
	t.Parallel()
	workstationtest.Tool(t, "jq")
	workstationtest.Tool(t, "unzip")

	const shared = "katlctl-2026.7.0-rc.0-linux-amd64"
	var artifacts []fakeArtifact
	for i, flavour := range []string{"standard", "lts"} {
		dir, _ := releaseCombineFixture(t, flavour, shared, "")
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		files := make(map[string]string)
		for _, entry := range entries {
			files[entry.Name()] = string(mustReadFile(t, filepath.Join(dir, entry.Name())))
		}
		// The byte path derives its checksums from the archive contents.
		delete(files, "SHA256SUMS")
		artifacts = append(artifacts, fakeArtifact{ID: 10 + i, Name: "katl-assembled-" + flavour + "-" + calledCommit, Files: files})
	}
	world := newDownloadWorld(t, 42, artifacts...)
	writeArtifact(t, world.dir, "plan", "stalled-partial\nok\nok\n")

	release, _ := readWorkflow(t, "release-artifacts.yml")
	var steps []workflowStep
	for _, step := range release.Jobs["bundle"].Steps {
		if step.Uses == "./.github/actions/combine-flavours" {
			steps = readActionSteps(t, step.Uses)
			break
		}
	}
	if len(steps) == 0 {
		t.Fatal("release bundle does not call the combine action")
	}
	root := repoRoot(t)
	for _, step := range steps {
		script := strings.NewReplacer(
			".github/scripts/hosted-download", filepath.Join(root, ".github", "scripts", "hosted-download"),
			"scripts/katl-release-artifacts", filepath.Join(root, "scripts", "katl-release-artifacts"),
		).Replace(step.Run)
		pattern := strings.ReplaceAll(step.Env["FLAVOURS"], "${{ github.sha }}", calledCommit)
		if out, err := runStepIn(world, script, "GITHUB_SHA="+calledCommit, "FLAVOURS="+pattern); err != nil {
			t.Fatalf("%s: %v\n%s", step.Name, err, out)
		}
	}
	if got := world.fetches(t); got != 3 {
		t.Errorf("fetched %d archives, want two artifacts and one retry", got)
	}
	world.delivered(t, "dist", map[string]string{
		shared:                   "shared katlctl",
		"katl-installer.efi":     "standard installer",
		"katl-installer-lts.efi": "lts installer",
	})
}

func TestReleaseCombine(t *testing.T) {
	t.Parallel()
	const shared = "katlctl-2026.7.0-rc.0-linux-amd64"
	const ltsInventory = "katl-runtime-lts.extensions.json"
	const facts = "katlos-target-facts-2026.7.0-rc.0.json"
	for _, tc := range []struct {
		name      string
		modes     []string
		wantError string
		change    string
	}{
		{name: "matching flavours", modes: []string{"combine", "combine-metadata"}},
		{name: "different shared file", modes: []string{"combine", "combine-metadata"}, wantError: shared, change: "shared"},
		{name: "different bytes with matching manifests", modes: []string{"combine"}, wantError: shared, change: "bytes"},
		{name: "different release versions", modes: []string{"combine-metadata"}, wantError: "release version", change: "version"},
		{name: "missing target facts", modes: []string{"combine", "combine-metadata"}, wantError: "is missing from flavour lts", change: "facts"},
		{name: "missing inventory", modes: []string{"combine-metadata"}, wantError: ltsInventory, change: "inventory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			standard, standardMetadata := releaseCombineFixture(t, "standard", shared, "")
			lts, ltsMetadata := releaseCombineFixture(t, "lts", shared, tc.change)
			inputs := map[string][2]string{
				"combine":          {standard, lts},
				"combine-metadata": {standardMetadata, ltsMetadata},
			}

			outputs := t.TempDir()
			for _, mode := range tc.modes {
				t.Run(mode, func(t *testing.T) {
					input := inputs[mode]
					command := exec.Command(filepath.Join(repoRoot(t), "scripts", "katl-release-artifacts"),
						mode, filepath.Join(outputs, mode), "standard="+input[0], "lts="+input[1])
					result, err := command.CombinedOutput()
					if tc.wantError != "" {
						if err == nil || !strings.Contains(string(result), tc.wantError) {
							t.Fatalf("error = %v, output = %q, want failure naming %q", err, result, tc.wantError)
						}
						return
					}
					if err != nil {
						t.Fatalf("%s failed: %v\n%s", mode, err, result)
					}
				})
			}
			if tc.wantError != "" || t.Failed() {
				return
			}

			full, metadata := filepath.Join(outputs, "combine"), filepath.Join(outputs, "combine-metadata")
			cli, err := os.Stat(filepath.Join(full, shared))
			if err != nil {
				t.Fatal(err)
			}
			if cli.Mode()&0o100 == 0 {
				t.Errorf("published katlctl is not executable: %s", cli.Mode())
			}

			notes := string(mustReadFile(t, filepath.Join(full, "RELEASE_NOTES.md")))
			for _, want := range []string{
				"## Changes\nstandard changes\n", "| Package | Standard | LTS |",
				"| Kernel | `6.19.1-1.fc44.x86_64` | `6.18.1-1.fc44.x86_64` |",
				"| systemd | `259.9-1.fc44.x86_64` |", "| drbd9 | `9.3.4` |",
			} {
				if !strings.Contains(notes, want) {
					t.Errorf("release notes missing %q:\n%s", want, notes)
				}
			}
			if strings.Contains(notes, "lts changes") || strings.Contains(notes, "single-flavour packages") {
				t.Errorf("release notes retain a superseded section:\n%s", notes)
			}
			if got := string(mustReadFile(t, filepath.Join(metadata, "RELEASE_NOTES.md"))); got != notes {
				t.Errorf("metadata release notes differ from full release notes:\n%s", got)
			}

			// Check the full output against independently hashed publication bytes and
			// require the complete published file set in both manifests.
			check := exec.Command("sha256sum", "--check", "--strict", "SHA256SUMS")
			check.Dir = full
			if out, err := check.CombinedOutput(); err != nil {
				t.Fatalf("verify full publication checksums: %v\n%s", err, out)
			}
			checksums := string(mustReadFile(t, filepath.Join(full, "SHA256SUMS")))
			var names []string
			for line := range strings.Lines(checksums) {
				_, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "  ")
				names = append(names, name)
			}
			wantNames := []string{
				"RELEASE_NOTES.md", "katl-installer-lts.efi", "katl-installer-lts.packages.tsv",
				"katl-installer.efi", "katl-installer.packages.tsv", ltsInventory,
				"katl-runtime-lts.packages.tsv", "katl-runtime.extensions.json",
				"katl-runtime.packages.tsv", facts, shared,
			}
			slices.Sort(names)
			slices.Sort(wantNames)
			if !slices.Equal(names, wantNames) {
				t.Errorf("published checksums cover %v, want %v", names, wantNames)
			}
			for _, dir := range []string{full, metadata} {
				document, err := katlosimage.DecodeReleaseTargetFacts(mustReadFile(t, filepath.Join(dir, facts)), "2026.7.0-rc.0")
				if err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"standard", "lts"} {
					if got, want := document.Flavours[name].Facts.Kernel, releaseTargetFacts(name).Facts.Kernel; got.Release != want.Release || got.Flavour != want.Flavour {
						t.Errorf("%s target facts kernel = %+v, want %+v", name, got, want)
					}
				}
			}
			// The joined bundle must pass the release's comparison with the
			// bytes each flavour qualified.
			equivalent := exec.Command(filepath.Join(repoRoot(t), "scripts", "katl-release"), "equivalent", full,
				"standard="+filepath.Join(standard, "SHA256SUMS"), "lts="+filepath.Join(lts, "SHA256SUMS"))
			if out, err := equivalent.CombinedOutput(); err != nil {
				t.Errorf("equivalent: %v\n%s", err, out)
			}
			if got := string(mustReadFile(t, filepath.Join(metadata, "SHA256SUMS"))); got != checksums {
				t.Errorf("metadata checksums differ from full publication checksums:\n%s", got)
			}
		})
	}
}

func releaseCombineFixture(t *testing.T, flavour, shared, change string) (full, metadata string) {
	t.Helper()
	full, metadata = t.TempDir(), t.TempDir()
	packages := "kernel-core\t0:6.19.1-1.fc44.x86_64\n"
	suffix := ""
	if flavour == "lts" {
		packages = "kernel-longterm-core\t0:6.18.1-1.fc44.x86_64\n"
		suffix = "-lts"
	}
	const runtimePackages = "systemd\t0:259.9-1.fc44.x86_64\ncontainerd\t0:2.2.0-1.fc44.x86_64\ncrun\t0:1.26-1.fc44.x86_64\n"

	inventoryDir := t.TempDir()
	writeReleaseExtensionInventory(t, inventoryDir, flavour)
	inventory := string(mustReadFile(t, filepath.Join(inventoryDir, "katl-runtime.extensions.json")))
	if change == "version" {
		inventory = strings.Replace(inventory, `"version":"2026.7.0-rc.0"`, `"version":"2026.7.0-rc.1"`, 1)
	}
	inventoryName := "katl-runtime" + suffix + ".extensions.json"
	smallFiles := map[string]string{
		inventoryName: inventory,
		"katl-installer" + suffix + ".packages.tsv": packages,
		"katl-runtime" + suffix + ".packages.tsv":   packages + runtimePackages,
		"RELEASE_NOTES.md":                          "## Changes\n" + flavour + " changes\n\n## Packages\n\nsingle-flavour packages\n\n## Verify\n",
	}
	if change != "facts" {
		facts, err := katlosimage.NewReleaseTargetFacts("2026.7.0-rc.0", map[string]katlosimage.RuntimeTargetFacts{flavour: releaseTargetFacts(flavour)})
		if err != nil {
			t.Fatal(err)
		}
		document, err := facts.Encode()
		if err != nil {
			t.Fatal(err)
		}
		smallFiles["katlos-target-facts-2026.7.0-rc.0.json"] = string(document)
	}
	write := func(dir, name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	payload := "shared katlctl"
	if change == "shared" {
		payload = "different katlctl"
	}
	installer := "katl-installer" + suffix + ".efi"
	write(full, shared, payload)
	if err := os.Chmod(filepath.Join(full, shared), 0o755); err != nil {
		t.Fatal(err)
	}
	write(full, installer, flavour+" installer")
	names := []string{shared, installer}
	for name, data := range smallFiles {
		write(full, name, data)
		if change != "inventory" || name != inventoryName {
			write(metadata, name, data)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	sum := exec.Command("sha256sum", names...)
	sum.Dir = full
	checksums, err := sum.Output()
	if err != nil {
		t.Fatalf("checksum fixture: %v", err)
	}
	for _, dir := range []string{full, metadata} {
		write(dir, "SHA256SUMS", string(checksums))
	}
	if change == "bytes" {
		write(full, shared, "modified after hashing")
	}
	return full, metadata
}
