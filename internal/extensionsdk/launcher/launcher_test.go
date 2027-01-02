package launcher

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionsdk"
)

const sdkDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// sdkEngine records every engine invocation and answers the inspect, info and
// run calls of a launcher.
type sdkEngine struct {
	calls    []string
	label    string
	present  bool
	rootless bool
	noPodman bool
	resolved []string
}

func (e *sdkEngine) sdk(version string) SDK {
	return SDK{
		version:   version,
		workspace: "/home/author/ws",
		uid:       1000,
		gid:       100,
		lookPath: func(name string) (string, error) {
			if name == "podman" && e.noPodman {
				return "", errors.New("missing")
			}
			return "/usr/bin/" + name, nil
		},
		resolve: func(_ context.Context, reference string) (string, error) {
			e.resolved = append(e.resolved, reference)
			return sdkDigest, nil
		},
		output: func(_ context.Context, name string, args ...string) (string, error) {
			e.calls = append(e.calls, name+" "+strings.Join(args, " "))
			switch {
			case args[0] == "info":
				if e.rootless {
					return "[name=seccomp,profile=builtin name=rootless]", nil
				}
				return "[name=seccomp,profile=builtin]", nil
			case !e.present:
				return "", errors.New("no such image")
			}
			return e.label + "\n", nil
		},
		run: func(_ context.Context, name string, args []string, _, _ io.Writer) error {
			e.calls = append(e.calls, name+" "+strings.Join(args, " "))
			if args[0] == "pull" {
				e.present = true
			}
			return nil
		},
	}
}

func TestExtensionSDKEngineArgv(t *testing.T) {
	const image = "ghcr.io/katl-dev/katl/extension-sdk@" + sdkDigest
	const inspect = `image inspect --format {{ index .Config.Labels "dev.katl.extension-sdk.contract" }} ` + image
	for _, tc := range []struct {
		name     string
		engine   *sdkEngine
		command  extensionsdk.Command
		wantLast string
	}{
		{
			name:     "podman pin",
			engine:   &sdkEngine{label: extensionsdk.ContractVersion, present: true},
			command:  extensionsdk.Command{Verb: "pin", Name: "gvisor", Version: "20261102.0", ResetRevision: true},
			wantLast: "podman run --rm --cap-drop=all --security-opt=no-new-privileges --security-opt=label=disable --userns=keep-id --volume /home/author/ws:/workspace --workdir /workspace " + image + " pin gvisor 20261102.0 --reset-revision",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := tc.engine.sdk("2026.11.9").Start(t.Context(), tc.command, &out, &out); err != nil {
				t.Fatal(err)
			}
			want := []string{"podman " + inspect, tc.wantLast}
			if strings.Join(tc.engine.calls, "\n") != strings.Join(want, "\n") {
				t.Errorf("engine calls:\n%s\nwant:\n%s", strings.Join(tc.engine.calls, "\n"), strings.Join(want, "\n"))
			}
			if got := strings.Join(tc.engine.resolved, ","); got != "ghcr.io/katl-dev/katl/extension-sdk:2026.11.9" {
				t.Errorf("resolved %q, want the tag of the caller's version", got)
			}
		})
	}
}

func TestExtensionSDKDockerUsers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rootless bool
		want     string
	}{
		{"rootful docker runs as the author", false, "--network=none --user 1000:100 --volume"},
		{"rootless docker needs no user", true, "--security-opt=label=disable --network=none --volume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &sdkEngine{label: extensionsdk.ContractVersion, present: true, rootless: tc.rootless, noPodman: true}
			sdk := engine.sdk("2026.11.9")
			sdk.workspace = workspace(t, "gvisor")
			if err := sdk.Start(t.Context(), extensionsdk.Command{Verb: "build", Name: "gvisor"}, io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			last := engine.calls[len(engine.calls)-1]
			if !strings.HasPrefix(last, "docker run --rm ") || !strings.Contains(last, tc.want) || !strings.HasSuffix(last, " build gvisor --sdk "+extensionsdk.Repository+"@"+sdkDigest) {
				t.Errorf("docker run = %q, want %q", last, tc.want)
			}
		})
	}
}

// An SDK that declares another contract may take other argv or mounts, so the
// launcher never runs it, whichever side is newer.
func TestExtensionSDKRefusesAnUnknownContract(t *testing.T) {
	for _, label := range []string{"4", "", "5.1"} {
		engine := &sdkEngine{label: label, present: true}
		err := engine.sdk("2026.11.9").Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "install the katl-extension release that matches the SDK") {
			t.Errorf("label %q: error = %v, want a contract refusal", label, err)
		}
		for _, call := range engine.calls {
			if strings.Contains(call, " run ") || strings.HasPrefix(call, "podman run") {
				t.Errorf("label %q ran the image: %q", label, call)
			}
		}
	}
}

func TestExtensionSDKPullsAnImageTheEngineLacks(t *testing.T) {
	engine := &sdkEngine{label: extensionsdk.ContractVersion}
	sdk := engine.sdk("2026.11.9-rc.1")
	sdk.workspace = t.TempDir()
	if err := sdk.Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	var verbs []string
	for _, call := range engine.calls {
		verbs = append(verbs, strings.Fields(call)[1])
	}
	if got := strings.Join(verbs, " "); got != "image pull image run" {
		t.Errorf("engine verbs = %q, want inspect, pull, inspect again, then run", got)
	}
}

func TestExtensionSDKSelection(t *testing.T) {
	const pinned = extensionsdk.Repository + "@" + sdkDigest
	engine := &sdkEngine{label: extensionsdk.ContractVersion, present: true}

	// A development build has no tag to resolve.
	if err := engine.sdk("git-1a2b3c4d").Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "--sdk") || len(engine.resolved) != 0 {
		t.Errorf("development build: error = %v, resolved %v; want a refusal naming --sdk", err, engine.resolved)
	}

	sdk := engine.sdk("git-1a2b3c4d")
	sdk.workspace = t.TempDir()
	sdk.override = pinned
	if err := sdk.Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard); err != nil || len(engine.resolved) != 0 {
		t.Errorf("override by digest: %v, resolved %v; want it used without resolution", err, engine.resolved)
	}

	sdk.override = extensionsdk.Repository + ":latest"
	if err := sdk.Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard); err == nil {
		t.Error("an override by tag was accepted; a tag can move")
	}

	engine = &sdkEngine{label: extensionsdk.ContractVersion, present: true, noPodman: true}
	missing := engine.sdk("2026.11.9")
	missing.lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	if err := missing.Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "install podman or docker") {
		t.Errorf("no engine: error = %v", err)
	}
}

// A bad image reference is the author's mistake whether or not the host has a
// container engine, so it is reported before the engine is looked up.
func TestExtensionSDKValidatesTheImageBeforeTheEngine(t *testing.T) {
	engine := &sdkEngine{label: extensionsdk.ContractVersion, present: true}
	sdk := engine.sdk("2026.11.9")
	sdk.lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	sdk.override = extensionsdk.Repository + ":2026.11.9"
	err := sdk.Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--sdk must name") {
		t.Errorf("error = %v, want the --sdk refusal on a host without an engine", err)
	}
}

// The workspace's SDK runs whatever the tool's own version, by the digest in the
// file when it has one.
func TestExtensionSDKRunsTheWorkspacePin(t *testing.T) {
	const other = "sha256:" + "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	for _, tc := range []struct {
		name, tool, content, wantImage, wantResolved string
	}{
		{"digest", "2027.3.0", "sdk: 2027.2.0@" + other, other, ""},
		{"version alone", "2027.3.0", "sdk: 2027.2.0", sdkDigest, extensionsdk.Repository + ":2027.2.0"},
		{"development tool", "git-1a2b3c4d", "sdk: 2027.2.0@" + other, other, ""},
		{"no sdk key", "2027.3.0", "targets: {}", sdkDigest, extensionsdk.Repository + ":2027.3.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &sdkEngine{label: extensionsdk.ContractVersion, present: true}
			sdk := engine.sdk(tc.tool)
			sdk.workspace = pinnedWorkspace(t, tc.content)
			if err := sdk.Start(t.Context(), extensionsdk.Command{Verb: "pin", Name: "a", Version: "1.0.0"}, io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			want := " --workdir /workspace " + extensionsdk.Repository + "@" + tc.wantImage + " pin a 1.0.0"
			if last := engine.calls[len(engine.calls)-1]; !strings.HasSuffix(last, want) {
				t.Errorf("run = %q, want suffix %q", last, want)
			}
			if got := strings.Join(engine.resolved, ","); got != tc.wantResolved {
				t.Errorf("resolved %q, want %q", got, tc.wantResolved)
			}
		})
	}
}

func TestExtensionSDKNamesTheVersionToInstall(t *testing.T) {
	engine := &sdkEngine{label: "6"}
	sdk := engine.sdk("2027.2.0")
	sdk.workspace = pinnedWorkspace(t, "sdk: 2027.4.0@"+sdkDigest)

	err := sdk.Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard)

	if err == nil || !strings.HasSuffix(err.Error(), "install katl-extension 2027.4.0") {
		t.Errorf("error = %v, want it to name 2027.4.0", err)
	}
	for _, call := range engine.calls {
		if strings.HasPrefix(call, "podman run") {
			t.Errorf("a container ran: %q", call)
		}
	}
}

func TestExtensionSDKNewWritesTheWorkspaceFile(t *testing.T) {
	const written = "apiVersion: extensions.katl.dev/v1alpha1\nkind: Workspace\nsdk: 2027.2.0@" + sdkDigest + "\n"
	for _, tc := range []struct {
		name, verb, existing, override, want string
	}{
		{name: "absent", verb: "new", want: written},
		{name: "existing", verb: "new", existing: "sdk: 2027.1.0 # mine\n", want: "sdk: 2027.1.0 # mine\n"},
		{name: "override", verb: "new", override: extensionsdk.Repository + "@" + sdkDigest},
		{name: "another command", verb: "pin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &sdkEngine{label: extensionsdk.ContractVersion, present: true}
			sdk := engine.sdk("2027.2.0")
			sdk.workspace, sdk.override = t.TempDir(), tc.override
			file := filepath.Join(sdk.workspace, extensionsdk.WorkspaceFile)
			if tc.existing != "" {
				if err := os.WriteFile(file, []byte(tc.existing), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			command := extensionsdk.Command{Verb: tc.verb, Name: "a"}
			if tc.verb == "pin" {
				command.Version = "1.0.0"
			}

			if err := sdk.Start(t.Context(), command, io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}

			got, err := os.ReadFile(file)
			if tc.want == "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("file = %q, %v; want none", got, err)
				}
				return
			}
			if string(got) != tc.want {
				t.Errorf("file = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// pinnedWorkspace is a workspace whose file holds content.
func pinnedWorkspace(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, extensionsdk.WorkspaceFile), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// workspace is a workspace that records its SDK and holds the extension name.
func workspace(t *testing.T, name string) string {
	t.Helper()
	dir := pinnedWorkspace(t, "sdk: 2026.11.9@"+sdkDigest+"\n")
	if err := os.MkdirAll(filepath.Join(dir, extensionsdk.ExtensionDirectory(name)), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A build has no network in any phase: it stages the cached sources, runs the
// recipe's script where it sees its extension's directory and the entry's
// sources, and can write only its own output, and packs in a container where no
// recipe code has run.
func TestExtensionSDKBuildIsolatesTheScript(t *testing.T) {
	const image = extensionsdk.Repository + "@" + sdkDigest
	engine := &sdkEngine{label: extensionsdk.ContractVersion, present: true}
	sdk := engine.sdk("2026.11.9")
	sdk.workspace = workspace(t, "bird")

	if err := sdk.Start(t.Context(), extensionsdk.Command{Verb: "build", Name: "bird", Version: "3.4.0"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}

	const run = "podman run --rm --cap-drop=all --security-opt=no-new-privileges --security-opt=label=disable "
	ws := sdk.workspace + ":/workspace"
	tail := " --workdir /workspace " + image + " "
	want := []string{
		run + "--network=none --userns=keep-id --volume " + ws + tail + "stage bird 3.4.0",
		run + "--network=none --userns=keep-id" +
			" --volume " + sdk.workspace + "/extensions/bird:/workspace/extensions/bird:ro" +
			" --volume " + sdk.workspace + "/_build/inputs/bird:/workspace/_build/sources:ro" +
			" --volume " + sdk.workspace + "/_build/compiled/bird:/workspace/_build/compiled/bird" + tail + "compile bird 3.4.0",
		run + "--network=none --userns=keep-id --volume " + ws + tail + "build bird 3.4.0 --sdk " + image,
	}
	if got := engine.calls[1:]; !slices.Equal(got, want) {
		t.Errorf("engine calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if info, err := os.Stat(filepath.Join(sdk.workspace, "_build", "compiled", "bird")); err != nil || !info.IsDir() {
		t.Errorf("the writable directory was not made before the engine mounts it: %v", err)
	}
}

// The engine mounts what a link points at, so a workspace that ships one would
// hand the build script a host directory to read or write.
func TestExtensionSDKBuildRefusesALinkedMount(t *testing.T) {
	for _, link := range []string{
		"_build", "_build/compiled", "_build/compiled/bird", "_build/inputs", "_build/inputs/bird",
		"extensions", "extensions/bird",
	} {
		t.Run(link, func(t *testing.T) {
			engine := &sdkEngine{label: extensionsdk.ContractVersion, present: true}
			sdk := engine.sdk("2026.11.9")
			sdk.workspace = pinnedWorkspace(t, "sdk: 2026.11.9@"+sdkDigest+"\n")
			location := filepath.Join(sdk.workspace, link)
			if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), location); err != nil {
				t.Fatal(err)
			}

			err := sdk.Start(t.Context(), extensionsdk.Command{Verb: "build", Name: "bird"}, io.Discard, io.Discard)

			if err == nil {
				t.Fatal("Start = nil, want a refusal")
			}
			for _, call := range engine.calls {
				if strings.Contains(call, " compile ") {
					t.Errorf("the script's container ran: %q", call)
				}
			}
		})
	}
}
