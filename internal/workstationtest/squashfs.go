package workstationtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// SquashFS packs files, keyed by slash-separated path, into a squashfs image
// and returns its path.
func SquashFS(t testing.TB, files map[string]string) string {
	t.Helper()
	mksquashfs := Tool(t, "mksquashfs")
	Tool(t, "unsquashfs")
	root := t.TempDir()
	// An image holds at least one file, whatever the case under test declares.
	if err := os.WriteFile(filepath.Join(root, "sentinel"), []byte("runtime root"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	image := filepath.Join(t.TempDir(), "root.squashfs")
	output, err := exec.Command(mksquashfs, root, image, "-noappend", "-quiet", "-no-progress", "-processors", "1").CombinedOutput()
	if err != nil {
		t.Fatalf("mksquashfs: %v: %s", err, output)
	}
	return image
}
