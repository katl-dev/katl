package configbundle

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/manifest"
)

const secretDefaults = `    hostConfiguration:
      secretFiles:
        db:
          files:
            - name: password
              source:
                env: DB_PASSWORD
            - name: tls.key
              source:
                file: keys/tls.key
              mode: "0600"
`

func secretSource(secretFiles string) string {
	return strings.Replace(validSourceConfig(), "    hostConfiguration:\n", secretFiles, 1)
}

// validateWithSources is what `katlctl config validate` runs: the source
// checks plus the availability of every secret source.
func validateWithSources(path string) error {
	if err := ValidateSourceFile(path); err != nil {
		return err
	}
	return CheckSecretSources(path, os.LookupEnv)
}

func lookupFrom(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

func buildWithCanary(t *testing.T, envCanary, fileCanary string) ([]byte, Result) {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "keys", "tls.key"), fileCanary)
	t.Setenv("DB_PASSWORD", envCanary)
	sourcePath := filepath.Join(root, "cluster.yaml")
	writeFile(t, sourcePath, secretSource(secretDefaults))
	archive, result, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	return archive, result
}

// Rejects an implementation that resolves secret sources like file-set
// sources: it would put the canary bytes in the normalized source, and the
// source digest would change with the secret.
func TestBuildArchiveKeepsSecretContentOutOfBundle(t *testing.T) {
	archiveA, resultA := buildWithCanary(t, "env-canary-AAAA", "file-canary-AAAA")
	archiveB, resultB := buildWithCanary(t, "env-canary-BBBB", "file-canary-BBBB")

	for _, canary := range []string{"env-canary-AAAA", "file-canary-AAAA"} {
		if bytes.Contains(archiveA, []byte(canary)) {
			t.Errorf("bundle contains secret bytes %q", canary)
		}
	}
	if resultA.Manifest.Source.SourceDigest != resultB.Manifest.Source.SourceDigest {
		t.Errorf("source digest changed with secret bytes: %s != %s", resultA.Manifest.Source.SourceDigest, resultB.Manifest.Source.SourceDigest)
	}
	if resultA.Digest != resultB.Digest || !bytes.Equal(archiveA, archiveB) {
		t.Errorf("bundle changed with secret bytes only")
	}

	selected, err := ReadSelectedNode(bytes.NewReader(archiveA), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
	if err != nil {
		t.Fatal(err)
	}
	got := selected.InstallManifest.Node.HostConfiguration.SecretFiles
	want := manifest.HostConfigurationSecretSet{State: manifest.HostConfigurationPresent, Files: []manifest.HostConfigurationSecretFile{
		{Name: "password", Mode: 0o400}, {Name: "tls.key", Mode: 0o600},
	}}
	if len(got) != 1 || !equalSecretSet(got["db"], want) {
		t.Errorf("install manifest secretFiles = %#v, want db = %#v", got, want)
	}
	if nodeSets := selected.NodeMaterial.InstallManifest.Node.HostConfiguration.SecretFiles; len(nodeSets) != 1 {
		t.Errorf("node material secretFiles = %#v", nodeSets)
	}
	// The normalized source keeps references, not content.
	sets, _ := selected.Source.Spec.Defaults.HostConfiguration.SecretFiles.Get()
	if sets["db"].Files[0].Source.Env != "DB_PASSWORD" || sets["db"].Files[1].Source.File != "keys/tls.key" {
		t.Errorf("normalized source = %#v", sets["db"])
	}
}

func equalSecretSet(a, b manifest.HostConfigurationSecretSet) bool {
	if a.State != b.State || len(a.Files) != len(b.Files) {
		return false
	}
	for i := range a.Files {
		if a.Files[i] != b.Files[i] {
			return false
		}
	}
	return true
}

// Rejects a merge that lets a default set leak past a node `state: absent`,
// or that merges a node set with the default of the same name instead of
// replacing it.
func TestResolveSecretFilesMergesDefaultsAndNodes(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "keys", "tls.key"), "key-bytes")
	nodeSets := `      hostConfiguration:
        secretFiles:
          db:
            state: absent
          api:
            files:
              - name: token
                source:
                  env: API_TOKEN
`
	source := strings.Replace(secretSource(secretDefaults), "      controlPlane: true\n", "      controlPlane: true\n"+nodeSets, 1)
	path := filepath.Join(root, "cluster.yaml")
	writeFile(t, path, source)

	sets, err := ResolveSecretFiles(path, "cp-1", lookupFrom(map[string]string{"API_TOKEN": "tok", "DB_PASSWORD": "pw"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(sets) != 1 || sets[0].Name != "api" || len(sets[0].Files) != 1 ||
		sets[0].Files[0].Name != "token" || string(sets[0].Files[0].Content) != "tok" || sets[0].Files[0].Mode != 0o400 {
		t.Fatalf("sets = %#v, want only api/token", sets)
	}
}

func TestResolveSecretFilesReadsContentAndModes(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "keys", "tls.key"), "key-bytes")
	path := filepath.Join(root, "cluster.yaml")
	writeFile(t, path, secretSource(secretDefaults))

	sets, err := ResolveSecretFiles(path, "cp-1", lookupFrom(map[string]string{"DB_PASSWORD": "pw"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(sets) != 1 || sets[0].Name != "db" || len(sets[0].Files) != 2 {
		t.Fatalf("sets = %#v", sets)
	}
	password, key := sets[0].Files[0], sets[0].Files[1]
	if password.Name != "password" || string(password.Content) != "pw" || password.Mode != 0o400 {
		t.Errorf("env file = %#v", password)
	}
	if key.Name != "tls.key" || string(key.Content) != "key-bytes" || key.Mode != 0o600 {
		t.Errorf("file source = %#v", key)
	}
}

// Each case names an implementation it rejects: one that skips the check, or
// that reports the failure without naming the set, file and variable or path.
func TestResolveSecretFilesRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name  string
		files string // YAML list items under files:
		env   map[string]string
		setup func(root string)
		want  []string
	}{
		{
			name:  "unset variable (silently provisions an empty secret)",
			files: "- name: password\n              source:\n                env: DB_PASSWORD\n",
			want:  []string{`secretFiles["db"]`, `"password"`, "DB_PASSWORD", "unset or empty"},
		},
		{
			name:  "empty variable (treats an empty string as set)",
			files: "- name: password\n              source:\n                env: DB_PASSWORD\n",
			env:   map[string]string{"DB_PASSWORD": ""},
			want:  []string{`"password"`, "DB_PASSWORD", "unset or empty"},
		},
		{
			name:  "missing file (swallows the read error)",
			files: "- name: key\n              source:\n                file: keys/missing\n",
			want:  []string{`"key"`, "keys/missing"},
		},
		{
			name:  "escaping path (skips the source-root rules)",
			files: "- name: key\n              source:\n                file: ../outside\n",
			want:  []string{"../outside", "non-escaping"},
		},
		{
			name:  "symlinked file (follows links out of the root)",
			files: "- name: key\n              source:\n                file: link\n",
			setup: func(root string) {
				if err := os.Symlink("keys/ok", filepath.Join(root, "link")); err != nil {
					panic(err)
				}
			},
			want: []string{`"key"`, "symbolic link"},
		},
		{
			name:  "empty file (accepts the output of a failed provider command)",
			files: "- name: key\n              source:\n                file: keys/empty\n",
			setup: func(root string) { writeFile(t, filepath.Join(root, "keys", "empty"), "") },
			want:  []string{`"key"`, "keys/empty", "empty"},
		},
		{
			name:  "both env and file (picks one silently)",
			files: "- name: key\n              source:\n                env: A\n                file: keys/ok\n",
			env:   map[string]string{"A": "x"},
			want:  []string{"exactly one of env or file"},
		},
		{
			name:  "neither env nor file",
			files: "- name: key\n              source: {}\n",
			want:  []string{"exactly one of env or file"},
		},
		{
			name:  "lower-case variable name",
			files: "- name: key\n              source:\n                env: db_password\n",
			env:   map[string]string{"db_password": "x"},
			want:  []string{"db_password", "[A-Z_][A-Z0-9_]*"},
		},
		{
			name:  "upper-case file name",
			files: "- name: Key\n              source:\n                env: A\n",
			env:   map[string]string{"A": "x"},
			want:  []string{`"Key"`},
		},
		{
			name:  "path separator in file name",
			files: "- name: a/b\n              source:\n                env: A\n",
			env:   map[string]string{"A": "x"},
			want:  []string{`"a/b"`},
		},
		{
			name:  "mode 0644",
			files: "- name: key\n              mode: \"0644\"\n              source:\n                env: A\n",
			env:   map[string]string{"A": "x"},
			want:  []string{"0644", "0400", "0600"},
		},
		{
			name:  "file over 64 KiB (checks only the node total)",
			files: "- name: big\n              source:\n                env: A\n",
			env:   map[string]string{"A": strings.Repeat("x", manifest.MaxSecretFileBytes+1)},
			want:  []string{`"big"`, "65536"},
		},
		{
			name:  "duplicate file name in a set",
			files: "- name: key\n              source:\n                env: A\n            - name: key\n              source:\n                env: A\n",
			env:   map[string]string{"A": "x"},
			want:  []string{"duplicates"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "keys", "ok"), "ok")
			if tt.setup != nil {
				tt.setup(root)
			}
			path := filepath.Join(root, "cluster.yaml")
			writeFile(t, path, secretSource("    hostConfiguration:\n      secretFiles:\n        db:\n          files:\n            "+tt.files))
			sets, err := ResolveSecretFiles(path, "cp-1", lookupFrom(tt.env))
			if err == nil {
				t.Fatalf("ResolveSecretFiles() = %#v, want error", sets)
			}
			if sets != nil {
				t.Errorf("returned sets with an error: %#v", sets)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

// Rejects a node limit enforced per file only: seventeen 64 KiB files exceed
// 1 MiB while each file stays within its own limit, and sixteen reach it.
func TestResolveSecretFilesEnforcesNodeLimit(t *testing.T) {
	root := t.TempDir()
	var files strings.Builder
	values := map[string]string{}
	for i := range 17 {
		name := string(rune('a' + i))
		files.WriteString("- name: f" + name + "\n              source:\n                env: V" + strings.ToUpper(name) + "\n            ")
		values["V"+strings.ToUpper(name)] = strings.Repeat("x", manifest.MaxSecretFileBytes)
	}
	path := filepath.Join(root, "cluster.yaml")
	writeFile(t, path, secretSource("    hostConfiguration:\n      secretFiles:\n        db:\n          files:\n            "+strings.TrimRight(files.String(), " ")))
	_, err := ResolveSecretFiles(path, "cp-1", lookupFrom(values))
	if err == nil || !strings.Contains(err.Error(), "1048576") {
		t.Fatalf("error = %v, want node limit", err)
	}

	files.Reset()
	for i := range 16 {
		name := string(rune('a' + i))
		files.WriteString("- name: f" + name + "\n              source:\n                env: V" + strings.ToUpper(name) + "\n            ")
	}
	writeFile(t, path, secretSource("    hostConfiguration:\n      secretFiles:\n        db:\n          files:\n            "+strings.TrimRight(files.String(), " ")))
	if _, err := ResolveSecretFiles(path, "cp-1", lookupFrom(values)); err != nil {
		t.Fatalf("exactly 1 MiB must be accepted: %v", err)
	}
}

func TestResolveSecretFilesRejectsUnknownNode(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "cluster.yaml")
	writeFile(t, path, secretSource(secretDefaults))
	if _, err := ResolveSecretFiles(path, "nope", lookupFrom(nil)); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Fatalf("error = %v", err)
	}
}

// Rejects a resolver that derives its own set list: it must agree with the
// compiled descriptor when a default set is absent, a node removes a default
// set, or a node clears all inherited sets with an empty map.
func TestResolveSecretFilesAgreesWithCompiledDescriptor(t *testing.T) {
	const nodeAnchor = "      controlPlane: true\n"
	tests := []struct {
		name     string
		defaults string
		node     string
		want     []string
	}{
		{
			name:     "default set absent, node silent",
			defaults: "    hostConfiguration:\n      secretFiles:\n        old:\n          state: absent\n        db:\n          files:\n            - name: password\n              source:\n                env: DB_PASSWORD\n",
			want:     []string{"db"},
		},
		{
			name:     "only an absent default set",
			defaults: "    hostConfiguration:\n      secretFiles:\n        old:\n          state: absent\n",
			want:     nil,
		},
		{
			name:     "node removes default set",
			defaults: secretDefaults,
			node:     "      hostConfiguration:\n        secretFiles:\n          db:\n            state: absent\n",
			want:     nil,
		},
		{
			name:     "node clears with empty map",
			defaults: secretDefaults,
			node:     "      hostConfiguration:\n        secretFiles: {}\n",
			want:     nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "keys", "tls.key"), "key")
			t.Setenv("DB_PASSWORD", "pw")
			source := secretSource(tt.defaults)
			if tt.node != "" {
				source = strings.Replace(source, nodeAnchor, nodeAnchor+tt.node, 1)
			}
			path := filepath.Join(root, "cluster.yaml")
			writeFile(t, path, source)

			archive, _, err := BuildArchive(BuildRequest{SourcePath: path})
			if err != nil {
				t.Fatal(err)
			}
			selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
			if err != nil {
				t.Fatal(err)
			}
			descriptor := selected.InstallManifest.Node.HostConfiguration.SecretFiles
			sets, err := ResolveSecretFiles(path, "cp-1", os.LookupEnv)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, set := range sets {
				got = append(got, set.Name)
				if _, ok := descriptor[set.Name]; !ok || len(descriptor[set.Name].Files) != len(set.Files) {
					t.Errorf("resolver set %q is not in the descriptor %#v", set.Name, descriptor)
				}
			}
			if len(got) != len(descriptor) || strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Errorf("resolver sets = %v, descriptor = %#v, want %v", got, descriptor, tt.want)
			}
		})
	}
}

// Rejects an implementation that compares source path text: each case names
// the secret file through a different spelling or alias of a file the bundle
// also packages, and the canary must never reach the archive.
func TestCompileRejectsSecretSourceThatBundleAlsoPackages(t *testing.T) {
	const canary = "overlap-canary-9f3a"
	kubeadmConfig := "apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\n# " + canary + "\nnetworking:\n  podSubnet: 10.244.0.0/16\n"
	kubeletConfig := "apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\n# " + canary + "\nshutdownGracePeriod: 45s\n"
	patch := "metadata:\n  labels:\n    katl.dev/profile: " + canary + "\n"
	secretAt := func(file string) string {
		return "    hostConfiguration:\n      secretFiles:\n        db:\n          files:\n            - name: key\n              source:\n                file: " + file + "\n"
	}
	fileSet := func(set string) func(string) string {
		return func(src string) string {
			return strings.Replace(src, "      fileSets:\n", "      fileSets:\n"+set, 1)
		}
	}
	directory := fileSet("        keys:\n          directory: keys\n          destination: /etc/keys\n")
	kubeadm := func(configFile, patchesDir string) func(string) string {
		return func(src string) string {
			k := "    version: v1.36.1\n    kubeadm:\n      configFile: " + configFile
			if patchesDir != "" {
				k += "\n      patchesDir: " + patchesDir
			}
			return strings.Replace(src, "    version: v1.36.1", k, 1)
		}
	}
	kubelet := func(configFile string) func(string) string {
		return func(src string) string {
			return strings.Replace(src, "  defaults:\n", "  defaults:\n    kubernetes:\n      kubelet:\n        configFile: "+configFile+"\n", 1)
		}
	}
	link := func(oldname, newname string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			t.Helper()
			if err := os.Symlink(oldname, filepath.Join(root, newname)); err != nil {
				t.Fatal(err)
			}
		}
	}
	hardLink := func(oldname, newname string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			t.Helper()
			if err := os.Link(filepath.Join(root, oldname), filepath.Join(root, newname)); err != nil {
				t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name   string
		files  map[string]string
		layout func(*testing.T, string)
		secret string
		wrap   func(string) string
		want   string
	}{
		{name: "file set directory", files: map[string]string{"keys/tls.key": canary}, secret: "keys/tls.key", wrap: directory, want: "secret file source"},
		{name: "dot-prefixed secret below directory", files: map[string]string{"keys/tls.key": canary}, secret: "./keys/tls.key", wrap: directory, want: "secret file source"},
		{name: "identical file set source", files: map[string]string{"keys/tls.key": canary}, secret: "keys/tls.key", want: "secret file source",
			wrap: fileSet("        keys:\n          files:\n            - path: /etc/keys/tls.key\n              source: keys/tls.key\n")},
		{name: "secret through symlinked directory", files: map[string]string{"keys/tls.key": canary}, layout: link("keys", "link"), secret: "link/tls.key", wrap: directory, want: "symbolic link"},
		{name: "secret is symlinked file", files: map[string]string{"keys/tls.key": canary}, layout: link("keys/tls.key", "alias.key"), secret: "alias.key", wrap: directory, want: "symbolic link"},
		{name: "secret is hard link of directory member", files: map[string]string{"keys/tls.key": canary}, layout: hardLink("keys/tls.key", "alias.key"), secret: "alias.key", wrap: directory, want: "secret file source"},
		{name: "directory member is hard link of secret", files: map[string]string{"secret.key": canary, "keys/other.conf": "ok"}, layout: hardLink("secret.key", "keys/tls.key"), secret: "secret.key", wrap: directory, want: "secret file source"},
		{name: "kubeadm config", files: map[string]string{"kubeadm.yaml": kubeadmConfig}, secret: "kubeadm.yaml", wrap: kubeadm("./kubeadm.yaml", ""), want: "secret file source"},
		{name: "kubeadm config hard link", files: map[string]string{"kubeadm.yaml": kubeadmConfig}, layout: hardLink("kubeadm.yaml", "alias.yaml"), secret: "alias.yaml", wrap: kubeadm("kubeadm.yaml", ""), want: "secret file source"},
		{name: "kubeadm patch", files: map[string]string{"kubeadm.yaml": kubeadmConfig, "patches/kube-apiserver0+merge.yaml": patch}, secret: "patches/kube-apiserver0+merge.yaml", wrap: kubeadm("kubeadm.yaml", "patches/"), want: "secret file source"},
		{name: "kubeadm patch below symlinked parent", files: map[string]string{"kubeadm.yaml": kubeadmConfig, "real/patches/kube-apiserver0+merge.yaml": patch}, layout: link("real", "link"), secret: "real/patches/kube-apiserver0+merge.yaml", wrap: kubeadm("kubeadm.yaml", "link/patches"), want: "secret file source"},
		{name: "kubeadm patch hard link", files: map[string]string{"kubeadm.yaml": kubeadmConfig, "patches/kube-apiserver0+merge.yaml": patch}, layout: hardLink("patches/kube-apiserver0+merge.yaml", "alias.yaml"), secret: "alias.yaml", wrap: kubeadm("kubeadm.yaml", "patches"), want: "secret file source"},
		{name: "kubelet config", files: map[string]string{"kubelet.yaml": kubeletConfig}, secret: "kubelet.yaml", wrap: kubelet("./kubelet.yaml"), want: "secret file source"},
		{name: "kubelet config hard link", files: map[string]string{"kubelet.yaml": kubeletConfig}, layout: hardLink("kubelet.yaml", "alias.yaml"), secret: "alias.yaml", wrap: kubelet("kubelet.yaml"), want: "secret file source"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for name, content := range tt.files {
				writeFile(t, filepath.Join(root, name), content)
			}
			if tt.layout != nil {
				tt.layout(t, root)
			}
			path := filepath.Join(root, "cluster.yaml")
			writeFile(t, path, tt.wrap(secretSource(secretAt(tt.secret))))
			archive, _, err := BuildArchive(BuildRequest{SourcePath: path})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("BuildArchive() error = %v, want %q", err, tt.want)
			}
			if bytes.Contains(archive, []byte(canary)) {
				t.Fatal("bundle holds the canary")
			}
		})
	}

	t.Run("extension source", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "keys", "tls.key"), canary)
		source := SourceConfig{Spec: SourceSpec{Defaults: SourceNodeLayer{
			HostConfiguration: SourceHostConfiguration{SecretFiles: supplied(map[string]SourceHostConfigurationSecretSet{
				"db": {Files: []SourceHostConfigurationSecretFile{{Name: "key", Source: SourceHostConfigurationSecretSource{File: "keys/tls.key"}}}},
			})},
			SystemExtensions: supplied([]SourceSystemExtension{{Configuration: manifest.SystemExtensionConfiguration{
				Files: []manifest.HostConfigurationFile{{Path: "/etc/ext/key", Source: "./keys/tls.key"}},
			}}}),
		}}}
		files, err := newSourceFiles(filepath.Join(root, "cluster.yaml"), source)
		if err != nil {
			t.Fatal(err)
		}
		_, err = resolveHostConfigurationSources(files, source)
		if err == nil || !strings.Contains(err.Error(), "secret file source") {
			t.Fatalf("error = %v, want secret file source refusal", err)
		}
	})
}

// Rejects a validation path that reports an unsupported mode twice, and one
// that leaves absolute and escaping secret paths to the resolver.
func TestValidateSourceFileChecksSecretFileReferences(t *testing.T) {
	tests := []struct {
		name, field, want string
	}{
		{"mode", "              source:\n                env: A\n              mode: \"0644\"\n", "0644"},
		{"absolute path", "              source:\n                file: /etc/shadow\n", "relative"},
		{"escaping path", "              source:\n                file: ../x\n", "non-escaping"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cluster.yaml")
			writeFile(t, path, secretSource("    hostConfiguration:\n      secretFiles:\n        db:\n          files:\n            - name: key\n"+tt.field))
			err := ValidateSourceFile(path)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ValidateSourceFile() error = %v, want %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "037777777777") || strings.Contains(err.Error(), "0xffffffff") {
				t.Errorf("mode reported a second time as a number: %v", err)
			}
		})
	}
}

// Rejects a resolver that validates only the merged layers: the node's absent
// set removes the defaults set before validation, yet compile rejects the
// absent declaration that lists files, so the resolver must as well.
func TestResolveSecretFilesRejectsWhatCompileRejects(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "keys", "tls.key"), "x")
	path := filepath.Join(root, "cluster.yaml")
	node := "      controlPlane: true\n      hostConfiguration:\n        secretFiles:\n          db:\n            state: absent\n            files:\n              - name: key\n                source:\n                  env: DB_PASSWORD\n"
	writeFile(t, path, strings.Replace(secretSource(secretDefaults), "      controlPlane: true\n", node, 1))

	_, _, buildErr := BuildArchive(BuildRequest{SourcePath: path})
	if buildErr == nil {
		t.Fatal("BuildArchive() accepted an absent set that lists files")
	}
	_, err := ResolveSecretFiles(path, "cp-1", lookupFrom(map[string]string{"DB_PASSWORD": "v"}))
	if err == nil {
		t.Fatal("ResolveSecretFiles() accepted what BuildArchive rejects")
	}
}

// Rejects a validate that stops before resolving kubeadm and kubelet inputs:
// it accepts a secret file source that compile refuses because the same file
// is a kubeadm patch or the kubelet config.
func TestValidateSourceFileRefusesSecretSourceOverlappingKubeadmInputs(t *testing.T) {
	kubeadmConfig := "apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\nnetworking:\n  podSubnet: 10.244.0.0/16\n"
	kubeletConfig := "apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nshutdownGracePeriod: 45s\n"
	patch := "metadata:\n  labels:\n    katl.dev/profile: x\n"
	tests := []struct {
		name   string
		files  map[string]string
		secret string
		wrap   func(string) string
	}{
		{name: "kubeadm patch", files: map[string]string{"kubeadm.yaml": kubeadmConfig, "patches/kube-apiserver0+merge.yaml": patch}, secret: "patches/kube-apiserver0+merge.yaml",
			wrap: func(src string) string {
				return strings.Replace(src, "    version: v1.36.1", "    version: v1.36.1\n    kubeadm:\n      configFile: kubeadm.yaml\n      patchesDir: patches", 1)
			}},
		{name: "kubelet config", files: map[string]string{"kubelet.yaml": kubeletConfig}, secret: "kubelet.yaml",
			wrap: func(src string) string {
				return strings.Replace(src, "  defaults:\n", "  defaults:\n    kubernetes:\n      kubelet:\n        configFile: kubelet.yaml\n", 1)
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for name, content := range tt.files {
				writeFile(t, filepath.Join(root, name), content)
			}
			secrets := "    hostConfiguration:\n      secretFiles:\n        db:\n          files:\n            - name: key\n              source:\n                file: " + tt.secret + "\n"
			path := filepath.Join(root, "cluster.yaml")
			writeFile(t, path, tt.wrap(secretSource(secrets)))

			_, _, buildErr := BuildArchive(BuildRequest{SourcePath: path})
			if buildErr == nil {
				t.Fatal("BuildArchive() accepted the overlap")
			}
			err := ValidateSourceFile(path)
			if err == nil || !strings.Contains(err.Error(), "secret file source") {
				t.Fatalf("ValidateSourceFile() error = %v, want secret file source refusal", err)
			}
		})
	}
}

// Rejects a validate that checks only that a file source exists, or only that
// an environment variable is declared: each unavailable source must fail with
// its field path and name, and never with the secret content of another.
func TestValidateSourceFileReportsUnavailableSecretSources(t *testing.T) {
	const envCanary, fileCanary = "env-canary-9f2c", "file-canary-71ab"
	tests := []struct {
		name  string
		env   map[string]string
		files map[string]string
		want  []string
	}{
		{"unset env", map[string]string{}, map[string]string{"keys/tls.key": fileCanary}, []string{`secretFiles["db"].files[0].source`, "DB_PASSWORD", "unset or empty"}},
		{"empty env", map[string]string{"DB_PASSWORD": ""}, map[string]string{"keys/tls.key": fileCanary}, []string{"DB_PASSWORD", "unset or empty"}},
		{"missing file", map[string]string{"DB_PASSWORD": envCanary}, nil, []string{`secretFiles["db"].files[1].source`, "keys/tls.key"}},
		{"empty file", map[string]string{"DB_PASSWORD": envCanary}, map[string]string{"keys/tls.key": ""}, []string{"keys/tls.key", "is empty"}},
		{"directory", map[string]string{"DB_PASSWORD": envCanary}, map[string]string{"keys/tls.key/x": "y"}, []string{"keys/tls.key", "regular file"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for name, content := range tt.files {
				writeFile(t, filepath.Join(root, name), content)
			}
			for name, value := range tt.env {
				t.Setenv(name, value)
			}
			if _, ok := tt.env["DB_PASSWORD"]; !ok {
				t.Setenv("DB_PASSWORD", "")
				os.Unsetenv("DB_PASSWORD")
			}
			path := filepath.Join(root, "cluster.yaml")
			writeFile(t, path, secretSource(secretDefaults))

			err := validateWithSources(path)
			if err == nil {
				t.Fatal("ValidateSourceFile() accepted an unavailable secret source")
			}
			for _, want := range append(tt.want, "provide the secret or change the source before submitting") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want %q", err, want)
				}
			}
			if err2 := validateWithSources(path); err2 == nil || err2.Error() != err.Error() {
				t.Errorf("repeated validate differs: %v vs %v", err2, err)
			}
			for _, canary := range []string{envCanary, fileCanary} {
				if strings.Contains(err.Error(), canary) {
					t.Errorf("error leaks secret content %q: %v", canary, err)
				}
			}
		})
	}
}

// Rejects a validate that checks the layers as written instead of each node's
// effective configuration: the node replaces the unavailable defaults source,
// so submission never reads it.
func TestValidateSourceFileAcceptsAvailableSecretSources(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "keys", "tls.key"), "k")
	t.Setenv("DB_PASSWORD", "p")
	path := filepath.Join(root, "cluster.yaml")
	writeFile(t, path, secretSource(secretDefaults))
	if err := validateWithSources(path); err != nil {
		t.Fatalf("ValidateSourceFile() error = %v", err)
	}

	os.Unsetenv("DB_PASSWORD")
	t.Setenv("OTHER", "o")
	override := "      hostConfiguration:\n        secretFiles:\n          db:\n            files:\n              - name: password\n                source:\n                  env: OTHER\n"
	config := secretSource(secretDefaults)
	config = strings.Replace(config, "      controlPlane: true\n", "      controlPlane: true\n"+override, 1)
	config = strings.Replace(config, "    - name: worker-1\n", "    - name: worker-1\n"+override, 1)
	writeFile(t, path, config)
	if err := validateWithSources(path); err != nil {
		t.Fatalf("ValidateSourceFile() with node override error = %v", err)
	}
}

// Rejects a validate that stops at the first unavailable source: both the unset
// variable and the missing file must be reported in one run.
func TestCheckSecretSourcesReportsEverySource(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "cluster.yaml")
	writeFile(t, path, secretSource(secretDefaults))
	err := CheckSecretSources(path, lookupFrom(nil))
	if err == nil {
		t.Fatal("CheckSecretSources() accepted unavailable sources")
	}
	for _, want := range []string{"DB_PASSWORD", "keys/tls.key", "files[0]", "files[1]"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
}

// Rejects a validate that skips the size caps submission enforces, which would
// pass a configuration whose submission then fails.
func TestCheckSecretSourcesAppliesSizeCaps(t *testing.T) {
	t.Run("one file over the per-file cap", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "keys", "tls.key"), strings.Repeat("k", 100<<10))
		path := filepath.Join(root, "cluster.yaml")
		writeFile(t, path, secretSource(secretDefaults))
		err := CheckSecretSources(path, lookupFrom(map[string]string{"DB_PASSWORD": "p"}))
		if err == nil || !strings.Contains(err.Error(), "exceeds 65536 bytes") {
			t.Fatalf("CheckSecretSources() error = %v, want the per-file cap", err)
		}
	})
	t.Run("files over the node total", func(t *testing.T) {
		root := t.TempDir()
		var files strings.Builder
		files.WriteString("    hostConfiguration:\n      secretFiles:\n        db:\n          files:\n")
		for i := range 17 {
			name := fmt.Sprintf("k%d", i)
			writeFile(t, filepath.Join(root, name), strings.Repeat("k", 64<<10))
			files.WriteString(fmt.Sprintf("            - name: %s\n              source:\n                file: %s\n", name, name))
		}
		path := filepath.Join(root, "cluster.yaml")
		writeFile(t, path, secretSource(files.String()))
		err := CheckSecretSources(path, lookupFrom(nil))
		if err == nil || !strings.Contains(err.Error(), "secret files exceed 1048576 bytes") {
			t.Fatalf("CheckSecretSources() error = %v, want the node total cap", err)
		}
	})
}
