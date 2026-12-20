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
