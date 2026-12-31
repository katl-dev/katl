package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/katl-dev/katl/internal/extensionsdk"
)

const sdkDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// The author commands refuse a bad name before any container starts, with the
// same validation the SDK applies.
func TestSystemExtensionAuthorCommandsRefuseAPathName(t *testing.T) {
	t.Setenv("KATLCTL_CONFIG", t.TempDir()+"/katlctl.yaml")
	for _, args := range [][]string{
		{"system-extension", "build", "../demo"},
		{"system-extension", "new", "a/b"},
		{"system-extension", "pin", "../demo", "1.0.0"},
		{"system-extension", "test", "../demo"},
	} {
		var out bytes.Buffer
		if err := run(t.Context(), args, &out, &out); err == nil || !strings.Contains(err.Error(), "must be a name, not a path") {
			t.Errorf("%v = %v, want a refusal", args, err)
		}
	}
}

// --sdk is consumed by katlctl and never reaches the SDK's argv, and only
// a digest of the SDK repository is accepted, whatever the command.
func TestSystemExtensionSDKFlag(t *testing.T) {
	t.Setenv("KATLCTL_CONFIG", t.TempDir()+"/katlctl.yaml")
	for _, verb := range []string{"new", "pin", "build", "test"} {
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

// fakePodman puts a podman on PATH that declares the current contract, records
// the argv of each call and ends a run with the shell command onRun. It returns
// the file that holds the calls.
func fakePodman(t *testing.T, onRun string) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >>'%s'\nif [ \"$1\" = run ]; then %s; fi\necho %s\n", calls, onRun, extensionsdk.ContractVersion)
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

// authorWorkspace makes a fresh directory the current one, as for an author.
func authorWorkspace(t *testing.T) string {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("KATLCTL_CONFIG", t.TempDir()+"/katlctl.yaml")
	workspace, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return workspace
}

// The SDK sees the --target file only as a read-only mount: its host path never
// reaches the SDK's argv.
func TestSystemExtensionTestMountsTheTarget(t *testing.T) {
	workspace := authorWorkspace(t)
	calls := fakePodman(t, "exit 0")
	if err := os.WriteFile("katlos.squashfs", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const image = extensionsdk.Repository + "@" + sdkDigest

	var out bytes.Buffer
	args := []string{"system-extension", "test", "demo", "1.0.0", "--target", "katlos.squashfs", "--output", "json", "--sdk", image}
	if err := run(t.Context(), args, &out, &out); err != nil {
		t.Fatal(err)
	}

	recorded, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	want := "--volume " + workspace + ":/workspace --volume " + filepath.Join(workspace, "katlos.squashfs") + ":/target:ro --workdir /workspace " +
		image + " test demo 1.0.0 --output json\n"
	if !strings.HasSuffix(string(recorded), want) {
		t.Errorf("engine calls:\n%s\nwant the run to end:\n%s", recorded, want)
	}
}

func TestSystemExtensionAuthorCommandsReportTheExit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		onRun string
		args  []string
		want  string
	}{
		{"failed test", "exit 1", []string{"test", "demo", "--target", "katlos.squashfs"}, "extension SDK test exited with status 1"},
		{"engine status", "exit 125", []string{"build", "demo"}, "extension SDK build exited with status 125"},
		{"killed engine", "kill -KILL $$", []string{"build", "demo"}, "signal: killed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authorWorkspace(t)
			fakePodman(t, tc.onRun)
			if err := os.WriteFile("katlos.squashfs", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			args := append([]string{"system-extension"}, tc.args...)
			args = append(args, "--sdk", extensionsdk.Repository+"@"+sdkDigest)
			if err := run(t.Context(), args, &out, &out); err == nil || err.Error() != tc.want {
				t.Errorf("%v = %v, want %q", tc.args, err, tc.want)
			}
		})
	}
}

func TestSystemExtensionTestRefusesATargetBeforeTheEngine(t *testing.T) {
	authorWorkspace(t)
	calls := fakePodman(t, "exit 0")
	if err := os.Mkdir("directory", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo("pipe", 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"", "missing.squashfs", "directory", "pipe"} {
		args := []string{"system-extension", "test", "demo", "--sdk", extensionsdk.Repository + "@" + sdkDigest}
		if target != "" {
			args = append(args, "--target", target)
		}
		var out bytes.Buffer
		err := run(t.Context(), args, &out, &out)
		if err == nil || !strings.Contains(err.Error(), "--target must name a readable KatlOS install or upgrade image file") {
			t.Errorf("--target %q = %v, want a refusal", target, err)
		}
	}
	if recorded, err := os.ReadFile(calls); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("engine calls = %q, %v; want none", recorded, err)
	}
}
