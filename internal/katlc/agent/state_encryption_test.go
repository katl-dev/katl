package agent

import (
	"context"
	"errors"
	"fmt"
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

func TestSelectGenerationRefusesRuntimeThatCannotUnlockState(t *testing.T) {
	for _, test := range []struct {
		name, runtime string
		observed      stateVolumeReader
		refused       bool
	}{
		{name: "older runtime, encrypted state", runtime: "2026.12.1", observed: encryptedStateVolume, refused: true},
		{name: "older candidate, encrypted state", runtime: "2026.12.1-rc.1", observed: encryptedStateVolume, refused: true},
		{name: "older runtime, unreadable state", runtime: "2026.12.1", observed: unreadableStateVolume, refused: true},
		{name: "older runtime, plaintext state", runtime: "2026.12.1", observed: plaintextStateVolume},
		{name: "first runtime that unlocks", runtime: "2026.12.2", observed: encryptedStateVolume},
		{name: "development build", runtime: "0.0.0-dev", observed: encryptedStateVolume},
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
			spec.Root.RuntimeVersion = test.runtime
			state, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, spec.CreatedAt)
			if err != nil {
				t.Fatal(err)
			}
			if err := generation.WriteGeneration(server.Root, spec, state, nil); err != nil {
				t.Fatal(err)
			}
			server.readStateVolume = test.observed
			server.volumeDevices = hermeticVolumeDevices(t)
			server.RunVolumeDiscovery = decoyDiskRunner("")
			reached := false
			server.MountBootRoot = func(context.Context, string) error { reached = true; return errors.New("stop after preflight") }

			_, err = server.SelectGeneration(t.Context(), &agentapi.GenerationMutationRequest{
				GenerationId: "earlier", ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName,
				ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0",
			})

			if reached == test.refused {
				t.Fatalf("SelectGeneration() = %v (boot entries reached: %t), want refusal %t", err, reached, test.refused)
			}
			if test.refused && (status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "unlock")) {
				t.Fatalf("SelectGeneration() error = %v, want a refusal naming unlocking", err)
			}
		})
	}
}
