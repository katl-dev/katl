package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// cp -aH: a link named on the command line is followed, as the plain cp calls
// that the command replaces did, and links inside a tree stay links.
func TestCloneFollowsALinkNamedAsASourceAndKeepsLinksInsideATree(t *testing.T) {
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

	if err := run([]string{"clone", filepath.Join(lib, "libx.so.2"), out}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(dir, "tree")
	if err := run([]string{"clone", lib, tree}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}

	if info, err := os.Lstat(filepath.Join(out, "libx.so.2")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("a link named as a source was not followed: %v, %v", info, err)
	}
	if data, err := os.ReadFile(filepath.Join(out, "libx.so.2")); err != nil || string(data) != "library" {
		t.Fatalf("library = %q, %v", data, err)
	}
	if target, err := os.Readlink(filepath.Join(tree, "libx.so.2")); err != nil || target != "libx.so.2.0.1" {
		t.Fatalf("link inside the tree = %q, %v", target, err)
	}
}

// A release operand that is empty, relative or unclean must never be
// resolved against the working directory, which a removal would then delete.
func TestReleaseRefusesOperandsThatAreNotCleanAbsolutePaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(dir, "a", "b", "sentinel")
	if err := os.WriteFile(sentinel, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(dir, "a"))

	for _, operand := range []string{"", ".", "b/..", "../a", "b", filepath.Join(dir, "a") + "/b/.."} {
		if err := run([]string{"release", operand}, &bytes.Buffer{}); err == nil {
			t.Errorf("release %q succeeded", operand)
		}
	}

	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("a refused release deleted the working directory: %v", err)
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
