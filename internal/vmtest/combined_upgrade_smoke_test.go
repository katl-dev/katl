package vmtest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
)

// combinedUpgradeUnit ships in every published version of the extension, so a
// booted node shows which bundle it runs.
const combinedUpgradeUnit = "katl-vmtest-combined-upgrade.service"

// TestInstalledRuntimeCombinedUpgradeExtension changes an extension bundle in
// the same operation as a KatlOS upgrade. The target's preparation program has
// no network, so the upgrade request has to carry what the node does not retain.
func TestInstalledRuntimeCombinedUpgradeExtension(t *testing.T) {
	options := DefaultOptions()
	if !options.Enabled {
		t.Skip("run with scripts/vmtest-run to upgrade a node together with its extension selection")
	}
	const name = "installed-runtime-combined-upgrade"
	run, ok := installedRuntimeWorldRunFor(t, name, NodeSpec{Name: "cp-1", Role: ControlPlane})
	if !ok {
		_ = RequireWorld(t)
		t.Fatal("installed runtime world is required")
	}
	upgradeImage := requirePinnedArtifact(t, RequireWorld(t), "katlos-upgrade-image").Path
	scenario := Scenario{Name: name}
	result, err := run.Runner.Plan(scenario)
	if err != nil {
		t.Fatal(err)
	}
	result = requirePlannedVMHost(t, run.Runner, scenario, result, HostRequirements{Libvirt: true, OVMF: true, KVM: options.KVM})

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	katlctl := configApplyKatlctl(BuildKatlctl(t, ctx, repoRoot(t)), result)
	runtime := run.Config
	runtime.VM.KVM = options.KVM
	runtime.VM.RAMMiB, runtime.VM.CPUs = 2048, 2
	runtime.VM.Timeout = 20 * time.Minute
	runtime.VM.VSock.Enabled = true
	runtime.VM.Agent.RequireHealth = true
	runtime.VM.PreserveNVRAM = true
	node, err := StartInstalledRuntimeNode(ctx, result, InstalledRuntimeNodeConfig{Name: "cp-1", Runtime: runtime}, VMRunner{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if t.Failed() {
			_ = node.StopFailure("combined upgrade extension test failed")
		} else if err := node.Stop(); err != nil && err != context.Canceled {
			t.Errorf("stop installed node: %v", err)
		}
	}()
	client, err := DialAgent(ctx, node.VSock.GuestCID, node.VSock.Port, node.Result.Artifacts.VSockTranscript)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if client != nil {
			_ = client.Close()
		}
	}()
	guest := NewGuestControl(node.Result, client)
	waitGenerationPromotion(t, ctx, guest, currentGenerationFromGuest(t, ctx, guest))
	address, err := netip.ParseAddr(node.Result.IPAddress)
	if err != nil {
		t.Fatalf("installed node management address: %v", err)
	}
	installed, err := manifest.Decode(strings.NewReader(guestCommandOutput(t, ctx, guest, "installed-intent", "dd", "if=/var/lib/katl/install/manifest.json", "status=none")))
	if err != nil {
		t.Fatal(err)
	}
	if installed.Node.Bootstrap == nil {
		t.Fatal("installed fixture has no bootstrap intent")
	}

	revision := func(description string) map[string]string {
		return map[string]string{"usr/lib/systemd/system/" + combinedUpgradeUnit: "[Unit]\nDescription=" + description + "\n[Service]\nType=oneshot\nExecStart=/usr/bin/true\n"}
	}
	registry := serveGuestSystemExtension(t, ctx, guest, "combined-upgrade", revision("first revision"), revision("second revision"))
	// katlctl resolves bundle selections on the workstation when it compiles.
	t.Setenv("SSL_CERT_DIR", registry.caDir)
	directory := filepath.Dir(katlctl.config)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	kernel, err := json.Marshal(installed.Node.Kernel.CommandLine)
	if err != nil {
		t.Fatal(err)
	}
	writeCluster := func(file, bundle string) string {
		path := filepath.Join(directory, file)
		source := fmt.Sprintf(`apiVersion: config.katl.dev/v1alpha1
kind: ClusterConfig
metadata:
  name: %s
spec:
  managementAuthentication: mtls
  controlPlaneEndpoint:
    host: %s
    port: 6443
  kubernetes:
    version: %s
  defaults:
    kernel:
      commandLine: %s
    access:
      ssh:
        authorizedKeys:
          - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl@example
    systemExtensions:
      - bundle: %s
  nodes:
    - name: cp-1
      controlPlane: true
      management:
        address: %s
      install:
        systemDisk:
          byID: /dev/disk/by-id/virtio-katl-root
`, VMTestManagementClusterName, address, installed.Node.Bootstrap.KubernetesVersion, kernel, bundle, address)
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	first := writeCluster("cluster.yaml", registry.refs[0])
	saveVMTestManagementContext(t, ctx, result, katlctl, first)
	runKatlctl(t, ctx, result, katlctl, "apply-first-bundle", "cluster", "apply", "--node", "cp-1", "--config", first)
	previousBoot := guestBootID(t, ctx, client)
	runKatlctl(t, ctx, result, katlctl, "reboot-into-first-bundle", "node", "reboot", "cp-1", "--timeout", "5m")
	_ = client.Close()
	guest, client = reconnectGuestAfterBoot(t, ctx, &node, previousBoot)
	source := currentGenerationFromGuest(t, ctx, guest)
	waitGenerationPromotion(t, ctx, guest, source)
	assertCombinedUpgradeExtension(t, ctx, result, katlctl, guest, "first-bundle", registry.refs[0], "first revision")
	// The apply is the control for the count below: the registry sees the node
	// when the node fetches from it.
	fetched := registry.connectionsFrom(address)
	if fetched == 0 {
		t.Fatalf("registry saw no connection from %s while the node applied a bundle selection", address)
	}

	compiled := filepath.Join(directory, "cluster-next.katlcfg")
	runKatlctl(t, ctx, result, katlctl, "compile-second-bundle", "config", "bundle", writeCluster("cluster-next.yaml", registry.refs[1]), "--output", compiled)
	upgrade := []string{"node", "upgrade", "cp-1", "--config", compiled, "--artifact", upgradeImage, "--apply-config"}
	previousBoot = guestBootID(t, ctx, client)
	runKatlctl(t, ctx, result, katlctl, "combined-upgrade", upgrade...)
	_ = client.Close()
	guest, client = reconnectGuestAfterBoot(t, ctx, &node, previousBoot)
	upgraded := currentGenerationFromGuest(t, ctx, guest)
	if upgraded == source {
		t.Fatalf("combined upgrade left the node on generation %s", source)
	}
	waitGenerationPromotion(t, ctx, guest, upgraded)
	assertCombinedUpgradeExtension(t, ctx, result, katlctl, guest, "combined-upgrade", registry.refs[1], "second revision")

	previousBoot = guestBootID(t, ctx, client)
	if output := string(runKatlctl(t, ctx, result, katlctl, "combined-upgrade-repeat", upgrade...)); !strings.Contains(output, "no reboot needed") {
		t.Fatalf("repeated combined upgrade output = %q, want it to report that nothing changes", output)
	}
	if got := currentGenerationFromGuest(t, ctx, guest); got != upgraded || guestBootID(t, ctx, client) != previousBoot {
		t.Fatalf("repeated combined upgrade moved the node to generation %s or rebooted it", got)
	}
	if selection := bootSelectionFromGuest(t, ctx, guest); selection.TrialGenerationID != "" || selection.TargetBootGenerationID != "" {
		t.Fatalf("repeated combined upgrade left a pending boot selection: %+v", selection)
	}
	if got := registry.connectionsFrom(address); got != fetched {
		t.Fatalf("node opened %d registry connections during the combined upgrade and its repeat, want none", got-fetched)
	}
}

// assertCombinedUpgradeExtension checks both the bundle the node reports and
// the unit systemd reads from the merged extension.
func assertCombinedUpgradeExtension(t *testing.T, ctx context.Context, result Result, katlctl katlctlRunner, guest *GuestControl, phase, ref, description string) {
	t.Helper()
	output := runKatlctl(t, ctx, result, katlctl, phase+"-extensions", "system-extension", "status", "--node", "cp-1", "--output", "json")
	var status struct {
		Extensions []*agentapi.SystemExtensionStatus `json:"extensions"`
	}
	if err := json.Unmarshal(output, &status); err != nil {
		t.Fatalf("%s: decode extension status: %v\n%s", phase, err, output)
	}
	_, digest, _ := strings.Cut(ref, "@")
	if len(status.Extensions) != 1 || status.Extensions[0].GetOciManifestDigest() != digest {
		t.Fatalf("%s: extension status = %s, want only manifest %s", phase, output, digest)
	}
	if unit := guestCommandOutput(t, ctx, guest, phase+"-unit", "systemctl", "cat", combinedUpgradeUnit); !strings.Contains(unit, "Description="+description) {
		t.Fatalf("%s: merged unit = %q, want %q", phase, unit, description)
	}
}
