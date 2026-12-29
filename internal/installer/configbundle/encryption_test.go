package configbundle

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/manifest"
)

// encryptedSourceConfig is validSourceConfig with state encryption as the
// cluster default, and with each node in plain given its own type none.
func encryptedSourceConfig(plain ...string) string {
	source := strings.Replace(validSourceConfig(), "    storage:\n      volumes:\n", `    storage:
      state:
        encryption:
          type: luks2
          unlock:
            tpm2: {}
      volumes:
`, 1)
	for _, node := range plain {
		disk := "byID: /dev/disk/by-id/ata-" + map[string]string{"cp-1": "cp", "worker-1": "worker"}[node] + "-root\n      storage:\n"
		source = strings.Replace(source, disk, disk+`        state:
          encryption:
            type: none
`, 1)
	}
	return source
}

func TestStateEncryptionAcrossNodeLayers(t *testing.T) {
	for _, test := range []struct {
		name, source string
		encrypted    map[string]bool
		wantFeature  bool
	}{
		{name: "not declared", source: validSourceConfig(), encrypted: map[string]bool{"cp-1": false, "worker-1": false}},
		{name: "cluster default", source: encryptedSourceConfig(), encrypted: map[string]bool{"cp-1": true, "worker-1": true}, wantFeature: true},
		{name: "node opts out", source: encryptedSourceConfig("worker-1"), encrypted: map[string]bool{"cp-1": true, "worker-1": false}, wantFeature: true},
		{name: "every node opts out", source: encryptedSourceConfig("cp-1", "worker-1"), encrypted: map[string]bool{"cp-1": false, "worker-1": false}},
	} {
		t.Run(test.name, func(t *testing.T) {
			archive, built, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, test.source)})
			if err != nil {
				t.Fatal(err)
			}
			features := built.Manifest.Compatibility.RequiredInstallerFeatures
			if got := slices.Contains(features, "storage-encryption-v1"); got != test.wantFeature {
				t.Errorf("required installer features = %v, want storage encryption %v", features, test.wantFeature)
			}
			for node, want := range test.encrypted {
				selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: node, AllowMissingKatlosImage: true})
				if err != nil {
					t.Fatal(err)
				}
				if got := selected.InstallManifest.Install.State.Encrypted(); got != want {
					t.Errorf("node %s encrypted = %v, want %v", node, got, want)
				}
			}
		})
	}
}

// A node with encrypted state in a bundle that does not require the feature
// would be installed unencrypted by an installer that ignores the field.
func TestEncryptedNodeRequiresTheInstallerFeature(t *testing.T) {
	archive, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, encryptedSourceConfig())})
	if err != nil {
		t.Fatal(err)
	}
	archive = mutateBundleManifest(t, archive, func(bundle *BundleManifest) {
		bundle.Compatibility.RequiredInstallerFeatures = []string{"config-bundle-v1"}
	})

	_, err = ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})

	if err == nil || !strings.Contains(err.Error(), manifest.EncryptionFeature) {
		t.Fatalf("ReadSelectedNode() error = %v, want the undeclared feature refused", err)
	}
}

func TestChangingStateEncryptionNeedsReinstall(t *testing.T) {
	for _, test := range []struct {
		name, before, after string
		changed             bool
	}{
		{name: "enabled", before: validSourceConfig(), after: encryptedSourceConfig(), changed: true},
		{name: "disabled", before: encryptedSourceConfig(), after: encryptedSourceConfig("cp-1"), changed: true},
		{name: "none written out", before: validSourceConfig(), after: encryptedSourceConfig("cp-1")},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolve := func(source string) NodeResolution {
				archive, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)})
				if err != nil {
					t.Fatal(err)
				}
				selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
				if err != nil {
					t.Fatal(err)
				}
				resolution, err := InspectSelectedNode(selected)
				if err != nil {
					t.Fatal(err)
				}
				return resolution
			}

			diff, err := DiffNodeResolutions(resolve(test.before), resolve(test.after))
			if err != nil {
				t.Fatal(err)
			}

			var operations []string
			for _, change := range diff.Changes {
				if change.Path == `spec.nodes["cp-1"].storage.state.encryption` {
					operations = append(operations, change.RequiredOperation)
				}
			}
			var want []string
			if test.changed {
				want = []string{"wipe-reinstall"}
			}
			if !slices.Equal(operations, want) {
				t.Fatalf("required operations = %v, want %v: %#v", operations, want, diff.Changes)
			}
		})
	}
}
