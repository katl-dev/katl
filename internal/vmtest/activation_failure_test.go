package vmtest

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/manifest"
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
	// A configuration change has to name the installed Kubernetes version.
	installed, err := manifest.Decode(strings.NewReader(guestCommandOutput(t, ctx, boot.guest, "installed-intent",
		"dd", "if=/var/lib/katl/install/manifest.json", "status=none")))
	if err != nil || installed.Node.Bootstrap == nil {
		t.Fatalf("read installed bootstrap intent: %v", err)
	}
	kubernetesVersion := installed.Node.Bootstrap.KubernetesVersion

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
	repair := "katlctl node generations select " + boot.generation
	boot.requireDiagnostic("case A", status, activationUnit, "recovery network", "katlctl node logs", repair, "katlctl node reboot")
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

	// Selecting the running generation rebuilds the record, so that the next
	// activation is healthy and clears the recovery files that case A's state
	// listed. Only public katlctl commands repair the node.
	listed := runKatlctl(t, ctx, result, katlctl, "case-a-generations", "node", "generations", "list", node.Name)
	if !strings.Contains(string(listed), boot.generation) {
		t.Fatalf("case A generations list lacks the running generation %s:\n%s", boot.generation, listed)
	}
	runKatlctl(t, ctx, result, katlctl, "case-a-select", "node", "generations", "select", boot.generation, node.Name)
	boot.recover("case-a-restore", boot.generation, state.Files, baselineRuntimeFiles)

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

	// A plan replaces nothing, so a failed activation does not refuse it, but it
	// still verifies the confext that an upgrade would carry over.
	clusterConfig := filepath.Join(filepath.Dir(katlctl.config), "cluster.yaml")
	spec, _ := generationRecordsFromGuest(t, ctx, boot.guest, boot.generation)
	upgrade := []string{"node", "upgrade", node.Name, "--config", clusterConfig, "--artifact", pinnedUpgradeImage(t, RequireWorld(t), spec.RuntimeVersion).Path}
	generations := boot.generationState()
	_, err = runKatlctlOutcome(t, ctx, result, katlctl, "case-b-damaged-upgrade-plan", append(slices.Clone(upgrade), "--plan")...)
	if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") || strings.Contains(err.Error(), "Generation activation failed") {
		t.Fatalf("case B upgrade plan with a damaged confext error = %v, want only its digest check to fail", err)
	}
	if got := boot.generationState(); got != generations {
		t.Fatalf("case B failed upgrade plan changed generation state from\n%s\nto\n%s", generations, got)
	}

	// Activation stays failed until the next boot even with the confext intact.
	writeGuestFile(t, ctx, boot.guest, tamperedPath, []byte(original), 0o644)
	generations = boot.generationState()
	runKatlctl(t, ctx, result, katlctl, "case-b-upgrade-plan", append(slices.Clone(upgrade), "--plan")...)
	_, err = runKatlctlOutcome(t, ctx, result, katlctl, "case-b-upgrade", upgrade...)
	if err == nil || !containsAll(err.Error(), "Generation activation failed", "--mode next-boot") {
		t.Fatalf("case B upgrade error = %v, want a refusal that names the failed activation and next-boot mode", err)
	}
	if got := boot.generationState(); got != generations {
		t.Fatalf("case B upgrade plan and refused upgrade changed generation state from\n%s\nto\n%s", generations, got)
	}
	writeGuestFile(t, ctx, boot.guest, tamperedPath, []byte(original+"# tampered\n"), 0o644)

	// An enrolled node must not look renamed while its generation's hostname is
	// not in effect. The kubelet configuration is what marks a node as enrolled,
	// and it persists outside the generation, so it and the node's membership
	// stay readable while activation has failed.
	const kubeletConfigPath = "/etc/kubernetes/kubelet.conf"
	if got := boot.guestShell("case-b-kubernetes-mount", "findmnt --noheadings --output SOURCE /etc/kubernetes"); !strings.Contains(got, "/lib/katl/kubernetes/etc-kubernetes") {
		t.Fatalf("case B /etc/kubernetes source = %q, want the persistent Kubernetes state", got)
	}
	boot.guestShell("case-b-enroll", "install -m 0600 /dev/null "+kubeletConfigPath)
	_, err = runKatlctlOutcome(t, ctx, result, katlctl, "case-b-cluster-apply", "cluster", "apply", "--config", clusterConfig, "--node", node.Name, "--plan")
	if err == nil || !containsAll(err.Error(), "node name cannot be confirmed", activationUnit, "katlctl node generations list") {
		t.Fatalf("case B cluster apply error = %v, want a refusal that names the failed activation and a way out", err)
	}
	for _, unwanted := range []string{"rename", "role change"} {
		if strings.Contains(err.Error(), unwanted) {
			t.Fatalf("case B cluster apply error mentions %q: %v", unwanted, err)
		}
	}
	// The only control plane cannot be replaced by wiping it.
	_, err = runKatlctlOutcome(t, ctx, result, katlctl, "case-b-wipe-plan", "node", "wipe", node.Name, "--config", clusterConfig, "--plan")
	if err == nil || !strings.Contains(err.Error(), "is the last control plane") {
		t.Fatalf("case B wipe plan error = %v, want a refusal to wipe the last control plane", err)
	}
	// A live apply would activate over the failed generation and make its
	// candidate the default without a boot having verified it.
	changes := t.TempDir()
	// renderChange renders the changed cluster configuration for node apply.
	renderChange := func(mode string) string {
		changed := activationRecoveryCluster(t, clusterConfig, kubernetesVersion, "1")
		rendered := runKatlctl(t, ctx, result, katlctl, "case-b-render-"+mode, "config", "render-node", "--config", changed, "--node", node.Name, "--mode", mode, "--desired-version", strconv.FormatInt(time.Now().Unix(), 10)+"000000000")
		path := filepath.Join(changes, mode+".yaml")
		if err := os.WriteFile(path, rendered, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	selectionBefore := bootSelectionFromGuest(t, ctx, boot.guest)
	_, err = runKatlctlOutcome(t, ctx, result, katlctl, "case-b-live-apply", "node", "apply", node.Name, "--mode", "live", "--config", renderChange("live"), "--endpoint", endpoint.String())
	if err == nil || !containsAll(err.Error(), "Generation activation failed", "--mode next-boot") {
		t.Fatalf("case B live apply error = %v, want a refusal that names the failed activation and next-boot mode", err)
	}
	if got := bootSelectionFromGuest(t, ctx, boot.guest); got.DefaultGenerationID != selectionBefore.DefaultGenerationID || got.TargetBootGenerationID != selectionBefore.TargetBootGenerationID {
		t.Fatalf("case B refused live apply changed the boot selection from %+v to %+v", selectionBefore, got)
	}

	// The only generation is the failed one, so the agent has to accept a
	// next-boot change. katlctl lists no command that stages it on a joined node,
	// so the test submits it with the hidden node apply.
	failed := boot.generation
	runKatlctl(t, ctx, result, katlctl, "case-b-stage", "node", "apply", node.Name, "--mode", "next-boot", "--config", renderChange("next-boot"), "--endpoint", endpoint.String())
	recovered := boot.stagedGeneration("case B node apply", failed)
	boot.guestShell("case-b-unenroll", "rm "+kubeletConfigPath)
	boot.recover("case-b-restore", recovered, state.Files, baselineRuntimeFiles)

	// Case C: a node that has not joined Kubernetes stages its recovery with
	// cluster apply.
	writeGuestFile(t, ctx, boot.guest, "/var/lib/katl/generations/"+recovered+"/confext"+activationRecoveryPath, []byte("# tampered\n"), 0o644)
	boot.reboot()
	boot.requireActivationFailed("SHA-256 mismatch")
	state = boot.recoveryState()
	boot.requireManaged("case-c")
	boot.awaitStatus("case-c-status", "failed")
	runKatlctl(t, ctx, result, katlctl, "case-c-cluster-apply", "cluster", "apply", "--config", activationRecoveryCluster(t, clusterConfig, kubernetesVersion, "0"), "--node", node.Name, "--mode", "next-boot")
	boot.recover("case-c-restore", boot.stagedGeneration("case C cluster apply", recovered), state.Files, baselineRuntimeFiles)

	boot.requireDamagedRecordsRefused(activationRecoveryCluster(t, clusterConfig, kubernetesVersion, "1"))

	if err := run.Scenario.WriteResult(WorldStatusPassed, ""); err != nil {
		t.Fatal(err)
	}
}

// activationRecoveryPath is the file that the recovery changes manage.
const activationRecoveryPath = "/etc/sysctl.d/80-katl-vmtest-recovery.conf"

// activationRecoveryCluster writes a copy of clusterConfig that declares
// kubernetesVersion and sets forwarding in activationRecoveryPath, and returns
// its path.
func activationRecoveryCluster(t *testing.T, clusterConfig, kubernetesVersion, forwarding string) string {
	t.Helper()
	source, err := os.ReadFile(clusterConfig)
	if err != nil {
		t.Fatal(err)
	}
	const defaults = "  defaults:\n"
	changed := strings.Replace(string(source), defaults, defaults+`    hostConfiguration:
      fileSets:
        recovery:
          files:
            - path: `+activationRecoveryPath+`
              content: |
                net.ipv4.ip_forward = `+forwarding+`
`, 1)
	if changed == string(source) {
		t.Fatalf("%s has no spec.defaults to change", clusterConfig)
	}
	const versionKey = "  kubernetes:\n    version: "
	head, rest, found := strings.Cut(changed, versionKey)
	_, tail, terminated := strings.Cut(rest, "\n")
	if !found || !terminated {
		t.Fatalf("%s has no spec.kubernetes.version to change", clusterConfig)
	}
	changed = head + versionKey + kubernetesVersion + "\n" + tail
	path := filepath.Join(filepath.Dir(clusterConfig), "cluster-recovery.yaml")
	if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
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

// generationState is what a host upgrade writes first: the boot selection, the
// generation records and the loader entries.
func (b *activationFailureBoot) generationState() string {
	b.t.Helper()
	return b.guestShell("generation-state", "find /var/lib/katl/boot/selection.json /var/lib/katl/generations /efi/loader/entries -type f -exec sha256sum {} + | sort -k2")
}

// stagedGeneration returns the generation that a change staged to replace
// previous at the next boot.
func (b *activationFailureBoot) stagedGeneration(change, previous string) string {
	b.t.Helper()
	staged := bootSelectionFromGuest(b.t, b.ctx, b.guest).TargetBootGenerationID
	if staged == "" || staged == previous {
		b.t.Fatalf("%s staged generation %q, want one that replaces %s", change, staged, previous)
	}
	return staged
}

// recover runs the reboot that the diagnostic offers, which has to work while
// activation is failed, and requires a healthy boot of generationID.
func (b *activationFailureBoot) recover(phase, generationID string, recoveryFiles, baseline []string) {
	b.t.Helper()
	b.generation = generationID
	b.rebootBy(func() {
		runKatlctl(b.t, b.ctx, b.result, b.katlctl, phase+"-reboot", "node", "reboot", b.node.Name, "--no-wait")
	})
	waitGenerationPromotion(b.t, b.ctx, b.guest, generationID)
	b.requireRestored(phase, recoveryFiles, baseline)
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
