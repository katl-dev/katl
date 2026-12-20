package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestCloneIntoADirectoryKeepsSymbolicLinksAsLinks(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib, "libx.so.2.0.1"), []byte("library"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("libx.so.2.0.1", filepath.Join(lib, "libx.so.2")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "overlay")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}

	err := run([]string{"clone", filepath.Join(lib, "libx.so.2"), filepath.Join(lib, "libx.so.2.0.1"), out}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}

	// Following the link would leave two regular files with the same bytes.
	if target, err := os.Readlink(filepath.Join(out, "libx.so.2")); err != nil || target != "libx.so.2.0.1" {
		t.Fatalf("link = %q, %v", target, err)
	}
	if data, err := os.ReadFile(filepath.Join(out, "libx.so.2.0.1")); err != nil || string(data) != "library" {
		t.Fatalf("library = %q, %v", data, err)
	}
}

func TestCloneOfOneTreeNamesTheDestination(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := run([]string{"clone", src, dst}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}

	if data, err := os.ReadFile(filepath.Join(dst, "sub", "file")); err != nil || string(data) != "data" {
		t.Fatalf("file = %q, %v", data, err)
	}
}

func TestMisuseIsAUsageError(t *testing.T) {
	for _, args := range [][]string{nil, {"clone", "only-one"}, {"pin", "a"}, {"release"}, {"root", "extra"}, {"unknown"}} {
		if err := run(args, &bytes.Buffer{}); err == nil {
			t.Errorf("run(%q) succeeded", args)
		} else if _, ok := err.(usageError); !ok {
			t.Errorf("run(%q) = %v, want a usage error", args, err)
		}
	}
}
