package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/boothealth"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/manifest"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/systemdisk"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const testLUKSUUID = "0f6b0f3e-6a43-4f0a-9d1c-3b6f1c2d4e5a"

func encryptedStateVolume() (systemdisk.StateVolume, error) {
	return systemdisk.StateVolume{Partition: systemdisk.Partition{Name: "vda4", Number: 4, DiskSeq: 9}, LUKSUUID: testLUKSUUID}, nil
}

func plaintextStateVolume() (systemdisk.StateVolume, error) {
	return systemdisk.StateVolume{Partition: systemdisk.Partition{Name: "vda4", Number: 4, DiskSeq: 9}}, nil
}

func unreadableStateVolume() (systemdisk.StateVolume, error) {
	return systemdisk.StateVolume{}, errors.New("sysfs is unavailable")
}

// cryptenrollSlots answers the slot listing for the encrypted test partition.
func cryptenrollSlots(_ context.Context, argv []string, _ func(int)) ToolResult {
	if !slices.Equal(argv, []string{"systemd-cryptenroll", "/dev/disk/by-diskseq/9-part4"}) {
		return ToolResult{Err: fmt.Errorf("unexpected command %q", argv), ExitStatus: 1}
	}
	return ToolResult{Stdout: []byte("SLOT TYPE\n   0 password\n   1 tpm2\n")}
}

func TestNodeStatusReportsStateEncryption(t *testing.T) {
	for _, test := range []struct {
		name, requested    string
		observed           stateVolumeReader
		actual, state      string
		credentials        []string
		uuid, health, says string
	}{
		{name: "encrypted as requested", requested: manifest.EncryptionLUKS2, observed: encryptedStateVolume,
			actual: "luks2", state: "unlocked", credentials: []string{"password", "tpm2"}, uuid: testLUKSUUID, health: boothealth.Healthy},
		{name: "plaintext as requested", requested: manifest.EncryptionNone, observed: plaintextStateVolume,
			actual: "none", health: boothealth.Healthy},
		{name: "requested encrypted, actually plaintext", requested: manifest.EncryptionLUKS2, observed: plaintextStateVolume,
			actual: "none", health: boothealth.Unhealthy, says: "encryption is none and the configuration requests luks2"},
		{name: "requested plaintext, actually encrypted", requested: manifest.EncryptionNone, observed: encryptedStateVolume,
			actual: "luks2", state: "unlocked", credentials: []string{"password", "tpm2"}, uuid: testLUKSUUID,
			health: boothealth.Unhealthy, says: "encryption is luks2 and the configuration requests none"},
		{name: "requested encrypted, unreadable", requested: manifest.EncryptionLUKS2, observed: unreadableStateVolume,
			health: boothealth.Unknown, says: "sysfs is unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, _ := knownGoodNode(t, healthSucceeded)
			server.readManagementNetwork = readReadyManagementNetwork
			server.readStateVolume = test.observed
			server.RunVolumeDiscovery = cryptenrollSlots
			server.encryptionCommands = &countingCredentialRunner{}
			writeStateEncryptionManifest(t, server.Root, test.requested)

			report, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
			if err != nil {
				t.Fatal(err)
			}

			got := report.GetStateEncryption()
			if got.GetRequestedType() != test.requested || got.GetActualType() != test.actual || got.GetState() != test.state ||
				got.GetLuksUuid() != test.uuid || !slices.Equal(got.GetCredentialTypes(), test.credentials) {
				t.Fatalf("state encryption = %v", got)
			}
			if report.GetBootHealthState() != test.health || !strings.Contains(report.GetBootHealthDiagnostic(), test.says) {
				t.Fatalf("boot health = %s (%s), want %s saying %q", report.GetBootHealthState(), report.GetBootHealthDiagnostic(), test.health, test.says)
			}
		})
	}
}

// tpmRunner is a TPM that either opens the state partition or does not.
type tpmRunner struct {
	countingCredentialRunner
	opens bool
}

func (r *tpmRunner) Run(_ context.Context, name string, args ...string) error {
	switch {
	case name == "systemd-cryptenroll" && !r.opens:
		return errors.New("TPM key integrity check failed")
	case name == "systemd-creds":
		// Sealing and unsealing copy the value, from the second-last
		// argument to the last.
		value, err := os.ReadFile(args[len(args)-2])
		if err != nil {
			return err
		}
		return os.WriteFile(args[len(args)-1], value, 0o600)
	}
	return nil
}

func TestNodeStatusWarnsWhileTPMDoesNotUnlockState(t *testing.T) {
	server := encryptedNode(t, &countingCredentialRunner{})
	server.readManagementNetwork = readReadyManagementNetwork
	tpm := &tpmRunner{}
	server.encryptionCommands = tpm
	writeStateEncryptionManifest(t, server.Root, manifest.EncryptionLUKS2)
	// warnings reports whether each status names the remedy, with the health.
	warnings := func(ctx context.Context) (string, bool, bool) {
		t.Helper()
		report, err := server.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		const remedy = "katlctl node encryption enroll-tpm"
		return report.GetBootHealthState(), strings.Contains(report.GetBootHealthDiagnostic(), remedy),
			strings.Contains(report.GetStateEncryption().GetDiagnostic(), remedy)
	}

	// The header still lists a TPM credential that does not open the volume.
	health, node, volume := warnings(t.Context())

	if health != boothealth.Healthy || !node || !volume {
		t.Fatalf("with a TPM that cannot unlock: health %s, warnings %t %t, want healthy and both", health, node, volume)
	}

	// enroll-tpm clears it without a reboot.
	tpm.opens = true
	if _, err := server.EnrollStorageTPM(t.Context(), &agentapi.EnrollStorageTPMRequest{
		ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName,
		ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0",
		Volume: &agentapi.VolumeRecoveryKeys{Volume: "state", Keys: []string{testStorageKey}},
	}); err != nil {
		t.Fatal(err)
	}

	health, node, volume = warnings(t.Context())

	if health != boothealth.Healthy || node || volume {
		t.Fatalf("after enroll-tpm: health %s, warnings %t %t, want healthy and neither", health, node, volume)
	}
}

// A request that ends while the TPM is asked observes nothing about it.
func TestCancelledTPMQuestionIsAskedAgain(t *testing.T) {
	server := newTestServer(t)
	tpm := &tpmRunner{}
	server.encryptionCommands = tpm
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	server.tpmCannotUnlock(cancelled, "/dev/disk/by-diskseq/9-part4")
	tpm.opens = true

	if server.tpmCannotUnlock(t.Context(), "/dev/disk/by-diskseq/9-part4") {
		t.Fatal("a cancelled question was remembered")
	}
}

// writeStateEncryptionManifest records what the node's configuration requests
// for its state partition.
func writeStateEncryptionManifest(t *testing.T, root, requested string) {
	t.Helper()
	value := bootstrapRuntimeManifest("control-plane")
	value.Node.Identity.SSH.AuthorizedKeys = []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl@example"}
	value.Install.TargetDisk.ByID = "/dev/disk/by-id/test-root"
	value.Install.WipeTarget = true
	value.KatlosImage.URL = "https://example.test/katlos-install.squashfs"
	value.KatlosImage.SizeBytes = 1
	value.Install.State.Encryption = &manifest.Encryption{Type: requested}
	if requested == manifest.EncryptionLUKS2 {
		value.Install.State.Encryption.Unlock = &manifest.Unlock{TPM2: &manifest.TPM2Unlock{}}
	}
	if err := configapply.WriteGenerationManifest(root, "generation-0", value); err != nil {
		t.Fatal(err)
	}
}

func TestSelectGenerationRefusesRuntimeWithoutNeededCapability(t *testing.T) {
	const (
		released   = "usr/lib/katl/configuration-capabilities-v1"
		facts      = "usr/lib/katl/target-facts.json"
		otherSlot  = "cccccccc-1111-2222-3333-444444444444"
		absentSlot = "dddddddd-1111-2222-3333-444444444444"
	)
	encryption := map[string]string{facts: `{"schemaVersion":2,"capabilities":{"node":["storage-encryption-v1"]}}`}
	sharedBase := map[string]string{released: "shared-kubelet-base-v1\n"}
	for _, test := range []struct {
		name     string
		declares map[string]string
		observed stateVolumeReader
		// slot holds the selected generation's root; empty is otherSlot.
		slot string
		// volume is the encryption of the selected generation's data volume.
		volume     string
		sharedBase bool
		// refused is part of the expected refusal; empty expects none.
		refused string
	}{
		{name: "encrypted volume", declares: sharedBase, observed: plaintextStateVolume, volume: manifest.EncryptionLUKS2, refused: "volume vault is encrypted"},
		{name: "encrypted volume, declared", declares: encryption, observed: plaintextStateVolume, volume: manifest.EncryptionLUKS2},
		{name: "plaintext volume", declares: sharedBase, observed: plaintextStateVolume, volume: manifest.EncryptionNone},
		{name: "encrypted state", declares: sharedBase, observed: encryptedStateVolume, refused: "the state partition is encrypted"},
		{name: "encrypted state, declared", declares: encryption, observed: encryptedStateVolume},
		{name: "unreadable state", declares: sharedBase, observed: unreadableStateVolume, refused: "check whether state is encrypted"},
		{name: "unreadable state, declared", declares: encryption, observed: unreadableStateVolume},
		{name: "plaintext state", observed: plaintextStateVolume},
		{name: "shared kubelet base", observed: plaintextStateVolume, sharedBase: true, refused: "shared-kubelet-base-v1"},
		{name: "shared kubelet base, declared", declares: sharedBase, observed: plaintextStateVolume, sharedBase: true},
		{name: "root slot that cannot be read", declares: encryption, observed: encryptedStateVolume, slot: absentSlot, refused: "its declaration could not be read"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newTestServer(t)
			writeCleanGenerationZeroState(t, server.Root)
			spec, _, err := generation.ReadGeneration(server.Root, "generation-0")
			if err != nil {
				t.Fatal(err)
			}
			spec.GenerationID = "earlier"
			spec.Confexts = nil
			spec.Boot.LoaderEntryPath = "loader/entries/katl-earlier.conf"
			spec.Root.PartitionUUID = otherSlot
			if test.slot != "" {
				spec.Root.PartitionUUID = test.slot
			}
			state, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, spec.CreatedAt)
			if err != nil {
				t.Fatal(err)
			}
			if err := generation.WriteGeneration(server.Root, spec, state, generation.ExtensionRecords{}); err != nil {
				t.Fatal(err)
			}
			config := validVolumeStatusManifest()
			config.Install.Volumes = nil
			if test.volume != "" {
				config.Install.Volumes = []manifest.Volume{{
					Name: "vault", Selector: manifest.VolumeSelector{Disk: &manifest.DiskSelector{Serial: "vault"}}, Filesystem: "xfs",
					Encryption: &manifest.Encryption{Type: test.volume},
				}}
				if test.volume == manifest.EncryptionLUKS2 {
					config.Install.Volumes[0].Encryption.Unlock = &manifest.Unlock{TPM2: &manifest.TPM2Unlock{}}
				}
			}
			if test.sharedBase {
				plan := bootstrapRuntimeKubeadmConfigs("control-plane")["default"]
				plan.SharedKubeletBase = true
				config.Node.Kubernetes.Kubeadm.ConfigRef = plan.Name
				if err := configapply.WriteGenerationKubeadmConfig(server.Root, "earlier", testNodeInput(t, plan)); err != nil {
					t.Fatal(err)
				}
			}
			if err := configapply.WriteGenerationManifest(server.Root, "earlier", config); err != nil {
				t.Fatal(err)
			}

			// The selected generation's root is not the booted one.
			host := newHostDisks(t, hostDisk{name: "vda", seq: 1, partitions: []hostPartition{
				{1, "KATL_ESP", "esp-partuuid", espType},
				{2, "KATL_ROOT_A", "aaaaaaaa-1111-2222-3333-444444444444", rootType},
				{3, "KATL_ROOT_B", otherSlot, rootType},
				{4, "KATL_STATE", "state-partuuid", stateType},
			}})
			writeTestFile(t, filepath.Join(server.Root, "dev/vda3"), runtimeHolding(t, test.declares))
			server.readStateVolume = test.observed
			server.volumeDevices = hermeticVolumeDevices(t)
			server.volumeDevices.bootedDisk = host.booted(0, 2)
			server.RunVolumeDiscovery = decoyDiskRunner("")
			reached := false
			server.MountBootRoot = func(context.Context, string) error { reached = true; return errors.New("stop after preflight") }

			_, err = server.SelectGeneration(t.Context(), &agentapi.GenerationMutationRequest{
				GenerationId: "earlier", ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName,
				ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0",
			})

			if test.refused != "" {
				if reached || status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), test.refused) {
					t.Fatalf("SelectGeneration() = %v (boot entries reached: %t), want a refusal saying %q", err, reached, test.refused)
				}
				return
			}
			// A selected volume still has to resolve, which this node's disks
			// do not provide for; only a generation without one gets further.
			if strings.Contains(fmt.Sprint(err), "capability") || test.volume == "" && !reached {
				t.Fatalf("SelectGeneration() = %v (boot entries reached: %t), want no capability refusal", err, reached)
			}
		})
	}
}
