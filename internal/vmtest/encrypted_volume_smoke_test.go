package vmtest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agent"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/recoverykey"
	"github.com/katl-dev/katl/internal/workstationtest"
)

const (
	vaultRecoveryKey = "cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv"
	vaultMount       = "/var/mnt/vault"
	vaultMapping     = "/dev/mapper/katl-volume-vault"
	vaultPartition   = "/dev/disk/by-partlabel/u-vault"
	vaultMarker      = vaultMount + "/katl-marker"

	// A second encrypted volume, so that one is still locked while enroll-tpm
	// mounts the other.
	walRecoveryKey = "vutrnlkj-ihgfedbc-vutrnlkj-ihgfedbc-vutrnlkj-ihgfedbc-vutrnlkj-ihgfedbc"
	walMount       = "/var/mnt/wal"
	walVolume      = "        - name: wal\n          selector:\n            disk:\n              serial: katl-wal\n" +
		"          filesystem: xfs\n          encryption:\n            type: luks2\n            unlock:\n              tpm2: {}\n"
)

// encryptedVaultChange is a change that leaves the node with no volumes, or
// with the encrypted vault volume.
func encryptedVaultChange(version int, vault, wipe bool) string {
	change := "apiVersion: katl.dev/v1alpha1\nkind: NodeConfigurationChange\nmetadata:\n  sourceID: storage-operator\n  desiredVersion: " +
		strconv.Quote(strconv.Itoa(version)) + "\nspec:\n  nodeOverrides:\n    cp-1:\n"
	if !vault {
		return change + "      volumes: []\n"
	}
	change += "      volumes:\n        - name: vault\n          selector:\n            disk:\n              serial: katl-vault\n" +
		"          filesystem: xfs\n          encryption:\n            type: luks2\n            unlock:\n              tpm2: {}\n"
	if wipe {
		change += "          wipe: true\n"
	}
	return change
}

// runEncryptedVolumeSmoke takes an installed node through the life of an
// encrypted data volume: created live with a staged recovery key, unlocked by
// the TPM on the next boot, removed and added back with its data, locked once
// the TPM is replaced, enrolled again with katlctl beside a second volume, and
// left untouched when it does not unlock.
//
// Beside it the node retains a generation whose runtime cannot unlock the
// volume, which the boot menu offers only while there is no such volume.
//
// ClusterConfig does not offer encrypted volumes, so the changes go to the
// agent directly.
func runEncryptedVolumeSmoke(t *testing.T, ctx context.Context, runner Runner, config InstalledRuntimeConfig, plannedAddress string, bin Katlctl) {
	t.Helper()
	original, err := runner.Plan(Scenario{
		Name:  "installed-runtime-config-apply-encrypted-volume",
		Disks: []DiskFixture{ExtraDisk("vault", "raw", "512M"), ExtraDisk("wal", "raw", "512M")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := CreateDisks(ctx, diskExec(nil), original.Disks); err != nil {
		t.Fatalf("create encrypted volume disk: %v", err)
	}
	config.VM.TPM = NewTPM(t, "")
	// The later boot with a new TPM keeps these firmware variables, which name
	// the generation to boot.
	config.VM.PreserveNVRAM = true

	var node RunningInstalledRuntimeNode
	var guest *GuestControl
	var client *AgentClient
	start := func(parent Result, config InstalledRuntimeConfig) {
		t.Helper()
		started, err := StartInstalledRuntimeNode(ctx, parent, InstalledRuntimeNodeConfig{Name: "cp-1", Runtime: config}, VMRunner{})
		if err != nil {
			t.Fatalf("StartInstalledRuntimeNode() error = %v", err)
		}
		node = started
		client, err = DialAgent(ctx, node.VSock.GuestCID, node.VSock.Port, node.Result.Artifacts.VSockTranscript)
		if err != nil {
			t.Fatalf("DialAgent() error = %v", err)
		}
		guest = NewGuestControl(node.Result, client)
	}
	stop := func() {
		t.Helper()
		_ = client.Close()
		if err := node.Stop(); err != nil && err != context.Canceled {
			t.Fatalf("stop node: %v", err)
		}
	}
	start(original, config)
	defer func() {
		if t.Failed() {
			guest.CollectDiagnostics(ctx, configApplyFailureDiagnostics())
			_ = node.StopFailure("encrypted volume smoke failed")
		}
	}()

	endpoint := katlcEndpoint(t, node, plannedAddress)
	waitGenerationPromotion(t, ctx, guest, currentGenerationFromGuest(t, ctx, guest))
	enrollConfigApplyNode(t, ctx, original, configApplyKatlctl(bin, original), endpoint)
	output := func(name string, argv ...string) string {
		t.Helper()
		return strings.TrimSpace(guestCommandOutput(t, ctx, guest, name, argv...))
	}
	succeeds := func(name string, argv ...string) bool {
		t.Helper()
		result, err := guest.RunCommand(ctx, GuestCommandRequest{Name: name, Argv: argv, AllowFailure: true})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return result.ExitStatus == 0
	}
	generations := 0
	// apply applies change live, with the recovery key staged under reference
	// when it creates the volume, and returns the finished operation.
	apply := func(change, reference string) (*agentapi.OperationStatus, error) {
		t.Helper()
		conn, agentClient := dialKatlcAgentForVMTest(t, ctx, endpoint)
		defer conn.Close()
		state, err := agentClient.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		generations++
		id := "vmtest-encrypted-volume-" + strconv.Itoa(generations)
		accepted, err := agentClient.ApplyGeneration(ctx, &agentapi.GenerationApplyRequest{
			ApiVersion: agent.APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: id, Actor: "installed-runtime config apply vmtest",
			ExpectedEnrollmentId: state.GetEnrollmentId(), ExpectedInventoryNodeName: state.GetInventoryNodeName(),
			ExpectedMachineId: state.GetMachineId(), ExpectedCurrentGenerationId: state.GetCurrentGenerationId(),
			CandidateGenerationId: id, ConfigYaml: change, RecoveryKeysReference: reference,
		})
		if err != nil {
			return nil, err
		}
		return waitKatlcOperationTerminal(t, ctx, endpoint, accepted.OperationId), nil
	}
	mustApply := func(change, reference string) *agentapi.OperationStatus {
		t.Helper()
		terminal, err := apply(change, reference)
		if err != nil || terminal.GetResult() != operation.ResultSucceeded || terminal.GetConfigApplyPhase() != "active" {
			t.Fatalf("apply = %+v, %v, want active success", terminal, err)
		}
		return terminal
	}

	incapable := retainIncapableGeneration(t, ctx, guest, currentGenerationFromGuest(t, ctx, guest))
	// requireOffered asks systemd-boot, which decides what the menu holds, and
	// the node's own listing.
	requireOffered := func(phase string, offered bool) {
		t.Helper()
		entries := output(phase+"-boot-entries", "bootctl", "list", "--no-pager", "--json=short")
		if got := strings.Contains(entries, "katl-"+incapable+".conf"); got != offered {
			t.Fatalf("%s: systemd-boot offers %s = %t, want %t: %s", phase, incapable, got, offered, entries)
		}
		conn, agentClient := dialKatlcAgentForVMTest(t, ctx, endpoint)
		defer conn.Close()
		list, err := agentClient.ListGenerations(ctx, &agentapi.ListGenerationsRequest{})
		if err != nil {
			t.Fatalf("%s: list generations: %v", phase, err)
		}
		at := slices.IndexFunc(list.GetGenerations(), func(item *agentapi.Generation) bool { return item.GetGenerationId() == incapable })
		if at < 0 {
			t.Fatalf("%s: %s is no longer listed", phase, incapable)
		}
		reason := list.GetGenerations()[at].GetUnavailableReason()
		if offered && reason != "" || !offered && !strings.Contains(reason, "needed because volume vault is encrypted") {
			t.Fatalf("%s: unavailable reason = %q, offered = %t", phase, reason, offered)
		}
	}
	requireOffered("before", true)
	func() {
		conn, agentClient := dialKatlcAgentForVMTest(t, ctx, endpoint)
		defer conn.Close()
		state, err := agentClient.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := agentClient.ValidateConfig(ctx, &agentapi.ValidateConfigRequest{
			ApiVersion: agent.APIVersion, Kind: "ValidateConfigRequest", ClientRequestId: "vmtest-encrypted-volume-plan", Actor: "installed-runtime config apply vmtest",
			ExpectedEnrollmentId: state.GetEnrollmentId(), ExpectedInventoryNodeName: state.GetInventoryNodeName(), NodeName: state.GetInventoryNodeName(),
			ExpectedMachineId: state.GetMachineId(), ExpectedCurrentGenerationId: state.GetCurrentGenerationId(),
			ApplyMode: generation.ApplyModeLive, CandidateGenerationId: "vmtest-encrypted-volume-plan", ConfigYaml: encryptedVaultChange(2, true, true),
		})
		if err != nil {
			t.Fatal(err)
		}
		if warnings := strings.Join(plan.GetWarnings(), "\n"); !plan.GetAccepted() || !strings.Contains(warnings, "generation "+incapable+" ") || !strings.Contains(warnings, "will not be bootable") {
			t.Fatalf("plan accepted = %t, warnings = %q, want %s named", plan.GetAccepted(), warnings, incapable)
		}
	}()
	requireOffered("planned", true)

	// Creating the volume needs its recovery key on the node first.
	if _, err := apply(encryptedVaultChange(1, true, true), ""); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("apply without a staged recovery key = %v, want FailedPrecondition", err)
	}
	if succeeds("vault-untouched-without-key", "test", "-e", vaultPartition) {
		t.Fatal("the refused apply partitioned the volume's disk")
	}
	stageKey := func(volume, key string) string {
		t.Helper()
		conn, agentClient := dialKatlcAgentForVMTest(t, ctx, endpoint)
		defer conn.Close()
		state, err := agentClient.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		staged, err := agentClient.StageRecoveryKeys(ctx, &agentapi.StageRecoveryKeysRequest{
			ExpectedEnrollmentId: state.GetEnrollmentId(), ExpectedInventoryNodeName: state.GetInventoryNodeName(),
			ExpectedMachineId: state.GetMachineId(), ExpectedCurrentGenerationId: state.GetCurrentGenerationId(),
			RecoveryKeys: map[string]string{volume: key},
		})
		if err != nil {
			t.Fatalf("stage recovery key: %v", err)
		}
		return staged.GetReference()
	}
	// Power lost while the apply creates the volume must leave the node able
	// to take the same apply again.
	func() {
		t.Helper()
		conn, agentClient := dialKatlcAgentForVMTest(t, ctx, endpoint)
		defer conn.Close()
		state, err := agentClient.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		accepted, err := agentClient.ApplyGeneration(ctx, &agentapi.GenerationApplyRequest{
			ApiVersion: agent.APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "vmtest-encrypted-volume-cut", Actor: "installed-runtime config apply vmtest",
			ExpectedEnrollmentId: state.GetEnrollmentId(), ExpectedInventoryNodeName: state.GetInventoryNodeName(),
			ExpectedMachineId: state.GetMachineId(), ExpectedCurrentGenerationId: state.GetCurrentGenerationId(),
			CandidateGenerationId: "vmtest-encrypted-volume-cut", ConfigYaml: encryptedVaultChange(2, true, true), RecoveryKeysReference: stageKey("vault", vaultRecoveryKey),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := AwaitState(ctx, 2*time.Minute, 50*time.Millisecond, func(ctx context.Context) (struct{}, bool, error) {
			found, err := guest.RunCommand(ctx, GuestCommandRequest{Name: "vault-partitioned", Argv: []string{"test", "-e", vaultPartition}, AllowFailure: true})
			return struct{}{}, err == nil && found.ExitStatus == 0, err
		}); err != nil {
			t.Fatalf("apply never partitioned the volume's disk: %v", err)
		}
		beforeCut := guestBootID(t, ctx, client)
		cycled, err := node.PowerCycle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		node = cycled
		_ = client.Close()
		guest, client = reconnectGuestAfterBoot(t, ctx, &node, beforeCut)
		waitGenerationPromotion(t, ctx, guest, currentGenerationFromGuest(t, ctx, guest))
		endpoint = katlcEndpoint(t, node, plannedAddress)
		if interrupted := waitKatlcOperationTerminal(t, ctx, endpoint, accepted.OperationId); interrupted.GetResult() == operation.ResultSucceeded {
			t.Fatal("the apply finished before the power cut")
		}
	}()
	created := mustApply(encryptedVaultChange(2, true, true), stageKey("vault", vaultRecoveryKey)).GetEncryptedVolumes()
	if len(created) != 1 || created[0].GetName() != "vault" || created[0].GetLuksUuid() == "" {
		t.Fatalf("encrypted volumes of the operation = %v, want vault and its LUKS UUID", created)
	}
	luksUUID := func(name string) string {
		t.Helper()
		return output(name, "blkid", "-s", "UUID", "-o", "value", vaultPartition)
	}
	requireUnlocked := func(phase string) {
		t.Helper()
		if got := output(phase+"-vault-source", "findmnt", "--noheadings", "--output=SOURCE", "--mountpoint", vaultMount); got != vaultMapping {
			t.Fatalf("%s: %s is mounted from %q, want %q", phase, vaultMount, got, vaultMapping)
		}
		if got := luksUUID(phase + "-vault-uuid"); got != created[0].GetLuksUuid() {
			t.Fatalf("%s: LUKS UUID = %q, want the created volume's %q", phase, got, created[0].GetLuksUuid())
		}
	}
	requireUnlocked("created")
	requireOffered("created", false)
	func() {
		conn, agentClient := dialKatlcAgentForVMTest(t, ctx, endpoint)
		defer conn.Close()
		state, err := agentClient.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = agentClient.SelectGeneration(ctx, &agentapi.GenerationMutationRequest{
			GenerationId: incapable, ExpectedEnrollmentId: state.GetEnrollmentId(), ExpectedInventoryNodeName: state.GetInventoryNodeName(),
			ExpectedMachineId: state.GetMachineId(), ExpectedCurrentGenerationId: state.GetCurrentGenerationId(),
		})
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "storage-encryption-v1") {
			t.Fatalf("selecting %s = %v, want a refusal naming the capability", incapable, err)
		}
	}()
	var slots []string
	for _, line := range strings.Split(output("vault-slots", "systemd-cryptenroll", vaultPartition), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] != "SLOT" {
			slots = append(slots, fields[1])
		}
	}
	slices.Sort(slots)
	if want := []string{"password", "tpm2"}; !slices.Equal(slots, want) {
		t.Fatalf("keyslots of the volume = %v, want %v", slots, want)
	}
	if strings.Contains(output("vault-agent-journal", "journalctl", "-q", "--no-pager", "-o", "cat", "-u", "katlc-agent.service"), vaultRecoveryKey) {
		t.Fatal("the agent journal holds the recovery key")
	}
	if staged := output("vault-staged-keys", "find", "/run/katl", "-type", "f", "-path", "*recovery-key*"); staged != "" {
		t.Fatalf("the node kept a staged recovery key in %q", staged)
	}
	marker := filepath.Join("/var/lib/katl/test-artifacts/config-apply", "vault-marker")
	writeGuestFile(t, ctx, guest, marker, []byte("keep\n"), 0o600)
	guestCommand(t, ctx, guest, "vault-write-marker", "install", "-m", "0600", marker, vaultMarker)
	guestCommand(t, ctx, guest, "vault-sync", "sync")

	guest, client = restartGuestAndReconnect(t, ctx, &node, guest, client)
	if err := guest.WaitBootComplete(ctx); err != nil {
		t.Fatal(err)
	}
	requireUnlocked("reboot")
	requireOffered("reboot", false)
	guestCommand(t, ctx, guest, "reboot-vault-marker", "test", "-f", vaultMarker)

	// Changing the entry of the mounted volume keeps it.
	mustApply(encryptedVaultChange(3, true, false), "")
	requireUnlocked("kept")
	guestCommand(t, ctx, guest, "kept-vault-marker", "test", "-f", vaultMarker)

	mustApply(encryptedVaultChange(4, false, false), "")
	if succeeds("removed-vault-mounted", "findmnt", "--mountpoint", vaultMount) || succeeds("removed-vault-mapping", "test", "-e", vaultMapping) {
		t.Fatal("the removed volume is still mounted or open")
	}
	requireOffered("removed", true)

	mustApply(encryptedVaultChange(5, true, false), "")
	requireUnlocked("re-added")
	requireOffered("re-added", false)
	guestCommand(t, ctx, guest, "re-added-vault-marker", "test", "-f", vaultMarker)
	mustApply(encryptedVaultChange(6, true, false)+walVolume+"          wipe: true\n", stageKey("wal", walRecoveryKey))
	stop()
	// The GPT header is the control: it shows that the search reads the disk.
	found, err := SearchDisk(ctx, filepath.Join(node.Result.VMDir, "vda.snapshot.qcow2"), DiskQCOW2, []byte("EFI PART"), []byte(vaultRecoveryKey))
	if err != nil {
		t.Fatal(err)
	}
	if want := []bool{true, false}; !slices.Equal(found, want) {
		t.Fatalf("system disk holds [GPT header, vault recovery key] = %v, want %v", found, want)
	}

	// A new TPM on the same disks and firmware.
	replaced, err := runner.Plan(Scenario{Name: "installed-runtime-config-apply-encrypted-volume-replaced-tpm"})
	if err != nil {
		t.Fatal(err)
	}
	replaced.Disks = original.Disks
	config.Disk = filepath.Join(node.Result.VMDir, "vda.snapshot.qcow2")
	config.DiskFormat = DiskQCOW2
	// The fixture describes the installed disk, not the one this node left.
	config.FixtureManifest = ""
	config.VM.TPM = NewTPM(t, "")
	config.VM.OVMFVars = filepath.Join(node.Result.VMDir, "OVMF_VARS.fd")
	start(replaced, config)
	endpoint = katlcEndpoint(t, node, plannedAddress)

	// The locked volume does not stop the generation or management.
	current := currentGenerationFromGuest(t, ctx, guest)
	waitGenerationPromotion(t, ctx, guest, current)
	if succeeds("replaced-tpm-vault-mounted", "findmnt", "--mountpoint", vaultMount) || succeeds("replaced-tpm-vault-mapping", "test", "-e", vaultMapping) {
		t.Fatal("the volume is open although its TPM was replaced")
	}

	// Nothing may land on the state partition under the locked volume's mount
	// point, where the volume would hide it once it mounts.
	if succeeds("locked-vault-file", "install", "-m", "0600", "/dev/null", vaultMount+"/katl-stray") {
		t.Fatal("created a file under the locked volume's mount point")
	}
	if succeeds("locked-vault-directory", "install", "-d", vaultMount+"/katl-stray.d") {
		t.Fatal("created a directory under the locked volume's mount point")
	}

	// The enrolment wrote katlctl's ClusterConfig and context for the first
	// boot of these disks, and the staged key was never saved there.
	katlctl := configApplyKatlctl(bin, original)
	directory := filepath.Dir(katlctl.config)
	keyFile := filepath.Join(directory, "management", recoverykey.FileName)
	saved := fmt.Sprintf("apiVersion: katl.dev/v1alpha1\nkind: RecoveryKeys\nkeys:\n- {cluster: katl-smoke, node: cp-1, volume: vault, key: %s, createdAt: 2026-01-01T00:00:00Z, state: active}\n- {cluster: katl-smoke, node: cp-1, volume: wal, key: %s, createdAt: 2026-01-01T00:00:00Z, state: active}\n", vaultRecoveryKey, walRecoveryKey)
	if err := os.WriteFile(keyFile, []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	encryption := func(name string, args ...string) []byte {
		t.Helper()
		args = append([]string{"node", "encryption"}, args...)
		return runKatlctl(t, ctx, original, katlctl, name, append(args, "cp-1", "--config", filepath.Join(directory, "cluster.yaml"), "--endpoint", endpoint)...)
	}
	requireVaultStatus := func(name, state string) {
		t.Helper()
		var reported struct {
			Volumes []struct{ Volume, Actual, State string }
		}
		if err := json.Unmarshal(encryption(name, "status", "--output", "json"), &reported); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, volume := range reported.Volumes {
			if volume.Volume == "vault" && volume.Actual == "luks2" && volume.State == state {
				return
			}
		}
		t.Fatalf("%s: status = %+v, want vault luks2 %s", name, reported.Volumes, state)
	}
	requireVaultStatus("locked-vault-status", "locked")
	if output := encryption("enroll-vault-tpm", "enroll-tpm"); !strings.Contains(string(output), "Enrolled the TPM for vault on cp-1") {
		t.Fatalf("enroll-tpm output = %q, want the vault volume enrolled", output)
	}
	requireUnlocked("enrolled")
	guestCommand(t, ctx, guest, "enrolled-wal-mounted", "findmnt", "--mountpoint", walMount)
	guestCommand(t, ctx, guest, "enrolled-vault-marker", "test", "-f", vaultMarker)
	// The volume itself stays writable.
	guestCommand(t, ctx, guest, "enrolled-vault-write", "install", "-m", "0600", "/dev/null", vaultMount+"/katl-enrolled")
	requireVaultStatus("enrolled-vault-status", "unlocked")

	// A volume the TPM cannot unlock is refused and keeps its data.
	guestCommand(t, ctx, guest, "wipe-vault-tpm-slot", "systemd-cryptenroll", "--wipe-slot=tpm2", vaultPartition)
	mustApply(encryptedVaultChange(7, false, false), "")
	refused, err := apply(encryptedVaultChange(8, true, false), "")
	if err != nil || refused.GetResult() == operation.ResultSucceeded || !strings.Contains(refused.GetFailureReason(), "enroll-tpm") {
		t.Fatalf("keeping the locked volume = %+v, %v, want a refusal naming enroll-tpm", refused, err)
	}
	if got := luksUUID("refused-vault-uuid"); got != created[0].GetLuksUuid() {
		t.Fatalf("LUKS UUID after the refusal = %q, want %q: the volume was formatted", got, created[0].GetLuksUuid())
	}
	if succeeds("refused-vault-mapping", "test", "-e", vaultMapping) {
		t.Fatal("the refused apply left the volume's mapping open")
	}
	stop()
}

// retainIncapableGeneration records a known-good generation on the empty root
// slot, holding a runtime that declares no capabilities, with a boot entry for
// it, and returns its ID. No published release without the capability is part
// of this test's artifacts.
func retainIncapableGeneration(t *testing.T, ctx context.Context, guest *GuestControl, current string) string {
	t.Helper()
	const (
		id     = "vmtest-incapable"
		slot   = "/dev/disk/by-partlabel/KATL_ROOT_B"
		staged = "/var/lib/katl/test-artifacts/config-apply/"
	)
	guestCommand(t, ctx, guest, "incapable-mount-esp", "systemctl", "start", "efi.mount")

	root := t.TempDir()
	dir := filepath.Join(generation.GenerationRecordsDir, current)
	for _, name := range []string{"spec.json", "status.json"} {
		content := guestCommandOutput(t, ctx, guest, "incapable-read-"+name, "systemd-run", "--quiet", "--wait", "--collect", "--pipe", "/usr/bin/cat", filepath.Join(dir, name))
		path := filepath.Join(root, dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	spec, _, err := generation.ReadGeneration(root, current)
	if err != nil {
		t.Fatalf("read generation %s: %v", current, err)
	}
	if spec.Root.Slot != "root-a" {
		t.Fatalf("running generation uses %s, so the other slot is not empty", spec.Root.Slot)
	}
	spec.GenerationID = id
	spec.Sysexts, spec.Confexts = nil, nil
	spec.Root.Slot = "root-b"
	spec.Root.PartitionUUID = strings.TrimSpace(guestCommandOutput(t, ctx, guest, "incapable-slot-uuid", "blkid", "-s", "PARTUUID", "-o", "value", slot))
	spec.Boot.LoaderEntryPath = "loader/entries/katl-" + id + ".conf"
	state, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, spec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, state, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(generation.GenerationRecordsDir, id)
	for _, name := range []string{"spec.json", "status.json"} {
		content, err := os.ReadFile(filepath.Join(root, record, name))
		if err != nil {
			t.Fatal(err)
		}
		writeGuestFile(t, ctx, guest, filepath.Join(record, name), content, 0o644)
	}

	image, err := os.ReadFile(workstationtest.SquashFS(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	writeGuestFile(t, ctx, guest, staged+"incapable-root.squashfs", image, 0o600)
	guestCommand(t, ctx, guest, "incapable-write-slot", "dd", "if="+staged+"incapable-root.squashfs", "of="+slot, "conv=fsync")

	entry := guestCommandOutput(t, ctx, guest, "incapable-read-entry", "systemd-run", "--quiet", "--wait", "--collect", "--pipe", "/usr/bin/cat", "/efi/loader/entries/katl-"+current+".conf")
	writeGuestFile(t, ctx, guest, staged+"incapable-entry.conf", []byte(entry), 0o644)
	guestCommand(t, ctx, guest, "incapable-install-entry", "install", "-m", "0644", staged+"incapable-entry.conf", "/efi/loader/entries/katl-"+id+".conf")
	guestCommand(t, ctx, guest, "incapable-sync", "sync")
	return id
}
