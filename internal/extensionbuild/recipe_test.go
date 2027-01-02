package extensionbuild

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestNewWritesDefaultsThatParse(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "extensions", "demo")

	created, err := New(directory, "demo")
	if err != nil || len(created) != 3 {
		t.Fatalf("New = %v, %v; want the recipe, a unit and a command entry", created, err)
	}
	command, err := os.Readlink(filepath.Join(directory, RootfsDirectory, "usr", "bin", "demo"))
	if err != nil || command != "../../opt/katl/demo/bin/demo" {
		t.Errorf("command entry = %q, %v; want a relative link to the program under the prefix", command, err)
	}

	for file, golden := range map[string]string{
		RecipeFile: "new-recipe.golden",
		filepath.Join(RootfsDirectory, "usr", "lib", "systemd", "system", "demo.service"): "new-unit.golden",
	} {
		got, err := os.ReadFile(filepath.Join(directory, file))
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(filepath.Join("testdata", golden))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}

	// The scaffold is valid, and builds only after its author pins a source.
	recipe, err := ParseRecipe(mustRead(t, filepath.Join(directory, RecipeFile)))
	if err != nil {
		t.Fatal(err)
	}
	entry, err := recipe.Entry("")
	if err != nil {
		t.Fatal(err)
	}
	if err := entry.Pinned(); err == nil {
		t.Error("the scaffold's empty sha256 counts as pinned")
	}
}

func TestNewKeepsExistingExtension(t *testing.T) {
	directory := t.TempDir()
	recipe := filepath.Join(directory, RecipeFile)
	if err := os.WriteFile(recipe, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := New(directory, "demo"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("New over an existing recipe = %v, want a refusal", err)
	}
	if got := mustRead(t, recipe); string(got) != "mine\n" {
		t.Fatalf("recipe = %q, want it untouched", got)
	}
	if _, err := os.Stat(filepath.Join(directory, RootfsDirectory)); err == nil {
		t.Fatal("a refused New left a rootfs behind")
	}
}

func TestNewRejectsInvalidNames(t *testing.T) {
	for _, name := range []string{"Demo", "9demo", "katl-demo", "zzzz-demo", "demo-conf", "de_mo", ""} {
		if _, err := New(t.TempDir(), name); err == nil {
			t.Errorf("New accepted the name %q", name)
		}
	}
}

func TestParseRecipeRejects(t *testing.T) {
	valid := string(mustRead(t, filepath.Join("testdata", "new-recipe.golden")))
	for _, test := range []struct {
		name, recipe, want string
	}{
		{"unknown field", valid + "extra: 1\n", "field extra not found"},
		{"per-version file field", strings.Replace(valid, "    revision: 1\n", "    revision: 1\n    file: versions/1.0.0.yaml\n", 1), "field file not found"},
		{"wrong abi", strings.Replace(valid, "katl-extension-1", "katl-extension-2", 1), "abi must be"},
		{"no versions", strings.Split(valid, "versions:")[0], "at least one entry"},
		{"revision zero", strings.Replace(valid, "revision: 1", "revision: 0", 1), "revision must be at least 1"},
		{"version that is not a tag", strings.Replace(valid, `"1.0.0"`, `"1.0.0+build"`, 1), "is not accepted"},
		{"unknown substitution", strings.Replace(valid, "v${version}", "v${tag}", 1), "${tag} is not a substitution"},
		{"install from a missing source", strings.Replace(valid, "from: main", "from: other", 1), `no such source`},
		{"source over ftp", strings.Replace(valid, "https://github.com", "ftp://github.com", 1), "http or https"},
		{"two documents", valid + "---\n" + valid, "exactly one YAML document"},
		{"reserved name", strings.ReplaceAll(valid, "name: demo", "name: katl-demo"), "invalid extension id"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := ParseRecipe([]byte(test.recipe))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ParseRecipe = %v, want %q", err, test.want)
			}
		})
	}
}

// A source URL is published in the SBOM, so a part that can hold a secret is
// refused without being repeated in the error.
func TestParseRecipeRefusesSecretsInSourceURL(t *testing.T) {
	valid := string(mustRead(t, filepath.Join("testdata", "new-recipe.golden")))
	for _, test := range []struct{ url, want string }{
		{"https://hunter2@example.com/demo", "user name or password"},
		{"https://user:hunter2@example.com/demo", "user name or password"},
		{"https://example.com/demo?token=hunter2", "query string"},
		{"https://example.com/get?file=demo-${version}.tar.gz&sig=hunter2", "query string"},
		{"https://example.com/demo#hunter2", "fragment"},
		{"https://user:hunter2%zz@example.com/demo", "not a valid URL"},
	} {
		recipe := regexp.MustCompile(`url: .*`).ReplaceAllLiteralString(valid, `url: "`+test.url+`"`)
		_, err := ParseRecipe([]byte(recipe))
		if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("ParseRecipe with url %s = %v, want %q and no secret", test.url, err, test.want)
		}
	}
}

func TestParseRecipeRejectsRepeatedVersion(t *testing.T) {
	recipe := `apiVersion: extensions.katl.dev/v1alpha1
kind: Extension
name: demo
abi: katl-extension-1
versions:
  - version: "1.0.0"
    revision: 1
  - version: "1.0.0"
    revision: 2
`
	if _, err := ParseRecipe([]byte(recipe)); err == nil || !strings.Contains(err.Error(), `version "1.0.0" is listed twice`) {
		t.Fatalf("ParseRecipe = %v, want a repeated version refused", err)
	}
}

// A license is accepted when it names only listed identifiers, a deprecated one
// included, and is kept as written.
func TestParseRecipeKeepsDeclaredLicenses(t *testing.T) {
	valid := string(mustRead(t, filepath.Join("testdata", "new-recipe.golden")))
	for _, test := range []struct{ line, want string }{
		{"", ""},
		{`        license: ""`, ""},
		{"        license: Apache-2.0", "Apache-2.0"},
		{"        license: GPL-2.0", "GPL-2.0"},
		{"        license: (Apache-2.0 OR MIT)", "(Apache-2.0 OR MIT)"},
	} {
		recipe, err := ParseRecipe([]byte(valid + test.line + "\n"))
		if err != nil {
			t.Errorf("%q: %v", test.line, err)
			continue
		}
		if got := recipe.Versions[0].Sources["main"].License; got != test.want {
			t.Errorf("%q: license = %q, want %q", test.line, got, test.want)
		}
	}
}

// A license that is not a list identifier is refused by source and value.
func TestParseRecipeRejectsUnlistedLicenses(t *testing.T) {
	valid := string(mustRead(t, filepath.Join("testdata", "new-recipe.golden")))
	for _, license := range []string{
		"GPLv2",
		"MIT or Apache-2.0",
		"MIT AND",
		"NOASSERTION",
		"LicenseRef-Foo",
		"MIT OR LicenseRef-Foo",
		"(MIT AND DocumentRef-x:LicenseRef-y)",
	} {
		want := `source "main": license "` + license + `" is not an SPDX expression of listed identifiers`
		_, err := ParseRecipe([]byte(valid + "        license: " + license + "\n"))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseRecipe with license %q = %v, want %q", license, err, want)
		}
	}
}

func TestEntrySelection(t *testing.T) {
	recipe := Recipe{Versions: []Entry{{Version: "1.0.0", Revision: 3}, {Version: "2.0.0", Revision: 1}}}

	if entry, err := recipe.Entry("2.0.0"); err != nil || entry.Tag() != "2.0.0-katl.1" {
		t.Fatalf("Entry(2.0.0) = %+v, %v", entry, err)
	}
	for _, version := range []string{"", "3.0.0"} {
		if _, err := recipe.Entry(version); err == nil || !strings.Contains(err.Error(), "1.0.0, 2.0.0") {
			t.Errorf("Entry(%q) = %v, want an error listing the versions", version, err)
		}
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
