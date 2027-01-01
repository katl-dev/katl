package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/katl-dev/katl/internal/imagemount"
)

// A restart of katl-extension-mount.service must not return the extensions to
// those of the booted generation after a live apply.
func TestExtensionsMountFollowsActivatedGeneration(t *testing.T) {
	for _, tc := range []struct {
		name, activated, want string
	}{
		{name: "first mount of the boot", want: "booted"},
		{name: "after a live apply", activated: "applied", want: "applied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(name, content string) {
				t.Helper()
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write("proc/cmdline", "ro katl.generation=booted\n")
			if tc.activated != "" {
				write("run/katl/activated-generation", tc.activated+"\n")
			}
			var mounted string
			previous := reactivateExtensions
			t.Cleanup(func() { reactivateExtensions = previous })
			reactivateExtensions = func(_ context.Context, _, id string, _ imagemount.CommandRunner) error {
				mounted = id
				return nil
			}

			if err := runExtensions(t.Context(), []string{"mount", "--root", root}, io.Discard); err != nil {
				t.Fatal(err)
			}

			if mounted != tc.want {
				t.Fatalf("mounted generation %q, want %q", mounted, tc.want)
			}
		})
	}
}
