package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/clidocs"
)

// The tool is for authors. status, inspect and validate serve an operator and
// stay in katlctl.
func TestCommandsAreTheAuthorCommands(t *testing.T) {
	var got []string
	for _, command := range newCommand(t.Context(), io.Discard, io.Discard).Commands() {
		got = append(got, command.Name())
	}
	slices.Sort(got)
	want := []string{"build", "fetch", "new", "pin", "publish", "test", "version"}
	if !slices.Equal(got, want) {
		t.Errorf("commands = %v, want %v", got, want)
	}
}

// A development build has no published SDK and must not resolve one by its
// version.
func TestDevelopmentBuildNeedsSDK(t *testing.T) {
	authorWorkspace(t)
	var out bytes.Buffer
	err := run(t.Context(), []string{"new", "demo"}, &out, &out)
	if err == nil || !strings.HasPrefix(err.Error(), "katl-extension dev is not a release") {
		t.Errorf("new = %v, want the development build refusal", err)
	}
}

// publish packs prebuilt images without a recipe or a container engine.
func TestPublishRequiresTheImageAndDestination(t *testing.T) {
	sysext := filepath.Join(t.TempDir(), "routing.raw")
	args := []string{"publish", "--name", "routing", "--artifact-version", "v1", "--payload-version", "v1",
		"--architecture", "x86_64", "--runtime-interface", "katl-runtime-1", "--created-at", "2026-01-01T00:00:00Z"}
	for _, tc := range []struct {
		extra []string
		want  string
	}{
		{nil, `required flag(s) "sysext" not set`},
		{[]string{"--sysext", sysext}, "--ref is required unless --pack-only is used"},
	} {
		var out bytes.Buffer
		if err := run(t.Context(), append(slices.Clone(args), tc.extra...), &out, &out); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("publish %v = %v, want %q", tc.extra, err, tc.want)
		}
	}
}

func TestDocumentedCommandsAndFlagsExist(t *testing.T) {
	clidocs.Check(t, filepath.Join("..", ".."), newCommand(context.Background(), io.Discard, io.Discard))
}

const recipe = `apiVersion: extensions.katl.dev/v1alpha1
kind: Extension
name: demo
abi: katl-extension-1
install:
  - from: main
    path: demo
    to: /opt/katl/demo/bin/demo
versions:
  - version: "1.0.0"
    revision: 1
    sources:
      main:
        url: https://example.invalid/demo.tar.gz
        sha256: ""
`

// The two forms of publish take different inputs, and the layout form pushes
// only what build wrote. The last case is refused before any registry is read.
func TestPublishNamedExtension(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"demo"}, "--ref is required"},
		{[]string{"demo", "--ref", "registry.example/demo", "--sysext", "demo.raw"}, "--sysext builds a legacy bundle"},
		{[]string{"demo", "--ref", "registry.example/demo", "--pack-only"}, "--pack-only builds a legacy bundle"},
		{[]string{"demo", "1.0.0", "--ref", "ghcr.io/katl-dev/demo"}, "publish to ghcr.io/katl-dev/extensions/NAME"},
	} {
		authorWorkspace(t)
		if err := os.MkdirAll("extensions/demo", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("extensions/demo/recipe.yaml", []byte(recipe), 0o644); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		if err := run(t.Context(), append([]string{"publish"}, tc.args...), &out, &out); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("publish %v = %v, want %q", tc.args, err, tc.want)
		}
	}
}
