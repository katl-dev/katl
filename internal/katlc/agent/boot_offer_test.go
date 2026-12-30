package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

// writeRetainedGeneration adds a known-good generation that copies
// generation-0's configuration and boots another root slot.
func writeRetainedGeneration(t *testing.T, root, id, partitionUUID string) {
	t.Helper()
	spec, _, err := generation.ReadGeneration(root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	spec.GenerationID = id
	spec.Confexts = nil
	spec.Sysexts = nil
	spec.Root.Slot = "root-b"
	spec.Root.PartitionUUID = partitionUUID
	spec.Boot.UKIPath = "/efi/EFI/katl/katl-" + id + ".efi"
	spec.Boot.LoaderEntryPath = "loader/entries/katl-" + id + ".conf"
	status, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, spec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, status, nil); err != nil {
		t.Fatal(err)
	}
	writeTestBootArtifacts(t, root, spec)
}

func TestApplyingAnEncryptedVolumeWithholdsGenerationsThatCannotUnlockIt(t *testing.T) {
	const otherSlot = "cccccccc-1111-2222-3333-444444444444"
	server := newTestServer(t)
	// The node has both root slots, which the retained generation needs to be
	// bootable at all.
	disks := newHostDisks(t, hostDisk{name: "vda", seq: 1, partitions: []hostPartition{
		{1, "KATL_ROOT_A", "11111111-1111-1111-1111-111111111111", rootType},
		{2, "KATL_ESP", "esp-partuuid", espType},
		{3, "KATL_ROOT_B", otherSlot, rootType},
		{4, "KATL_STATE", "state-partuuid", stateType},
	}})
	disks.mountRoot(t, server.Root, 1)
	writeTestFile(t, filepath.Join(server.Root, "dev/vda1"), string(testBootRootImage()))
	// The retained generation's runtime declares no capabilities.
	writeTestFile(t, filepath.Join(server.Root, "dev/vda3"), runtimeHolding(t, nil))
	writeConfigApplyBaseState(t, server.Root)
	writeRetainedGeneration(t, server.Root, "earlier", otherSlot)
	server.volumeDevices = hermeticVolumeDevices(t)
	server.volumeDevices.bootedDisk = disks.booted(0, 1)
	server.readStateVolume = plaintextStateVolume

	entry := filepath.Join(server.Root, "efi/loader/entries/katl-earlier.conf")
	host := &encryptingHost{t: t, keyFiles: map[string]string{}}
	partitioned := false
	run := func(ctx context.Context, argv []string, started func(int)) ToolResult {
		if argv[0] == "systemd-repart" {
			partitioned = true
			if _, err := os.Stat(entry); !os.IsNotExist(err) {
				t.Errorf("the volume was written while the boot menu offered the earlier generation: %v", err)
			}
		}
		return host.run(ctx, argv, started)
	}
	server.RunVolumeDiscovery = run
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.RunTool = run
	executor.volumeDevices = server.volumeDevices
	executor.readStateVolume = server.readStateVolume
	executor.ConfigApplyRunner = &fakeConfigApplyRunner{}
	executor.ConfigApplyActivator = &fakeConfigApplyActivator{}
	executor.recoveryKeys = server.recoveryKeys
	// Every update of the boot menu mounts the boot root first. A caller that
	// sees the operation finished must find the menu already settled.
	executor.MountBootRoot = func(context.Context, string) error {
		records, err := server.Store.List()
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.Result != "" {
				t.Errorf("boot entries updated after operation %s was reported %s", record.OperationID, record.Result)
			}
		}
		return nil
	}
	server.Dispatcher = executor
	ctx := context.Background()

	validation, err := server.ValidateConfig(ctx, &agentapi.ValidateConfigRequest{
		ApiVersion: APIVersion, Kind: "ValidateConfigRequest", ClientRequestId: "req-offer", Actor: "test-actor",
		ApplyMode: generation.ApplyModeLive, CandidateGenerationId: "generation-encrypted", ConfigYaml: encryptedVolumeYAML(),
	})
	if err != nil {
		t.Fatal(err)
	}
	warnings := strings.Join(validation.GetWarnings(), "\n")
	for _, want := range []string{"generation earlier (KatlOS 0.1.0) will not be bootable", "volume data is encrypted", "no generation of another KatlOS release will remain bootable"} {
		if !validation.Accepted || !strings.Contains(warnings, want) {
			t.Errorf("plan warnings = %q, want %q", warnings, want)
		}
	}
	if _, err := os.Stat(entry); err != nil {
		t.Fatalf("planning changed the boot entries: %v", err)
	}

	staged, err := server.StageRecoveryKeys(ctx, &agentapi.StageRecoveryKeysRequest{
		ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName, ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0",
		RecoveryKeys: map[string]string{"data": stagedRecoveryKey},
	})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := server.ApplyGeneration(ctx, &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "req-offer-apply",
		Actor: "test-actor", CandidateGenerationId: "generation-encrypted", ConfigYaml: encryptedVolumeYAML(),
		RecoveryKeysReference: staged.Reference,
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if record.Result != operation.ResultSucceeded || !partitioned {
		t.Fatalf("apply = %s (%s), partitioned = %t", record.Result, record.FailureReason, partitioned)
	}

	if _, err := os.Stat(entry); !os.IsNotExist(err) {
		t.Errorf("boot menu offers the earlier generation after the apply: %v", err)
	}
	list, err := server.ListGenerations(ctx, &agentapi.ListGenerationsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(list.Generations, func(item *agentapi.Generation) bool { return item.GenerationId == "earlier" })
	if at < 0 || !strings.Contains(list.Generations[at].UnavailableReason, "needed because volume data is encrypted") {
		t.Errorf("listed generations = %v, want the earlier one kept with its reason", list.Generations)
	}
}
