package rpmdir

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"math"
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

// A filesystem with 32-bit timestamps clamps seconds from 2038, which would
// give every digest above the limit one time.
func TestPinnedTimeStaysBelow2038(t *testing.T) {
	seen := map[int64]string{}
	for i := range 2000 {
		sum := sha256.Sum256(fmt.Appendf(nil, "rpm %d", i))
		got := pinnedTime(sum[:])
		if got.Unix() < 1 || got.Unix() > math.MaxInt32-1 {
			t.Fatalf("digest %x maps to %v, outside 1 to 2^31-2 seconds", sum, got)
		}
		if again := pinnedTime(sum[:]); !again.Equal(got) {
			t.Fatalf("digest %x maps to %v and %v", sum, got, again)
		}
		if other, ok := seen[got.Unix()]; ok {
			t.Fatalf("rpm %d and %s map to the same second %d", i, other, got.Unix())
		}
		seen[got.Unix()] = fmt.Sprint(i)
	}
	for _, sum := range [][]byte{
		bytes.Repeat([]byte{0x00}, 32), bytes.Repeat([]byte{0xff}, 32),
	} {
		if s := pinnedTime(sum).Unix(); s < 1 || s > math.MaxInt32-1 {
			t.Errorf("digest %x maps to second %d", sum, s)
		}
	}
}
