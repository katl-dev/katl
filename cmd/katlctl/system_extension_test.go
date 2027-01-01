package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionbuild"
	"github.com/opencontainers/image-spec/specs-go"

	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestSystemExtensionInspectAndValidate(t *testing.T) {
	t.Setenv("KATLCTL_CONFIG", filepath.Join(t.TempDir(), "katlctl.yaml"))
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	layer := payloadbundle.DescribeBytes([]byte("fixture"), "systemd-sysext", "application/vnd.katl.sysext.raw.v1", "gvisor.raw")
	config := fmt.Sprintf(`{
		"apiVersion":"payload.katl.dev/v1alpha1","kind":"SystemExtensionBundle","name":"gvisor",
		"artifactKind":"katl.system-extension.v3","artifactVersion":"1","payloadVersion":"2","architecture":"x86_64",
		"supportedRuntimeInterfaces":["katl-runtime-1"],"createdAt":"2026-11-28T00:00:00Z",
		"requires":[{"kind":"abi","comparison":"equals","operand":"katl-extension-1"},
		            {"kind":"interface","name":"containerd.shim","comparison":"any-of","operand":[
		              "2", "3"
		            ]}],
		"claims":[{"kind":"containerd.runtime","name":"runsc"}],
		"payloads":[{"role":"systemd-sysext","fileName":"gvisor.raw","mediaType":"application/vnd.katl.sysext.raw.v1",
		             "sizeBytes":7,"digest":%q}]
	}`, layer.Descriptor.Digest)
	dir := t.TempDir()
	pins := make(map[string]string)
	for _, test := range []struct{ name, config string }{
		{"valid", config},
		{"unknown field", strings.Replace(config, "{", `{"unexpected":1,`, 1)},
		{"no evaluator", strings.Replace(config, `{"kind":"abi"`, `{"kind":"kernel-module","comparison":"present","operand":"wireguard"},{"kind":"abi"`, 1)},
	} {
		packed, err := payloadbundle.Export(t.Context(), dir, payloadbundle.PackRequest{
			ArtifactType: systemextensionbundle.ArtifactType, ConfigMediaType: systemextensionbundle.ConfigMediaType,
			Config: []byte(test.config), Blobs: []payloadbundle.Blob{layer},
		})
		if err != nil {
			t.Fatal(err)
		}
		pins[test.name] = packed.ManifestDigest
	}
	sbom := digest.FromString("sbom")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		suffix, ok := strings.CutPrefix(r.URL.Path, "/v2/extensions/gvisor/")
		collection, pin, split := strings.Cut(suffix, "/")
		if ok && collection == "referrers" && pin == pins["valid"] {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
			_ = json.NewEncoder(w).Encode(ocispec.Index{
				Versioned: specs.Versioned{SchemaVersion: 2},
				MediaType: ocispec.MediaTypeImageIndex,
				Manifests: []ocispec.Descriptor{
					{MediaType: ocispec.MediaTypeImageManifest, ArtifactType: extensionbuild.SBOMMediaType, Digest: sbom, Size: 1},
					{MediaType: ocispec.MediaTypeImageManifest, ArtifactType: "application/vnd.example.signature", Digest: digest.FromString("other"), Size: 1},
				},
			})
			return
		}
		id, err := digest.Parse(pin)
		if !ok || !split || err != nil || id.Algorithm() != digest.SHA256 || (collection != "manifests" && collection != "blobs") {
			http.NotFound(w, r)
			return
		}
		data, err := os.ReadFile(filepath.Join(dir, "blobs", "sha256", id.Encoded()))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		mediaType := "application/octet-stream"
		if collection == "manifests" {
			mediaType = ocispec.MediaTypeImageManifest
		}
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Docker-Content-Digest", pin)
		http.ServeContent(w, r, id.Encoded(), time.Time{}, bytes.NewReader(data))
	}))
	defer server.Close()
	originalTransport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = originalTransport })

	for _, verb := range []string{"inspect", "validate"} {
		t.Run(verb, func(t *testing.T) {
			for _, test := range []struct{ variant, output, wantError string }{
				{"valid", "text", ""},
				{"valid", "json", ""},
				{"unknown field", "text", "unknown field"},
				{"no evaluator", "text", "no evaluator"},
			} {
				t.Run(test.variant+"/"+test.output, func(t *testing.T) {
					var out bytes.Buffer
					cmd := newSystemExtensionCommand(t.Context(), &out, io.Discard)
					cmd.SetOut(io.Discard)
					cmd.SetErr(io.Discard)
					ref := strings.TrimPrefix(server.URL, "https://") + "/extensions/gvisor@" + pins[test.variant]
					cmd.SetArgs([]string{verb, ref, "--architecture", "x86_64", "--runtime-interface", "katl-runtime-1", "--output", test.output})
					err := cmd.Execute()
					if test.wantError != "" {
						if err == nil || !strings.Contains(err.Error(), test.wantError) {
							t.Fatalf("command returned %v, want %q", err, test.wantError)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if test.output == "json" {
						var report systemExtensionInspectReport
						if err := json.Unmarshal(out.Bytes(), &report); err != nil {
							t.Fatal(err)
						}
						if len(report.Bundle.Requires) != 2 || len(report.Bundle.Claims) != 1 {
							t.Fatalf("command omitted v3 manifest fields: %s", &out)
						}
						return
					}
					for _, want := range []string{
						"artifact-kind: katl.system-extension.v3\n",
						"compatibility: not evaluated; requirements are decided against a target\n",
						"claims: containerd.runtime runsc\n",
						`requires: {"kind":"interface","name":"containerd.shim","comparison":"any-of","operand":["2","3"]}` + "\n",
					} {
						if !strings.Contains(out.String(), want) {
							t.Errorf("command output missing %q:\n%s", want, &out)
						}
					}
					if got := strings.Count(out.String(), "\nrequires: "); got != 2 {
						t.Errorf("command printed %d requirements, want 2", got)
					}
					if strings.Count(out.String(), "\nsbom: ") != 1 || !strings.Contains(out.String(), "\nsbom: "+sbom.String()+"\n") {
						t.Errorf("command output does not list the one SBOM referrer:\n%s", &out)
					}
				})
			}
		})
	}
}
