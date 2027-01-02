package launcher

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/extensionsdk"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/targetfacts"
)

const sdkImage = extensionsdk.Repository + "@" + sdkDigest

// releases serves the assets of published releases by name, and records every
// request.
type releases struct {
	assets    map[string][]byte
	requested []string
}

func (r *releases) RoundTrip(request *http.Request) (*http.Response, error) {
	name := path.Base(request.URL.Path)
	r.requested = append(r.requested, name)
	status, body := http.StatusOK, r.assets[name]
	if body == nil {
		status = http.StatusNotFound
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(bytes.NewReader(body)), Request: request}, nil
}

// publish adds the facts asset and upgrade image metadata of one release, and
// returns the asset's digest. runtime is the digest the image metadata names.
func (r *releases) publish(t *testing.T, version, runtime string) string {
	t.Helper()
	if r.assets == nil {
		r.assets = map[string][]byte{}
	}
	flavours := map[string]katlosimage.RuntimeTargetFacts{}
	for name, suffix := range map[string]string{"standard": "", "lts": "-lts"} {
		flavours[name] = katlosimage.RuntimeTargetFacts{
			RuntimeSHA256: strings.Repeat("b", 64),
			Facts: targetfacts.Facts{
				SchemaVersion: 2, Architecture: "x86_64",
				Kernel: targetfacts.Kernel{Release: "6.12.0", Flavour: name},
			},
		}
		image := "katlos" + suffix + "-upgrade-" + version + "-x86_64.squashfs"
		metadata, err := json.Marshal(katlosimage.ArtifactMetadata{
			APIVersion: katlosimage.APIVersion, Kind: katlosimage.ArtifactMetadataKind, ImageRole: katlosimage.RoleUpgrade,
			Format: katlosimage.FormatSquashFS, Version: version, BuildID: "1", Architecture: "x86_64", Flavour: name,
			RuntimeInterface: "katl-runtime-1", Path: image, SizeBytes: 1, SHA256: strings.Repeat("a", 64),
			ChecksumPath: image + ".sha256", EmbeddedIndexPath: "index.json", CreatedAt: "2027-01-01T00:00:00Z",
			ExtensionRelease: &extensionrelease.Manifest{Target: extensionrelease.Target{
				Version: version, Architecture: "x86_64", Flavour: name, RuntimeInterface: "katl-runtime-1",
				Kernel: kernelmodule.Target{Release: "6.12.0", RuntimeSHA256: runtime},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		r.assets[image+".json"] = metadata
	}
	document, err := katlosimage.NewReleaseTargetFacts(version, flavours)
	if err != nil {
		t.Fatal(err)
	}
	data, err := document.Encode()
	if err != nil {
		t.Fatal(err)
	}
	r.assets[katlosimage.ReleaseTargetFactsName(version)] = data
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func fetchSDK(t *testing.T, engine *sdkEngine, published *releases, workspaceFile string) SDK {
	t.Helper()
	sdk := engine.sdk("2027.2.0")
	sdk.workspace = workspace(t, "demo")
	if err := os.WriteFile(filepath.Join(sdk.workspace, "extensions", "demo", "recipe.yaml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sdk.workspace, extensionsdk.WorkspaceFile)
	if workspaceFile == "" {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	} else if err := os.WriteFile(file, []byte(workspaceFile), 0o644); err != nil {
		t.Fatal(err)
	}
	sdk.client = &http.Client{Transport: published}
	return sdk
}

func readWorkspaceFile(t *testing.T, sdk SDK) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(sdk.workspace, extensionsdk.WorkspaceFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestFetchRecordsMissingDigestsInPlace(t *testing.T) {
	published := &releases{}
	oldest := published.publish(t, "2027.1.0", strings.Repeat("b", 64))
	newest := published.publish(t, "2027.2.0", strings.Repeat("b", 64))
	engine := &sdkEngine{label: extensionsdk.ContractVersion}
	const before = `# pinned by the team
targets:
  newest: "v2027.2.0"   # Renovate bumps this
  oldest: v2027.1.0
kind: Workspace
sdk: 2027.2.0
extra: {kept: yes}
`
	sdk := fetchSDK(t, engine, published, before)

	if err := sdk.Fetch(t.Context(), "", io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}

	want := strings.NewReplacer(
		`"v2027.2.0"`, `"v2027.2.0@`+newest+`"`,
		"oldest: v2027.1.0", "oldest: v2027.1.0@"+oldest,
		"sdk: 2027.2.0", "sdk: 2027.2.0@"+sdkDigest,
	).Replace(before)
	if got := readWorkspaceFile(t, sdk); got != want {
		t.Errorf("workspace file:\n%s\nwant:\n%s", got, want)
	}
	for _, digest := range []string{oldest, newest} {
		if _, err := os.Stat(filepath.Join(sdk.workspace, "_build", "targets", strings.TrimPrefix(digest, "sha256:")+".json")); err != nil {
			t.Errorf("facts are not cached: %v", err)
		}
	}
	for _, name := range published.requested {
		if strings.HasSuffix(name, ".squashfs") {
			t.Errorf("downloaded the image %s", name)
		}
	}
	last := engine.calls[len(engine.calls)-1]
	if !strings.HasSuffix(last, " "+sdkImage+" fetch demo") || strings.Contains(last, "--network=none") {
		t.Errorf("source fetch = %q, want a run with network", last)
	}
	if err := sdk.Fetch(t.Context(), "", io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := readWorkspaceFile(t, sdk); got != want {
		t.Errorf("a repeated fetch changed the file:\n%s", got)
	}
}

func TestFetchRefusesWhatItCannotVouchFor(t *testing.T) {
	other := "sha256:" + strings.Repeat("1", 64)
	for _, tc := range []struct {
		name          string
		runtime       string
		workspaceFile string
		want          string
	}{
		{"facts of another runtime", strings.Repeat("c", 64), "sdk: 2027.2.0\ntargets:\n  newest: v2027.2.0\n", "does not match the image"},
		{"facts other than the recorded ones", strings.Repeat("b", 64), "sdk: 2027.2.0\ntargets:\n  newest: v2027.2.0@" + other + "\n", "targets.newest records " + other},
		{"release without facts", strings.Repeat("b", 64), "sdk: 2027.2.0\ntargets:\n  newest: v2027.1.3\n", "publishes no target facts"},
		{"digest of another SDK version", strings.Repeat("b", 64), "sdk: 2027.2.0@" + other + "\ntargets:\n  newest: v2027.2.0\n", "but the tag 2027.2.0 names " + sdkDigest},
		{"no sdk to write a digest beside", strings.Repeat("b", 64), "targets:\n  newest: v2027.2.0\n", "add `sdk: 2027.2.0`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			published := &releases{}
			published.publish(t, "2027.2.0", tc.runtime)
			sdk := fetchSDK(t, &sdkEngine{label: extensionsdk.ContractVersion}, published, tc.workspaceFile)

			err := sdk.Fetch(t.Context(), "", io.Discard, io.Discard)

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Fetch = %v, want %q", err, tc.want)
			}
			if got := readWorkspaceFile(t, sdk); got != tc.workspaceFile {
				t.Errorf("workspace file changed:\n%s", got)
			}
			if cached, _ := filepath.Glob(filepath.Join(sdk.workspace, "_build", "targets", "*")); len(cached) != 0 {
				t.Errorf("cached refused facts: %v", cached)
			}
		})
	}
}

func TestFetchWithAnSDKOverrideWritesNothing(t *testing.T) {
	published := &releases{}
	published.publish(t, "2027.2.0", strings.Repeat("b", 64))
	const before = "sdk: 2027.2.0\ntargets:\n  newest: v2027.2.0\n"
	engine := &sdkEngine{label: extensionsdk.ContractVersion}
	sdk := fetchSDK(t, engine, published, before)
	sdk.override = sdkImage

	if err := sdk.Fetch(t.Context(), "demo", io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}

	if got := readWorkspaceFile(t, sdk); got != before || len(engine.resolved) != 0 {
		t.Errorf("workspace file = %q, resolved %v; want neither touched", got, engine.resolved)
	}
}

// build and test make no request and start no container with network.
func TestBuildAndTestAreOffline(t *testing.T) {
	const recorded = "sdk: 2027.2.0@" + sdkDigest + "\ntargets:\n  newest: v2027.2.0@" + sdkDigest + "\n"
	for _, verb := range []string{"build", "test"} {
		engine := &sdkEngine{label: extensionsdk.ContractVersion, present: true}
		sdk := fetchSDK(t, engine, &releases{}, recorded)

		if err := sdk.Start(t.Context(), extensionsdk.Command{Verb: verb, Name: "demo"}, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}

		if len(engine.resolved) != 0 {
			t.Errorf("%s resolved %v", verb, engine.resolved)
		}
		runs := 0
		for _, call := range engine.calls {
			if strings.HasPrefix(call, "podman run ") {
				runs++
				if !strings.Contains(call, " --network=none ") {
					t.Errorf("%s ran with network: %s", verb, call)
				}
			}
		}
		if runs == 0 {
			t.Errorf("%s ran nothing", verb)
		}
	}
}

func TestBuildAndTestRefuseWhatFetchHasNotLeft(t *testing.T) {
	pinned := "sdk: 2027.2.0@" + sdkDigest + "\n"
	for _, tc := range []struct {
		name          string
		workspaceFile string
		present       bool
		want          string
	}{
		{"no workspace file", "", true, "names no sdk"},
		{"sdk without digest", "sdk: 2027.2.0\n", true, "sdk 2027.2.0 has no digest"},
		{"target without digest", pinned + "targets:\n  oldest: v2027.1.0\n", true, "targets.oldest v2027.1.0 has no digest"},
		{"SDK not present", pinned, false, "is not present"},
	} {
		for _, verb := range []string{"build", "test"} {
			engine := &sdkEngine{label: extensionsdk.ContractVersion, present: tc.present}
			sdk := fetchSDK(t, engine, &releases{}, tc.workspaceFile)

			err := sdk.Start(t.Context(), extensionsdk.Command{Verb: verb, Name: "demo"}, io.Discard, io.Discard)

			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "katl-extension fetch") {
				t.Errorf("%s with %s = %v, want %q naming fetch", verb, tc.name, err, tc.want)
			}
			if len(engine.resolved) != 0 {
				t.Errorf("%s with %s resolved %v", verb, tc.name, engine.resolved)
			}
			for _, call := range engine.calls {
				if strings.HasPrefix(call, "podman pull") || strings.HasPrefix(call, "podman run") {
					t.Errorf("%s with %s made the call %q", verb, tc.name, call)
				}
			}
		}
	}
}
