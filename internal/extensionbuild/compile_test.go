package extensionbuild_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionbuild"
)

const buildRecipe = `build:
  script: build.sh
  sources: [main]
`

func scripted(t *testing.T, source []byte, script string) *workspace {
	t.Helper()
	w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": source})
	w.recipe(t, buildRecipe, demoVersions(source))
	w.write(t, "build.sh", "set -eu\n"+script, 0o644)
	return w
}

// What the script installs, from its unpacked source and its environment, is
// what the images hold, and two builds of it are the same bytes.
func TestCompilePacksWhatTheScriptInstalls(t *testing.T) {
	source := archive(t, member{"demo-1.0.0/greeting", 0o644, "hello"}, member{"demo-1.0.0/configure", 0o755, "#!/bin/sh\necho configured\n"})
	t.Setenv("LEAKED", "yes")
	w := scripted(t, source, `./configure
test "$PWD" = "$SOURCE_DIR"
mkdir -p "$DESTDIR/opt/katl/demo/bin" "$DESTDIR/usr/bin" "$DESTDIR/etc/demo"
{ cat greeting; echo " $SOURCE_DATE_EPOCH ${LEAKED-unset} $SOURCE_DIR"; } >"$DESTDIR/etc/demo/built"
cp configure "$DESTDIR/opt/katl/demo/bin/demo"
ln -s ../../opt/katl/demo/bin/demo "$DESTDIR/usr/bin/demo"
`)

	first, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	again, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	if first.ManifestDigest != again.ManifestDigest || first.SBOMDigest != again.SBOMDigest {
		t.Errorf("built %s and %s, then %s and %s for the same inputs", first.ManifestDigest, first.SBOMDigest, again.ManifestDigest, again.SBOMDigest)
	}
	_, images := readImages(t, first)
	want := "hello 0 unset " + filepath.Join(w.scratch, "source", "demo-1.0.0") + "\n"
	if got := images["demo-conf.raw"]["/etc/demo/built"].content; got != want {
		t.Errorf("built file holds %q, want %q", got, want)
	}
	if program := images["demo.raw"]["/opt/katl/demo/bin/demo"]; program.mode.Perm() != 0o755 {
		t.Errorf("opt/katl/demo/bin/demo = %+v, want the executable the script copied", program)
	}
	if !strings.Contains(w.output.String(), "configured") {
		t.Errorf("output %q lacks the script's", w.output.String())
	}
	sbom, err := os.ReadFile(first.SBOM)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sbom), `"relationshipType": "GENERATED_FROM"`) || strings.Contains(string(sbom), "from rootfs") {
		t.Errorf("SBOM does not attribute the compiled files to the source:\n%s", sbom)
	}
}

func TestCompileKeepsNothingFromAFailedScript(t *testing.T) {
	source := archive(t, member{"demo-1.0.0/greeting", 0o644, "hello"})
	w := scripted(t, source, `mkdir -p "$DESTDIR/opt/katl/demo/bin"; echo x >"$DESTDIR/opt/katl/demo/bin/demo"`)
	if _, err := w.buildVersion(t, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	w.write(t, "build.sh", "mkdir -p \"$DESTDIR/opt/katl/demo/bin\"\necho half >\"$DESTDIR/opt/katl/demo/bin/demo\"\nexit 3\n", 0o644)

	_, err := w.buildVersion(t, "1.0.0")

	if err == nil || !strings.Contains(err.Error(), "build.sh exited with status 3") {
		t.Fatalf("Compile = %v, want the script and its status", err)
	}
	if _, err := extensionbuild.Build(t.Context(), w.request("1.0.0")); err == nil || !strings.Contains(err.Error(), "build.sh has not run") {
		t.Errorf("Build after a failed script = %v, want a refusal to pack an earlier or partial result", err)
	}
}

// A unit in rootfs/ sits beside what the script installs, and one path still has
// one provider.
func TestBuildCombinesRootfsAndTheScript(t *testing.T) {
	source := archive(t, member{"demo-1.0.0/greeting", 0o644, "hello"})
	w := scripted(t, source, `mkdir -p "$DESTDIR/opt/katl/demo/bin"; echo x >"$DESTDIR/opt/katl/demo/bin/demo"`)
	w.write(t, "rootfs/usr/lib/systemd/system/demo.service", "[Service]\nExecStart=/opt/katl/demo/bin/demo\n", 0o644)

	built, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	_, images := readImages(t, built)
	for _, name := range []string{"/opt/katl/demo/bin/demo", "/usr/lib/systemd/system/demo.service"} {
		if _, ok := images["demo.raw"][name]; !ok {
			t.Errorf("%s is missing", name)
		}
	}
	w.write(t, "rootfs/opt/katl/demo/bin/demo", "other\n", 0o755)
	if _, err := w.buildVersion(t, "1.0.0"); err == nil || !strings.Contains(err.Error(), "/opt/katl/demo/bin/demo is provided by both") {
		t.Errorf("build = %v, want one provider for opt/katl/demo/bin/demo", err)
	}
}

// What a script installs goes through the same checks as other content.
func TestBuildRefusesWhatTheScriptInstallsOutsideTheExtension(t *testing.T) {
	source := archive(t, member{"demo-1.0.0/greeting", 0o644, "hello"})
	for _, tc := range []struct{ name, script, want string }{
		{"outside the images", `mkdir -p "$DESTDIR/var/lib/demo"; echo x >"$DESTDIR/var/lib/demo/state"`, "DESTDIR/var"},
		{"refused by inspection", `mkdir -p "$DESTDIR/usr/lib/systemd/system-generators"; echo x >"$DESTDIR/usr/lib/systemd/system-generators/demo"`, "usr/lib/systemd/system-generators"},
		{"absolute link", `mkdir -p "$DESTDIR/usr/lib"; ln -s /etc/passwd "$DESTDIR/usr/lib/passwd"`, "must be relative"},
		{"destdir replaced by a link", `rmdir "$DESTDIR"; ln -s "$SOURCE_DIR" "$DESTDIR"`, "not a directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := scripted(t, source, tc.script)

			_, err := w.buildVersion(t, "1.0.0")

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("build = %v, want %q", err, tc.want)
			}
			if _, err := os.Stat(filepath.Join(w.build, "extensions", "demo", "1.0.0-katl.3")); err == nil {
				t.Error("a refused build left a layout")
			}
		})
	}
}

// Compile and Build run without network, so neither may fetch.
func TestOnlyFetchDownloads(t *testing.T) {
	source := archive(t, member{"demo-1.0.0/greeting", 0o644, "hello"})
	w := scripted(t, source, "true")

	compileErr := extensionbuild.Compile(t.Context(), w.request("1.0.0"), w.scratch, &w.output)
	_, buildErr := extensionbuild.Build(t.Context(), w.request("1.0.0"))

	for name, err := range map[string]error{"Compile": compileErr, "Build": buildErr} {
		if err == nil || !strings.Contains(err.Error(), "is not fetched") {
			t.Errorf("%s = %v, want it to name the missing source", name, err)
		}
	}
	if len(w.requests) != 0 {
		t.Errorf("requests = %v, want none", w.requests)
	}
}

func tarball(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var data bytes.Buffer
	tw := tar.NewWriter(&data)
	for _, header := range headers {
		header.Mode = 0o644
		if err := tw.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

// Build systems compare modification times, so a source keeps them.
func TestCompileUnpacksModificationTimes(t *testing.T) {
	when := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	source := tarball(t, tar.Header{Typeflag: tar.TypeReg, Name: "old", ModTime: when},
		tar.Header{Typeflag: tar.TypeLink, Name: "hard", Linkname: "old"},
		tar.Header{Typeflag: tar.TypeSymlink, Name: "soft", Linkname: "old"})
	w := scripted(t, source, `mkdir -p "$DESTDIR/etc/demo"; { date -u -r old +%Y; ls; } >"$DESTDIR/etc/demo/built"`)

	built, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	_, images := readImages(t, built)
	got := strings.Fields(images["demo-conf.raw"]["/etc/demo/built"].content)
	if want := []string{"2020", "hard", "old", "soft"}; !slices.Equal(got, want) {
		t.Errorf("unpacked source = %q, want %q", got, want)
	}
}

// Unpacking happens before the sandbox's author sees the source, but a pinned
// archive is still not allowed to write outside its own directory.
func TestCompileRefusesAnArchiveThatEscapes(t *testing.T) {
	outside := t.TempDir()
	for _, tc := range []struct {
		name    string
		headers []tar.Header
	}{
		{"parent path", []tar.Header{{Typeflag: tar.TypeReg, Name: "../escaped"}}},
		{"absolute path", []tar.Header{{Typeflag: tar.TypeReg, Name: outside + "/escaped"}}},
		{"through a link", []tar.Header{{Typeflag: tar.TypeSymlink, Name: "way", Linkname: outside}, {Typeflag: tar.TypeReg, Name: "way/escaped"}}},
		{"hard link to the outside", []tar.Header{{Typeflag: tar.TypeLink, Name: "escaped", Linkname: "../escaped"}}},
		{"device", []tar.Header{{Typeflag: tar.TypeChar, Name: "tty"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := scripted(t, tarball(t, tc.headers...), "true")

			_, err := w.buildVersion(t, "1.0.0")

			if err == nil || !strings.Contains(err.Error(), "unpack source main") {
				t.Fatalf("build = %v, want the source refused", err)
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Errorf("outside the source directory: %v, %v", entries, err)
			}
			if _, err := os.Stat(filepath.Join(w.scratch, "escaped")); err == nil {
				t.Error("a member was written beside the source directory")
			}
		})
	}
}

func TestParseRecipeChecksTheBuildStep(t *testing.T) {
	recipe := func(build string) string {
		return "apiVersion: extensions.katl.dev/v1alpha1\nkind: Extension\nname: demo\nabi: katl-extension-1\n" + build +
			"versions:\n  - version: \"1\"\n    revision: 1\n    sources:\n      main: {url: https://example.test/a, sha256: \"\"}\n      other: {url: https://example.test/b, sha256: \"\"}\n"
	}
	if _, err := extensionbuild.ParseRecipe([]byte(recipe("build: {script: scripts/build.sh, sources: [main]}\n"))); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ build, want string }{
		{"build: {sources: [main]}\n", "inside the extension's directory"},
		{"build: {script: ../build.sh, sources: [main]}\n", "inside the extension's directory"},
		{"build: {script: /build.sh, sources: [main]}\n", "inside the extension's directory"},
		{"build: {script: build.sh}\n", "exactly one source"},
		{"build: {script: build.sh, sources: [main, other]}\n", "exactly one source"},
		{"build: {script: build.sh, sources: [absent]}\n", `no source "absent"`},
	} {
		if _, err := extensionbuild.ParseRecipe([]byte(recipe(tc.build))); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s = %v, want %q", tc.build, err, tc.want)
		}
	}
}

// A file edited after the script ran would be recorded as what was compiled.
func TestBuildRefusesWhatChangedAfterTheScriptRan(t *testing.T) {
	source := archive(t, member{"demo-1.0.0/greeting", 0o644, "hello"})
	w := scripted(t, source, `mkdir -p "$DESTDIR/opt/katl/demo/bin"; echo x >"$DESTDIR/opt/katl/demo/bin/demo"`)
	if _, err := w.buildVersion(t, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	w.write(t, "build.sh", "exit 0\n", 0o644)

	if _, err := extensionbuild.Build(t.Context(), w.request("1.0.0")); err == nil || !strings.Contains(err.Error(), "changed after its build script ran") {
		t.Errorf("build = %v, want a refusal", err)
	}
}

// The sandbox shows a build script the inputs directory in place of every
// fetched source, so it must hold those of the entry and no other.
func TestStageKeepsOnlyTheEntrysSourcesAsInputs(t *testing.T) {
	first := archive(t, member{"demo-1.0.0/demo", 0o755, "one"})
	second := archive(t, member{"demo-2.0.0/demo", 0o755, "two"})
	w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": first, "/demo-2.0.0.tar.gz": second})
	line1, line2, _ := strings.Cut(demoVersions(first), `version: "2.0.0"`)
	sum1, sum2 := sha256.Sum256(first), sha256.Sum256(second)
	w.recipe(t, demoInstall, line1+`version: "2.0.0"`+strings.Replace(line2, hex.EncodeToString(sum1[:]), hex.EncodeToString(sum2[:]), 1))

	for version, source := range map[string][]byte{"1.0.0": first, "2.0.0": second} {
		if err := extensionbuild.Fetch(t.Context(), w.server.Client(), w.request(version), io.Discard); err != nil {
			t.Fatal(err)
		}
		if err := extensionbuild.Stage(w.request(version)); err != nil {
			t.Fatal(err)
		}
		inputs, err := os.ReadDir(extensionbuild.InputsDirectory(w.build, "demo"))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(source)
		if len(inputs) != 1 || inputs[0].Name() != hex.EncodeToString(sum[:]) {
			t.Errorf("inputs of %s = %v, want only its source", version, inputs)
		}
	}
}
