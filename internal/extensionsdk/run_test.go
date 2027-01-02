package extensionsdk

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/katl-dev/katl/internal/workstationtest"
)

// testSDK is the image a build names.
const testSDK = Repository + "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// runCommand runs the SDK's argv in the current workspace. A build names
// testSDK, as the launcher names its image.
func runCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	if len(args) > 0 && args[0] == "build" {
		args = append(args, "--sdk", testSDK)
	}
	command, err := Parse(args)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	err = Run(t.Context(), command, &out)
	return out.String(), err
}

// scaffold creates the demo extension in a fresh workspace and points its recipe
// at a source served locally. It returns the recipe and the source's digest.
func scaffold(t *testing.T) (recipe, sourceSHA256 string, requests func() int) {
	t.Helper()
	t.Chdir(t.TempDir())

	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	tw := tar.NewWriter(zw)
	body := "#!/bin/sh\necho demo\n"
	if err := tw.WriteHeader(&tar.Header{Name: "demo-1.0.0-linux-x86_64/demo", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	var served atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		if r.URL.Path != "/demo-1.0.0-linux-x86_64.tar.gz" {
			http.NotFound(w, r)
			return
		}
		w.Write(compressed.Bytes())
	}))
	t.Cleanup(server.Close)
	digest := sha256.Sum256(compressed.Bytes())

	if output, err := runCommand(t, "new", "demo"); err != nil || !strings.Contains(output, "created extensions/demo/recipe.yaml") {
		t.Fatalf("new = %q, %v", output, err)
	}
	recipePath := filepath.Join("extensions", "demo", "recipe.yaml")
	scaffolded, err := os.ReadFile(recipePath)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(scaffolded), "https://github.com/OWNER/REPOSITORY/releases/download/v${version}/demo-${version}-linux-${arch}.tar.gz",
		server.URL+"/demo-${version}-linux-${arch}.tar.gz", 1)
	if err := os.WriteFile(recipePath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	return edited, hex.EncodeToString(digest[:]), func() int { return int(served.Load()) }
}

// The author journey through the SDK's argv: scaffold, edit, pin, build.
func TestAuthorJourney(t *testing.T) {
	workstationtest.Tool(t, "mkfs.erofs")
	edited, digest, requests := scaffold(t)

	if _, err := runCommand(t, "build", "../demo"); err == nil || !strings.Contains(err.Error(), "must be a name, not a path") {
		t.Fatalf("build with a path = %v, want a refusal", err)
	}
	// Building before pinning says which step is missing.
	if _, err := runCommand(t, "build", "demo"); err == nil || !strings.Contains(err.Error(), "katl-extension pin demo 1.0.0") {
		t.Fatalf("build before pin = %v, want the pin command to run", err)
	}

	recipePath := filepath.Join("extensions", "demo", "recipe.yaml")
	output, err := runCommand(t, "pin", "demo", "1.0.0")
	if err != nil || !strings.Contains(output, "sha256:"+digest) {
		t.Fatalf("pin = %q, %v", output, err)
	}
	pinned, err := os.ReadFile(recipePath)
	if err != nil || string(pinned) != strings.Replace(edited, `sha256: ""`, `sha256: "`+digest+`"`, 1) {
		t.Fatalf("recipe after pin = %q, %v", pinned, err)
	}

	// pin kept what it downloaded, so the build needs no fetch.
	if output, err := runCommand(t, "stage", "demo"); err != nil {
		t.Fatalf("stage after pin = %q, %v", output, err)
	}
	// A recipe without a build script runs nothing, wherever it is compiled.
	if output, err := runCommand(t, "compile", "demo"); err != nil || output != "" {
		t.Fatalf("compile without a build script = %q, %v", output, err)
	}
	output, err = runCommand(t, "build", "demo")
	if err != nil {
		t.Fatalf("build = %q, %v", output, err)
	}
	if got := requests(); got != 1 {
		t.Errorf("pin and build made %d requests, want one download", got)
	}

	// With the cache gone, build and stage name fetch and download nothing.
	if err := os.RemoveAll(filepath.Join("_build", "sources")); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"stage", "build"} {
		if _, err := runCommand(t, verb, "demo"); err == nil || !strings.Contains(err.Error(), "katl-extension fetch demo") {
			t.Errorf("cold %s = %v, want the fetch command", verb, err)
		}
	}
	if got := requests(); got != 1 {
		t.Errorf("a cold cache made %d requests, want none beyond pin's", got-1)
	}
	if output, err := runCommand(t, "fetch", "demo"); err != nil {
		t.Fatalf("fetch = %q, %v", output, err)
	}
	if output, err = runCommand(t, "build", "demo"); err != nil {
		t.Fatalf("build after fetch = %q, %v", output, err)
	}

	for _, want := range []string{
		"built demo 1.0.0-katl.1",
		"version       1.0.0 (revision 1)",
		"architecture  x86_64",
		"layout        _build/extensions/demo/1.0.0-katl.1 (OCI layout)",
		"not run; run `katl-extension test demo --target IMAGE`",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("build output lacks %q:\n%s", want, output)
		}
	}
	if _, err := os.Stat(filepath.Join("_build", "extensions", "demo", "1.0.0-katl.1", "index.json")); err != nil {
		t.Errorf("no OCI layout at the reported path: %v", err)
	}
	// The reported SBOM is a file in the layout with the reported digest.
	_, line, _ := strings.Cut(output, "\n  sbom ")
	line, _, _ = strings.Cut(line, "\n")
	fields := strings.Fields(line)
	if len(fields) != 2 {
		t.Fatalf("build output lacks the SBOM's digest and path:\n%s", output)
	}
	document, err := os.ReadFile(fields[1])
	if err != nil {
		t.Fatalf("no SBOM at the reported path: %v", err)
	}
	if sum := sha256.Sum256(document); fields[0] != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Errorf("SBOM at %s does not have the reported digest %s", fields[1], fields[0])
	}
}
