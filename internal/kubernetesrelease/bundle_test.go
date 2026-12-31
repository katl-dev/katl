package kubernetesrelease

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// releasedBundle is the config of a bundle KatlOS 2027.1.1 installs, cut to the
// fields the check reads.
const releasedBundle = `{
  "supportedRuntimeInterfaces": ["katl-runtime-1"],
  "payloads": [{"role": "systemd-sysext", "mediaType": "application/vnd.katl.sysext.raw.v1"}],
  "metadata": [
    {"role": "sysext-metadata", "mediaType": "application/vnd.katl.kubernetes.sysext.metadata.v1+json"},
    {"role": "package-provenance", "mediaType": "application/vnd.katl.package-provenance.v1+json"},
    {"role": "catalog-fragment", "mediaType": "application/vnd.katl.kubernetes.catalog.entry.v1+json"}
  ],
  "signatures": [{"type": "unsigned-fixture"}]
}`

const releasedMetadata = `{"runtimeInterface": "katl-runtime-1", "compatibleRuntime": {"interface": "katl-runtime-1"}}`

func TestCheckStagedBundle(t *testing.T) {
	tests := map[string]struct {
		old, new string
		want     string
	}{
		"released form": {},
		"a fifth layer": {
			old:  `"metadata": [`,
			new:  `"metadata": [{"role": "sbom", "mediaType": "application/spdx+json"},`,
			want: "has 5 layers",
		},
		"a layer in place of a known one": {
			old:  `"role": "catalog-fragment"`,
			new:  `"role": "sbom"`,
			want: `unexpected or repeated layer role "sbom"`,
		},
		"a second runtime interface": {
			old:  `["katl-runtime-1"]`,
			new:  `["katl-runtime-1", "katl-runtime-2"]`,
			want: "supports runtime interfaces",
		},
		"another metadata interface": {
			old:  `{"interface": "katl-runtime-1"}`,
			new:  `{"interface": "katl-runtime-2"}`,
			want: "no compatible runtime katl-runtime-1",
		},
		"another media type": {
			old:  `sysext.raw.v1`,
			new:  `sysext.raw.v2`,
			want: "layer systemd-sysext has media type",
		},
		"no marker": {old: `unsigned-fixture`, new: `cosign`, want: "no unsigned-fixture marker"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(file, content string) string {
				full := filepath.Join(dir, file)
				if err := os.WriteFile(full, []byte(strings.Replace(content, test.old, test.new, 1)), 0o600); err != nil {
					t.Fatal(err)
				}
				return full
			}

			err := CheckStagedBundle(write("bundle.json", releasedBundle), write("metadata.json", releasedMetadata))

			if test.want == "" {
				if err != nil {
					t.Fatalf("CheckStagedBundle() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("CheckStagedBundle() error = %v, want %q", err, test.want)
			}
		})
	}
}
