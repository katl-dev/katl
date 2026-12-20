package artifactpin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Where a hard link is impossible the run takes its own bytes, which a later
// in-place write to the source must not reach.
func TestCloneOrCopyIsIndependentOfSource(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	write(t, src, "original")

	if err := cloneOrCopy(src, dst, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("changed!"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "original" {
		t.Fatalf("copy = %q, %v; want the original bytes", got, err)
	}
	if info, err := os.Stat(dst); err != nil || info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("copy mode = %v, %v; want read-only", info.Mode(), err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("directory has %d entries, want only src and dst", len(entries))
	}
}

// The builder publishes by renaming a new file over the old name, so a pin keeps
// the bytes it bound and refuses to replace a file it already made.
func TestPinKeepsBytesAfterRename(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	write(t, src, "v1")

	if err := Pin(src, dst); err != nil {
		t.Fatal(err)
	}
	write(t, src+".new", "v2")
	if err := os.Rename(src+".new", src); err != nil {
		t.Fatal(err)
	}

	if got, err := os.ReadFile(dst); err != nil || string(got) != "v1" {
		t.Fatalf("pinned = %q, %v; want v1", got, err)
	}
	if err := Pin(src, dst); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("second pin = %v, want an already-exists error", err)
	}
}

func TestVerifySidecars(t *testing.T) {
	const digest = "aaaa"
	for _, tc := range []struct {
		name     string
		sidecars map[string]string
		wantErr  string
	}{
		{name: "no sidecars"},
		{name: "matching checksum", sidecars: map[string]string{".sha256": digest + "  artifact\n"}},
		{name: "matching metadata", sidecars: map[string]string{".json": `{"sha256":"` + digest + `"}`}},
		{name: "metadata without a digest", sidecars: map[string]string{".json": `{"name":"x"}`}},
		{name: "differing checksum", sidecars: map[string]string{".sha256": "bbbb  artifact\n"}, wantErr: "artifact.sha256 records bbbb"},
		{name: "differing metadata", sidecars: map[string]string{".json": `{"sha256":"bbbb"}`}, wantErr: "artifact.json records bbbb"},
		{name: "matching checksum, differing metadata", sidecars: map[string]string{".sha256": digest, ".json": `{"sha256":"bbbb"}`}, wantErr: "artifact.json"},
		{name: "empty checksum", sidecars: map[string]string{".sha256": "\n"}, wantErr: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "artifact")
			write(t, path, "bytes")
			for suffix, content := range tc.sidecars {
				write(t, path+suffix, content)
			}

			err := VerifySidecars(path, digest)

			if tc.wantErr == "" && err != nil {
				t.Fatalf("VerifySidecars() = %v, want nil", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("VerifySidecars() = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
