package rpmdir

import (
	"os"
	"path/filepath"
	"testing"
)

func pinned(t *testing.T, name, content string) int64 {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Pin(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime().UnixNano()
}

// mkosi's cache manifest holds only an RPM's name and modification time.
func TestPinKeysTheTimeOnContent(t *testing.T) {
	if pinned(t, "containerd.rpm", "built with go1.26.8") != pinned(t, "containerd.rpm", "built with go1.26.8") {
		t.Error("identical RPMs carry different times, so a cached image would not match across checkouts")
	}
	if pinned(t, "containerd.rpm", "built with go1.26.8") == pinned(t, "containerd.rpm", "built with go1.26.9") {
		t.Error("same-name RPMs with different content carry one time, so a cached image holding the old RPM would be reused")
	}
	if pinned(t, "a.rpm", "x") <= 0 {
		t.Error("pinned time is not positive")
	}
}
