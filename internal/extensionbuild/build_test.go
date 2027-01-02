package extensionbuild_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionbuild"
	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/targetfacts"
	"github.com/katl-dev/katl/internal/workstationtest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	sysextRecord  = "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\nSYSEXT_SCOPE=system\nARCHITECTURE=x86-64\nKATL_EXTENSION_ABI=katl-extension-1\n"
	confextRecord = "ID=katlos\nCONFEXT_LEVEL=1\nCONFEXT_SCOPE=system\nARCHITECTURE=x86-64\nKATL_EXTENSION_ABI=katl-extension-1\n"
)

type member struct {
	name string
	mode int64
	body string
}

func archive(t *testing.T, members ...member) []byte {
	t.Helper()
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	tw := tar.NewWriter(zw)
	for _, m := range members {
		if err := tw.WriteHeader(&tar.Header{Name: m.name, Mode: m.mode, Size: int64(len(m.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(m.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errorsJoin(tw.Close(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	return compressed.Bytes()
}

func errorsJoin(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// workspace is an extension directory and a build directory, with a server
// for its sources.
type workspace struct {
	directory, build, scratch string
	output                    bytes.Buffer
	server                    *httptest.Server
	requests                  []string
}

func newWorkspace(t *testing.T, sources map[string][]byte) *workspace {
	t.Helper()
	workstationtest.Tool(t, "mkfs.erofs")
	w := &workspace{directory: filepath.Join(t.TempDir(), "demo"), build: filepath.Join(t.TempDir(), "_build"), scratch: t.TempDir()}
	w.server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.requests = append(w.requests, r.URL.Path)
		body, ok := sources[r.URL.Path]
		if !ok {
			http.NotFound(rw, r)
			return
		}
		rw.Write(body)
	}))
	t.Cleanup(w.server.Close)
	if err := os.MkdirAll(w.directory, 0o755); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *workspace) write(t *testing.T, name, content string, mode fs.FileMode) {
	t.Helper()
	location := filepath.Join(w.directory, name)
	if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(location, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(location, mode); err != nil {
		t.Fatal(err)
	}
}

func (w *workspace) recipe(t *testing.T, install, versions string) {
	t.Helper()
	w.write(t, extensionbuild.RecipeFile, `apiVersion: extensions.katl.dev/v1alpha1
kind: Extension
name: demo
abi: katl-extension-1
`+install+"versions:\n"+strings.ReplaceAll(versions, "HOST", w.server.URL), 0o644)
}

func (w *workspace) link(t *testing.T, name, target string) {
	t.Helper()
	location := filepath.Join(w.directory, name)
	if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, location); err != nil {
		t.Fatal(err)
	}
}

func (w *workspace) buildVersion(t *testing.T, version string) (extensionbuild.Built, error) {
	t.Helper()
	request := w.request(version)
	if err := extensionbuild.Fetch(t.Context(), w.server.Client(), request, io.Discard); err != nil {
		return extensionbuild.Built{}, err
	}
	if err := extensionbuild.Compile(t.Context(), request, w.scratch, &w.output); err != nil {
		return extensionbuild.Built{}, err
	}
	return extensionbuild.Build(t.Context(), request)
}

func (w *workspace) request(version string) extensionbuild.BuildRequest {
	return extensionbuild.BuildRequest{Directory: w.directory, Version: version, BuildDirectory: w.build, SDK: testSDK}
}

const testSDK = "ghcr.io/katl-dev/katl/extension-sdk@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

const demoInstall = `install:
  - from: main
    path: demo-${version}/demo
    to: /opt/katl/demo/bin/demo
`

func demoVersions(main []byte) string {
	return `  - version: "1.0.0"
    revision: 3
    sources:
      main:
        url: HOST/demo-${version}.tar.gz
        sha256: ` + digest(main) + `
  - version: "2.0.0"
    revision: 1
    sources:
      main:
        url: HOST/demo-${version}.tar.gz
        sha256: ` + digest(main) + `
`
}

type imageEntry struct {
	mode    fs.FileMode
	content string
}

// readImages resolves the built layout and lists the entries of each payload.
func readImages(t *testing.T, built extensionbuild.Built) (systemextensionbundle.Resolved, map[string]map[string]imageEntry) {
	t.Helper()
	resolved, err := systemextensionbundle.Resolve(t.Context(), systemextensionbundle.ResolveRequest{
		LayoutDir: built.Layout, Reference: "example.com/extensions/demo@" + built.ManifestDigest,
	})
	if err != nil {
		t.Fatal(err)
	}
	images := map[string]map[string]imageEntry{}
	for _, payload := range resolved.Payloads {
		image, err := extensionimage.Open(bytes.NewReader(payload.Data), int64(len(payload.Data)), extensionimage.DefaultLimits())
		if err != nil {
			t.Fatalf("%s is not a profile image: %v", payload.Descriptor.FileName, err)
		}
		entries, err := image.Entries()
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]imageEntry{}
		for _, entry := range entries {
			content := entry.Link
			if entry.Type == extensionimage.TypeRegular {
				reader, err := image.Open(entry)
				if err != nil {
					t.Fatal(err)
				}
				data := make([]byte, entry.Size)
				if _, err := reader.ReadAt(data, 0); err != nil && entry.Size > 0 {
					t.Fatal(err)
				}
				content = string(data)
			}
			files[entry.Path] = imageEntry{mode: entry.Mode, content: content}
		}
		images[payload.Descriptor.FileName] = files
	}
	return resolved, images
}

func TestBuildWritesAV3Layout(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "executed")
	binary := "#!/bin/sh\ntouch " + marker + "\n"
	main := archive(t, member{"demo-1.0.0/demo", 0o755, binary}, member{"demo-1.0.0/README", 0o644, "read me"})
	w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": main})
	w.recipe(t, demoInstall, demoVersions(main))
	w.write(t, "rootfs/usr/lib/systemd/system/demo.service", "[Service]\nExecStart=/opt/katl/demo/bin/demo\n", 0o644)
	w.write(t, "rootfs/opt/katl/demo/share/note", "a note\n", 0o600)
	w.write(t, "rootfs/etc/demo/demo.conf", "greeting=hello\n", 0o664)
	if err := os.Symlink("./note", filepath.Join(w.directory, "rootfs/opt/katl/demo/share/link")); err != nil {
		t.Fatal(err)
	}
	w.link(t, "rootfs/usr/bin/demo", "../../opt/katl/demo/bin/demo")

	built, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	if built.Tag != "1.0.0-katl.3" || built.Architecture != "x86_64" || built.Version != "1.0.0" || built.Revision != 3 {
		t.Errorf("built = %+v", built)
	}
	if want := filepath.Join(w.build, "extensions", "demo", "1.0.0-katl.3"); built.Layout != want {
		t.Errorf("layout = %s, want %s", built.Layout, want)
	}
	resolved, images := readImages(t, built)
	bundle := resolved.Bundle
	if bundle.ArtifactKind != systemextensionbundle.ABIArtifactKind || bundle.Name != "demo" ||
		bundle.ArtifactVersion != "1.0.0-katl.3" || bundle.PayloadVersion != "1.0.0" ||
		bundle.Architecture != "x86_64" {
		t.Errorf("bundle = %+v", bundle)
	}
	wantSysext := map[string]imageEntry{
		"/":                            {mode: 0o755},
		"/opt":                         {mode: 0o755},
		"/opt/katl":                    {mode: 0o755},
		"/opt/katl/demo":               {mode: 0o755},
		"/opt/katl/demo/bin":           {mode: 0o755},
		"/opt/katl/demo/bin/demo":      {mode: 0o755, content: binary},
		"/opt/katl/demo/share":         {mode: 0o755},
		"/opt/katl/demo/share/note":    {mode: 0o644, content: "a note\n"},
		"/opt/katl/demo/share/link":    {mode: 0o777, content: "./note"},
		"/usr":                         {mode: 0o755},
		"/usr/bin":                     {mode: 0o755},
		"/usr/bin/demo":                {mode: 0o777, content: "../../opt/katl/demo/bin/demo"},
		"/usr/lib":                     {mode: 0o755},
		"/usr/lib/extension-release.d": {mode: 0o755},
		"/usr/lib/extension-release.d/extension-release.demo": {mode: 0o644, content: sysextRecord},
		"/usr/lib/systemd":                     {mode: 0o755},
		"/usr/lib/systemd/system":              {mode: 0o755},
		"/usr/lib/systemd/system/demo.service": {mode: 0o644, content: "[Service]\nExecStart=/opt/katl/demo/bin/demo\n"},
	}
	wantConfext := map[string]imageEntry{
		"/":                        {mode: 0o755},
		"/etc":                     {mode: 0o755},
		"/etc/demo":                {mode: 0o755},
		"/etc/demo/demo.conf":      {mode: 0o644, content: "greeting=hello\n"},
		"/etc/extension-release.d": {mode: 0o755},
		"/etc/extension-release.d/extension-release.demo-conf": {mode: 0o644, content: confextRecord},
	}
	for file, want := range map[string]map[string]imageEntry{"demo.raw": wantSysext, "demo-conf.raw": wantConfext} {
		if got := images[file]; !equalEntries(got, want) {
			t.Errorf("%s = %v, want %v", file, got, want)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the build executed a payload binary")
	}
	if got := strings.Join(w.requests, ","); got != "/demo-1.0.0.tar.gz" {
		t.Errorf("fetched %s, want only the selected version's source", got)
	}
}

func equalEntries(got, want map[string]imageEntry) bool {
	if len(got) != len(want) {
		return false
	}
	for path, entry := range want {
		if got[path] != entry {
			return false
		}
	}
	return true
}

func TestBuildIsReproducibleAndReplacesTheLayout(t *testing.T) {
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "one"})
	w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": main})
	w.recipe(t, demoInstall, demoVersions(main))
	w.write(t, "rootfs/etc/demo/demo.conf", "first\n", 0o644)
	first, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	// The same inputs in another build directory give the same bundle.
	other := *w
	other.build = filepath.Join(t.TempDir(), "_build")
	again, err := other.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if again.ManifestDigest != first.ManifestDigest {
		t.Errorf("manifest digest %s, then %s for the same inputs", first.ManifestDigest, again.ManifestDigest)
	}

	// The SBOM and the manifest that attaches it are the same too, and record
	// no time of the build.
	_, firstReferrer, firstSBOM := attachedSBOM(t, first.Layout)
	_, againReferrer, _ := attachedSBOM(t, again.Layout)
	if again.SBOMDigest != first.SBOMDigest || againReferrer != firstReferrer {
		t.Errorf("SBOM %s in %s, then %s in %s for the same inputs", first.SBOMDigest, firstReferrer, again.SBOMDigest, againReferrer)
	}
	if created := firstSBOM.Annotations[ocispec.AnnotationCreated]; created != "1970-01-01T00:00:00Z" {
		t.Errorf("SBOM manifest created %q, want a fixed time", created)
	}

	// A changed input rebuilt in place leaves one bundle, not two.
	w.write(t, "rootfs/etc/demo/demo.conf", "second\n", 0o644)
	changed, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if changed.ManifestDigest == first.ManifestDigest || changed.Layout != first.Layout {
		t.Errorf("rebuild = %+v after %+v", changed, first)
	}
	blobs, err := os.ReadDir(filepath.Join(changed.Layout, "blobs", "sha256"))
	if err != nil || len(blobs) != 7 {
		t.Errorf("layout holds %d blobs, %v; want the config, two images and manifest of one bundle, and the empty config, document and manifest of one SBOM", len(blobs), err)
	}
	entries, err := os.ReadDir(filepath.Dir(changed.Layout))
	if err != nil || len(entries) != 1 {
		t.Errorf("build left %v, %v; want only the layout", entries, err)
	}
}

// attachedSBOM reads the layout's index and returns the digest of the manifest
// tagged as the bundle, and the manifest of the one SBOM beside it with that
// manifest's digest.
func attachedSBOM(t *testing.T, layout string) (bundle, referrer string, sbom ocispec.Manifest) {
	t.Helper()
	decode := func(file string, value any) {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, value); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	var index ocispec.Index
	decode(filepath.Join(layout, "index.json"), &index)
	for _, descriptor := range index.Manifests {
		if descriptor.Annotations[ocispec.AnnotationRefName] == "bundle" {
			bundle = descriptor.Digest.String()
			continue
		}
		referrer = descriptor.Digest.String()
		decode(filepath.Join(layout, "blobs", "sha256", descriptor.Digest.Encoded()), &sbom)
	}
	if len(index.Manifests) != 2 || bundle == "" || referrer == "" {
		t.Fatalf("index lists %+v, want a bundle and its SBOM", index.Manifests)
	}
	return bundle, referrer, sbom
}

// A download carries no mode, so where it is installed decides it.
func TestBuildMakesRawSourcesExecutableInProgramDirectories(t *testing.T) {
	tool := []byte("tool\n")
	w := newWorkspace(t, map[string][]byte{"/tool": tool})
	modes := map[string]fs.FileMode{
		"/opt/katl/demo/bin/tool":             0o755,
		"/opt/katl/demo/sbin/tool":            0o755,
		"/opt/katl/demo/libexec/tool":         0o755,
		"/opt/katl/demo/libexec/helpers/tool": 0o755,
		"/opt/katl/demo/share/tool":           0o644,
		"/opt/katl/demo/share/bin/tool":       0o644,
		"/opt/katl/demo/bin.d/tool":           0o644,
	}
	install := "install:\n"
	for _, to := range slices.Sorted(maps.Keys(modes)) {
		install += "  - from: tool\n    to: " + to + "\n"
	}
	w.recipe(t, install, `  - version: "1.0.0"
    revision: 1
    sources:
      tool:
        url: HOST/tool
        sha256: `+digest(tool)+`
`)

	built, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	_, images := readImages(t, built)
	for name, mode := range modes {
		if got := images["demo.raw"][name].mode; got != mode {
			t.Errorf("%s has mode %o, want %o", name, got, mode)
		}
	}
}

func TestBuildAttachesAnSBOMOfItsInputs(t *testing.T) {
	helper := "#!/bin/sh\necho helper\n"
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "demo binary\n"}, member{"demo-1.0.0/README", 0o644, "read me"})
	w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": main, "/helper-1.0.0-x86_64": []byte(helper)})
	w.recipe(t, demoInstall+`  - from: helper
    to: /opt/katl/demo/bin/demo-helper
`, `  - version: "1.0.0"
    revision: 3
    sources:
      main:
        url: HOST/demo-${version}.tar.gz
        sha256: `+digest(main)+`
        license: (Apache-2.0 OR MIT)
      helper:
        url: HOST/helper-${version}-${arch}
        sha256: `+digest([]byte(helper))+`
`)
	w.write(t, "rootfs/etc/demo/demo.conf", "greeting=hello\n", 0o644)

	built, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	bundle, _, sbom := attachedSBOM(t, built.Layout)
	if bundle != built.ManifestDigest || sbom.Subject == nil || sbom.Subject.Digest.String() != bundle {
		t.Errorf("bundle %s, built %s, SBOM subject %+v", bundle, built.ManifestDigest, sbom.Subject)
	}
	if sbom.ArtifactType != "application/spdx+json" || len(sbom.Layers) != 1 || sbom.Layers[0].MediaType != "application/spdx+json" || sbom.Layers[0].Digest.String() != built.SBOMDigest {
		t.Errorf("SBOM manifest = %+v, built %s", sbom, built.SBOMDigest)
	}
	document, err := os.ReadFile(built.SBOM)
	if err != nil {
		t.Fatal(err)
	}
	if got := "sha256:" + digest(document); got != built.SBOMDigest {
		t.Errorf("%s holds %s, want %s", built.SBOM, got, built.SBOMDigest)
	}

	golden, err := os.ReadFile(filepath.Join("testdata", "sbom.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	expected := strings.NewReplacer("HOST", w.server.URL, "BUNDLE", strings.TrimPrefix(bundle, "sha256:"), "MAIN_SHA256", digest(main)).Replace(string(golden))
	var got, want any
	if err := json.Unmarshal(document, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SBOM =\n%s\nwant\n%s", document, expected)
	}
}

func TestBuildNeedsPinnedVerifiedSources(t *testing.T) {
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "one"})
	versions := demoVersions(main)
	for _, test := range []struct{ name, versions, want string }{
		{"unpinned", strings.Replace(versions, digest(main), `""`, 1), "katl-extension pin"},
		{"digest of other bytes", strings.Replace(versions, digest(main), digest([]byte("other")), 1), "SHA-256"},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": main})
			w.recipe(t, demoInstall, test.versions)

			_, err := w.buildVersion(t, "1.0.0")

			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Build = %v, want %q", err, test.want)
			}
			if _, err := os.Stat(filepath.Join(w.build, "extensions")); err == nil {
				t.Error("a refused build left a layout directory")
			}
		})
	}
}

func TestBuildRejectsContentThatCannotBeAnExtension(t *testing.T) {
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "one"}, member{"demo-1.0.0/suid", 0o4755, "x"})
	zstd := append([]byte{0x28, 0xb5, 0x2f, 0xfd}, "compressed"...)
	for _, test := range []struct {
		name    string
		source  []byte
		install string
		rootfs  func(t *testing.T, w *workspace)
		want    string
	}{
		{
			name: "rootfs outside usr, opt and etc", source: main, install: demoInstall, want: "/var is outside /usr, /opt and /etc",
			rootfs: func(t *testing.T, w *workspace) { w.write(t, "rootfs/var/lib/state", "x", 0o644) },
		},
		{
			name: "absolute symlink", source: main, install: demoInstall, want: "must be relative",
			rootfs: func(t *testing.T, w *workspace) {
				if err := os.MkdirAll(filepath.Join(w.directory, "rootfs/usr/lib"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/etc/passwd", filepath.Join(w.directory, "rootfs/usr/lib/passwd")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "set-user-ID file in rootfs", source: main, install: demoInstall, want: "set-user-ID",
			rootfs: func(t *testing.T, w *workspace) { w.write(t, "rootfs/usr/bin/tool", "x", 0o755|fs.ModeSetuid) },
		},
		{name: "set-user-ID archive member", source: main, want: "set-user-ID", install: strings.Replace(demoInstall, "demo-${version}/demo", "demo-${version}/suid", 1)},
		{
			name: "install and rootfs provide one path", source: main, install: demoInstall, want: "/opt/katl/demo/bin/demo is provided by both rootfs/opt/katl/demo/bin/demo and install from main",
			rootfs: func(t *testing.T, w *workspace) { w.write(t, "rootfs/opt/katl/demo/bin/demo", "x", 0o755) },
		},
		{name: "install outside the images", source: main, want: "install to \"/var/demo\"", install: strings.Replace(demoInstall, "/opt/katl/demo/bin/demo", "/var/demo", 1)},
		{name: "missing archive member", source: main, want: `no member "demo-1.0.0/absent"`, install: strings.Replace(demoInstall, "demo-${version}/demo", "demo-${version}/absent", 1)},
		{name: "compression it cannot read", source: zstd, install: demoInstall, want: "zstd-compressed"},
		{name: "nothing to install", source: main, want: "installs nothing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": test.source})
			w.recipe(t, test.install, demoVersions(test.source))
			if test.rootfs != nil {
				test.rootfs(t, w)
			}

			_, err := w.buildVersion(t, "1.0.0")

			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Build = %v, want %q", err, test.want)
			}
			if _, err := os.Stat(filepath.Join(w.build, "extensions")); err == nil {
				t.Error("a refused build left a layout directory")
			}
		})
	}
}

func TestBuildNamesTheVersionToChoose(t *testing.T) {
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "one"})
	w := newWorkspace(t, map[string][]byte{})
	w.recipe(t, demoInstall, demoVersions(main))

	// Stage is the first phase of a build.
	err := extensionbuild.Stage(w.request(""))

	if err == nil || !strings.Contains(err.Error(), "1.0.0, 2.0.0") {
		t.Fatalf("Build = %v, want the listed versions", err)
	}
}

func TestBuildMakesTheSysextOnlyWithoutEtc(t *testing.T) {
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "one"})
	w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": main})
	w.recipe(t, demoInstall, demoVersions(main))

	built, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	if _, images := readImages(t, built); len(images) != 1 || images["demo.raw"] == nil {
		t.Errorf("payloads = %v, want only demo.raw", images)
	}
}

// requirementLines formats requirements for comparison without depending on
// their order in the manifest.
func requirementLines(requirements []extensionfacts.Requirement) []string {
	var lines []string
	for _, r := range requirements {
		lines = append(lines, strings.TrimSpace(strings.Join([]string{r.Kind, r.Name, r.Comparison, string(r.Operand)}, " ")))
	}
	slices.Sort(lines)
	return lines
}

func TestBuildDeclaresWhatInspectionDerives(t *testing.T) {
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "#!/bin/sh\n"})
	w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": main})
	w.recipe(t, demoInstall, demoVersions(main))
	w.write(t, "rootfs/usr/lib/systemd/system/demo.service", "[Service]\nExecStart=/opt/katl/demo/bin/demo\nDynamicUser=yes\nStateDirectory=demo\n", 0o644)
	w.write(t, "rootfs/opt/katl/demo/share/note", "a note\n", 0o644)
	w.write(t, "rootfs/etc/demo/demo.conf", "greeting=hello\n", 0o644)

	built, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	resolved, _ := readImages(t, built)
	payloads := map[string]io.ReaderAt{}
	for _, payload := range resolved.Payloads {
		payloads[payload.Descriptor.FileName] = bytes.NewReader(payload.Data)
	}
	if _, err := systemextensionbundle.Inspect(resolved.Bundle, payloads, targetfacts.Facts{Policy: targetfacts.ExtensionPolicy()}); err != nil {
		t.Errorf("inspection refuses the built layout: %v", err)
	}
	wantRequires := []string{
		`abi  equals "katl-extension-1"`,
		`path-class  provided "core"`,
		`path-class  provided "systemd.units"`,
	}
	if got := requirementLines(resolved.Bundle.Requires); !slices.Equal(got, wantRequires) {
		t.Errorf("requires = %q, want %q", got, wantRequires)
	}
	wantClaims := []extensionfacts.Claim{{Kind: "state-directory", Name: "demo"}}
	if !slices.Equal(resolved.Bundle.Claims, wantClaims) {
		t.Errorf("claims = %v, want %v", resolved.Bundle.Claims, wantClaims)
	}
}

func TestBuildRefusesWhatInspectionRefuses(t *testing.T) {
	const unit = "rootfs/usr/lib/systemd/system/demo.service"
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "#!/bin/sh\n"})
	w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": main})
	w.recipe(t, demoInstall, demoVersions(main))
	refused := func(t *testing.T) {
		t.Helper()
		_, err := w.buildVersion(t, "1.0.0")
		if err == nil {
			t.Fatal("Build accepted a unit with a static account")
		}
		for _, want := range []string{"demo 1.0.0-katl.3 cannot be an extension", "User=demo needs a static account. Use DynamicUser=yes"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("Build = %v, want %q", err, want)
			}
		}
		for _, unwanted := range []string{"understates", "needs the target's"} {
			if strings.Contains(err.Error(), unwanted) {
				t.Errorf("Build = %v, want no %q", err, unwanted)
			}
		}
	}

	w.write(t, unit, "[Service]\nExecStart=/opt/katl/demo/bin/demo\nUser=demo\n", 0o644)
	refused(t)
	layouts := filepath.Join(w.build, "extensions", "demo")
	if entries, err := os.ReadDir(layouts); err != nil || len(entries) != 0 {
		t.Errorf("refused build left %v, %v", entries, err)
	}

	// A refused rebuild keeps the layout that the last accepted build wrote.
	w.write(t, unit, "[Service]\nExecStart=/opt/katl/demo/bin/demo\nDynamicUser=yes\n", 0o644)
	accepted, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	w.write(t, unit, "[Service]\nExecStart=/opt/katl/demo/bin/demo\nUser=demo\n", 0o644)
	refused(t)
	readImages(t, accepted)
	if entries, err := os.ReadDir(layouts); err != nil || len(entries) != 1 {
		t.Errorf("refused rebuild left %v, %v; want only the accepted layout", entries, err)
	}
}

func TestBuildRefusesContentWithoutAValidator(t *testing.T) {
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "#!/bin/sh\n"})
	w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": main})
	w.recipe(t, demoInstall, demoVersions(main))
	w.write(t, "rootfs/usr/lib/udev/rules.d/90-demo.rules", `ACTION=="add", ENV{DEMO}="1"`+"\n", 0o644)

	_, err := w.buildVersion(t, "1.0.0")

	const want = `path class at "/usr/lib/udev/rules.d/90-demo.rules": udev.rules content is not supported in an extension yet. Remove the files of this class`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Build = %v, want %q", err, want)
	}
	if _, err := os.Stat(filepath.Join(w.build, "extensions", "demo", "1.0.0-katl.3")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("refused build left a layout: %v", err)
	}
}

func TestBuildRefusesContentOutsideThePrefix(t *testing.T) {
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "#!/bin/sh\n"})
	for _, test := range []struct{ name, to, path, want string }{
		{name: "program installed as a command", to: "/usr/bin/demo", path: "/usr/bin/demo", want: "a command or plugin entry is a relative symbolic link"},
		{name: "private content in usr", to: "/usr/lib/demo/demo", path: "/usr/lib/demo/demo", want: `Move private content under "/opt/katl/demo"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": main})
			w.recipe(t, strings.Replace(demoInstall, "/opt/katl/demo/bin/demo", test.to, 1), demoVersions(main))

			_, err := w.buildVersion(t, "1.0.0")

			if err == nil || !strings.Contains(err.Error(), test.path) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Build = %v, want %s refused with %q", err, test.path, test.want)
			}
			if _, err := os.Stat(filepath.Join(w.build, "extensions", "demo", "1.0.0-katl.3")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("refused build left a layout: %v", err)
			}
		})
	}
}

func TestBuildRefusesWhatNeedsTargetFacts(t *testing.T) {
	const unit = "rootfs/usr/lib/systemd/system/demo.service"
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "#!/bin/sh\n"})
	for _, test := range []struct{ name, file, content, missing string }{
		{
			name: "containerd drop-in", file: "rootfs/etc/containerd/conf.d/50-demo.toml",
			content: "version = 3\n[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.demo]\n",
			missing: "CRI runtime plugin",
		},
		{name: "base group", file: unit, content: "[Service]\nGroup=netdev\n", missing: "base groups"},
		{name: "supplementary base group", file: unit, content: "[Service]\nDynamicUser=yes\nSupplementaryGroups=netdev\n", missing: "base groups"},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": main})
			w.recipe(t, demoInstall, demoVersions(main))
			w.write(t, test.file, test.content, 0o644)

			_, err := w.buildVersion(t, "1.0.0")

			if err == nil {
				t.Fatal("Build accepted content that only a target's facts can judge")
			}
			want := []string{
				"needs the target's " + test.missing,
				strings.TrimPrefix(test.file, "rootfs"),
			}
			for _, want := range want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Build = %v, want %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "understates") {
				t.Errorf("Build = %v, want no understated declaration", err)
			}
			if _, err := os.Stat(filepath.Join(w.build, "extensions", "demo", "1.0.0-katl.3")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("refused build left a layout: %v", err)
			}
		})
	}
}

// dropIn adds a containerd runtime handler that the base's runc shim runs.
func (w *workspace) dropIn(t *testing.T) {
	t.Helper()
	w.write(t, "rootfs/etc/containerd/conf.d/50-demo.toml",
		"version = 3\n[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.demo]\nruntime_type = \"io.containerd.runc.v2\"\n", 0o644)
}

// containerdTarget is a target that can judge a drop-in and Group=netdev.
func containerdTarget(name string, configVersion int) extensionbuild.Target {
	return extensionbuild.Target{Name: name, Facts: targetfacts.Facts{
		Policy: targetfacts.ExtensionPolicy(),
		Interfaces: targetfacts.Interfaces{
			ContainerdConfig: configVersion, ContainerdRuntimePlugin: "io.containerd.cri.v1.runtime",
		},
		BasePaths:  pathinventory.Inventory{"usr/bin/containerd-shim-runc-v2": {Type: pathinventory.File}},
		BaseGroups: []string{"netdev"},
	}}
}

func TestBuildInspectsAgainstItsTargets(t *testing.T) {
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "#!/bin/sh\n"})
	w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": main})
	w.recipe(t, demoInstall, demoVersions(main))
	w.dropIn(t)
	w.write(t, "rootfs/usr/lib/systemd/system/demo.service", "[Service]\nDynamicUser=yes\nSupplementaryGroups=netdev\n", 0o644)
	if _, err := w.buildVersion(t, "1.0.0"); err == nil {
		t.Fatal("Build accepted the content without a target")
	}
	request := w.request("1.0.0")

	request.Targets = []extensionbuild.Target{containerdTarget("KatlOS A", 3)}
	built, err := extensionbuild.Build(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}

	resolved, _ := readImages(t, built)
	payloads := map[string]io.ReaderAt{}
	for _, payload := range resolved.Payloads {
		payloads[payload.Descriptor.FileName] = bytes.NewReader(payload.Data)
	}
	if _, err := systemextensionbundle.Inspect(resolved.Bundle, payloads, request.Targets[0].Facts); err != nil {
		t.Errorf("inspection against the target refuses the built layout: %v", err)
	}
	if got, want := requirementLines(resolved.Bundle.Requires), `interface containerd.config exact ["3"]`; !slices.Contains(got, want) {
		t.Errorf("requires = %q, want %q among them", got, want)
	}
	if want := (extensionfacts.Claim{Kind: "containerd.runtime", Name: "demo"}); !slices.Contains(resolved.Bundle.Claims, want) {
		t.Errorf("claims = %v, want %v among them", resolved.Bundle.Claims, want)
	}

	// Every target judges the content, and a refusal leaves the layout.
	request.Targets = append(request.Targets, containerdTarget("KatlOS B", 4))
	_, err = extensionbuild.Build(t.Context(), request)
	if err == nil || !strings.Contains(err.Error(), "on KatlOS B: containerd.config") {
		t.Errorf("Build = %v, want the refusal of the second target", err)
	}
	readImages(t, built)
}

// The manifest digest covers the record, so a registry's copy of the bundle
// says what it was built from.
func TestBuildRecordsTheInputsAndTheSDK(t *testing.T) {
	source := archive(t, member{"demo-1.0.0/demo", 0o755, "#!/bin/sh\n"})
	w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": source})
	w.recipe(t, demoInstall, demoVersions(source))

	first, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	recipe, entry, err := extensionbuild.ReadEntry(w.directory, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	want, err := extensionbuild.Fingerprint(w.directory, recipe, entry)
	if err != nil {
		t.Fatal(err)
	}
	if first.Fingerprint != want || first.SDK != testSDK {
		t.Errorf("record = %q, %q; want %q, %q", first.Fingerprint, first.SDK, want, testSDK)
	}

	request := w.request("1.0.0")
	request.SDK = strings.Replace(testSDK, "0123", "4567", 1)
	other, err := extensionbuild.Build(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if other.Fingerprint != first.Fingerprint || other.ManifestDigest == first.ManifestDigest || other.SDK != request.SDK {
		t.Errorf("another SDK built %+v after %+v; want the same fingerprint and another manifest", other.Contents, first.Contents)
	}

	request.SDK = ""
	if _, err := extensionbuild.Build(t.Context(), request); err == nil || !strings.Contains(err.Error(), "--sdk") {
		t.Errorf("build without an SDK = %v, want a refusal", err)
	}
}

func TestBuildDeclaresTheReplacedUnits(t *testing.T) {
	main := archive(t, member{"demo-1.0.0/demo", 0o755, "#!/bin/sh\n"})
	const replaces = demoInstall + "replacesUnits: [systemd-timesyncd.service]\n"
	w := newWorkspace(t, map[string][]byte{"/demo-1.0.0.tar.gz": main})
	w.recipe(t, replaces, demoVersions(main))
	const unit = "rootfs/usr/lib/systemd/system/demo.service"

	// Without the conflict the declared claim is refused, not dropped.
	w.write(t, unit, "[Service]\nExecStart=/opt/katl/demo/bin/demo\n", 0o644)
	if _, err := w.buildVersion(t, "1.0.0"); err == nil || !strings.Contains(err.Error(), "Conflicts=systemd-timesyncd.service") {
		t.Fatalf("Build = %v, want the claim refused without its conflict", err)
	}

	w.write(t, unit, "[Unit]\nConflicts=systemd-timesyncd.service\n[Service]\nExecStart=/opt/katl/demo/bin/demo\n", 0o644)
	built, err := w.buildVersion(t, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	resolved, _ := readImages(t, built)
	want := []extensionfacts.Claim{{Kind: extensionfacts.ReplacesUnitClaim, Name: "systemd-timesyncd.service"}}
	if !slices.Equal(resolved.Bundle.Claims, want) {
		t.Errorf("claims = %v, want %v", resolved.Bundle.Claims, want)
	}
}
