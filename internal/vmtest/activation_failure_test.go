package vmtest

import (
	"context"
	"encoding/json"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/networkdconfig"
	"github.com/katl-dev/katl/internal/recoverynetwork"
	"github.com/katl-dev/katl/internal/retry"
)

const (
	activationUnit       = "katl-generation-activate.service"
	recoveryNetworkUnit  = "katl-recovery-network.service"
	recoveryNetworkState = "/" + recoverynetwork.StatePath
	recoveryRuntimeDir   = "/run/systemd/network"
)

// TestInstalledRuntimeActivationFailureKeepsManagement fails generation
// activation in two ways and requires the node to stay manageable on its
// recovery network, then to leave it on the next healthy activation.
func TestInstalledRuntimeActivationFailureKeepsManagement(t *testing.T) {
	if !DefaultOptions().Enabled {
		t.Skip("run with scripts/vmtest-run")
	}
	const scenario = "installed-runtime-activation-failure"
	run, ok := installedRuntimeWorldRunFor(t, scenario, NodeSpec{Name: "cp-1", Role: ControlPlane})
	if !ok {
		t.Fatal("run this test with a vmtest world")
	}
	reserved, err := netip.ParseAddr(run.Node.Address)
	if err != nil || !reserved.Is4() || !run.Node.Reserved {
		t.Fatalf("need a reserved IPv4 address for %s, got %q: %v", run.Node.Name, run.Node.Address, err)
	}
	result, err := run.Runner.Plan(Scenario{Name: scenario})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	katlctl := configApplyKatlctl(BuildKatlctl(t, ctx, repoRoot(t)), result)

	run.Config.VM.Timeout = 15 * time.Minute
	run.Config.VM.PreserveNVRAM = true
	node, err := StartInstalledRuntimeNode(ctx, result, InstalledRuntimeNodeConfig{
		Name: run.Node.Name, Runtime: run.Config,
	}, VMRunner{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if t.Failed() {
			_ = node.StopFailure("activation failure recovery failed")
			return
		}
		_ = node.Stop()
	}()

	management := inventory.ManagementAddress{Host: inventory.HostFromAddr(reserved)}
	endpoint := management.Endpoint().AddrPort()
	enrollConfigApplyNode(t, ctx, result, katlctl, endpoint.String())
	client, err := DialAgent(ctx, node.VSock.GuestCID, node.VSock.Port, node.Result.Artifacts.VSockTranscript)
	if err != nil {
		t.Fatal(err)
	}
	boot := &activationFailureBoot{
		t: t, ctx: ctx, node: &node, result: result, katlctl: katlctl,
		reserved: netip.PrefixFrom(reserved, 32), endpoint: endpoint,
		client: client, guest: NewGuestControl(node.Result, client),
	}
	defer func() { boot.client.Close() }()
	boot.generation = currentGenerationFromGuest(t, ctx, boot.guest)
	waitGenerationPromotion(t, ctx, boot.guest, boot.generation)
	boot.bootID = guestBootID(t, ctx, boot.client)

	// Baseline: a healthy boot has no recovery state, and its runtime networkd
	// directory is what every later healthy boot must return to.
	boot.requireHealthy("baseline")
	baselineRuntimeFiles := boot.runtimeNetworkFiles()

	// Case A: an undecodable boot selection fails activation, so no
	// configuration merges and the recovery network takes the generation's own
	// networkd files.
	const selectionPath = "/var/lib/katl/boot/selection.json"
	// The fixture's only networkd file is its operator DHCP unit, which
	// replaces Katl's default 10-lan.network.
	const fixtureNetworkFile = "80-katl-vmtest-dhcp.network"
	generationNetworkPath := "/var/lib/katl/generations/" + boot.generation + "/confext/etc/systemd/network/" + fixtureNetworkFile
	selection := readGuestFile(t, ctx, boot.guest, selectionPath)
	writeGuestFile(t, ctx, boot.guest, selectionPath, []byte(`{"truncated":`), 0o644)
	boot.reboot()

	boot.requireActivationFailed("boot selection")
	state := boot.recoveryState()
	if state.Source != recoverynetwork.SourceGeneration || state.GenerationID != boot.generation {
		t.Fatalf("case A recovery state = %+v, want source %s of generation %s", state, recoverynetwork.SourceGeneration, boot.generation)
	}
	if !slices.Equal(state.Files, []string{fixtureNetworkFile}) {
		t.Fatalf("case A recovery files = %q, want only the fixture's %s", state.Files, fixtureNetworkFile)
	}
	generationNetworkFile := readGuestFile(t, ctx, boot.guest, generationNetworkPath)
	if got := boot.guestShell("case-a-recovery-network-file", "cat "+recoveryRuntimeDir+"/"+fixtureNetworkFile); got != generationNetworkFile {
		t.Fatalf("case A recovery %s = %q, want the generation's copy %q", fixtureNetworkFile, got, generationNetworkFile)
	}
	boot.requireManaged("case-a")
	status := boot.awaitStatus("case-a-status", "failed")
	boot.requireDiagnostic("case A", status, activationUnit, "recovery network", "katlctl node logs", "katlctl cannot change, reboot or wipe the node")
	if strings.Contains(status.BootHealthDiagnostic, "katlctl node reboot") {
		t.Fatalf("case A diagnostic offers a reboot that an unreadable boot selection refuses: %q", status.BootHealthDiagnostic)
	}
	logs := runKatlctl(t, ctx, result, katlctl, "case-a-logs", "node", "logs", node.Name, "--unit", "katl-generation-activate", "--lines", "50")
	if !strings.Contains(string(logs), "boot selection") {
		t.Fatalf("case A node logs lack the activation error:\n%s", logs)
	}
	if got := boot.unitProperty("katl-boot-complete.target", "ActiveState"); got != "inactive" {
		t.Fatalf("case A katl-boot-complete.target is %q, want inactive", got)
	}
	if got := guestBootID(t, ctx, boot.client); got != boot.bootID {
		t.Fatalf("case A changed boot ID from %s to %s", boot.bootID, got)
	}

	// Restoring the record makes the next activation healthy, which clears the
	// recovery files that case A's state listed.
	writeGuestFile(t, ctx, boot.guest, selectionPath, []byte(selection), 0o644)
	boot.reboot()
	boot.requireRestored("case-a-restore", state.Files, baselineRuntimeFiles)

	// Case B: a tampered confext fails the digest check, so the recovery
	// network cannot trust the generation's files and writes Katl's default.
	tamperedPath := generationNetworkPath
	original := readGuestFile(t, ctx, boot.guest, tamperedPath)
	writeGuestFile(t, ctx, boot.guest, tamperedPath, []byte(original+"# tampered\n"), 0o644)
	boot.reboot()

	boot.requireActivationFailed("SHA-256 mismatch")
	state = boot.recoveryState()
	if state.Source != recoverynetwork.SourceDefault || state.Reason == "" {
		t.Fatalf("case B recovery state = %+v, want source %s with a reason", state, recoverynetwork.SourceDefault)
	}
	got := boot.guestShell("case-b-recovery-network-file", "cat "+recoveryRuntimeDir+"/10-lan.network")
	if got != networkdconfig.DefaultContent || strings.Contains(got, "# tampered") {
		t.Fatalf("case B recovery 10-lan.network = %q, want the default content only", got)
	}
	boot.requireManaged("case-b")
	status = boot.awaitStatus("case-b-status", "failed")
	boot.requireDiagnostic("case B", status, activationUnit, "DHCP", "--endpoint", "katlctl node generations list")
	runKatlctl(t, ctx, result, katlctl, "case-b-generations", "node", "generations", "list", node.Name)

	// An enrolled node must not look renamed, and so due for a wipe, while its
	// generation's hostname is not in effect. The kubelet configuration is what
	// marks a node as enrolled, and it persists outside the generation.
	const kubeletConfigPath = "/etc/kubernetes/kubelet.conf"
	boot.guestShell("case-b-enroll", "install -m 0600 /dev/null "+kubeletConfigPath)
	clusterConfig := filepath.Join(filepath.Dir(katlctl.config), "cluster.yaml")
	_, err = runKatlctlOutcome(t, ctx, result, katlctl, "case-b-cluster-apply", "cluster", "apply", "--config", clusterConfig, "--node", node.Name, "--plan")
	if err == nil || !containsAll(err.Error(), "node name cannot be confirmed", activationUnit, "katlctl node generations list") {
		t.Fatalf("case B cluster apply error = %v, want a refusal that names the failed activation and a way out", err)
	}
	for _, unwanted := range []string{"rename", "role change", "node wipe"} {
		if strings.Contains(err.Error(), unwanted) {
			t.Fatalf("case B cluster apply error mentions %q: %v", unwanted, err)
		}
	}
	boot.guestShell("case-b-unenroll", "rm "+kubeletConfigPath)

	writeGuestFile(t, ctx, boot.guest, tamperedPath, []byte(original), 0o644)
	// The reboot that the diagnostic offers has to work while activation is
	// failed.
	boot.rebootBy(func() {
		runKatlctl(t, ctx, result, katlctl, "case-b-reboot", "node", "reboot", node.Name, "--no-wait")
	})
	boot.requireRestored("case-b-restore", state.Files, baselineRuntimeFiles)

	if err := run.Scenario.WriteResult(WorldStatusPassed, ""); err != nil {
		t.Fatal(err)
	}
}

// activationFailureBoot is the guest as seen in its current boot.
type activationFailureBoot struct {
	t        *testing.T
	ctx      context.Context
	node     *RunningInstalledRuntimeNode
	result   Result
	katlctl  katlctlRunner
	reserved netip.Prefix
	endpoint netip.AddrPort

	generation string
	client     *AgentClient
	guest      *GuestControl
	bootID     string
}

// reboot restarts the guest and reconnects to its next boot.
func (b *activationFailureBoot) reboot() {
	b.t.Helper()
	b.rebootBy(func() {
		if err := requestGuestReboot(b.ctx, b.guest); err != nil {
			b.t.Fatalf("request guest reboot: %v", err)
		}
	})
}

// rebootBy reconnects to the boot that follows the reboot that request starts.
func (b *activationFailureBoot) rebootBy(request func()) {
	b.t.Helper()
	cursor := len(b.node.handle.notifyEvents())
	request()
	_ = b.client.Close()
	client, bootID, err := discoverGuestBoot(b.ctx, b.node, b.bootID, cursor)
	if err != nil {
		b.t.Fatal(err)
	}
	b.client, b.bootID = client, bootID
	b.guest = NewGuestControl(b.node.Result, client)
}

func (b *activationFailureBoot) guestShell(name, script string) string {
	b.t.Helper()
	return guestCommandOutput(b.t, b.ctx, b.guest, name, "systemd-run", "--quiet", "--wait", "--collect", "--pipe", "/usr/bin/sh", "-ec", script)
}

func (b *activationFailureBoot) unitProperty(unit, property string) string {
	b.t.Helper()
	return strings.TrimSpace(guestCommandOutput(b.t, b.ctx, b.guest, "show-"+unit, "systemctl", "show", "--property="+property, "--value", unit))
}

func (b *activationFailureBoot) runtimeNetworkFiles() []string {
	b.t.Helper()
	listing := b.guestShell("runtime-network-files", "if [ -d "+recoveryRuntimeDir+" ]; then find "+recoveryRuntimeDir+" -mindepth 1 -printf '%P\\n'; fi")
	files := strings.Fields(listing)
	slices.Sort(files)
	return files
}

// recoveryState reads the state the recovery network wrote in this boot.
func (b *activationFailureBoot) recoveryState() recoverynetwork.State {
	b.t.Helper()
	var state recoverynetwork.State
	data := readGuestFile(b.t, b.ctx, b.guest, recoveryNetworkState)
	if err := json.Unmarshal([]byte(data), &state); err != nil {
		b.t.Fatalf("decode %s: %v\n%s", recoveryNetworkState, err, data)
	}
	return state
}

// requireActivationFailed checks that activation failed with wantError in its
// journal and that no generation configuration is in effect.
func (b *activationFailureBoot) requireActivationFailed(wantError string) {
	b.t.Helper()
	if got := b.unitProperty(activationUnit, "ActiveState"); got != "failed" {
		b.t.Fatalf("%s is %q, want failed", activationUnit, got)
	}
	journal := guestCommandOutput(b.t, b.ctx, b.guest, "activation-journal", "journalctl", "--boot", "--no-pager", "--output=cat", "--unit="+activationUnit)
	if !strings.Contains(journal, wantError) {
		b.t.Fatalf("%s journal lacks %q:\n%s", activationUnit, wantError, journal)
	}
	if got := b.unitProperty("systemd-confext.service", "ActiveState"); got == "active" {
		b.t.Fatal("systemd-confext.service is active after failed activation")
	}
	if entries := b.guestShell("etc-network-entries", "if [ -d /etc/systemd/network ]; then find /etc/systemd/network -mindepth 1; fi"); strings.TrimSpace(entries) != "" {
		b.t.Fatalf("/etc/systemd/network has entries after failed activation:\n%s", entries)
	}
}

// requireManaged checks that the node holds its reserved address and answers
// on its management endpoint.
func (b *activationFailureBoot) requireManaged(phase string) {
	b.t.Helper()
	link, err := guestInterfaceForMAC(b.ctx, b.guest, b.node.handle.Plan.MACAddress)
	if err != nil {
		b.t.Fatalf("%s: %v", phase, err)
	}
	if err := waitCarrierAddress(b.ctx, b.client, link, b.reserved, "1", true); err != nil {
		b.t.Fatalf("%s: node did not hold %s on %s: %v", phase, b.reserved, link, err)
	}
	if err := WaitManagementEndpoint(b.ctx, b.node.Name, b.endpoint, managementStartupTimeout); err != nil {
		b.t.Fatalf("%s: %v", phase, err)
	}
}

type activationFailureStatus struct {
	Health               string `json:"health"`
	Generation           string `json:"generation"`
	BootHealthDiagnostic string `json:"bootHealthDiagnostic"`
}

// awaitStatus polls node status until its health is want. Any other health,
// including a healthy one, keeps the wait going until it times out.
func (b *activationFailureBoot) awaitStatus(phase, want string) activationFailureStatus {
	b.t.Helper()
	ctx, stop := context.WithTimeout(b.ctx, 2*time.Minute)
	defer stop()
	backoff := retry.NewBackoff(250*time.Millisecond, 2*time.Second)
	got, err := retry.Await(ctx, &backoff, func(ctx context.Context) (activationFailureStatus, bool, error) {
		output, err := runKatlctlOutcome(b.t, ctx, b.result, b.katlctl, phase, "node", "status", b.node.Name, "--output", "json")
		if err != nil {
			return activationFailureStatus{}, false, err
		}
		var status activationFailureStatus
		err = json.Unmarshal(output, &status)
		return status, status.Health == want, err
	}, nil)
	if err != nil || got.Generation != b.generation {
		b.t.Fatalf("%s: node status = %+v, want health %s on generation %s: %v", phase, got, want, b.generation, err)
	}
	return got
}

func (b *activationFailureBoot) requireDiagnostic(phase string, status activationFailureStatus, wants ...string) {
	b.t.Helper()
	if !containsAll(status.BootHealthDiagnostic, wants...) {
		b.t.Fatalf("%s: boot health diagnostic = %q, want it to contain %q", phase, status.BootHealthDiagnostic, wants)
	}
}

// requireHealthy checks a healthy boot that never ran the recovery network.
func (b *activationFailureBoot) requireHealthy(phase string) {
	b.t.Helper()
	b.awaitStatus(phase+"-status", "OK")
	if got := strings.TrimSpace(b.guestShell(phase+"-recovery-state", "if [ -e "+recoveryNetworkState+" ]; then echo present; fi; ls -A /"+recoverynetwork.Dir+" 2>/dev/null || true")); got != "" {
		b.t.Fatalf("%s: recovery network state remains: %q", phase, got)
	}
	if got := b.unitProperty(recoveryNetworkUnit, "ConditionResult"); got != "no" {
		b.t.Fatalf("%s: %s ConditionResult = %q, want no", phase, recoveryNetworkUnit, got)
	}
}

// requireRestored checks that a healthy activation removed the recovery
// network and returned the runtime networkd directory to its baseline.
func (b *activationFailureBoot) requireRestored(phase string, recoveryFiles, baseline []string) {
	b.t.Helper()
	b.requireHealthy(phase)
	files := b.runtimeNetworkFiles()
	if !slices.Equal(files, baseline) {
		b.t.Fatalf("%s: %s holds %q, want the baseline %q", phase, recoveryRuntimeDir, files, baseline)
	}
	for _, file := range recoveryFiles {
		if !slices.Contains(baseline, file) && slices.Contains(files, file) {
			b.t.Fatalf("%s: recovery file %s remains in %s", phase, file, recoveryRuntimeDir)
		}
	}
	link, err := guestInterfaceForMAC(b.ctx, b.guest, b.node.handle.Plan.MACAddress)
	if err != nil {
		b.t.Fatalf("%s: %v", phase, err)
	}
	if err := waitCarrierAddress(b.ctx, b.client, link, b.reserved, "1", true); err != nil {
		b.t.Fatalf("%s: node did not hold %s on %s: %v", phase, b.reserved, link, err)
	}
}
