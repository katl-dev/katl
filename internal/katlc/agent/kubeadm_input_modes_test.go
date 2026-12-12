package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestTightenKubeadmInputModes(t *testing.T) {
	root := t.TempDir()
	seed := func(path string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(root, path)
		if filepath.Ext(path) == "" {
			if err := os.MkdirAll(full, 0o755); err != nil {
				t.Fatal(err)
			}
			return
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("token: abcdef.0123456789abcdef\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(full, mode); err != nil {
			t.Fatal(err)
		}
	}
	// Input stored by earlier versions: world-readable files in 0755 directories.
	stored := []string{
		"var/lib/katl/generations/gen0/kubeadm-input/control-plane/config.yaml",
		"var/lib/katl/generations/gen0/kubeadm-input/control-plane/patches/kube-apiserver+json.yaml",
		"var/lib/katl/generations/gen1/kubeadm-input/worker/config.yaml",
		"var/lib/katl/cluster/kubeadm/control-plane/config.yaml",
	}
	for _, path := range stored {
		seed(path, 0o644)
	}
	// Neighbouring state is not kubeadm input and keeps its mode.
	seed("var/lib/katl/generations/gen0/manifest.json", 0o644)
	seed("var/lib/katl/generations/gen0/confext/etc/katl/kubeadm/control-plane/config.yaml", 0o600)
	outside := filepath.Join(t.TempDir(), "outside.conf")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "var/lib/katl/cluster/kubeadm/control-plane/link.yaml")); err != nil {
		t.Fatal(err)
	}

	for pass := 1; pass <= 2; pass++ {
		if err := tightenKubeadmInputModes(root); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		for _, path := range stored {
			assertMode(t, filepath.Join(root, path), 0o600)
		}
		for _, dir := range []string{
			"var/lib/katl/generations/gen0/kubeadm-input", "var/lib/katl/generations/gen0/kubeadm-input/control-plane",
			"var/lib/katl/generations/gen0/kubeadm-input/control-plane/patches", "var/lib/katl/generations/gen1/kubeadm-input/worker",
			"var/lib/katl/cluster/kubeadm", "var/lib/katl/cluster/kubeadm/control-plane",
		} {
			assertMode(t, filepath.Join(root, dir), 0o700)
		}
	}

	assertMode(t, filepath.Join(root, "var/lib/katl/generations/gen0/manifest.json"), 0o644)
	assertMode(t, filepath.Join(root, "var/lib/katl/generations/gen0"), 0o755)
	assertMode(t, filepath.Join(root, "var/lib/katl/generations/gen0/confext/etc/katl/kubeadm"), 0o755)
	assertMode(t, outside, 0o644)
}

// A repair that treats an entry vanishing between listing and restricting it
// as a failure ends the walk and leaves the remaining entries at 0644.
func TestTightenEntrySkipsVanishedEntry(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}

	if err := tightenEntry(file, entries[0], nil); err != nil {
		t.Fatalf("entry removed after listing: %v", err)
	}
	if err := tightenEntry(file, nil, &fs.PathError{Op: "lstat", Path: file, Err: os.ErrNotExist}); err != nil {
		t.Fatalf("entry that cannot be read: %v", err)
	}
	if err := tightenEntry(file, nil, errors.New("input/output error")); err == nil {
		t.Fatal("read failure was ignored")
	}
}

func TestTightenKubeadmInputModesWithoutStoredInput(t *testing.T) {
	if err := tightenKubeadmInputModes(t.TempDir()); err != nil {
		t.Fatalf("node without kubeadm input: %v", err)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %04o, want %04o", path, got, want)
	}
}
