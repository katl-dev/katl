package vmtest

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/operation"
)

const (
	managementKeyPath    = "/var/lib/katl/identity/management/server.key"
	managementIdentity   = "/var/lib/katl/identity/management/"
	installManifestPath  = "/var/lib/katl/install/manifest.json"
	generationsDirectory = "/var/lib/katl/generations"
)

// Rejects an implementation that persists the full manifest, management key included, on install or config apply.
func TestInstalledRuntimePersistedManifestsOmitManagementKey(t *testing.T) {
	options := DefaultOptions()
	if !options.Enabled {
		t.Skip("set -katl.vmtest.run or KATL_VMTEST_RUN=1 to run the persisted manifest smoke")
	}
	const scenarioName = "installed-runtime-persisted-manifests"
	runner := NewRunner(options)
	runtime := InstalledRuntimeConfig{}
	var plannedAddress string
	var worldScenario *WorldScenario
	if worldRun, ok := installedRuntimeWorldRunFor(t, scenarioName, NodeSpec{Name: "cp-1", Role: ControlPlane}); ok {
		runner, runtime = worldRun.Runner, worldRun.Config
		plannedAddress = worldRun.Node.Address
		worldScenario = worldRun.Scenario
	} else {
		_ = RequireWorld(t)
	}
	scenario := Scenario{Name: scenarioName}
	result, err := runner.Plan(scenario)
	if err != nil {
		t.Fatal(err)
	}
	result = requirePlannedVMHost(t, runner, scenario, result, HostRequirements{Libvirt: true, OVMF: true, KVM: runner.options().KVM})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	katlctl := configApplyKatlctl(BuildKatlctl(t, ctx, repoRoot(t)), result)
	vm := runtime.VM
	vm.KVM = runner.options().KVM
	vm.RAMMiB, vm.CPUs = 2048, 2
	vm.Timeout = 15 * time.Minute
	vm.VSock.Enabled = true
	vm.Agent.RequireHealth = true
	vm.PreserveNVRAM = true
	node, err := StartInstalledRuntimeNode(ctx, result, InstalledRuntimeNodeConfig{
		Name: "cp-1",
		Runtime: InstalledRuntimeConfig{
			Disk: runtime.Disk, DiskFormat: runtime.DiskFormat, ESPArtifacts: runtime.ESPArtifacts,
			FixtureManifest: runtime.FixtureManifest, NodeMetadata: runtime.NodeMetadata, VM: vm,
		},
	}, VMRunner{})
	if err != nil {
		t.Fatalf("start installed node: %v", err)
	}
	defer func() {
		if t.Failed() {
			_ = node.StopFailure("persisted manifest smoke failed")
		} else {
			_ = node.Stop()
		}
	}()
	client, err := DialAgent(ctx, node.VSock.GuestCID, node.VSock.Port, node.Result.Artifacts.VSockTranscript)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	guest := NewGuestControl(node.Result, client)

	currentGeneration := currentGenerationFromGuest(t, ctx, guest)
	waitGenerationPromotion(t, ctx, guest, currentGeneration)
	endpoint := katlcEndpoint(t, node, plannedAddress)
	enrollConfigApplyNode(t, ctx, result, katlctl, endpoint)

	// A live udev apply is the cheapest fixture that creates a generation.
	const appliedGeneration = "2026.06.06-vmtest-manifest"
	accepted := submitKatlctlConfigApply(t, ctx, result, katlctl, endpoint, "persisted-manifest-apply", "", appliedGeneration, configApplyFixture(t, "live-udev.yaml"), false)
	status := waitKatlcOperationTerminal(t, ctx, endpoint, accepted.OperationId)
	if status.Result != operation.ResultSucceeded {
		t.Fatalf("config apply status = %+v, want succeeded", status)
	}

	assertManifestsOmitManagementKey(t, ctx, guest)

	node.Result.finish(StatusPassed, "", runner.time())
	if err := runner.Write(scenario, node.Result); err != nil {
		t.Fatal(err)
	}
	if worldScenario != nil {
		if err := worldScenario.WriteResult(WorldStatusPassed, ""); err != nil {
			t.Fatal(err)
		}
	}
}

func assertManifestsOmitManagementKey(t *testing.T, ctx context.Context, guest *GuestControl) {
	t.Helper()
	pem := guestCommandOutput(t, ctx, guest, "management-key", "dd", "if="+managementKeyPath, "status=none")
	var body string
	for _, line := range strings.Split(pem, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "-----") {
			body = line
			break
		}
	}
	if len(body) < 16 {
		t.Fatalf("management key at %s has no body line", managementKeyPath)
	}

	// Searching with find keeps grep out of the agent allowlist.
	search := func(name string, asKatl bool) []string {
		argv := []string{"find", "/var/lib/katl", "-type", "f", "-exec", "grep", "-lF", "--", body, "{}", "+"}
		if asKatl {
			argv = append([]string{"systemd-run", "--quiet", "--wait", "--collect", "--pipe", "--uid=katl", "/usr/bin/find"}, argv[1:]...)
		}
		record, err := guest.RunCommand(ctx, GuestCommandRequest{Name: name, Argv: argv, Timeout: 2 * time.Minute, StdoutLimit: 1 << 20, StderrLimit: 1 << 20, AllowFailure: true})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return strings.Fields(readOptionalFile(t, record.Stdout))
	}
	// User katl cannot read the identity directory, so it must find nothing.
	if found := search("key-search-katl", true); len(found) != 0 {
		t.Fatalf("user katl found the management key in %v", found)
	}
	found := search("key-search-root", false)
	if len(found) == 0 {
		t.Fatalf("root search did not find the management key under %s; the search is vacuous", managementIdentity)
	}
	for _, path := range found {
		if !strings.HasPrefix(path, managementIdentity) {
			t.Errorf("management key persisted outside %s: %s", managementIdentity, path)
		}
	}

	manifests := strings.Fields(guestCommandOutput(t, ctx, guest, "generation-manifests", "find", generationsDirectory, "-name", "manifest.json", "-type", "f"))
	if len(manifests) < 2 {
		t.Fatalf("generation manifests = %v, want the install and the applied generation", manifests)
	}
	for _, path := range append(manifests, installManifestPath) {
		var persisted struct {
			Node struct {
				Identity map[string]json.RawMessage `json:"identity"`
			} `json:"node"`
		}
		content := guestCommandOutput(t, ctx, guest, "manifest-"+filepath.Base(filepath.Dir(path)), "dd", "if="+path, "status=none")
		if err := json.Unmarshal([]byte(content), &persisted); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if _, ok := persisted.Node.Identity["management"]; ok || strings.Contains(content, body) {
			t.Errorf("%s carries management credentials", path)
		}
	}
}
