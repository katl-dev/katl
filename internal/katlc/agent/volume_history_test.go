package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

// The node runs generation-0, as after a rollback to it, while a newer
// generation still records the data volume it provisioned on vdb.
func TestApplyAfterRollbackRequiresRebindToWipeVolume(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	recordVolumeGeneration(t, server.Root, "generation-volume", dataBinding)
	server.RunVolumeDiscovery = volumeDisksRunner("data-fs")
	server.volumeDevices = hermeticVolumeDevices(t)

	result, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
		ApiVersion: APIVersion, Kind: "ValidateConfigRequest", ClientRequestId: "req-after-rollback",
		Actor: "test-actor", ApplyMode: generation.ApplyModeAuto, CandidateGenerationId: "generation-after-rollback", NodeName: "node-a",
		ConfigYaml: strings.Join([]string{
			"apiVersion: katl.dev/v1alpha1",
			"kind: NodeConfigurationChange",
			"metadata:",
			"  sourceID: operator",
			"  desiredVersion: \"4\"",
			"apply:",
			"  mode: auto",
			"spec:",
			"  clusterDefaults:",
			"    volumes:",
			"      - name: data",
			"        selector:",
			"          disk:",
			"            serial: data-b",
			"        filesystem: xfs",
			"        wipe: true",
			"",
		}, "\n"),
	})

	message := result.GetFailureReason()
	if err != nil {
		message = err.Error()
	}
	if result.GetAccepted() || !strings.Contains(message, "--rebind-volume node-a/data") || !strings.Contains(message, "wipe: false") {
		t.Fatalf("validation = %+v, %v; want a refusal naming --rebind-volume node-a/data and how to keep the data", result, err)
	}
}

var dataBinding = generation.VolumeBinding{Name: "data", PartitionUUID: "data-part", FilesystemUUID: "data-fs"}

// Erasing storage the node has bound needs rebind authority, whatever the
// running generation and the volume's name say about it.
func TestErasingBoundStorageRequiresRebind(t *testing.T) {
	disk := func(name, serial string, wipe bool) manifest.Volume {
		return manifest.Volume{Name: name, Selector: manifest.VolumeSelector{Disk: &manifest.DiskSelector{Serial: serial}}, Filesystem: "xfs", Wipe: wipe}
	}
	partition := func(name, filesystem string, wipe bool) manifest.Volume {
		return manifest.Volume{Name: name, Selector: manifest.VolumeSelector{Partition: &manifest.PartitionSelector{PartUUID: "data-part"}}, Filesystem: filesystem, Wipe: wipe}
	}
	blank := `{"name":"vdc","path":"/dev/vdc","type":"disk","serial":"blank","size":4294967296,"ro":false,"mountpoints":[]}`
	tests := []struct {
		name            string
		current         []manifest.Volume
		currentBindings []generation.VolumeBinding
		desired         manifest.Volume
		rebinds         []string
		want            []string
		explains        []string // parts of the refusal an operator needs
	}{
		{name: "another name takes the disk", desired: disk("scratch", "data-b", true), want: []string{"cp-1/data"}},
		{name: "another name formats the partition", desired: partition("scratch", "xfs", true), want: []string{"cp-1/data"}},
		{
			name:    "bound partition volume changes filesystem",
			current: []manifest.Volume{partition("data", "ext4", true)}, currentBindings: []generation.VolumeBinding{dataBinding},
			desired: partition("data", "xfs", true), want: []string{"cp-1/data"},
		},
		{
			// The volume was since rebound to the attached disk, which a
			// rolled-back generation does not know.
			name:            "rollback past a disk replacement",
			current:         []manifest.Volume{disk("data", "data-a", true)},
			currentBindings: []generation.VolumeBinding{{Name: "data", PartitionUUID: "old-part", FilesystemUUID: "old-fs"}},
			desired:         disk("data", "data-b", true), want: []string{"cp-1/data"}, explains: []string{"PARTUUID=data-part", "wipe: false"},
		},
		{name: "authorised", desired: disk("data", "data-b", true), rebinds: []string{"cp-1/data"}},
		{name: "preserving the volume", desired: disk("data", "data-b", false)},
		{name: "wiping a blank disk", desired: disk("scratch", "blank", true)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			writeConfigApplyBaseState(t, root)
			recordVolumeGeneration(t, root, "generation-volume", dataBinding)

			_, err := planVolumeTransition(context.Background(), root, hermeticVolumeDevices(t), volumeDisksRunnerWith([]string{blank}, "data-fs"),
				volumesManifest(test.current...), volumesManifest(test.desired), test.currentBindings, "cp-1", nil, test.rebinds)

			var authority *VolumeRebindAuthorityError
			if errors.As(err, &authority) {
				if !slices.Equal(authority.Required, test.want) {
					t.Fatalf("required rebinds = %v, want %v", authority.Required, test.want)
				}
				for _, part := range test.explains {
					if !strings.Contains(err.Error(), part) {
						t.Fatalf("refusal = %v, want it to mention %q", err, part)
					}
				}
				return
			}
			if err != nil || test.want != nil {
				t.Fatalf("planVolumeTransition() error = %v, want required rebinds %v", err, test.want)
			}
		})
	}
}

// Without the node's binding history nothing shows that a disk is unused, so
// erasing it needs the operator's authority.
func TestUnreadableBindingHistoryRequiresRebindToWipe(t *testing.T) {
	desired := manifest.Volume{Name: "scratch", Selector: manifest.VolumeSelector{Disk: &manifest.DiskSelector{Serial: "data-b"}}, Filesystem: "xfs", Wipe: true}
	damage := map[string]string{
		"retired record":  generation.RetiredVolumeBindingsPath,
		"generation spec": generation.GenerationRecordsDir + "/generation-damaged/spec.json",
	}
	for name, path := range damage {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeConfigApplyBaseState(t, root)
			if err := os.MkdirAll(filepath.Dir(rootedRuntimePath(root, path)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(rootedRuntimePath(root, path), []byte("{"), 0o644); err != nil {
				t.Fatal(err)
			}
			plan := func(rebinds ...string) error {
				_, err := planVolumeTransition(context.Background(), root, hermeticVolumeDevices(t), volumeDisksRunner("data-fs"),
					volumesManifest(), volumesManifest(desired), nil, "cp-1", nil, rebinds)
				return err
			}

			err := plan()

			var authority *VolumeRebindAuthorityError
			if !errors.As(err, &authority) || !slices.Equal(authority.Required, []string{"cp-1/scratch"}) || !strings.Contains(err.Error(), "--rebind-volume cp-1/scratch") {
				t.Fatalf("planVolumeTransition() error = %v, want it to name --rebind-volume cp-1/scratch", err)
			}
			if err := plan("cp-1/scratch"); err != nil {
				t.Fatalf("planVolumeTransition() with authority error = %v", err)
			}
		})
	}
}

// What can still be read of a damaged history keeps protecting its volumes.
func TestDamagedBindingHistoryStillNamesReadableVolumes(t *testing.T) {
	root := t.TempDir()
	writeConfigApplyBaseState(t, root)
	recordVolumeGeneration(t, root, "generation-volume", dataBinding)
	if err := os.WriteFile(rootedRuntimePath(root, generation.RetiredVolumeBindingsPath), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	desired := manifest.Volume{Name: "scratch", Selector: manifest.VolumeSelector{Disk: &manifest.DiskSelector{Serial: "data-b"}}, Filesystem: "xfs", Wipe: true}

	_, err := planVolumeTransition(context.Background(), root, hermeticVolumeDevices(t), volumeDisksRunner("data-fs"),
		volumesManifest(), volumesManifest(desired), nil, "cp-1", nil, []string{"cp-1/scratch"})

	var authority *VolumeRebindAuthorityError
	if !errors.As(err, &authority) || !slices.Equal(authority.Required, []string{"cp-1/data"}) {
		t.Fatalf("planVolumeTransition() error = %v, want it to require cp-1/data", err)
	}
}

// recordVolumeGeneration records a committed generation holding bindings
// beside the generation the node runs.
func recordVolumeGeneration(t *testing.T, root, id string, bindings ...generation.VolumeBinding) {
	t.Helper()
	spec, state, err := generation.ReadGeneration(root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	spec.GenerationID, spec.Sysexts, spec.Confexts = id, nil, nil
	spec.Boot.LoaderEntryPath = "loader/entries/katl-" + id + ".conf"
	spec.VolumeBindings = bindings
	state, err = generation.NewGenerationStatus(spec, state.CommitState, state.BootState, state.HealthState, spec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, state, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
}
