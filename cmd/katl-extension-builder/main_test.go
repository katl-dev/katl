package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The entrypoint's argv is the SDK's v1 contract, so the launcher's exact
// arguments run the author commands and anything else is refused before the
// workspace is touched.
func TestRunV1Argv(t *testing.T) {
	t.Chdir(t.TempDir())

	var out bytes.Buffer
	if err := run(t.Context(), []string{"new", "demo"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "created extensions/demo/recipe.yaml") {
		t.Errorf("new output = %q", out.String())
	}
	if _, err := os.Stat(filepath.Join("extensions", "demo", "recipe.yaml")); err != nil {
		t.Error(err)
	}

	for _, args := range [][]string{nil, {"build", "--build-dir", "_build", "demo"}, {"publish", "demo"}, {"new", "../escape"}} {
		if err := run(t.Context(), args, &out); err == nil {
			t.Errorf("run(%q) succeeded, want a refusal", args)
		}
	}
	if _, err := os.Stat(filepath.Join("..", "escape")); err == nil {
		t.Error("a path name escaped the workspace")
	}
}
