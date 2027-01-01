package agent

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/manifest"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

func passwordAndTPMSlots(context.Context, []string, func(int)) ToolResult {
	return ToolResult{Stdout: []byte("SLOT TYPE\n   0 password\n   1 tpm2\n")}
}

func TestVolumeEncryptionIsReadFromTheDisk(t *testing.T) {
	luks := func(version string, children ...discovery.BlockDevice) discovery.BlockDevice {
		return discovery.BlockDevice{FilesystemSignature: "crypto_LUKS", FilesystemVersion: version, FilesystemUUID: "luks-uuid", Partitions: children}
	}
	for _, test := range []struct {
		name      string
		encrypted bool
		partition *discovery.BlockDevice
		actual    string
		state     string
	}{
		{name: "locked", encrypted: true, partition: new(luks("2")), actual: "luks2", state: "locked"},
		{name: "unlocked", encrypted: true, partition: new(luks("2", discovery.BlockDevice{Type: discovery.DeviceCrypt})), actual: "luks2", state: "unlocked"},
		{name: "another container", encrypted: true, partition: new(luks("1")), state: "unsupported"},
		{name: "empty", encrypted: true, partition: &discovery.BlockDevice{}, actual: "none", state: "uninitialised"},
		{name: "plaintext", partition: &discovery.BlockDevice{FilesystemSignature: "xfs", FilesystemUUID: "data-fs"}, actual: "none"},
		// The recorded filesystem UUID no longer matches, and the report is of
		// what the partition holds.
		{name: "recreated without encryption", encrypted: true, partition: &discovery.BlockDevice{FilesystemSignature: "xfs", FilesystemUUID: "new-fs"}, actual: "none"},
		{name: "detached", encrypted: true, state: "missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			set := volumeSet{system: discovery.BlockDevice{Path: "/dev/vda"}}
			if test.partition != nil {
				partition := *test.partition
				partition.Path, partition.PartitionUUID = "/dev/vdb1", "data-part"
				set.facts.BlockDevices = []discovery.BlockDevice{{Path: "/dev/vdb", Partitions: []discovery.BlockDevice{partition}}}
			}
			volume := manifest.Volume{Name: "data"}
			if test.encrypted {
				volume.Encryption = encryption
			}

			got := volumeEncryption(context.Background(), set, volume, disk.VolumeBinding{Name: "data", PartitionUUID: "data-part", FilesystemUUID: "data-fs"}, passwordAndTPMSlots)

			if got.GetRequestedType() != volume.EncryptionType() || got.GetActualType() != test.actual || got.GetState() != test.state {
				t.Fatalf("encryption = %v, want actual %q and state %q", got, test.actual, test.state)
			}
			if luks2 := test.actual == "luks2"; luks2 != (got.GetLuksUuid() == "luks-uuid") || luks2 != (len(got.GetCredentialTypes()) > 0) {
				t.Fatalf("encryption = %v, want the header's UUID and credentials only for LUKS2", got)
			}
		})
	}
}

// recordingCredentialRunner accepts every command, with a TPM that unseals
// what it seals.
type recordingCredentialRunner struct{ commands []string }

func (r *recordingCredentialRunner) Run(_ context.Context, name string, args ...string) error {
	r.commands = append(r.commands, name+" "+strings.Join(args, " "))
	if name != "systemd-creds" {
		return nil
	}
	data, err := os.ReadFile(args[len(args)-2])
	if err != nil {
		return err
	}
	return os.WriteFile(args[len(args)-1], data, 0o600)
}

func (r *recordingCredentialRunner) RunInput(ctx context.Context, _ string, name string, args ...string) error {
	return r.Run(ctx, name, args...)
}

// encryptedVolumeNode is a node whose encrypted volume data stayed locked, as
// after its TPM was replaced. mounts says whether activation mounts it.
type encryptedVolumeNode struct {
	*testServer
	credentials *recordingCredentialRunner
	restarted   bool
	mounts      bool
}

func newEncryptedVolumeNode(t *testing.T) *encryptedVolumeNode {
	t.Helper()
	credentials := &recordingCredentialRunner{}
	node := &encryptedVolumeNode{testServer: encryptedNode(t, &countingCredentialRunner{}), credentials: credentials, mounts: true}
	node.encryptionCommands = credentials
	spec, state, err := generation.ReadGeneration(node.Root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(node.Root, "var/lib/katl/generations/generation-0")); err != nil {
		t.Fatal(err)
	}
	spec.VolumeBindings = []generation.VolumeBinding{{Name: "data", PartitionUUID: "data-part", FilesystemUUID: "data-fs"}}
	state, err = generation.NewGenerationStatus(spec, state.CommitState, state.BootState, state.HealthState, spec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(node.Root, spec, state, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	mounted := validVolumeStatusManifest()
	mounted.Install.Volumes = []manifest.Volume{{
		Name: "data", Selector: manifest.VolumeSelector{Disk: &manifest.DiskSelector{ByID: "/dev/disk/by-id/virtio-katl-data"}}, Filesystem: "xfs", Encryption: encryption,
	}}
	if err := configapply.WriteGenerationManifest(node.Root, "generation-0", mounted); err != nil {
		t.Fatal(err)
	}
	disks := volumeDisksRunner("data-fs")
	node.volumeDevices = hermeticVolumeDevices(t)
	node.RunVolumeDiscovery = func(ctx context.Context, argv []string, progress func(int)) ToolResult {
		switch {
		case argv[0] == "lsblk":
			result := disks(ctx, argv, progress)
			result.Stdout = []byte(strings.Replace(string(result.Stdout), `"fstype":"xfs","uuid":"data-fs"`, `"fstype":"crypto_LUKS","fsver":"2","uuid":"data-fs"`, 1))
			return result
		case argv[0] == "systemctl" && argv[1] == "show":
			if node.restarted && node.mounts {
				return ToolResult{Stdout: []byte("ActiveState=active\nJob=\n")}
			}
			return ToolResult{Stdout: []byte("ActiveState=inactive\nJob=\n")}
		case argv[0] == "systemctl" && argv[1] == "is-active":
			if node.restarted && node.mounts {
				return ToolResult{}
			}
			return ToolResult{ExitStatus: 3}
		case argv[0] == "systemctl":
			node.restarted = slices.Equal(argv[1:], []string{"restart", "katl-volumes-activate.service"})
			return ToolResult{}
		case argv[0] == "systemd-cryptenroll":
			return passwordAndTPMSlots(ctx, argv, progress)
		default:
			return disks(ctx, argv, progress)
		}
	}
	return node
}

func (n *encryptedVolumeNode) enroll(t *testing.T, volume string) (*agentapi.StorageCredentialsResult, error) {
	t.Helper()
	return n.EnrollStorageTPM(t.Context(), &agentapi.EnrollStorageTPMRequest{
		ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName,
		ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0",
		Volume: &agentapi.VolumeRecoveryKeys{Volume: volume, Keys: []string{testStorageKey}},
	})
}

func TestEnrollingTheTPMOfADataVolumeMountsIt(t *testing.T) {
	for _, mounts := range []bool{true, false} {
		node := newEncryptedVolumeNode(t)
		node.mounts = mounts

		reply, err := node.enroll(t, "data")

		if err != nil || !reply.GetTpmUnlocks() || reply.GetLuksUuid() != "data-fs" || !node.restarted {
			t.Fatalf("EnrollStorageTPM() = %v, %v, activation restarted = %v", reply, err, node.restarted)
		}
		if (reply.GetDiagnostic() == "") != mounts {
			t.Fatalf("diagnostic = %q with a volume that mounts = %v", reply.GetDiagnostic(), mounts)
		}
		// The binding selects the partition, and nothing else is opened.
		devices := 0
		for _, command := range node.credentials.commands {
			if strings.Contains(command, "/dev/") {
				devices++
				if !strings.Contains(command, "/dev/vdb1") {
					t.Errorf("command on another device: %q", command)
				}
			}
		}
		if devices == 0 {
			t.Fatalf("no command opened the volume: %q", node.credentials.commands)
		}
	}
}

// With logs still locked, the restart of activation fails at once while
// systemd is still mounting data.
func TestStartVolumeWaitsForItsMountWhileAnotherVolumeIsLocked(t *testing.T) {
	for _, settled := range []string{"active", "failed"} {
		t.Run(settled, func(t *testing.T) {
			pending, restarted := 2, false
			run := func(_ context.Context, argv []string, _ func(int)) ToolResult {
				switch argv[1] {
				case "restart":
					restarted = true
					return ToolResult{ExitStatus: 1}
				case "is-active":
					return ToolResult{ExitStatus: 3}
				}
				if unit := argv[len(argv)-1]; !restarted || unit != "var-mnt-data.mount" {
					return ToolResult{Err: fmt.Errorf("unexpected observation of %s", unit)}
				}
				if pending > 0 {
					pending--
					return ToolResult{Stdout: []byte("ActiveState=inactive\nJob=412\n")}
				}
				return ToolResult{Stdout: []byte("ActiveState=" + settled + "\nJob=\n")}
			}

			err := startVolume(t.Context(), "data", run)

			if (err == nil) != (settled == "active") {
				t.Fatalf("startVolume() = %v with a mount that ends %s", err, settled)
			}
		})
	}
}

func TestEnrollTPMRefusesAVolumeThatIsNotEncrypted(t *testing.T) {
	node := newEncryptedVolumeNode(t)

	for _, name := range []string{"removed", "unknown", ""} {
		if _, err := node.enroll(t, name); status.Code(err) != codes.InvalidArgument {
			t.Errorf("EnrollStorageTPM(%q) error = %v, want InvalidArgument", name, err)
		}
	}
	if len(node.credentials.commands) != 0 {
		t.Fatalf("refusals ran %q", node.credentials.commands)
	}
}

// A container other than the bound one takes no credential change, even with a
// key that would open it.
func TestCredentialChangesRefuseAStaleVolumeBinding(t *testing.T) {
	rotate := rotateRequest(testStorageKey)
	rotate.Volume = &agentapi.VolumeRecoveryKeys{Volume: "data", Keys: []string{testStorageKey}}
	for name, change := range map[string]func(*encryptedVolumeNode) error{
		"enroll-tpm": func(node *encryptedVolumeNode) error {
			_, err := node.enroll(t, "data")
			return err
		},
		"rotate-recovery-key": func(node *encryptedVolumeNode) error {
			_, err := node.RotateRecoveryKey(t.Context(), rotate)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			node := newEncryptedVolumeNode(t)
			read := node.RunVolumeDiscovery
			node.RunVolumeDiscovery = func(ctx context.Context, argv []string, progress func(int)) ToolResult {
				result := read(ctx, argv, progress)
				if argv[0] == "lsblk" {
					result.Stdout = bytes.ReplaceAll(result.Stdout, []byte(`"uuid":"data-fs"`), []byte(`"uuid":"another-container"`))
				}
				return result
			}

			err := change(node)

			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "filesystem UUID another-container") {
				t.Fatalf("error = %v, want the stale binding", err)
			}
			if len(node.credentials.commands) != 0 || node.restarted {
				t.Fatalf("refusal ran %q, activation restarted = %v", node.credentials.commands, node.restarted)
			}
		})
	}
}

func TestNodeStatusNamesEnrollTPMForALockedVolume(t *testing.T) {
	node := newEncryptedVolumeNode(t)

	reply, err := node.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})

	if err != nil || len(reply.GetVolumes()) != 1 {
		t.Fatalf("GetNodeStatus() = %v, %v", reply.GetVolumes(), err)
	}
	volume := reply.GetVolumes()[0]
	for surface, diagnostic := range map[string]string{"node status": volume.GetFailureDiagnostic(), "encryption status": volume.GetEncryption().GetDiagnostic()} {
		if !strings.Contains(diagnostic, "katlctl node encryption enroll-tpm") {
			t.Errorf("%s diagnostic = %q, want enroll-tpm named", surface, diagnostic)
		}
	}
}
