package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

func TestNodeVolumeStatusReportsMountHealthAndDiagnostic(t *testing.T) {
	root := t.TempDir()
	installManifest := validVolumeStatusManifest()
	installManifest.Install.Volumes = []manifest.Volume{{
		Name: "local-hostpath", Selector: manifest.VolumeSelector{Partition: &manifest.PartitionSelector{}}, Filesystem: "xfs",
	}}
	if err := configapply.WriteGenerationManifest(root, "generation-1", installManifest); err != nil {
		t.Fatal(err)
	}
	runner := func(_ context.Context, argv []string, _ func(int)) ToolResult {
		switch argv[0] {
		case "systemctl":
			return ToolResult{Stdout: []byte("LoadState=loaded\nActiveState=failed\nSubState=failed\nResult=exit-code\nStateChangeTimestamp=now\n")}
		case "journalctl":
			return ToolResult{Stdout: []byte("mount: wrong fs type")}
		default:
			t.Fatalf("unexpected argv: %#v", argv)
			return ToolResult{}
		}
	}
	noDiscovery := func(context.Context, []string, func(int)) ToolResult {
		return ToolResult{Err: errors.New("discovery unavailable")}
	}
	status, err := nodeVolumeStatus(context.Background(), root, "generation-1", runner, hermeticVolumeDevices(t), noDiscovery)
	if err != nil {
		t.Fatalf("nodeVolumeStatus() error = %v", err)
	}
	if len(status) != 1 || status[0].GetName() != "local-hostpath" || status[0].GetMountPath() != "/var/mnt/local-hostpath" {
		t.Fatalf("status = %#v", status)
	}
	if status[0].GetActiveState() != "failed" || !strings.Contains(status[0].GetFailureDiagnostic(), "wrong fs type") {
		t.Fatalf("failed volume status = %#v", status[0])
	}
}

func validVolumeStatusManifest() manifest.Manifest {
	return manifest.Manifest{
		APIVersion: manifest.APIVersion,
		Kind:       manifest.Kind,
		Node: manifest.NodeConfig{
			Identity: manifest.NodeIdentity{
				Hostname: "node-1",
				SSH: manifest.SSHIdentity{AuthorizedKeys: []string{
					"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl",
				}},
			},
			SystemRole: "worker",
		},
		Install: manifest.InstallConfig{
			WipeTarget: true,
			TargetDisk: manifest.DiskSelector{ByID: "/dev/disk/by-id/test-root"},
		},
		KatlosImage: manifest.KatlosImage{
			LocalRef: "images/katlos.raw", SHA256: strings.Repeat("a", 64), SizeBytes: 1024,
			Version: "0.1.0", Architecture: "x86_64", Role: "install",
		},
	}
}

func TestNodeVolumeStatusNamesOtherStorageAtTheMountPoint(t *testing.T) {
	other := `{"name":"vdd","path":"/dev/vdd","type":"disk","serial":"other","size":4294967296,"ro":false,"mountpoints":[],"children":[{"name":"vdd1","path":"/dev/vdd1","type":"part","size":4293918720,"ro":false,"fstype":"xfs","uuid":"other-fs","partuuid":"other-part","mountpoints":["/var/mnt/data"]}]}`
	for _, test := range []struct {
		name           string
		filesystemUUID string
		mounted        []string
		wantSource     string
		wantDiagnostic []string
	}{
		{name: "bound storage", filesystemUUID: "data-fs", mounted: []string{"/dev/vdb1"}, wantSource: "PARTUUID=data-part"},
		{
			name: "replacement partition", filesystemUUID: "data-fs", mounted: []string{"/dev/vdd1"}, wantSource: "PARTUUID=other-part",
			wantDiagnostic: []string{"mounted from PARTUUID=other-part, not from PARTUUID=data-part", "reboot the node"},
		},
		{
			name: "replacement mounted over bound storage", filesystemUUID: "data-fs", mounted: []string{"/dev/vdb1", "/dev/vdd1"}, wantSource: "PARTUUID=other-part",
			wantDiagnostic: []string{"mounted from PARTUUID=other-part"},
		},
		{
			name: "recreated filesystem", filesystemUUID: "new-fs", mounted: []string{"/dev/vdb1"}, wantSource: "PARTUUID=data-part",
			wantDiagnostic: []string{"not the volume's recorded storage", "--rebind-volume node-1/data"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			writeCleanGenerationZeroState(t, root)
			writeVolumeGeneration(t, root, "generation-1")
			units := func(context.Context, []string, func(int)) ToolResult {
				return ToolResult{Stdout: []byte("LoadState=loaded\nActiveState=active\nSubState=mounted\nResult=success\n")}
			}
			disks := volumeDisksRunnerWith([]string{other}, test.filesystemUUID)
			mounts := make([]string, 0, len(test.mounted))
			for _, source := range test.mounted {
				mounts = append(mounts, fmt.Sprintf(`{"source":%q,"target":"/var/mnt/data","fstype":"xfs","options":"rw"}`, source))
			}
			discovery := func(ctx context.Context, argv []string, progress func(int)) ToolResult {
				if argv[0] == "findmnt" {
					return ToolResult{Stdout: []byte(`{"filesystems":[` + strings.Join(mounts, ",") + `]}`)}
				}
				return disks(ctx, argv, progress)
			}

			status, err := nodeVolumeStatus(context.Background(), root, "generation-1", units, hermeticVolumeDevices(t), discovery)

			if err != nil {
				t.Fatalf("nodeVolumeStatus() error = %v", err)
			}
			if len(status) != 1 || status[0].GetMountSource() != test.wantSource {
				t.Fatalf("volume status = %#v, want source %s", status, test.wantSource)
			}
			diagnostic := status[0].GetFailureDiagnostic()
			if len(test.wantDiagnostic) == 0 && diagnostic != "" {
				t.Fatalf("diagnostic = %q, want none", diagnostic)
			}
			for _, want := range test.wantDiagnostic {
				if !strings.Contains(diagnostic, want) {
					t.Fatalf("diagnostic = %q, want it to say %q", diagnostic, want)
				}
			}
		})
	}
}

func TestNodeVolumeStatusNamesMappingOpenOnOtherStorage(t *testing.T) {
	root := t.TempDir()
	writeCleanGenerationZeroState(t, root)
	writeVolumeGeneration(t, root, "generation-1")
	mounted, err := generationManifest(root, "generation-1")
	if err != nil {
		t.Fatal(err)
	}
	mounted.Install.Volumes[0].Encryption = encryption
	if err := configapply.WriteGenerationManifest(root, "generation-1", mounted); err != nil {
		t.Fatal(err)
	}
	mapping := func(name, fsUUID string) string {
		return fmt.Sprintf(`"children":[{"name":%q,"path":"/dev/mapper/%s","type":"crypt","size":4277141504,"ro":false,"fstype":"xfs","uuid":%q,"mountpoints":["/var/mnt/data"]}]`, name, name, fsUUID)
	}
	bound := `{"name":"vdb","path":"/dev/vdb","type":"disk","serial":"bound","size":4294967296,"ro":false,"mountpoints":[],"children":[{"name":"vdb1","path":"/dev/vdb1","type":"part","size":4293918720,"ro":false,"fstype":"crypto_LUKS","fsver":"2","uuid":"data-fs","partuuid":"data-part","mountpoints":[]}]}`
	other := `{"name":"vdd","path":"/dev/vdd","type":"disk","serial":"other","size":4294967296,"ro":false,"mountpoints":[],"children":[{"name":"vdd1","path":"/dev/vdd1","type":"part","size":4293918720,"ro":false,"fstype":"crypto_LUKS","fsver":"2","uuid":"other-luks","partuuid":"other-part","mountpoints":[],` + mapping("katl-volume-data", "new-fs") + `}]}`
	disks := volumeDisksRunnerWith([]string{bound, other})
	discovery := func(ctx context.Context, argv []string, progress func(int)) ToolResult {
		if argv[0] == "findmnt" {
			return ToolResult{Stdout: []byte(`{"filesystems":[{"source":"/dev/mapper/katl-volume-data","target":"/var/mnt/data","fstype":"xfs","options":"rw"}]}`)}
		}
		return disks(ctx, argv, progress)
	}
	units := func(context.Context, []string, func(int)) ToolResult {
		return ToolResult{Stdout: []byte("LoadState=loaded\nActiveState=active\nSubState=mounted\nResult=success\n")}
	}

	status, err := nodeVolumeStatus(context.Background(), root, "generation-1", units, hermeticVolumeDevices(t), discovery)

	if err != nil {
		t.Fatalf("nodeVolumeStatus() error = %v", err)
	}
	if len(status) != 1 || status[0].GetMountSource() != "PARTUUID=other-part" || !strings.Contains(status[0].GetFailureDiagnostic(), "not from PARTUUID=data-part") {
		t.Fatalf("volume status = %#v, want the mapping's own partition reported", status)
	}
}
