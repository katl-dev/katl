package extensionsdk

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const pinDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestReadWorkspaceConfig(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		want    SDKPin
	}{
		{"version and digest", "sdk: 2027.2.0@" + pinDigest + "\n", SDKPin{Version: "2027.2.0", Digest: pinDigest}},
		{"quoted candidate alone", "sdk: \"2027.2.0-rc.1\"\n", SDKPin{Version: "2027.2.0-rc.1"}},
		// A newer SDK may read keys that this launcher does not.
		{"other keys", "kind: Workspace\nregistry: ghcr.io/katl-dev/extensions\nsdk: 2027.2.0\n", SDKPin{Version: "2027.2.0"}},
		{"no sdk", "registry: ghcr.io/katl-dev/extensions\n", SDKPin{}},
		{"empty file", "", SDKPin{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadWorkspaceConfig(workspaceWith(t, tc.content))
			if err != nil || got.SDK != tc.want {
				t.Errorf("ReadWorkspaceConfig = %+v, %v; want %+v", got.SDK, err, tc.want)
			}
		})
	}
}

// A value that names no published SDK is refused rather than replaced by the
// tool's own version.
func TestReadWorkspaceConfigRefuses(t *testing.T) {
	for _, content := range []string{
		"sdk: \"1\"\n",
		"sdk: \"\"\n",
		"sdk: v2027.2.0\n",
		"sdk: 2027.2.0-dev.1\n",
		"sdk: 2027.2.0@\n",
		"sdk: 2027.2.0@sha256:abc\n",
		"sdk: 2027.2.0\nsdk: 2027.3.0\n",
		"sdk: [2027.2.0]\n",
		"targets:\n  newest: 2027.2.0\n",
		"targets:\n  newest: v2027.2.0-dev.1\n",
		"targets:\n  newest: v2027.2.0@sha256:abc\n",
		"targets:\n  latest: v2027.2.0\n",
	} {
		if got, err := ReadWorkspaceConfig(workspaceWith(t, content)); err == nil || !strings.HasPrefix(err.Error(), WorkspaceFile+": ") {
			t.Errorf("%q = %+v, %v; want a refusal naming the file", content, got.SDK, err)
		}
	}
}

func workspaceWith(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, WorkspaceFile), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}
