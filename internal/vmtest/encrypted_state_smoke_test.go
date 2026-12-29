package vmtest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer"
	"github.com/katl-dev/katl/internal/installer/handoff"
	"github.com/katl-dev/katl/internal/installer/operation"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/retry"
)

// TestEncryptedStateInstall installs a node with an encrypted state partition,
// after a power cut in the middle of an earlier attempt. The node must reboot
// unattended by its TPM, keep its enrolment through host upgrades and rollbacks, ask for the recovery key at its console once the TPM
// is replaced, and leave neither its data nor that key readable on its disk.
func TestEncryptedStateInstall(t *testing.T) {
	if !DefaultOptions().Enabled {
		t.Skip("run with scripts/vmtest-run")
	}
	const (
		scenario    = "encrypted-state"
		recoveryKey = "cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv"
		wrongKey    = "vutrnlkj-ihgfedbc-vutrnlkj-ihgfedbc-vutrnlkj-ihgfedbc-vutrnlkj-ihgfedbc"
		canary      = "katl-encrypted-state-canary"
		canaryPath  = "/var/lib/katl/test-artifacts/encrypted-state-canary"
		prompt      = "Please enter passphrase for disk KATL_STATE (katl-state):"
		// The settle target's job timeout runs from the start of boot, so
		// this wait at the console outlasts it.
		settleTimeout = 90 * time.Second
		consoleWait   = settleTimeout + 15*time.Second
	)
	run, ok := firstInstallWorldRunFor(t, scenario, NodeSpec{Name: "cp-1", Role: ControlPlane}, true)
	if !ok {
		t.Fatal("run this test with a vmtest world")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()

	tpm := NewTPM(t, "")
	vm := VMConfig{
		KVM:     run.Runner.options().KVM,
		RAMMiB:  2048,
		CPUs:    2,
		Timeout: 12 * time.Minute,
		VSock:   VSockConfig{Enabled: true},
		Agent:   AgentControlConfig{RequireHealth: true},
		TPM:     tpm,
	}
	installerVM, runtimeVM := firstInstallFixtureVMConfigs(vm)
	// A handed-over manifest makes the installer copy the KatlOS image into
	// /run, which a fifth of 2 GiB cannot hold.
	installerVM.RAMMiB = 4096

	config := run.Config
	config.PreseedManifest = false
	config.GuestHandoff = true
	config.Manifest = encryptedStateManifest(t, config.ManifestPath)
	config.ConfigBundle = ""
	config.SelectedNode = ""
	config.Installer.VM = installerVM
	config.Installer.VM.Network = run.Node.VMNetwork()
	config.Runtime.VM = runtimeVM
	config.Runtime.RequireVMTestAgent = true

	cut := config
	cutDisk := powerCutAfterPartitioning(t, ctx, run.Runner, scenario+"-cut", cut, recoveryKey)

	// The retry finds the partitions and the LUKS header of the cut attempt on
	// its disk, and installs with the same key.
	config.TargetDisk = SnapshotDisk("root", cutDisk, DiskQCOW2)
	config.HandoffPoster = func(ctx context.Context, endpoint string, manifest []byte) (int, string, error) {
		return postEncryptedInstall(ctx, endpoint, recoveryKey, manifest)
	}
	// RunFirstInstall ends with a boot of the installed disk that nobody types
	// at, so its agent answers only if the TPM unlocked state.
	installed, err := RunFirstInstall(ctx, run.Runner, Scenario{Name: scenario + "-install"}, config)
	if err != nil {
		t.Fatal(err)
	}
	if installed.Status != StatusPassed {
		t.Fatalf("install status = %q, failure = %q, run dir = %s", installed.Status, installed.FailureSummary, installed.RunDir)
	}

	runtime := config.Runtime
	runtime.Disk = installed.Disks[0].HostPath
	runtime.DiskFormat = installed.Disks[0].Format
	runtime.ESPArtifacts = installed.Artifacts.InstalledESP
	runtime.VM.Network = config.Network.attach(runtime.VM.Network)

	parent, err := run.Runner.Plan(Scenario{Name: scenario + "-unattended"})
	if err != nil {
		t.Fatal(err)
	}
	node, err := StartInstalledRuntimeNode(ctx, parent, InstalledRuntimeNodeConfig{Name: run.Node.Name, Runtime: runtime}, VMRunner{})
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			_ = node.StopFailure("encrypted state check failed")
		}
	}()
	client, guest := vtpmGuest(t, ctx, node)
	requireEncryptedState(t, ctx, guest, "first-boot")
	writeGuestFile(t, ctx, guest, canaryPath, []byte(canary), 0o600)
	guestCommand(t, ctx, guest, "sync-canary", "sync")
	client.Close()

	node, err = node.PowerCycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := node.handle.CheckAgent(); err != nil {
		t.Fatal(err)
	}
	client, guest = vtpmGuest(t, ctx, node)
	awaitSettledBoot(t, ctx, guest)
	requireEncryptedState(t, ctx, guest, "power-cycle")
	guest, client = upgradeEncryptedNode(t, ctx, &node, guest, client)
	client.Close()
	// The next node boots from this node's disk, so that it keeps the canary.
	overlay := filepath.Join(node.Result.VMDir, "vda.snapshot.qcow2")
	stopped = true
	if err := node.Stop(); err != nil && err != context.Canceled {
		t.Fatalf("stop installed node: %v", err)
	}

	dropIn := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "[Unit]\nJobTimeoutSec=%d\n", int(settleTimeout.Seconds())))
	runtime.Disk = overlay
	runtime.DiskFormat = DiskQCOW2
	runtime.VM.TPM = NewTPM(t, "")
	runtime.VM.SerialIdleTimeout = -1
	// The drop-in sorts before the one the boot generates, which must win.
	runtime.VM.Boot.CommandLine = []string{"systemd.set_credential_binary=systemd.unit-dropin.katl-boot-health-settled.target~10-vmtest:" + dropIn}

	parent, err = run.Runner.Plan(Scenario{Name: scenario + "-replaced-tpm"})
	if err != nil {
		t.Fatal(err)
	}
	var consoleLog string
	replaced, err := StartInstalledRuntimeNode(ctx, parent, InstalledRuntimeNodeConfig{
		Name: run.Node.Name, Runtime: runtime,
		BeforeAgent: func(handle *VMHandle) error {
			consoleLog = handle.Plan.SerialLog
			waitCtx, expire := context.WithTimeout(ctx, 5*time.Minute)
			defer expire()
			if err := handle.WaitForConsole(waitCtx, 0, prompt); err != nil {
				return err
			}
			select {
			case <-time.After(consoleWait):
			case <-ctx.Done():
				return ctx.Err()
			}
			mark := handle.ConsoleMark()
			if err := handle.AnswerPasswordPrompt(waitCtx, 0, prompt, wrongKey); err != nil {
				return err
			}
			if err := handle.AnswerPasswordPrompt(waitCtx, mark, prompt, recoveryKey); err != nil {
				return fmt.Errorf("no second prompt after a wrong key: %w", err)
			}
			return nil
		},
	}, VMRunner{})
	if err != nil {
		t.Fatal(err)
	}
	replacedStopped := false
	defer func() {
		if !replacedStopped {
			_ = replaced.StopFailure("recovery key unlock check failed")
		}
	}()
	client, guest = vtpmGuest(t, ctx, replaced)
	awaitSettledBoot(t, ctx, guest)
	if got := guestCommandOutput(t, ctx, guest, "settle-dropins", "systemctl", "show", "--property=DropInPaths", "--value", "katl-boot-health-settled.target"); !strings.Contains(got, "10-vmtest.conf") {
		t.Fatalf("settle target drop-ins = %q, want the shortened timeout loaded", got)
	}
	if got := readGuestFile(t, ctx, guest, canaryPath); got != canary {
		t.Fatalf("canary after recovery = %q", got)
	}
	client.Close()
	replacedStopped = true
	if err := replaced.Stop(); err != nil && err != context.Canceled {
		t.Fatalf("stop recovered node: %v", err)
	}

	serial, err := os.ReadFile(consoleLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serial), recoveryKey) {
		t.Fatal("the console echoed the recovery key")
	}
	// The GPT header is the control: it shows that the search reads the disk.
	found, err := SearchDisk(ctx, filepath.Join(replaced.Result.VMDir, "vda.snapshot.qcow2"), DiskQCOW2, []byte("EFI PART"), []byte(canary), []byte(recoveryKey))
	if err != nil {
		t.Fatal(err)
	}
	if want := []bool{true, false, false}; !slices.Equal(found, want) {
		t.Fatalf("disk holds [GPT header, canary, recovery key] = %v, want %v", found, want)
	}
}

// upgradeEncryptedNode takes an encrypted node through a host upgrade whose
// trial boot fails, one that is promoted and a rollback. Every boot must unlock
// by the TPM with the enrolment of the install, and the node must report it.
func upgradeEncryptedNode(t *testing.T, ctx context.Context, node *RunningInstalledRuntimeNode, guest *GuestControl, client *AgentClient) (*GuestControl, *AgentClient) {
	t.Helper()
	endpoint := katlcEndpoint(t, *node, "")
	katlctl := configApplyKatlctl(BuildKatlctl(t, ctx, repoRoot(t)), node.Result)
	enrollConfigApplyNode(t, ctx, node.Result, katlctl, endpoint)
	enrolled := luksHeaderDigest(t, ctx, guest, "enrolled")
	requireEncryptionStatus(t, ctx, guest, endpoint, "enrolled")

	previousGeneration := currentGenerationFromGuest(t, ctx, guest)
	previousSpec := generationFromGuest(t, ctx, guest, previousGeneration)
	upgrade := pinnedUpgradeImage(t, RequireWorld(t), previousSpec.RuntimeVersion)
	stage := func(candidate, config string) {
		t.Helper()
		conn, katlc := dialKatlcAgentForVMTest(t, ctx, endpoint, node.Name)
		status, err := katlc.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
		conn.Close()
		if err != nil {
			t.Fatal(err)
		}
		localRef := stageHostUpgradeArtifactForVMTest(t, ctx, endpoint, node.Name, status.GetMachineId(), upgrade)
		_, operationStatus := submitHostUpgradeAndWait(t, ctx, endpoint, node.Name, status.GetMachineId(), previousGeneration, candidate, localRef, upgrade, "host-upgrade-handoff", config)
		if operationStatus.GetResult() != operation.ResultSucceeded || !operationStatus.GetBootHealthPending() {
			t.Fatalf("host upgrade to %s status = %+v", candidate, operationStatus)
		}
	}

	failing, err := os.ReadFile(configApplyFixture(t, "next-boot-required-unit-failure.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	const failedCandidate = "host-upgrade-encrypted-failed"
	stage(failedCandidate, string(failing))
	previousBootID := guestBootID(t, ctx, client)
	_, rebootErr := runKatlctlOutcome(t, ctx, node.Result, katlctl, "reboot-failed-trial", "node", "reboot", node.Name, "--timeout", "8m")
	if rebootErr == nil || !strings.Contains(rebootErr.Error(), "rejected generation "+failedCandidate+" during boot health and returned on generation "+previousGeneration) {
		t.Fatalf("failed-trial reboot error = %v, want the fallback report", rebootErr)
	}
	_ = client.Close()
	guest, client = reconnectGuestAfterGeneration(t, ctx, node, previousBootID, previousGeneration)
	requireEncryptedState(t, ctx, guest, "failed-trial")
	if got := luksHeaderDigest(t, ctx, guest, "failed-trial"); got != enrolled {
		t.Fatal("a failed upgrade trial rewrote the LUKS header")
	}

	const candidate = "host-upgrade-encrypted"
	stage(candidate, "")
	guest, client = restartGuestAndReconnect(t, ctx, node, guest, client)
	waitGenerationPromotion(t, ctx, guest, candidate)
	requireEncryptedState(t, ctx, guest, "upgraded")
	requireEncryptionStatus(t, ctx, guest, endpoint, "upgraded")
	if got := luksHeaderDigest(t, ctx, guest, "upgraded"); got != enrolled {
		t.Fatal("a host upgrade rewrote the LUKS header")
	}

	selectBootGeneration(t, ctx, endpoint, node.Name, previousGeneration, false)
	guest, client = restartGuestAndReconnect(t, ctx, node, guest, client)
	waitGenerationPromotion(t, ctx, guest, previousGeneration)
	requireEncryptedState(t, ctx, guest, "rollback")
	requireEncryptionStatus(t, ctx, guest, endpoint, "rollback")
	if got := luksHeaderDigest(t, ctx, guest, "rollback"); got != enrolled {
		t.Fatal("a rollback rewrote the LUKS header")
	}
	return guest, client
}

func luksDevice(t *testing.T, ctx context.Context, guest *GuestControl, phase string) string {
	t.Helper()
	return strings.TrimSpace(guestCommandOutput(t, ctx, guest, phase+"-luks-device", "blkid", "-t", "TYPE=crypto_LUKS", "-o", "device"))
}

// luksHeaderDigest digests the LUKS2 header and its keyslot area, which any
// enrolment or removal of a credential rewrites.
func luksHeaderDigest(t *testing.T, ctx context.Context, guest *GuestControl, phase string) string {
	t.Helper()
	const header = "/run/katl-vmtest-luks-header"
	guestCommand(t, ctx, guest, phase+"-luks-header", "dd", "if="+luksDevice(t, ctx, guest, phase), "of="+header, "bs=1M", "count=16")
	return guestFileSHA256(t, ctx, guest, phase+"-luks-header-digest", header)
}

// requireEncryptionStatus checks what the node reports against its LUKS header.
func requireEncryptionStatus(t *testing.T, ctx context.Context, guest *GuestControl, endpoint, phase string) {
	t.Helper()
	uuid := strings.TrimSpace(guestCommandOutput(t, ctx, guest, phase+"-luks-uuid", "blkid", "-s", "UUID", "-o", "value", luksDevice(t, ctx, guest, phase)))
	conn, katlc := dialKatlcAgentForVMTest(t, ctx, endpoint)
	defer conn.Close()
	status, err := katlc.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatalf("%s: read node status: %v", phase, err)
	}
	got := status.GetStateEncryption()
	types := slices.Sorted(slices.Values(got.GetCredentialTypes()))
	if got.GetRequestedType() != "luks2" || got.GetActualType() != "luks2" || got.GetState() != "unlocked" ||
		got.GetLuksUuid() != uuid || !slices.Equal(types, []string{"password", "tpm2"}) || got.GetDiagnostic() != "" {
		t.Fatalf("%s: state encryption status = %+v, want unlocked luks2 %s with password and tpm2", phase, got, uuid)
	}
}

// encryptedStateManifest returns the install manifest at path with an
// encrypted state partition. No configuration can request one yet.
func encryptedStateManifest(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("decode install manifest: %v", err)
	}
	install, ok := manifest["install"].(map[string]any)
	if !ok {
		t.Fatalf("install manifest has no install section: %s", data)
	}
	install["state"] = map[string]any{"encryption": map[string]any{"type": "luks2", "unlock": map[string]any{"tpm2": map[string]any{}}}}
	data, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// powerCutAfterPartitioning starts an install and cuts the installer's power
// once it has wiped the target and created its partitions. It returns the disk
// the attempt leaves behind.
func powerCutAfterPartitioning(t *testing.T, ctx context.Context, runner Runner, name string, config FirstInstallConfig, key string) string {
	t.Helper()
	var plan VMPlan
	config.Installer.VM.HandoffHooks = []HandoffHook{{
		Name: "capture-installer",
		Run: func(_ context.Context, event HandoffEvent) error {
			plan = event.Plan
			return nil
		},
	}}
	cut := false
	config.HandoffPoster = func(ctx context.Context, endpoint string, manifest []byte) (int, string, error) {
		code, body, err := postEncryptedInstall(ctx, endpoint, key, manifest)
		if err != nil || code != 200 {
			return code, body, err
		}
		status, err := handoffEndpoint(endpoint, "/v1/status")
		if err != nil {
			return code, body, err
		}
		waitCtx, expire := context.WithTimeout(ctx, 5*time.Minute)
		defer expire()
		backoff := retry.NewBackoff(100*time.Millisecond, 500*time.Millisecond)
		observed, err := retry.Await(waitCtx, &backoff, func(ctx context.Context) (installstatus.Record, bool, error) {
			record, err := handoffInstallStatus(ctx, status)
			if err != nil {
				return record, false, nil
			}
			failed := record.State == installstatus.StateFailedBeforeMutation || record.State == installstatus.StateFailedAfterMutation
			return record, failed || slices.Contains(record.CompletedSteps, string(installer.CreatePartitions)), nil
		}, nil)
		if err != nil {
			return code, body, fmt.Errorf("wait for the installer to partition: %w", err)
		}
		if !slices.Contains(observed.CompletedSteps, string(installer.CreatePartitions)) || observed.State != installstatus.StateRunning {
			return code, body, fmt.Errorf("installer was not running past partitioning: state %q, error %q", observed.State, observed.LastError)
		}
		if _, err := runVirsh(plan.LibvirtURI)(ctx, "destroy", plan.DomainName); err != nil {
			return code, body, fmt.Errorf("cut the installer's power: %w", err)
		}
		cut = true
		return code, body, nil
	}
	result, err := RunFirstInstall(ctx, runner, Scenario{Name: name}, config)
	if err != nil {
		t.Fatal(err)
	}
	if !cut || result.Status != StatusFailed {
		t.Fatalf("interrupted install: power cut = %v, status = %q, failure = %q", cut, result.Status, result.FailureSummary)
	}
	return result.Disks[0].HostPath
}

// postEncryptedInstall stages the recovery key and posts the manifest with the
// reference to it, as an install of an encrypted node does.
func postEncryptedInstall(ctx context.Context, endpoint, key string, manifest []byte) (int, string, error) {
	keys, err := handoffEndpoint(endpoint, "/v1/recovery-keys")
	if err != nil {
		return 0, "", err
	}
	body, err := json.Marshal(handoff.RecoveryKeysRequest{Keys: map[string]string{"state": key}})
	if err != nil {
		return 0, "", err
	}
	code, response, err := postRemote(ctx, keys, body, "application/json")
	if err != nil || code != 200 {
		return code, response, fmt.Errorf("stage recovery key: status %d, error %v", code, err)
	}
	var staged struct {
		Reference string `json:"reference"`
	}
	if err := json.Unmarshal([]byte(response), &staged); err != nil || staged.Reference == "" {
		return code, response, fmt.Errorf("stage recovery key: no reference in %q", response)
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return 0, "", err
	}
	query := parsed.Query()
	query.Set("recoveryKeys", staged.Reference)
	parsed.RawQuery = query.Encode()
	return postRemote(ctx, parsed.String(), manifest, "application/json")
}

func handoffEndpoint(endpoint, path string) (string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	parsed.Path, parsed.RawQuery = path, ""
	return parsed.String(), nil
}

// requireEncryptedState checks on a running node that /var is the unlocked
// state partition, enrolled with exactly the TPM and one passphrase.
func requireEncryptedState(t *testing.T, ctx context.Context, guest *GuestControl, phase string) {
	t.Helper()
	output := func(name string, argv ...string) string {
		t.Helper()
		return strings.TrimSpace(guestCommandOutput(t, ctx, guest, phase+"-"+name, argv...))
	}
	if got := output("var-source", "findmnt", "--noheadings", "--output=SOURCE", "/var"); got != "/dev/mapper/katl-state" {
		t.Fatalf("%s: /var is mounted from %q", phase, got)
	}
	if got := output("mapping-table", "dmsetup", "table", "katl-state"); !strings.Contains(got, "allow_discards") {
		t.Fatalf("%s: state mapping does not pass discards: %q", phase, got)
	}
	device := output("luks-device", "blkid", "-t", "TYPE=crypto_LUKS", "-o", "device")
	var slots []string
	for _, line := range strings.Split(output("slots", "systemd-cryptenroll", device), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] != "SLOT" {
			slots = append(slots, fields[1])
		}
	}
	slices.Sort(slots)
	if want := []string{"password", "tpm2"}; !slices.Equal(slots, want) {
		t.Fatalf("%s: keyslots of %s = %v, want %v", phase, device, slots, want)
	}
	if got := output("firstboot-enrolment", "journalctl", "-b", "-q", "--no-pager", "_SYSTEMD_UNIT=systemd-cryptenroll-firstboot.service"); got != "" {
		t.Fatalf("%s: systemd-cryptenroll-firstboot ran:\n%s", phase, got)
	}
	// systemd-gpt-auto-generator would add a second unit for the partition.
	units := output("cryptsetup-units", "systemctl", "list-units", "--all", "--plain", "--no-legend", "systemd-cryptsetup@*")
	if lines := strings.Split(units, "\n"); len(lines) != 1 || !strings.HasPrefix(lines[0], `systemd-cryptsetup@katl\x2dstate.service`) {
		t.Fatalf("%s: cryptsetup units = %q, want only the one for state", phase, units)
	}
}

func awaitSettledBoot(t *testing.T, ctx context.Context, guest *GuestControl) {
	t.Helper()
	// is-system-running returns once no boot job is left, so a settle target
	// whose job timed out is inactive by then.
	record, err := guest.RunCommand(ctx, GuestCommandRequest{
		Name: "await-boot", Argv: []string{"systemctl", "is-system-running", "--wait"},
		Timeout: 5 * time.Minute, AllowFailure: true,
	})
	if err != nil {
		t.Fatalf("wait for the boot to finish: %v (%s)", err, record.Stdout)
	}
	guestCommand(t, ctx, guest, "settled", "systemctl", "is-active", "katl-boot-health-settled.target")
}

func handoffInstallStatus(ctx context.Context, endpoint string) (installstatus.Record, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return installstatus.Record{}, err
	}
	response, err := (&http.Client{Timeout: handoffProbeTimeout}).Do(request)
	if err != nil {
		return installstatus.Record{}, err
	}
	defer response.Body.Close()
	var status handoff.HandoffStatus
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
		return installstatus.Record{}, err
	}
	return status.InstallStatus, nil
}
