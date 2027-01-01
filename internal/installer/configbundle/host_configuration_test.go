package configbundle

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"

	"github.com/katl-dev/katl/internal/installer/manifest"
)

func TestResolveHostConfigurationSourcesEmbedsContent(t *testing.T) {
	root := t.TempDir()
	sourceDir := filepath.Join(root, "files")
	if err := os.MkdirAll(sourceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "forwarding.conf"), []byte("net.ipv4.ip_forward = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fileSets := map[string]SourceHostConfigurationFileSet{
		"forwarding": {Files: []manifest.HostConfigurationFile{{
			Path:   "/etc/sysctl.d/80-forwarding.conf",
			Source: "files/forwarding.conf",
		}}},
	}
	source := SourceConfig{Spec: SourceSpec{Defaults: SourceNodeLayer{
		HostConfiguration: SourceHostConfiguration{FileSets: supplied(fileSets)},
	}}}
	files, err := newSourceFiles(filepath.Join(root, "cluster.yaml"), source)
	if err != nil {
		t.Fatalf("newSourceFiles() error = %v", err)
	}
	resolved, err := resolveHostConfigurationSources(files, source)
	if err != nil {
		t.Fatalf("resolveHostConfigurationSources() error = %v", err)
	}
	resolvedFileSets, _ := resolved.Spec.Defaults.HostConfiguration.FileSets.Get()
	file := resolvedFileSets["forwarding"].Files[0]
	if file.Source != "" || file.Content == nil || *file.Content != "net.ipv4.ip_forward = 1\n" {
		t.Fatalf("resolved file = %#v", file)
	}
	if err := manifest.ValidateHostConfiguration(lowerHostConfiguration(resolved.Spec.Defaults.HostConfiguration), false); err != nil {
		t.Fatalf("resolved config is not self-contained: %v", err)
	}
}

func TestBuildArchiveCarriesExternalHostConfigurationIntoNodeMaterial(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "files", "storage.conf"), "br_netfilter\n")
	source := strings.Replace(validSourceConfig(), `    hostConfiguration:
      fileSets:
`, `    hostConfiguration:
      sysfs:
        - path: /sys/module/printk/parameters/time
          value: N
      fileSets:
        storage-modules:
          files:
            - path: /etc/modules-load.d/80-storage.conf
              source: files/storage.conf
`, 1)
	sourcePath := filepath.Join(root, "cluster.yaml")
	writeFile(t, sourcePath, source)
	archive, _, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{
		NodeName:                "cp-1",
		AllowMissingKatlosImage: true,
	})
	if err != nil {
		t.Fatalf("ReadSelectedNode() error = %v", err)
	}
	set := selected.NodeMaterial.InstallManifest.Node.HostConfiguration.Sets["storage-modules"]
	if len(set.Files) != 1 || set.Files[0].Source != "" || set.Files[0].Content == nil || *set.Files[0].Content != "br_netfilter\n" {
		t.Fatalf("compiled host configuration = %#v", set)
	}
	if got := selected.NodeMaterial.InstallManifest.Node.HostConfiguration.Sysfs; len(got) != 1 || got[0].Name != "/sys/module/printk/parameters/time" || got[0].Value != "N" {
		t.Fatalf("compiled sysfs configuration = %#v", got)
	}
	foundModules := false
	foundSysfs := false
	for _, file := range selected.NodeMaterial.NativeEtcFiles {
		if file.Path == "/etc/modules-load.d/80-storage.conf" && file.Content == "br_netfilter\n" {
			foundModules = true
		}
		if file.Path == manifest.HostConfigurationSysfsTmpfilesPath {
			foundSysfs = true
		}
	}
	if !foundModules {
		t.Fatalf("node native files do not contain storage module config: %#v", selected.NodeMaterial.NativeEtcFiles)
	}
	if !foundSysfs {
		t.Fatalf("node native files do not contain generated sysfs config: %#v", selected.NodeMaterial.NativeEtcFiles)
	}
}

func TestReadHostConfigurationSourceRejectsEscapesAndSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.conf")
	if err := os.WriteFile(outside, []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linked.conf")); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		source string
		want   string
	}{
		{source: "../outside.conf", want: "non-escaping"},
		{source: outside, want: "relative"},
		{source: "linked.conf", want: "symbolic link"},
	}
	for _, tt := range tests {
		t.Run(tt.source, func(t *testing.T) {
			_, err := readHostConfigurationSource(root, tt.source)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("readHostConfigurationSource() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestReadHostConfigurationSourceAcceptsExplicitCurrentDirectory(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "routing.conf"), "router id 192.0.2.1;\n")
	data, err := readHostConfigurationSource(root, "./routing.conf")
	if err != nil {
		t.Fatalf("readHostConfigurationSource() error = %v", err)
	}
	if string(data) != "router id 192.0.2.1;\n" {
		t.Fatalf("content = %q", data)
	}
}

func TestMaskedUnitsReachNodeMaterial(t *testing.T) {
	for _, tc := range []struct {
		name     string
		nodeMask string
		want     bool
	}{
		{name: "inherited", want: true},
		{name: "cleared", nodeMask: "      hostConfiguration:\n        maskedUnits: []\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := strings.Replace(validSourceConfig(), "    hostConfiguration:\n", "    hostConfiguration:\n      maskedUnits: [bluetooth.service]\n", 1)
			source = strings.Replace(source, "    - name: cp-1\n", "    - name: cp-1\n"+tc.nodeMask, 1)
			root := t.TempDir()
			sourcePath := filepath.Join(root, "cluster.yaml")
			writeFile(t, sourcePath, source)
			archive, _, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
			if err != nil {
				t.Fatal(err)
			}
			selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
			if err != nil {
				t.Fatal(err)
			}

			found := false
			for _, file := range selected.NodeMaterial.NativeEtcFiles {
				if file.Path == "/etc/systemd/system/bluetooth.service" {
					found = true
					if file.Content != "" || file.Mode != 0o644 {
						t.Fatalf("mask = %#v", file)
					}
				}
			}
			if found != tc.want {
				t.Fatalf("mask present = %t, want %t", found, tc.want)
			}
			if got := len(selected.NodeMaterial.InstallManifest.Node.HostConfiguration.MaskedUnits) > 0; got != tc.want {
				t.Fatalf("manifest masks present = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestEnabledUnitsLayering(t *testing.T) {
	for _, tc := range []struct{ name, overlay, want string }{
		{"inherit", "", "systemd-timesyncd.service"},
		{"replace", "      hostConfiguration:\n        enabledUnits: [example@one.service]\n", "example@one.service"},
		{"clear", "      hostConfiguration:\n        enabledUnits: []\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := strings.Replace(validSourceConfig(), "    hostConfiguration:\n", "    hostConfiguration:\n      enabledUnits: [systemd-timesyncd.service]\n", 1)
			source = strings.Replace(source, "    - name: cp-1\n", "    - name: cp-1\n"+tc.overlay, 1)
			sourcePath := filepath.Join(t.TempDir(), "cluster.yaml")
			writeFile(t, sourcePath, source)
			archive, _, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
			if err != nil {
				t.Fatal(err)
			}
			selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(selected.NodeMaterial.InstallManifest.Node.HostConfiguration.EnabledUnits, " "); got != tc.want {
				t.Fatalf("enabled units = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGenerationRetentionLayering(t *testing.T) {
	source, err := DecodeSource(strings.NewReader(validSourceConfig()))
	if err != nil {
		t.Fatal(err)
	}
	count := 3
	source.Spec.Defaults.GenerationRetention = &generation.Retention{KeepLast: &count, MaxAge: "14d"}
	layer, err := ResolveNodeLayer(source.Spec.Defaults, source.Spec.Nodes[0])
	if err != nil {
		t.Fatal(err)
	}
	keep, age, err := layer.GenerationRetention.Limits()
	if err != nil || keep != 3 || age != 14*24*time.Hour {
		t.Fatalf("inherited retention %d %s %v", keep, age, err)
	}
	source.Spec.Nodes[0].GenerationRetention = &generation.Retention{MaxAge: "7d"}
	layer, err = ResolveNodeLayer(source.Spec.Defaults, source.Spec.Nodes[0])
	if err != nil {
		t.Fatal(err)
	}
	keep, age, err = layer.GenerationRetention.Limits()
	if err != nil || keep != 5 || age != 7*24*time.Hour {
		t.Fatalf("replacement retention %d %s %v", keep, age, err)
	}
}

func TestTimeSyncLayering(t *testing.T) {
	source, err := DecodeSource(strings.NewReader(validSourceConfig()))
	if err != nil {
		t.Fatal(err)
	}
	source.Spec.Defaults.TimeSync = &manifest.TimeSync{Provider: "chronyd.service"}
	for _, test := range []struct {
		name string
		node *manifest.TimeSync
		want string
	}{
		{name: "inherited", want: "chronyd.service"},
		{name: "node returns to timesyncd", node: &manifest.TimeSync{Provider: "systemd-timesyncd.service"}, want: "systemd-timesyncd.service"},
		{name: "node states none", node: &manifest.TimeSync{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := source.Spec.Nodes[0]
			node.TimeSync = test.node

			layer, err := ResolveNodeLayer(source.Spec.Defaults, node)

			if err != nil || layer.TimeSync == nil || layer.TimeSync.Provider != test.want {
				t.Fatalf("ResolveNodeLayer() time setting = %+v, %v; want provider %q", layer.TimeSync, err, test.want)
			}
		})
	}
}
