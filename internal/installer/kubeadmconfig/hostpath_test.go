package kubeadmconfig

import (
	"fmt"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestValidateHostPathsSecretFiles(t *testing.T) {
	const volume = `
apiServer:
  extraVolumes:
    - name: enc
      hostPath: %s
      mountPath: %s
      %s
`
	tests := []struct {
		name string
		// rejects names the incorrect implementation this case falsifies.
		rejects string
		sets    []string
		doc     string
		want    string
	}{
		{
			name:    "read-only declared set directory",
			rejects: "keeps denying all of /run",
			sets:    []string{"enc"},
			doc:     volumeDoc(volume, "/run/katl/secret-files/enc", "/run/katl/secret-files/enc", "readOnly: true"),
		},
		{
			name:    "read-only file below declared set",
			rejects: "allows only the set directory itself",
			sets:    []string{"enc"},
			doc:     volumeDoc(volume, "/run/katl/secret-files/enc/encryption.yaml", "/run/katl/secret-files/enc/encryption.yaml", "readOnly: true"),
		},
		{
			name:    "writable volume",
			rejects: "allows the prefix without checking readOnly: true",
			sets:    []string{"enc"},
			doc:     volumeDoc(volume, "/run/katl/secret-files/enc", "/run/katl/secret-files/enc", "readOnly: false"),
			want:    "host path /run/katl/secret-files/enc is denied",
		},
		{
			name:    "volume without readOnly",
			rejects: "treats a missing readOnly as read-only",
			sets:    []string{"enc"},
			doc:     volumeDoc(volume, "/run/katl/secret-files/enc", "/run/katl/secret-files/enc", "type: Directory"),
			want:    "host path /run/katl/secret-files/enc is denied",
		},
		{
			name:    "declared mount path over an ordinary host path",
			rejects: "exempts a declared mountPath without its own read-only volume",
			sets:    []string{"enc"},
			doc:     "apiServer:\n  extraVolumes:\n    - name: a\n      hostPath: /var/lib/example\n      mountPath: /run/katl/secret-files/enc\n      readOnly: true\n",
			want:    "host path /run/katl/secret-files/enc is denied",
		},
		{
			name:    "secret-files root",
			rejects: "allows the whole store when any set is declared",
			sets:    []string{"enc"},
			doc:     volumeDoc(volume, "/run/katl/secret-files", "/run/katl/secret-files", "readOnly: true"),
			want:    "host path /run/katl/secret-files is denied",
		},
		{
			name:    "undeclared set",
			rejects: "allows any set below the root",
			sets:    []string{"enc"},
			doc:     volumeDoc(volume, "/run/katl/secret-files/other", "/run/katl/secret-files/other", "readOnly: true"),
			want:    "host path /run/katl/secret-files/other is denied",
		},
		{
			name:    "no declared sets",
			rejects: "allows read-only secret-file volumes regardless of declarations",
			doc:     volumeDoc(volume, "/run/katl/secret-files/enc", "/run/katl/secret-files/enc", "readOnly: true"),
			want:    "host path /run/katl/secret-files/enc is denied",
		},
		{
			name:    "set name that extends a declared name",
			rejects: "matches declared sets with a string prefix",
			sets:    []string{"enc"},
			doc:     volumeDoc(volume, "/run/katl/secret-files/enc2", "/run/katl/secret-files/enc2", "readOnly: true"),
			want:    "host path /run/katl/secret-files/enc2 is denied",
		},
		{
			name:    "traversal into another set",
			rejects: "cleans the path before checking the set",
			sets:    []string{"enc"},
			doc:     volumeDoc(volume, "/run/katl/secret-files/enc/../other", "/run/katl/secret-files/enc", "readOnly: true"),
			want:    "host path /run/katl/secret-files/enc/../other is denied",
		},
		{
			name:    "traversal out of the store",
			rejects: "allows ../ after a declared set",
			sets:    []string{"enc"},
			doc:     volumeDoc(volume, "/run/katl/secret-files/enc/../../../../etc/kubernetes", "/run/katl/secret-files/enc", "readOnly: true"),
			want:    "host path /run/katl/secret-files/enc/../../../../etc/kubernetes is denied",
		},
		{
			name:    "other run path",
			rejects: "allows /run/katl or the runtime directory beside the store",
			sets:    []string{"enc"},
			doc:     volumeDoc(volume, "/run/katl", "/run/katl", "readOnly: true"),
			want:    "host path /run/katl is denied",
		},
		{
			name:    "hidden revision file beside sets",
			rejects: "allows every entry directly under the store",
			sets:    []string{"enc"},
			doc:     volumeDoc(volume, "/run/katl/secret-files/.revision", "/run/katl/secret-files/.revision", "readOnly: true"),
			want:    "host path /run/katl/secret-files/.revision is denied",
		},
		{
			name:    "extraArgs value for declared set",
			rejects: "denies the encryption-provider-config argument the volume exists for",
			sets:    []string{"enc"},
			doc:     "apiServer:\n  extraArgs:\n    - name: encryption-provider-config\n      value: /run/katl/secret-files/enc/encryption.yaml\n",
		},
		{
			name:    "extraArgs value for undeclared set",
			rejects: "allows extraArgs by prefix without the declared set",
			sets:    []string{"enc"},
			doc:     "apiServer:\n  extraArgs:\n    - name: encryption-provider-config\n      value: /run/katl/secret-files/other/encryption.yaml\n",
			want:    "host path /run/katl/secret-files/other/encryption.yaml is denied",
		},
		{
			name:    "kubelet extra args value",
			rejects: "allows a declared path anywhere a name/value pair appears, including host-level kubelet flags",
			sets:    []string{"enc"},
			doc:     "nodeRegistration:\n  kubeletExtraArgs:\n    - name: root-dir\n      value: /run/katl/secret-files/enc\n",
			want:    "host path /run/katl/secret-files/enc is denied",
		},
		{
			name:    "declared path as a plain field",
			rejects: "allows a declared path in any scalar position",
			sets:    []string{"enc"},
			doc:     "staticPodPath: /run/katl/secret-files/enc\n",
			want:    "host path /run/katl/secret-files/enc is denied",
		},
		{
			name:    "unrelated denied path in a secret-file volume",
			rejects: "skips the denial list for any scalar in a volume that has a declared host path",
			sets:    []string{"enc"},
			doc:     "apiServer:\n  extraVolumes:\n    - name: a\n      hostPath: /run/katl/secret-files/enc\n      mountPath: /etc/kubernetes/pki\n      readOnly: true\n",
			want:    "host path /etc/kubernetes/pki is denied",
		},
		{
			name:    "writable volume under /var/run",
			rejects: "denies /run but not its /var/run symlink alias",
			sets:    []string{"enc"},
			doc:     volumeDoc(volume, "/var/run/katl/secret-files/enc", "/var/run/katl/secret-files/enc", "readOnly: false"),
			want:    "host path /var/run/katl/secret-files/enc is denied",
		},
		{
			name:    "alias supplies a denied host path",
			rejects: "walks only literal scalars and never follows aliases",
			doc:     "a: &p /etc/kubernetes\nvolumes:\n  - hostPath: *p\n",
			want:    "anchors and aliases are not supported",
		},
		{
			name:    "anchored mapping key",
			rejects: "skips mapping keys when scanning for denied paths",
			doc:     "&p /run/x: y\n",
			want:    "anchors and aliases are not supported",
		},
		{
			name:    "merge key",
			rejects: "ignores << merges that import hostPath or readOnly",
			doc:     "base:\n  readOnly: true\nvol:\n  <<: {hostPath: /usr}\n",
			want:    "merge keys are not supported",
		},
		{
			name:    "binary scalar encoding a denied path",
			rejects: "scans the base64 text and lets the decoder produce /etc/shadow",
			doc:     "volumes:\n  - hostPath: !!binary L2V0Yy9zaGFkb3c=\n",
			want:    "explicit YAML tags are not supported",
		},
		{
			name:    "custom tag on a collection",
			rejects: "rejects only well-known tags",
			doc:     "volumes: !custom\n  - hostPath: /tmp/x\n",
			want:    "explicit YAML tags are not supported",
		},
		{
			name:    "duplicate readOnly key",
			rejects: "uses the first readOnly while the decoder uses the last",
			sets:    []string{"enc"},
			doc:     "apiServer:\n  extraVolumes:\n    - hostPath: /run/katl/secret-files/enc\n      readOnly: true\n      readOnly: false\n",
			want:    "duplicate key \"readOnly\"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var node yaml.Node
			if err := yaml.Unmarshal([]byte(tt.doc), &node); err != nil {
				t.Fatalf("parse: %v", err)
			}
			err := ValidateHostPaths(&node, tt.sets)
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("ValidateHostPaths() error = %v (must not: %s)", err, tt.rejects)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("ValidateHostPaths() error = %v, want %q (must not: %s)", err, tt.want, tt.rejects)
			}
		})
	}
}

// Both validation paths share one list; every entry is denied by both. A
// per-path copy missing a credential entry would accept one of these.
func TestValidateHostPathsDeniesEveryListedPrefix(t *testing.T) {
	for _, prefix := range deniedHostPathPrefixes {
		for _, value := range []string{prefix, prefix + "/child"} {
			var node yaml.Node
			if err := yaml.Unmarshal([]byte("field: "+value+"\n"), &node); err != nil {
				t.Fatal(err)
			}
			if err := ValidateHostPaths(&node, []string{"enc"}); err == nil {
				t.Errorf("ValidateHostPaths(%s) accepted a denied path", value)
			}
		}
	}
}

func volumeDoc(template string, hostPath, mountPath, extra string) string {
	return fmt.Sprintf(template, hostPath, mountPath, extra)
}
