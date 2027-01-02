package extensionsdk

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/distribution/reference"
	"github.com/katl-dev/katl/internal/extensionbuild"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/workstationtest"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// fakeRegistry stores what is pushed to any repository named demo and serves it
// back by tag or digest. It has no referrers API, like ghcr.io.
type fakeRegistry struct {
	server *httptest.Server
	mu     sync.Mutex
	// objects are blobs and manifests, by digest and by manifests/TAG.
	objects map[string]storedObject
	// refuse answers a request with 403 when it returns true.
	refuse func(method, path string, body []byte) bool
}

type storedObject struct {
	mediaType string
	data      []byte
}

func registry(t *testing.T) *fakeRegistry {
	t.Helper()
	f := &fakeRegistry{objects: map[string]storedObject{}}
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_, last, _ := strings.Cut(r.URL.Path, "/demo/")
		var body []byte
		if r.Method == http.MethodPut {
			body, _ = io.ReadAll(r.Body)
		}
		if f.refuse != nil && f.refuse(r.Method, last, body) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch {
		case r.Method == http.MethodPost && last == "blobs/uploads/":
			w.Header().Set("Location", r.URL.Path+"u")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut && last == "blobs/uploads/u":
			// A publication that gives up cancels its other uploads, which can
			// arrive cut short after the next one starts.
			pin := r.URL.Query().Get("digest")
			if digest.FromBytes(body).String() != pin {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.objects[pin] = storedObject{data: body}
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && strings.HasPrefix(last, "manifests/"):
			pin := digest.FromBytes(body).String()
			object := storedObject{mediaType: r.Header.Get("Content-Type"), data: body}
			f.objects[pin], f.objects[last] = object, object
			w.Header().Set("Docker-Content-Digest", pin)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && last == "tags/list":
			tags := f.tags()
			if len(tags) == 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"tags": tags})
		case r.Method == http.MethodGet && strings.HasPrefix(last, "referrers/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet || r.Method == http.MethodHead:
			object, ok := f.objects[last]
			if !ok {
				object, ok = f.objects[strings.TrimPrefix(strings.TrimPrefix(last, "manifests/"), "blobs/")]
			}
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", object.mediaType)
			w.Header().Set("Docker-Content-Digest", digest.FromBytes(object.data).String())
			w.Header().Set("Content-Length", fmt.Sprint(len(object.data)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(object.data)
			}
		default:
			t.Errorf("unexpected registry request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

// tags lists what manifests were pushed under. The caller holds mu.
func (f *fakeRegistry) tags() []string {
	var tags []string
	for name := range f.objects {
		if tag, ok := strings.CutPrefix(name, "manifests/"); ok && !strings.HasPrefix(tag, "sha256:") {
			tags = append(tags, tag)
		}
	}
	slices.Sort(tags)
	return tags
}

func (f *fakeRegistry) published() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tags()
}

// builtWorkspace is a fresh workspace with the demo extension built, and a
// request that publishes it to registry.
func builtWorkspace(t *testing.T, registry *fakeRegistry) PublishRequest {
	t.Helper()
	workstationtest.Tool(t, "mkfs.erofs")
	scaffold(t)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	for _, args := range [][]string{{"pin", "demo", "1.0.0"}, {"fetch", "demo"}, {"build", "demo"}} {
		if output, err := runCommand(t, args...); err != nil {
			t.Fatalf("%v = %q, %v", args, output, err)
		}
	}
	return PublishRequest{
		Name:       "demo",
		Repository: strings.TrimPrefix(registry.server.URL, "https://") + "/extensions/demo",
		Client:     registry.server.Client(),
	}
}

func referrers(t *testing.T, request PublishRequest, manifestDigest string) []ocispec.Descriptor {
	t.Helper()
	repository, err := payloadbundle.NewRepository(request.Repository, request.Client, false)
	if err != nil {
		t.Fatal(err)
	}
	found, err := payloadbundle.ListReferrers(t.Context(), repository, digest.Digest(manifestDigest), systemextensionbundle.SBOMMediaType, 8)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func addUnit(t *testing.T) {
	t.Helper()
	extra := filepath.Join("extensions", "demo", "rootfs", "usr", "lib", "systemd", "system", "extra.service")
	if err := os.WriteFile(extra, []byte("[Service]\nExecStart=/opt/katl/demo/bin/demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPublish(t *testing.T) {
	server := registry(t)
	request := builtWorkspace(t, server)

	published, err := Publish(t.Context(), request)
	if err != nil || published.Existing || published.Reference != request.Repository+":1.0.0-katl.1" {
		t.Fatalf("publish = %+v, %v", published, err)
	}
	// The printed reference resolves in the registry to the bundle that was
	// built, and its SBOM is listed with it.
	fetched, err := payloadbundle.Fetch(t.Context(), payloadbundle.FetchRequest{
		Reference:       published.Reference + "@" + published.ManifestDigest,
		ArtifactType:    systemextensionbundle.ArtifactType,
		ConfigMediaType: systemextensionbundle.ConfigMediaType,
		Client:          request.Client,
	})
	if err != nil || fetched.ManifestDigest != published.ManifestDigest {
		t.Fatalf("fetch the published reference = %s, %v", fetched.ManifestDigest, err)
	}
	if found := referrers(t, request, published.ManifestDigest); len(found) != 1 {
		t.Fatalf("SBOM referrers = %v, want one", found)
	}
	if again, err := Publish(t.Context(), request); err != nil || !again.Existing || again.ManifestDigest != published.ManifestDigest || again.PublishedSDK != "" {
		t.Fatalf("repeated publish = %+v, %v", again, err)
	}

	// Another SDK gives another manifest of the same inputs: the tag stays.
	other := Repository + "@sha256:" + strings.Repeat("1", 64)
	command, err := Parse([]string{"build", "demo", "--sdk", other})
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), command, io.Discard); err != nil {
		t.Fatal(err)
	}
	again, err := Publish(t.Context(), request)
	if err != nil || !again.Existing || again.ManifestDigest != published.ManifestDigest || again.PublishedSDK != testSDK || again.BuiltSDK != other {
		t.Fatalf("publish of another SDK's build = %+v, %v", again, err)
	}

	// An unchanged tag needs no layout.
	if err := os.RemoveAll("_build"); err != nil {
		t.Fatal(err)
	}
	if again, err := Publish(t.Context(), request); err != nil || !again.Existing {
		t.Fatalf("publish without a layout = %+v, %v", again, err)
	}

	// Changed inputs under the same revision would change what the tag means,
	// whether or not they were built.
	addUnit(t)
	if _, err := Publish(t.Context(), request); err == nil || !strings.Contains(err.Error(), "published with other inputs; raise the revision") {
		t.Fatalf("publish over a used tag = %v, want a refusal", err)
	}

	request.Repository += ":latest"
	if _, err := Publish(t.Context(), request); err == nil || !strings.Contains(err.Error(), "without a tag or digest") {
		t.Fatalf("publish to a tagged reference = %v, want a refusal", err)
	}
}

func TestPublishRefusesAMissingOrStaleLayout(t *testing.T) {
	server := registry(t)
	request := builtWorkspace(t, server)

	addUnit(t)
	if _, err := Publish(t.Context(), request); err == nil || !strings.Contains(err.Error(), "is not of the current") || !strings.Contains(err.Error(), "katl-extension build demo") {
		t.Fatalf("publish of a stale layout = %v, want the build command", err)
	}
	if err := os.RemoveAll("_build"); err != nil {
		t.Fatal(err)
	}
	if _, err := Publish(t.Context(), request); err == nil || !strings.Contains(err.Error(), "run katl-extension build demo first") {
		t.Fatalf("publish before build = %v, want the build command", err)
	}
	if tags := server.published(); len(tags) != 0 {
		t.Errorf("refused publications left %v", tags)
	}
}

// A publication that stops anywhere leaves no build tag, and repeating it
// completes it.
func TestPublishWritesTheTagLast(t *testing.T) {
	const tag = "1.0.0-katl.1"
	for _, test := range []struct {
		name   string
		refuse func(method, path string, body []byte) bool
	}{
		{"blobs", func(method, path string, _ []byte) bool {
			return method == http.MethodPut && path == "blobs/uploads/u"
		}},
		{"bundle", func(method, path string, _ []byte) bool {
			return method == http.MethodPut && strings.HasPrefix(path, "manifests/manifest-sha256-")
		}},
		{"SBOM", func(method, path string, body []byte) bool {
			return method == http.MethodPut && strings.HasPrefix(path, "manifests/sha256:") && bytes.Contains(body, []byte(`"subject"`))
		}},
		{"SBOM listing", func(method, path string, _ []byte) bool {
			return method == http.MethodPut && strings.HasPrefix(path, "manifests/sha256-")
		}},
		{"tag", func(method, path string, _ []byte) bool {
			return method == http.MethodPut && path == "manifests/"+tag
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := registry(t)
			request := builtWorkspace(t, server)
			refused := false
			server.refuse = func(method, path string, body []byte) bool {
				stop := test.refuse(method, path, body)
				refused = refused || stop
				return stop
			}

			if published, err := Publish(t.Context(), request); err == nil || !refused {
				t.Fatalf("publish = %+v, %v; refused %v", published, err, refused)
			}
			if slices.Contains(server.published(), tag) {
				t.Fatalf("a failed publication left the tag: %v", server.published())
			}

			server.mu.Lock()
			server.refuse = nil
			server.mu.Unlock()
			published, err := Publish(t.Context(), request)
			if err != nil {
				t.Fatalf("repeated publish = %v", err)
			}
			if found := referrers(t, request, published.ManifestDigest); len(found) != 1 || !slices.Contains(server.published(), tag) {
				t.Errorf("tags %v, SBOM referrers %v", server.published(), found)
			}
		})
	}
}

func TestPublishRefusesARepositoryOfOtherContent(t *testing.T) {
	t.Run("legacy bundles", func(t *testing.T) {
		server := registry(t)
		request := builtWorkspace(t, server)
		image := filepath.Join(t.TempDir(), "routing.raw")
		if err := os.WriteFile(image, []byte("sysext"), 0o644); err != nil {
			t.Fatal(err)
		}
		built, err := systemextensionbundle.Build(systemextensionbundle.BuildRequest{
			Name: "routing", ArtifactVersion: "v1", PayloadVersion: "v1", Architecture: "x86_64",
			SupportedRuntimeInterfaces: []string{"katl-runtime-1"}, CreatedAt: time.Unix(0, 0).UTC(),
			Payloads: []systemextensionbundle.Input{{Path: image, Role: systemextensionbundle.SysextRole, FileName: "routing.raw"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := payloadbundle.Publish(t.Context(), payloadbundle.PublishRequest{
			Reference: request.Repository + ":v1", ArtifactType: systemextensionbundle.ArtifactType,
			ConfigMediaType: systemextensionbundle.ConfigMediaType, Config: built.Manifest, Blobs: built.Blobs,
			Client: request.Client,
		}); err != nil {
			t.Fatal(err)
		}
		before := server.published()

		if _, err := Publish(t.Context(), request); err == nil || !strings.Contains(err.Error(), "holds katl.system-extension.v1 bundles; publish v3 bundles to another repository") {
			t.Fatalf("publish beside legacy bundles = %v, want a refusal", err)
		}
		if after := server.published(); !slices.Equal(before, after) {
			t.Errorf("a refused publication changed the tags from %v to %v", before, after)
		}
	})
	t.Run("a tag without a record", func(t *testing.T) {
		server := registry(t)
		request := builtWorkspace(t, server)
		published, err := Publish(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		server.mu.Lock()
		object := server.objects[published.ManifestDigest]
		object.data = bytes.ReplaceAll(object.data, []byte(extensionbuild.FingerprintAnnotation), []byte("dev.example.other"))
		server.objects["manifests/1.0.0-katl.1"] = object
		server.objects[digest.FromBytes(object.data).String()] = object
		server.mu.Unlock()

		if _, err := Publish(t.Context(), request); err == nil || !strings.Contains(err.Error(), "records no comparable fingerprint; raise the revision") {
			t.Fatalf("publish over an unrecorded tag = %v, want a refusal", err)
		}
	})
	t.Run("tags that cannot be listed", func(t *testing.T) {
		server := registry(t)
		request := builtWorkspace(t, server)
		server.refuse = func(_, path string, _ []byte) bool { return path == "tags/list" }

		if _, err := Publish(t.Context(), request); err == nil || !strings.Contains(err.Error(), "list the tags") {
			t.Fatalf("publish with the tags denied = %v, want a failure", err)
		}
		if tags := server.published(); len(tags) != 0 {
			t.Errorf("a refused publication left %v", tags)
		}
	})
}

func TestPublishLimitsKatlsNamespace(t *testing.T) {
	for repository, allowed := range map[string]bool{
		"ghcr.io/katl-dev/extensions/bird":                   true,
		"ghcr.io/katl-dev/extensions-test/katl-journey":      true,
		"ghcr.io/someone/katl-dev/bird":                      true,
		"registry.example/katl-dev/bird":                     true,
		"ghcr.io/katl-dev/bird":                              false,
		"ghcr.io/katl-dev/katl/extensions/bird":              false,
		"ghcr.io/katl-dev/extensions":                        false,
		"ghcr.io/katl-dev/extensions-test/bird":              false,
		"ghcr.io/katl-dev/extensions-test/katl-journey/more": false,
		"ghcr.io:443/katl-dev/bird":                          false,
		"GHCR.io/katl-dev/bird":                              false,
	} {
		named, err := reference.ParseNamed(repository)
		if err != nil {
			t.Fatalf("%s: %v", repository, err)
		}
		if err := allowedRepository(named); (err == nil) != allowed {
			t.Errorf("%s = %v, want allowed %v", repository, err, allowed)
		}
	}
}
