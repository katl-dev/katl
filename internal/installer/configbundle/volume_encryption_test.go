package configbundle

import (
	"bytes"
	"slices"
	"strings"
	"testing"
)

const volumeEncryption = `          encryption:
            type: luks2
            unlock:
              tpm2: {}
`

// encryptedVolumeSourceConfig is validSourceConfig with the data volume
// encrypted by default, and with each node in plain given its own type none.
func encryptedVolumeSourceConfig(plain ...string) string {
	source := strings.Replace(validSourceConfig(), "          filesystem: xfs\n", "          filesystem: xfs\n"+volumeEncryption, 1)
	for _, node := range plain {
		disk := "byID: /dev/disk/by-id/ata-" + map[string]string{"cp-1": "cp", "worker-1": "worker"}[node] + "-data\n"
		source = strings.Replace(source, disk, disk+`            encryption:
              type: none
`, 1)
	}
	return source
}

func TestVolumeEncryptionAcrossNodeLayers(t *testing.T) {
	for _, test := range []struct {
		name, source string
		encrypted    map[string]bool
	}{
		{name: "not declared", source: validSourceConfig(), encrypted: map[string]bool{"cp-1": false, "worker-1": false}},
		{name: "cluster default", source: encryptedVolumeSourceConfig(), encrypted: map[string]bool{"cp-1": true, "worker-1": true}},
		{name: "node opts out", source: encryptedVolumeSourceConfig("worker-1"), encrypted: map[string]bool{"cp-1": true, "worker-1": false}},
		{name: "every node opts out", source: encryptedVolumeSourceConfig("cp-1", "worker-1"), encrypted: map[string]bool{"cp-1": false, "worker-1": false}},
	} {
		t.Run(test.name, func(t *testing.T) {
			archive, built, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, test.source)})
			if err != nil {
				t.Fatal(err)
			}
			wantFeature := test.encrypted["cp-1"] || test.encrypted["worker-1"]
			features := built.Manifest.Compatibility.RequiredInstallerFeatures
			if got := slices.Contains(features, "storage-encryption-v1"); got != wantFeature {
				t.Errorf("required installer features = %v, want storage encryption %v", features, wantFeature)
			}
			for node, want := range test.encrypted {
				selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: node, AllowMissingKatlosImage: true})
				if err != nil {
					t.Fatal(err)
				}
				volumes := selected.InstallManifest.Install.Volumes
				if len(volumes) != 1 || volumes[0].Encrypted() != want {
					t.Fatalf("node %s volumes = %+v, want data encrypted %v", node, volumes, want)
				}
				// Runtimes that predate the field refuse it even when it asks
				// for nothing.
				if !want && volumes[0].Encryption != nil {
					t.Errorf("node %s carries encryption %+v for an unencrypted volume", node, volumes[0].Encryption)
				}
			}
		})
	}
}

func TestVolumeEncryptionRefusals(t *testing.T) {
	partition := strings.Replace(encryptedVolumeSourceConfig(), `              disk:
                byID: /dev/disk/by-id/ata-cp-data
`, `              partition:
                byVolumeName: true
`, 1)
	for _, test := range []struct {
		name, source string
		want         []string
	}{
		{name: "partition selector under an encrypted default", source: partition, want: []string{"storage.volumes[0].encryption requires a disk selector", "select the whole disk with selector.disk"}},
		{name: "none with an unlock mechanism", source: strings.Replace(encryptedVolumeSourceConfig(), "type: luks2", "type: none", 1), want: []string{"encryption.unlock must be omitted with type none"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, test.source)})

			for _, want := range test.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("BuildArchive() error = %v, want %q", err, want)
				}
			}
		})
	}
}

func TestVolumeEncryptionInTheConfigDiff(t *testing.T) {
	for _, test := range []struct {
		name, before, after string
		changed             bool
	}{
		{name: "enabled", before: validSourceConfig(), after: encryptedVolumeSourceConfig(), changed: true},
		{name: "none written out", before: validSourceConfig(), after: encryptedVolumeSourceConfig("cp-1")},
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

			changed := slices.ContainsFunc(diff.Changes, func(change ConfigFieldChange) bool {
				return change.Path == `spec.nodes["cp-1"].storage.volumes["data"]`
			})
			if changed != test.changed {
				t.Fatalf("data volume changed = %v, want %v: %#v", changed, test.changed, diff.Changes)
			}
		})
	}
}
