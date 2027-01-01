package extensionbuild_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionbuild"
)

const fingerprintRecipe = `apiVersion: extensions.katl.dev/v1alpha1
kind: Extension
name: demo
abi: katl-extension-1
build:
  script: build.sh
  sources: [main]
versions:
  - version: "1.0.0"
    revision: 1
    sources:
      main:
        url: https://example.invalid/demo-${version}.tar.gz
        sha256: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
        license: MIT
`

// extensionDirectory is an extension with each kind of entry that a
// fingerprint tells apart.
func extensionDirectory(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	for _, err := range []error{
		os.WriteFile(filepath.Join(directory, extensionbuild.RecipeFile), []byte(fingerprintRecipe), 0o644),
		os.WriteFile(filepath.Join(directory, "build.sh"), []byte("make\n"), 0o644),
		os.MkdirAll(filepath.Join(directory, "rootfs", "usr", "bin"), 0o755),
		os.Symlink("../../opt/katl/demo/bin/demo", filepath.Join(directory, "rootfs", "usr", "bin", "demo")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return directory
}

func fingerprint(t *testing.T, directory string) string {
	t.Helper()
	recipe, entry, err := extensionbuild.ReadEntry(directory, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	got, err := extensionbuild.Fingerprint(directory, recipe, entry)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// Published tags are compared on v1 values, so an unchanged extension keeps the
// same one across releases of the builder.
func TestFingerprintV1IsStable(t *testing.T) {
	const want = "v1:sha256:9889a40486c98ed70d7811861a721161313b5c6ffa8329537c2765da8d43753b"
	got := fingerprint(t, extensionDirectory(t))
	if got != want {
		t.Errorf("Fingerprint = %s, want %s", got, want)
	}
}

func TestFingerprintCoversTheExtensionDirectory(t *testing.T) {
	base := fingerprint(t, extensionDirectory(t))
	replace := func(file, old, new string) func(string) error {
		return func(directory string) error {
			path := filepath.Join(directory, file)
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if !strings.Contains(string(data), old) {
				t.Fatalf("%s does not hold %q", file, old)
			}
			return os.WriteFile(path, []byte(strings.Replace(string(data), old, new, 1)), 0o644)
		}
	}

	for _, test := range []struct {
		name    string
		change  func(directory string) error
		changes bool
	}{
		{"a comment", replace(extensionbuild.RecipeFile, "versions:\n", "# supported lines\nversions:\n"), false},
		{"another entry", replace(extensionbuild.RecipeFile, "license: MIT\n", "license: MIT\n  - version: \"2.0.0\"\n    revision: 1\n    sources:\n      main: {url: \"https://example.invalid/2\", sha256: \"\"}\n"), false},
		{"the revision", replace(extensionbuild.RecipeFile, "revision: 1", "revision: 2"), true},
		{"a source URL", replace(extensionbuild.RecipeFile, "example.invalid", "mirror.invalid"), true},
		{"a license", replace(extensionbuild.RecipeFile, "license: MIT", "license: Apache-2.0"), true},
		{"the script", replace("build.sh", "make\n", "make -j4\n"), true},
		{"an executable bit", func(directory string) error {
			return os.Chmod(filepath.Join(directory, "build.sh"), 0o755)
		}, true},
		{"a link target", func(directory string) error {
			link := filepath.Join(directory, "rootfs", "usr", "bin", "demo")
			if err := os.Remove(link); err != nil {
				return err
			}
			return os.Symlink("../../opt/katl/demo/bin/other", link)
		}, true},
		{"a file outside rootfs", func(directory string) error {
			return os.WriteFile(filepath.Join(directory, "fix.patch"), []byte("patch\n"), 0o644)
		}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := extensionDirectory(t)
			if err := test.change(directory); err != nil {
				t.Fatal(err)
			}
			if got := fingerprint(t, directory); (got != base) != test.changes {
				t.Errorf("Fingerprint = %s, base %s; want a change: %v", got, base, test.changes)
			}
		})
	}
}

// Every accepted version gives a tag that the Renovate preset shipped to
// clusters can order.
func TestVersionGrammarMatchesTheRenovatePreset(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "renovate", "cluster.json"))
	if err != nil {
		t.Fatal(err)
	}
	var preset struct {
		CustomManagers []struct{ DepTypeTemplate, VersioningTemplate string }
	}
	if err := json.Unmarshal(data, &preset); err != nil {
		t.Fatal(err)
	}
	var versioning *regexp.Regexp
	for _, manager := range preset.CustomManagers {
		if manager.DepTypeTemplate == "katl-extension" {
			expression := strings.TrimPrefix(manager.VersioningTemplate, "regex:")
			versioning = regexp.MustCompile(strings.ReplaceAll(expression, "(?<", "(?P<"))
		}
	}
	if versioning == nil {
		t.Fatal("renovate/cluster.json has no katl-extension manager")
	}

	for version, accepted := range map[string]bool{
		"1":              true,
		"4.9":            true,
		"1.2.3":          true,
		"20261123.2":     true,
		"1.2.3-rc.1":     true,
		"1.2.3-beta-2":   true,
		"v1.2.3":         false,
		"1.2.3.4":        false,
		"1.2.":           false,
		"1.2.3-":         false,
		"1.2.3_1":        false,
		"1.2.3-katl.1":   false,
		"1.2.3-a-katl.b": false,
		"latest":         false,
	} {
		_, err := extensionbuild.ParseRecipe([]byte(strings.Replace(fingerprintRecipe, `"1.0.0"`, `"`+version+`"`, 1)))
		if (err == nil) != accepted {
			t.Errorf("version %q: %v, want accepted %v", version, err, accepted)
		}
		if err != nil {
			if !strings.Contains(err.Error(), "use up to three numeric parts and an optional prerelease") {
				t.Errorf("version %q: %v does not name the accepted form", version, err)
			}
			continue
		}
		entry := extensionbuild.Entry{Version: version, Revision: 7}
		match := versioning.FindStringSubmatch(entry.Tag())
		if match == nil || match[versioning.SubexpIndex("build")] != "7" {
			t.Errorf("tag %s is not ordered by the Renovate versioning: %q", entry.Tag(), match)
		}
	}
}
