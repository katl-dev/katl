package extensionsdk

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/workstationtest"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// registry stores what is pushed to any repository and serves it back by tag or
// digest.
func registry(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	objects := map[string][]byte{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_, last, _ := strings.Cut(r.URL.Path, "/demo/")
		switch {
		case r.Method == http.MethodPost && last == "blobs/uploads/":
			w.Header().Set("Location", r.URL.Path+"u")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut && last == "blobs/uploads/u":
			data, _ := io.ReadAll(r.Body)
			objects[r.URL.Query().Get("digest")] = data
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && strings.HasPrefix(last, "manifests/"):
			data, _ := io.ReadAll(r.Body)
			pin := digest.FromBytes(data).String()
			objects[pin] = data
			objects[last] = data
			w.Header().Set("Docker-Content-Digest", pin)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet || r.Method == http.MethodHead:
			data, ok := objects[last]
			if !ok {
				data, ok = objects[strings.TrimPrefix(strings.TrimPrefix(last, "manifests/"), "blobs/")]
			}
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", digest.FromBytes(data).String())
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(data)
			}
		default:
			t.Errorf("unexpected registry request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestPublish(t *testing.T) {
	workstationtest.Tool(t, "mkfs.erofs")
	scaffold(t)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	server := registry(t)
	repository := strings.TrimPrefix(server.URL, "https://") + "/extensions/demo"
	request := PublishRequest{Name: "demo", Repository: repository, Client: server.Client()}

	if _, err := Publish(t.Context(), request); err == nil || !strings.Contains(err.Error(), "run katlctl system-extension build demo first") {
		t.Fatalf("publish before build = %v, want the build command", err)
	}
	for _, args := range [][]string{{"pin", "demo", "1.0.0"}, {"fetch", "demo"}, {"build", "demo"}} {
		if output, err := runCommand(t, args...); err != nil {
			t.Fatalf("%v = %q, %v", args, output, err)
		}
	}

	published, err := Publish(t.Context(), request)
	if err != nil || published.Existing || published.Reference != repository+":1.0.0-katl.1" {
		t.Fatalf("publish = %+v, %v", published, err)
	}
	// The printed reference resolves in the registry to the bundle that was built.
	fetched, err := payloadbundle.Fetch(t.Context(), payloadbundle.FetchRequest{
		Reference:       published.Reference + "@" + published.ManifestDigest,
		ArtifactType:    systemextensionbundle.ArtifactType,
		ConfigMediaType: systemextensionbundle.ConfigMediaType,
		Client:          server.Client(),
	})
	if err != nil || fetched.ManifestDigest != published.ManifestDigest {
		t.Fatalf("fetch the published reference = %s, %v", fetched.ManifestDigest, err)
	}
	if again, err := Publish(t.Context(), request); err != nil || !again.Existing || again.ManifestDigest != published.ManifestDigest {
		t.Fatalf("repeated publish = %+v, %v", again, err)
	}

	// Changed content under the same revision would change what the tag means.
	extra := filepath.Join("extensions", "demo", "rootfs", "usr", "lib", "systemd", "system", "extra.service")
	if err := os.WriteFile(extra, []byte("[Service]\nExecStart=/opt/katl/demo/bin/demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := runCommand(t, "build", "demo"); err != nil {
		t.Fatalf("rebuild = %q, %v", output, err)
	}
	if _, err := Publish(t.Context(), request); err == nil || !strings.Contains(err.Error(), "refusing to replace") || !strings.Contains(err.Error(), "raise the revision") {
		t.Fatalf("publish over a used tag = %v, want a refusal", err)
	}

	request.Repository = repository + ":latest"
	if _, err := Publish(t.Context(), request); err == nil || !strings.Contains(err.Error(), "without a tag or digest") {
		t.Fatalf("publish to a tagged reference = %v, want a refusal", err)
	}
}
