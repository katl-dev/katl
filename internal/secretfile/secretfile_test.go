package secretfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCreateNeverOverwrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "secret.yaml")
	if err := Create(path, []byte("a: 1\n")); err != nil {
		t.Fatal(err)
	}
	if err := Create(path, []byte("a: 2\n")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second Create() error = %v, want os.ErrExist", err)
	}
	assertFile(t, path, "a: 1\n")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %04o, want 0600", info.Mode().Perm())
	}
	if names, err := os.ReadDir(filepath.Dir(path)); err != nil || len(names) != 1 {
		t.Fatalf("directory holds %v, %v; want only the secret file", names, err)
	}
}

// A second name for the old file shows whether Replace wrote into it, which a
// crash could leave half done.
func TestReplaceLeavesTheOldFileWhole(t *testing.T) {
	dir := t.TempDir()
	path, old := filepath.Join(dir, "secret.yaml"), filepath.Join(dir, "old")
	if err := Create(path, []byte("a: 1\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, old); err != nil {
		t.Fatal(err)
	}
	if err := Replace(path, []byte("a: 2\n")); err != nil {
		t.Fatal(err)
	}
	assertFile(t, old, "a: 1\n")
	assertFile(t, path, "a: 2\n")
}

func TestReadRefusesPlaintextOthersCanRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret.yaml")
	if err := os.WriteFile(path, []byte("a: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0o640, 0o604} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if data, _, err := Read("test secrets", path); err == nil || data != nil {
			t.Fatalf("Read() at mode %04o = %q, %v; want a refusal", mode, data, err)
		}
	}
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s = %q, want %q", path, got, want)
	}
}
