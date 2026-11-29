package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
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

func (e *sdkEngine) sdk(version string) extensionSDK {
	return extensionSDK{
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
			engine:   &sdkEngine{label: "1", present: true},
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
				t.Errorf("resolved %q, want the tag of katlctl's own version", got)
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
		{"rootful docker runs as the author", false, "--user 1000:100 --volume"},
		{"rootless docker needs no user", true, "--security-opt=label=disable --volume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &sdkEngine{label: "1", present: true, rootless: tc.rootless, noPodman: true}
			if err := engine.sdk("2026.11.9").Start(t.Context(), extensionsdk.Command{Verb: "build", Name: "gvisor"}, io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			last := engine.calls[len(engine.calls)-1]
			if !strings.HasPrefix(last, "docker run --rm ") || !strings.Contains(last, tc.want) || !strings.HasSuffix(last, " build gvisor") {
				t.Errorf("docker run = %q, want %q", last, tc.want)
			}
		})
	}
}

// An SDK that declares another contract may take other argv or mounts, so the
// launcher never runs it, whichever side is newer.
func TestExtensionSDKRefusesAnUnknownContract(t *testing.T) {
	for _, label := range []string{"2", "", "1.1"} {
		engine := &sdkEngine{label: label, present: true}
		err := engine.sdk("2026.11.9").Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "install the katlctl release that matches the SDK") {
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
	engine := &sdkEngine{label: "1"}
	if err := engine.sdk("2026.11.9-rc.1").Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard); err != nil {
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
	engine := &sdkEngine{label: "1", present: true}

	// A development build has no tag to resolve.
	if err := engine.sdk("git-1a2b3c4d").Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "--sdk") || len(engine.resolved) != 0 {
		t.Errorf("development build: error = %v, resolved %v; want a refusal naming --sdk", err, engine.resolved)
	}

	sdk := engine.sdk("git-1a2b3c4d")
	sdk.override = pinned
	if err := sdk.Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard); err != nil || len(engine.resolved) != 0 {
		t.Errorf("override by digest: %v, resolved %v; want it used without resolution", err, engine.resolved)
	}

	sdk.override = extensionsdk.Repository + ":latest"
	if err := sdk.Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard); err == nil {
		t.Error("an override by tag was accepted; a tag can move")
	}

	engine = &sdkEngine{label: "1", present: true, noPodman: true}
	missing := engine.sdk("2026.11.9")
	missing.lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	if err := missing.Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "install podman or docker") {
		t.Errorf("no engine: error = %v", err)
	}
}

// The author commands refuse a bad name before any container starts, with the
// same validation the SDK applies.
func TestSystemExtensionAuthorCommandsRefuseAPathName(t *testing.T) {
	t.Setenv("KATLCTL_CONFIG", t.TempDir()+"/katlctl.yaml")
	for _, args := range [][]string{
		{"system-extension", "build", "../demo"},
		{"system-extension", "new", "a/b"},
		{"system-extension", "pin", "../demo", "1.0.0"},
	} {
		var out bytes.Buffer
		if err := run(t.Context(), args, &out, &out); err == nil || !strings.Contains(err.Error(), "must be a name, not a path") {
			t.Errorf("%v = %v, want a refusal", args, err)
		}
	}
}

// --sdk is consumed by katlctl: the SDK's argv stays the v1 contract, and only
// a digest of the SDK repository is accepted, whatever the command.
func TestSystemExtensionSDKFlag(t *testing.T) {
	t.Setenv("KATLCTL_CONFIG", t.TempDir()+"/katlctl.yaml")
	for _, verb := range []string{"new", "pin", "build"} {
		var out bytes.Buffer
		if err := run(t.Context(), []string{"system-extension", verb, "--help"}, &out, &out); err != nil || !strings.Contains(out.String(), "--sdk") {
			t.Errorf("%s --help = %q, %v; want the --sdk flag", verb, out.String(), err)
		}
	}
	for _, bad := range []string{
		extensionsdk.Repository + ":2026.11.9",
		extensionsdk.Repository + "@sha256:abc",
		"example.test/other/image@" + sdkDigest,
	} {
		var out bytes.Buffer
		args := []string{"system-extension", "new", "demo", "--sdk", bad}
		if err := run(t.Context(), args, &out, &out); err == nil || !strings.Contains(err.Error(), "--sdk must name") {
			// no engine is needed: the reference is refused before any engine call
			t.Errorf("--sdk %q = %v, want a refusal", bad, err)
		}
	}
}

// A bad image reference is the author's mistake whether or not the host has a
// container engine, so it is reported before the engine is looked up.
func TestExtensionSDKValidatesTheImageBeforeTheEngine(t *testing.T) {
	engine := &sdkEngine{label: "1", present: true}
	sdk := engine.sdk("2026.11.9")
	sdk.lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	sdk.override = extensionsdk.Repository + ":2026.11.9"
	err := sdk.Start(t.Context(), extensionsdk.Command{Verb: "new", Name: "a"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--sdk must name") {
		t.Errorf("error = %v, want the --sdk refusal on a host without an engine", err)
	}
}
