package extensionbuild

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const stale = "0000000000000000000000000000000000000000000000000000000000000000"

// pinRecipe has formatting a re-encoding would change: a leading comment,
// trailing comments, two annotations, extra spacing, flow style and all three
// scalar styles. The second entry's digests are quoted.
const pinRecipe = `# Recipes for the demo line.
apiVersion: extensions.katl.dev/v1alpha1
kind: Extension
name: demo   # keep this comment
abi: katl-extension-1
install:
  - { from: main, path: "demo-${version}/demo", to: /opt/katl/demo/bin/demo }
versions:
  # renovate: datasource=github-releases packageName=o/demo depName=demo extractVersion=^v(?<version>1\..+)$
  - version: "1.0.0"
    revision:   4
    sources:
      main:
        url:    HOST/demo-${version}.tar.gz
        sha256: ` + stale + `   # not pinned yet
        license: GPL-2.0 OR MIT   # as upstream states it

  # renovate: datasource=github-releases packageName=o/demo depName=demo-next extractVersion=^v(?<version>2\..+)$
  - version: '2.0.0'
    revision: 7
    sources:
      main: {url: "HOST/demo-${version}.tar.gz", sha256: "` + stale + `"}
      extra:
        url: HOST/extra-${version}
        sha256: '` + stale + `'
`

type sourceServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
}

// serveSources serves each path's bytes and records which paths are asked for.
func serveSources(t *testing.T, files map[string][]byte) *sourceServer {
	t.Helper()
	s := &sourceServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests = append(s.requests, r.URL.Path)
		s.mu.Unlock()
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *sourceServer) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(slices.Values(s.requests))
}

func sum(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func pinFixture(t *testing.T) (server *sourceServer, path string, digests map[string]string) {
	t.Helper()
	files := map[string][]byte{
		"/demo-1.0.0.tar.gz": []byte("demo one"),
		"/demo-2.0.0.tar.gz": []byte("demo two"),
		"/extra-2.0.0":       []byte("extra two"),
	}
	server = serveSources(t, files)
	path = filepath.Join(t.TempDir(), RecipeFile)
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(pinRecipe, "HOST", server.URL)), 0o640); err != nil {
		t.Fatal(err)
	}
	digests = map[string]string{}
	for name, body := range files {
		digests[name] = sum(body)
	}
	return server, path, digests
}

func TestPinChangesOnlyTheNamedEntrysDigests(t *testing.T) {
	server, path, digests := pinFixture(t)
	before := string(mustRead(t, path))

	pinned, err := PinFile(t.Context(), server.Client(), path, "1.0.0", false, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// The oracle is the input text with the one digest replaced, so any
	// reformatting, comment loss or edit to the other entry differs from it.
	want := strings.Replace(before, "sha256: "+stale+"   # not pinned yet", "sha256: "+digests["/demo-1.0.0.tar.gz"]+"   # not pinned yet", 1)
	if got := string(mustRead(t, path)); got != want {
		t.Errorf("recipe after pin:\n%s\nwant:\n%s", got, want)
	}
	if len(pinned) != 1 || pinned[0].Name != "main" || pinned[0].SHA256 != digests["/demo-1.0.0.tar.gz"] || !pinned[0].Changed {
		t.Errorf("pinned = %+v", pinned)
	}
	if got := server.asked(); !slices.Equal(got, []string{"/demo-1.0.0.tar.gz"}) {
		t.Errorf("pin fetched %v, want only the named entry's source", got)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("recipe mode = %v, %v; want 0640 kept", info.Mode(), err)
	}
	assertNoTemporaryFiles(t, filepath.Dir(path))
}

func TestPinKeepsQuoteStylesAndResetsRevision(t *testing.T) {
	server, path, digests := pinFixture(t)
	before := string(mustRead(t, path))

	if _, err := PinFile(t.Context(), server.Client(), path, "2.0.0", true, t.TempDir()); err != nil {
		t.Fatal(err)
	}

	want := strings.Replace(before, `sha256: "`+stale+`"}`, `sha256: "`+digests["/demo-2.0.0.tar.gz"]+`"}`, 1)
	want = strings.Replace(want, `sha256: '`+stale+`'`, `sha256: '`+digests["/extra-2.0.0"]+`'`, 1)
	want = strings.Replace(want, "    revision: 7\n", "    revision: 1\n", 1)
	if got := string(mustRead(t, path)); got != want {
		t.Errorf("recipe after pin:\n%s\nwant:\n%s", got, want)
	}
	if got := server.asked(); !slices.Equal(got, []string{"/demo-2.0.0.tar.gz", "/extra-2.0.0"}) {
		t.Errorf("pin fetched %v, want the entry's two sources", got)
	}
}

func TestPinWithoutResetKeepsRevision(t *testing.T) {
	server, path, _ := pinFixture(t)

	if _, err := PinFile(t.Context(), server.Client(), path, "2.0.0", false, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mustRead(t, path)), "    revision: 7\n") {
		t.Error("pin changed the revision without being asked to")
	}
}

func TestPinIsIdempotent(t *testing.T) {
	server, path, _ := pinFixture(t)
	if _, err := PinFile(t.Context(), server.Client(), path, "1.0.0", false, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	once := mustRead(t, path)

	pinned, err := PinFile(t.Context(), server.Client(), path, "1.0.0", true, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if pinned[0].Changed {
		t.Error("pinning an already pinned source reports a change")
	}
	// Resetting the revision of a recipe that has already been pinned is the
	// only difference between the two runs.
	if got := string(mustRead(t, path)); got != strings.Replace(string(once), "revision:   4", "revision:   1", 1) {
		t.Errorf("second pin changed more than the revision:\n%s", got)
	}
}

func TestPinLeavesRecipeAloneWhenNothingChanges(t *testing.T) {
	server, path, _ := pinFixture(t)
	if _, err := PinFile(t.Context(), server.Client(), path, "1.0.0", false, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := PinFile(t.Context(), server.Client(), path, "1.0.0", false, t.TempDir()); err != nil {
		t.Fatal(err)
	}

	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("an unchanged pin rewrote the recipe: %v, %v", after, err)
	}
}

func TestPinFailuresLeaveTheRecipe(t *testing.T) {
	server, path, _ := pinFixture(t)
	original := mustRead(t, path)

	for _, test := range []struct {
		name, version, want string
		prepare             func()
	}{
		{name: "unknown version", version: "3.0.0", want: `no version "3.0.0"`},
		{name: "no version", version: "", want: "needs the version"},
		{name: "unreachable source", version: "1.0.0", want: "404", prepare: func() {
			os.WriteFile(path, []byte(strings.Replace(string(original), "demo-${version}.tar.gz", "missing-${version}", 1)), 0o644)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.prepare != nil {
				test.prepare()
			}
			before := mustRead(t, path)

			_, err := PinFile(t.Context(), server.Client(), path, test.version, true, t.TempDir())

			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("PinFile = %v, want %q", err, test.want)
			}
			if got := mustRead(t, path); string(got) != string(before) {
				t.Errorf("a failed pin changed the recipe:\n%s", got)
			}
			assertNoTemporaryFiles(t, filepath.Dir(path))
		})
	}
}

func TestPinRefusesAnEntryItCannotEditInPlace(t *testing.T) {
	server := serveSources(t, map[string][]byte{"/demo": []byte("demo")})
	for _, test := range []struct{ name, sha, want string }{
		{"no sha256 field", "", "no sha256 field"},
		{"empty value", "        sha256:\n", "expected a value"},
		{"escaped quotes", "        sha256: \"\\u0030\"\n", "cannot edit this quoted value"},
		{"block scalar", "        sha256: |\n          " + stale + "\n", "block or flow scalar"},
	} {
		t.Run(test.name, func(t *testing.T) {
			recipe := `apiVersion: extensions.katl.dev/v1alpha1
kind: Extension
name: demo
abi: katl-extension-1
versions:
  - version: "1.0.0"
    revision: 1
    sources:
      main:
        url: ` + server.URL + `/demo
` + test.sha
			path := filepath.Join(t.TempDir(), RecipeFile)
			if err := os.WriteFile(path, []byte(recipe), 0o644); err != nil {
				t.Fatal(err)
			}

			_, err := PinFile(context.Background(), server.Client(), path, "1.0.0", false, t.TempDir())

			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("PinFile = %v, want %q", err, test.want)
			}
			if got := mustRead(t, path); string(got) != recipe {
				t.Errorf("a refused pin changed the recipe:\n%s", got)
			}
		})
	}
}

func assertNoTemporaryFiles(t *testing.T, directory string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != RecipeFile {
			t.Errorf("pin left %s behind", entry.Name())
		}
	}
}
