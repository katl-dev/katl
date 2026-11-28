package pathinventory

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestMeasure(t *testing.T) {
	base, layer := t.TempDir(), t.TempDir()
	for _, dir := range []string{filepath.Join(base, "usr/lib"), filepath.Join(layer, "usr/lib/owner")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{filepath.Join(base, "usr/lib/owner"), filepath.Join(layer, "usr/lib/owner/child")} {
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("usr/lib", filepath.Join(base, "lib")); err != nil {
		t.Fatal(err)
	}

	for root, want := range map[string]Inventory{
		base: {
			"usr":           {Type: "directory"},
			"usr/lib":       {Type: "directory"},
			"usr/lib/owner": {Type: "file"},
			"lib":           {Type: "symlink", Target: "usr/lib"},
		},
		layer: {
			"usr":                 {Type: "directory"},
			"usr/lib":             {Type: "directory"},
			"usr/lib/owner":       {Type: "directory"},
			"usr/lib/owner/child": {Type: "file"},
		},
	} {
		got, err := Measure(os.DirFS(root))
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(got, want) {
			t.Errorf("inventory = %+v, want %+v", got, want)
		}
	}
}
