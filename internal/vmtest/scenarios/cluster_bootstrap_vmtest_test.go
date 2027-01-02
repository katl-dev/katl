package scenarios

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/kubernetescompat"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/sysextcatalog"

	"github.com/katl-dev/katl/internal/apiproxy"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/artifact"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/kubernetesbundle"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/operatorconsole/consoletest"
	"github.com/katl-dev/katl/internal/persistedrecord"
	"github.com/katl-dev/katl/internal/sysextimage"
	"github.com/katl-dev/katl/internal/vmtest"
	vmtestpb "github.com/katl-dev/katl/internal/vmtest/proto"
	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestInstalledRuntimeTwoNodeOperationBackedBootstrapSmoke(t *testing.T) {
	if run, ok := operationBackedWorldSmokeRun(t, "installed-runtime-two-node-operation-backed-bootstrap", false); ok {
		runOperationBackedBootstrapSmoke(t, run, bootstrapProof)
		return
	}

	options := vmtest.DefaultOptions()
	if !options.Enabled {
		t.Skip("set -katl.vmtest.run or KATL_VMTEST_RUN=1 to run two-node operation-backed bootstrap smoke")
	}
	_ = vmtest.RequireWorld(t)
}

func TestKubeadmUpgradeWithoutCNI(t *testing.T) {
	if run, ok := operationBackedWorldSmokeRun(t, "kubeadm-upgrade-without-cni", true); ok {
		runOperationBackedBootstrapSmoke(t, run, preCNIUpgradeProof)
		return
	}
	options := vmtest.DefaultOptions()
	if !options.Enabled {
		t.Skip("run through scripts/vmtest-run to prove a Kubernetes upgrade before CNI installation")
	}
	_ = vmtest.RequireWorld(t)
}

func TestKubeadmUpgradeOperationSmoke(t *testing.T) {
	if run, ok := operationBackedWorldSmokeRun(t, "kubeadm-upgrade-operation", true); ok {
		runOperationBackedBootstrapSmoke(t, run, upgradeProof)
		return
	}
	options := vmtest.DefaultOptions()
	if !options.Enabled {
		t.Skip("run through scripts/vmtest-run to prove Kubernetes upgrade operations")
	}
	_ = vmtest.RequireWorld(t)
}

type operationBackedSmokeRun struct {
	WorldScenario *vmtest.WorldScenario
	Options       vmtest.Options
	Runner        vmtest.Runner
	Scenario      vmtest.Scenario
	Result        vmtest.Result
	Inputs        operationBackedSmokeInputs
	LibvirtURI    string
	Network       string
}

type operationBackedSmokeInputs struct {
	ControlPlaneDisk       string
	ControlPlaneDiskFormat string
	ControlPlaneESP        string
	ControlPlaneFixture    string
	ControlPlaneMetadata   string
	ControlPlaneAddress    string
	ControlPlaneNetwork    vmtest.VMNetworkConfig
	ControlPlaneInstall    firstInstallProvenance
	WorkerDisk             string
	WorkerDiskFormat       string
	WorkerESP              string
	WorkerFixture          string
	WorkerMetadata         string
	WorkerAddress          string
	WorkerNetwork          vmtest.VMNetworkConfig
	WorkerInstall          firstInstallProvenance
	KubernetesVersion      string
	SSHPrivateKey          string
	WorldProvenance        multiNodeWorldProvenancePaths
}

type firstInstallProvenance struct {
	InstallerUKI         string
	InstallerKernel      string
	InstallerInitrd      string
	InstallerCommandLine []string
	RuntimeArtifact      string
	InstallManifest      string
	FirstInstallMode     string
}

func operationBackedWorldSmokeRun(t *testing.T, scenarioName string, upgrade bool) (operationBackedSmokeRun, bool) {
	t.Helper()
	if strings.TrimSpace(os.Getenv(vmtest.WorldManifestEnv)) == "" {
		return operationBackedSmokeRun{}, false
	}
	world := vmtest.RequireWorld(t)
	world = operationBackedFreshFixtureWorld(world)
	repo := katlRepoRoot(t)
	kvm := vmtest.DefaultOptions().KVM
	specs := twoNodeWorldRuntimeSpecs()
	kubernetesVersion := operationBackedKubernetesVersion(t, repo, upgrade)
	if err := ensurePublishedRuntimeFixturesForWorld(world, repo, specs, kvm, kubernetesVersion); err != nil {
		failWorldFixtureSetup(t, world, scenarioName, err)
	}
	run, err := planOperationBackedWorldSmokeRunNamed(world, repo, kubernetesVersion, kvm, scenarioName)
	if run.WorldScenario != nil {
		t.Cleanup(run.WorldScenario.Release)
	}
	if err != nil {
		failTwoNodeWorldSetup(t, run.WorldScenario, err)
	}
	requireScenarioHostTools(t, run.Runner, run.Scenario, run.Result, "two-node operation-backed bootstrap smoke prerequisites missing")
	return run, true
}

func operationBackedFreshFixtureWorld(world vmtest.World) vmtest.World {
	world.CacheDir = filepath.Join(world.RunDir, "operation-backed-fixtures")
	return world
}

func operationBackedKubernetesVersion(t *testing.T, repo string, upgrade bool) string {
	t.Helper()
	_, sourceMetadata, err := kubernetesSourceSysext(repo, upgrade)
	if err != nil {
		t.Fatal(err)
	}
	if version := firstString(os.Getenv("KATL_KUBERNETES_VERSION"), os.Getenv("KATL_KUBERNETES_PAYLOAD_VERSION")); version != "" {
		return version
	}
	if strings.TrimSpace(os.Getenv("KATL_VMTEST_KUBERNETES_BUNDLE")) != "" {
		t.Fatal("KATL_KUBERNETES_VERSION is required with a published bundle")
	}
	for _, path := range []string{
		os.Getenv("KATL_KUBERNETES_SYSEXT_METADATA"),
		sourceMetadata,
	} {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var metadata struct {
			PayloadVersion string `json:"payloadVersion"`
		}
		if err := json.Unmarshal(data, &metadata); err != nil {
			t.Fatalf("decode Kubernetes sysext metadata %s: %v", path, err)
		}
		if strings.TrimSpace(metadata.PayloadVersion) != "" {
			return metadata.PayloadVersion
		}
	}
	return "v1.36.1"
}

func planOperationBackedWorldSmokeRunNamed(world vmtest.World, repo, kubernetesVersion string, kvm vmtest.KVMPolicy, scenarioName string) (operationBackedSmokeRun, error) {
	scenario, err := world.PlanScenario(scenarioName, vmtest.Nodes(2))
	if err != nil {
		return operationBackedSmokeRun{}, err
	}
	run := operationBackedSmokeRun{WorldScenario: scenario}
	buildRoots := publishedRuntimeBuildRoots(world, repo)
	cpPublished, err := vmtest.FindPublishedFirstInstallRuntimeFixtureInBuildRoots(buildRoots, vmtest.NodeSpec{Name: "cp-1", Role: vmtest.ControlPlane})
	if err != nil {
		_ = scenario.WriteSetupFailure(err)
		return run, err
	}
	workerPublished, err := vmtest.FindPublishedFirstInstallRuntimeFixtureInBuildRoots(buildRoots, vmtest.NodeSpec{Name: "worker-1", Role: vmtest.Worker})
	if err != nil {
		_ = scenario.WriteSetupFailure(err)
		return run, err
	}
	cp, err := vmtest.AddPublishedInstalledRuntimeNodeFromBuildRoots(scenario, buildRoots, vmtest.NodeSpec{Name: "cp-1", Role: vmtest.ControlPlane})
	if err != nil {
		_ = scenario.WriteSetupFailure(err)
		return run, err
	}
	worker, err := vmtest.AddPublishedInstalledRuntimeNodeFromBuildRoots(scenario, buildRoots, vmtest.NodeSpec{Name: "worker-1", Role: vmtest.Worker})
	if err != nil {
		_ = scenario.WriteSetupFailure(err)
		return run, err
	}
	options := vmtest.Options{
		Enabled:   true,
		StateRoot: filepath.Join(scenario.Dir, "vm-runs"),
		Keep:      vmtest.KeepFailed,
		KVM:       kvm,
		Missing:   vmtest.MissingFails,
	}
	runner := vmtest.NewRunner(options)
	vmScenario := vmtest.Scenario{Name: scenarioName}
	result, err := runner.Plan(vmScenario)
	if err != nil {
		_ = scenario.WriteSetupFailure(err)
		return run, err
	}
	result.Started = time.Now().UTC()
	return operationBackedSmokeRun{
		WorldScenario: scenario,
		Options:       options,
		Runner:        runner,
		Scenario:      vmtest.Scenario{Name: scenarioName},
		Result:        result,
		LibvirtURI:    world.Libvirt.URI,
		Network:       scenario.World.Network.Name,
		Inputs: operationBackedSmokeInputs{
			ControlPlaneDisk:       cp.Config.Disk,
			ControlPlaneDiskFormat: string(cp.Config.DiskFormat),
			ControlPlaneESP:        cp.Config.ESPArtifacts,
			ControlPlaneFixture:    cp.Config.FixtureManifest,
			ControlPlaneMetadata:   cp.Config.NodeMetadata,
			ControlPlaneAddress:    cp.Node.Address,
			ControlPlaneNetwork:    cp.Node.VMNetwork(),
			ControlPlaneInstall:    firstInstallProvenanceFromPublished(cpPublished),
			WorkerDisk:             worker.Config.Disk,
			WorkerDiskFormat:       string(worker.Config.DiskFormat),
			WorkerESP:              worker.Config.ESPArtifacts,
			WorkerFixture:          worker.Config.FixtureManifest,
			WorkerMetadata:         worker.Config.NodeMetadata,
			WorkerAddress:          worker.Node.Address,
			WorkerNetwork:          worker.Node.VMNetwork(),
			WorkerInstall:          firstInstallProvenanceFromPublished(workerPublished),
			KubernetesVersion:      firstString(kubernetesVersion, "v1.36.1"),
			SSHPrivateKey:          filepath.Join(vmtest.WorldFixtureCacheDir(world), "ssh", "id_ed25519"),
			WorldProvenance:        multiNodeWorldProvenanceForSpecs(world, repo, twoNodeWorldRuntimeSpecs()),
		},
	}, nil
}

func firstInstallProvenanceFromPublished(published vmtest.PublishedFirstInstallRuntimeFixture) firstInstallProvenance {
	return firstInstallProvenance{
		InstallerUKI:         published.InstallerUKI,
		InstallerKernel:      published.InstallerKernel,
		InstallerInitrd:      published.InstallerInitrd,
		InstallerCommandLine: slices.Clone(published.InstallerCommandLine),
		RuntimeArtifact:      published.RuntimeArtifact,
		InstallManifest:      published.InstallManifest,
		FirstInstallMode:     published.FirstInstallMode,
	}
}

// operationBackedProof selects the journey that follows the shared two-node
// bootstrap.
type operationBackedProof int

const (
	bootstrapProof operationBackedProof = iota
	upgradeProof
	readdressProof
	preCNIUpgradeProof
)

func runOperationBackedBootstrapSmoke(t *testing.T, smoke operationBackedSmokeRun, proof operationBackedProof) {
	t.Helper()
	proveUpgrade := proof == upgradeProof || proof == preCNIUpgradeProof
	canonicalEndpoint := "api.unpublished.katl.test:6443"
	options := smoke.Options
	runner := smoke.Runner
	scenario := smoke.Scenario
	result := smoke.Result
	inputs := smoke.Inputs
	requireVMHost(t, runner, scenario, result, vmtest.HostRequirements{
		Libvirt: true,
		OVMF:    true,
		KVM:     options.KVM,
	})
	inventoryPath := filepath.Join(result.ManifestDir, "bootstrap-inventory.yaml")
	kubeconfigPath := filepath.Join(result.RunDir, "operator-kubeconfig.yaml")
	kubeconfigMetadataPath := filepath.Join(result.RunDir, "operator-kubeconfig-metadata.json")
	contextPath := filepath.Join(result.RunDir, "katlctl.yaml")
	stdoutPath := filepath.Join(result.RunDir, "katlctl-bootstrap.stdout")
	stderrPath := filepath.Join(result.RunDir, "katlctl-bootstrap.stderr")
	kubectlOut := filepath.Join(result.RunDir, "kubectl-get-nodes.txt")
	evidenceDir := filepath.Join(result.RunDir, "operation-evidence")
	artifactManifestPath := filepath.Join(result.ManifestDir, "operation-backed-bootstrap-artifacts.json")
	bootstrapFixture, err := stageBootstrapFixtureInputs(result.ManifestDir, bootstrapFixtureInputsForRun(katlRepoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	kubernetesBundle, bundleServer, err := stageOperationBackedKubernetesPayloadBundle(katlRepoRoot(t), result, smoke.WorldScenario.World.Network.Gateway, inputs.KubernetesVersion, proveUpgrade)
	if err != nil {
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("stage Kubernetes payload bundle: %v", err)
	}
	defer bundleServer.Close()
	cpResult, err := vmtest.PlannedInstalledRuntimeNodeResult(result, "cp-1")
	if err != nil {
		t.Fatal(err)
	}
	workerResult, err := vmtest.PlannedInstalledRuntimeNodeResult(result, "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	plannedNodes := []vmtest.RunningInstalledRuntimeNode{
		{Name: "cp-1", Result: cpResult},
		{Name: "worker-1", Result: workerResult},
	}
	if err := writeOperationBackedArtifactManifest(artifactManifestPath, result, inputs, plannedNodes, operationBackedArtifacts{
		Inventory:          inventoryPath,
		Kubeconfig:         kubeconfigPath,
		KubeconfigMetadata: kubeconfigMetadataPath,
		BootstrapStdout:    stdoutPath,
		BootstrapStderr:    stderrPath,
		KubectlOutput:      kubectlOut,
		BootstrapFixture:   bootstrapFixture,
		KubernetesBundle:   kubernetesBundle,
		EvidenceDir:        evidenceDir,
	}); err != nil {
		t.Fatal(err)
	}

	timeout := 45 * time.Minute
	if proof == readdressProof {
		// Each re-address reboots the worker.
		timeout += 20 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// A node runs for the whole scenario, so the scenario's deadline bounds it.
	nodeVM := func(network vmtest.VMNetworkConfig) vmtest.VMConfig {
		config := operationBackedVMConfigForRun(smoke, network, 0)
		config.Timeout = timeout
		return config
	}
	cpNode, err := vmtest.StartInstalledRuntimeNode(ctx, result, vmtest.InstalledRuntimeNodeConfig{
		Name: "cp-1",
		Runtime: vmtest.InstalledRuntimeConfig{
			Disk:            inputs.ControlPlaneDisk,
			DiskFormat:      vmtest.DiskFormat(inputs.ControlPlaneDiskFormat),
			ESPArtifacts:    inputs.ControlPlaneESP,
			FixtureManifest: inputs.ControlPlaneFixture,
			NodeMetadata:    inputs.ControlPlaneMetadata,
			VM:              nodeVM(inputs.ControlPlaneNetwork),
		},
	}, vmtest.VMRunner{})
	if err != nil {
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("start control-plane VM: %v", err)
	}
	defer stopNode(t, cpNode)

	workerNode, err := vmtest.StartInstalledRuntimeNode(ctx, result, vmtest.InstalledRuntimeNodeConfig{
		Name: "worker-1",
		Runtime: vmtest.InstalledRuntimeConfig{
			Disk:            inputs.WorkerDisk,
			DiskFormat:      vmtest.DiskFormat(inputs.WorkerDiskFormat),
			ESPArtifacts:    inputs.WorkerESP,
			FixtureManifest: inputs.WorkerFixture,
			NodeMetadata:    inputs.WorkerMetadata,
			VM:              nodeVM(inputs.WorkerNetwork),
		},
	}, vmtest.VMRunner{})
	if err != nil {
		collectTwoNodeDiagnostics("", cpNode)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("start worker VM: %v", err)
	}
	defer stopNode(t, workerNode)

	nodes := []vmtest.RunningInstalledRuntimeNode{cpNode, workerNode}
	for _, node := range nodes {
		if err := installKubernetesBundleCA(ctx, node, kubernetesBundle); err != nil {
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("install Kubernetes bundle CA on %s: %v", node.Name, err)
		}
	}
	cpAddress, err := liveNodeIPv4Address(ctx, cpNode, firstString(cpNode.Result.IPAddress, inputs.ControlPlaneAddress))
	if err != nil {
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("read control-plane IP address: %v", err)
	}
	workerAddress, err := liveNodeIPv4Address(ctx, workerNode, firstString(workerNode.Result.IPAddress, inputs.WorkerAddress))
	if err != nil {
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("read worker IP address: %v", err)
	}
	var cniFixtures map[string]nodeCNIFixture
	// Bootstrap and configuration must work before the operator installs CNI.
	for _, node := range nodes {
		started, err := runNodeCommand(ctx, node, []string{"systemctl", "start", "containerd.service"}, 32<<10)
		if err == nil && started.ExitStatus != 0 {
			err = commandErrorDetail(started)
		}
		if err != nil {
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("start %s containerd for image fixtures: %v", node.Name, err)
		}
	}
	if proveUpgrade {
		canonicalEndpoint = net.JoinHostPort(cpAddress, "6443")
	}
	imageFixtures, err := stageKubernetesImageFixtures(ctx, katlRepoRoot(t), inputs.KubernetesVersion, nodes...)
	if err == nil && proveUpgrade {
		var upgradeFixtures map[string][]nodeImageFixture
		targetVersion, versionErr := upgradeFixtureVersion(katlRepoRoot(t))
		err = versionErr
		if err == nil {
			upgradeFixtures, err = stageKubernetesImageFixtures(ctx, katlRepoRoot(t), targetVersion, nodes...)
		}
		mergeNodeImageFixtures(imageFixtures, upgradeFixtures)
	}
	if err == nil {
		var workloadFixtures map[string][]nodeImageFixture
		workloadFixtures, err = stageTwoNodeImageFixtures(ctx, katlRepoRoot(t), result.RunDir, nodes...)
		mergeNodeImageFixtures(imageFixtures, workloadFixtures)
	}
	if err != nil {
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("stage bootstrap images: %v", err)
	}
	if err := os.MkdirAll(evidenceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bootSelectionsBefore := map[string]string{}
	for _, node := range nodes {
		nodeEvidenceDir := filepath.Join(evidenceDir, node.Name)
		if err := os.MkdirAll(nodeEvidenceDir, 0o755); err != nil {
			t.Fatal(err)
		}
		beforeSelection, err := readNodeFileWithRetry(ctx, node, "/var/lib/katl/boot/selection.json", 128<<10, 2*time.Minute)
		if err != nil {
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("read %s boot selection before bootstrap: %v", node.Name, err)
		}
		beforeSelectionPath := filepath.Join(nodeEvidenceDir, "boot-selection-before.json")
		if err := os.WriteFile(beforeSelectionPath, beforeSelection, 0o600); err != nil {
			t.Fatal(err)
		}
		assertGeneration0Selection(t, beforeSelection)
		bootSelectionsBefore[node.Name] = beforeSelectionPath
	}
	for _, endpoint := range []struct {
		name    string
		address string
	}{
		{name: "cp-1", address: cpAddress},
		{name: "worker-1", address: workerAddress},
	} {
		if err := waitForKatlcAgentTCP(ctx, endpoint.name, endpoint.address, 2*time.Minute); err != nil {
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("wait for %s katlc agent TCP endpoint: %v", endpoint.name, err)
		}
	}
	enrollments, err := readTwoNodeEnrollments(ctx, cpAddress, workerAddress)
	if err != nil {
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("read installed node enrollment identities: %v", err)
	}
	if err := writeOperationBackedInventory(inventoryPath, inputs.KubernetesVersion, kubernetesBundle, cpAddress, workerAddress, enrollments); err != nil {
		t.Fatal(err)
	}
	if err := writeTwoNodeWorkstationContext(contextPath, map[string]string{"cp-1": cpAddress, "worker-1": workerAddress}, enrollments); err != nil {
		t.Fatal(err)
	}
	katlctl := buildKatlctlCommand(t, ctx, katlRepoRoot(t), contextPath)
	assertSwappedEnrollmentRefused(t, ctx, katlctl, result.RunDir, inputs.KubernetesVersion, kubernetesBundle, cpAddress, workerAddress, enrollments)
	for _, node := range nodes {
		if err := assertOperatorSSH(ctx, inputs.SSHPrivateKey, node.Result.IPAddress); err != nil {
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("%s operator SSH: %v", node.Name, err)
		}
	}
	if err := writeOperationBackedArtifactManifest(artifactManifestPath, result, inputs, nodes, operationBackedArtifacts{
		Inventory:            inventoryPath,
		Kubeconfig:           kubeconfigPath,
		KubeconfigMetadata:   kubeconfigMetadataPath,
		BootstrapStdout:      stdoutPath,
		BootstrapStderr:      stderrPath,
		KubectlOutput:        kubectlOut,
		EvidenceDir:          evidenceDir,
		CNIFixtures:          cniFixtures,
		ImageFixtures:        imageFixtures,
		KubernetesBundle:     kubernetesBundle,
		BootSelectionsBefore: bootSelectionsBefore,
	}); err != nil {
		t.Fatal(err)
	}

	bootIDs, err := captureNodeBootIDs(ctx, nodes...)
	if err != nil {
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("read boot IDs before bootstrap: %v", err)
	}
	addresses := map[string]string{"cp-1": cpAddress, "worker-1": workerAddress}
	if !proveUpgrade {
		if err := stageBootstrapKubeletInput(t, ctx, smoke, contextPath, addresses, kubernetesBundle); err != nil {
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("prepare fresh-bootstrap native kubelet input: %v", err)
		}
	}
	bootstrapSources, err := readTwoNodeEnrollments(ctx, cpAddress, workerAddress)
	if err != nil {
		t.Fatalf("read configured generations before bootstrap: %v", err)
	}
	bootstrapIntentDigests := map[string]string{}
	for _, node := range nodes {
		intent, err := readKubeletNode(ctx, inputs.SSHPrivateKey, addresses[node.Name], node.Name, "cat /var/lib/katl/cluster/intent.json")
		if err != nil {
			t.Fatalf("read %s bootstrap source intent: %v", node.Name, err)
		}
		if err := os.WriteFile(filepath.Join(evidenceDir, node.Name, "bootstrap-source-intent.json"), intent, 0o600); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(intent)
		bootstrapIntentDigests[node.Name] = hex.EncodeToString(digest[:])
	}
	var stdout, stderr bytes.Buffer
	bootstrapArgs := []string{
		"cluster", "bootstrap",
		"--init-node", "cp-1",
		"--kubeconfig-out", kubeconfigPath,
		"--overwrite-kubeconfig",
	}
	if proveUpgrade {
		bootstrapArgs = append(bootstrapArgs, "--inventory", inventoryPath,
			"--control-plane-endpoint", canonicalEndpoint,
			"--kubernetes-bundle", kubernetesBundle.Ref,
			"--node-address", "cp-1="+cpAddress,
			"--node-address", "worker-1="+workerAddress)
	} else {
		bootstrapArgs = append(bootstrapArgs, "--config", filepath.Join(result.RunDir, "bootstrap-kubelet/cluster.katlcfg"))
	}
	err = runKatlctlCommand(t, ctx, katlctl, katlRepoRoot(t), bootstrapArgs, &stdout, &stderr)
	if err == nil {
		err = assertNodeBootIDsUnchanged(ctx, bootIDs, nodes...)
	}
	_ = os.WriteFile(stdoutPath, stdout.Bytes(), 0o644)
	_ = os.WriteFile(stderrPath, stderr.Bytes(), 0o644)
	_ = writeKubeconfigMetadata(kubeconfigPath, kubeconfigMetadataPath)
	err = bootstrapCommandError(err, stdout.String())
	if err != nil {
		_ = os.WriteFile(filepath.Join(result.RunDir, "katlctl-bootstrap-error.txt"), []byte(err.Error()+"\n"), 0o644)
		collectOperationBackedFailureEvidence(ctx, cpNode, filepath.Join(evidenceDir, "cp-1"), "bootstrap-init")
		collectOperationBackedFailureEvidence(ctx, workerNode, filepath.Join(evidenceDir, "worker-1"), "bootstrap-join-worker")
		nodeStatus := collectNodeStatusDiagnostics(ctx, evidenceDir, nodes...)
		collectKubectlDiagnosticsForFailure(ctx, cpNode, kubeconfigPath, result.RunDir)
		collectTwoNodeDiagnostics("", nodes...)
		_ = writeOperationBackedArtifactManifest(artifactManifestPath, result, inputs, nodes, operationBackedArtifacts{
			Inventory:            inventoryPath,
			Kubeconfig:           kubeconfigPath,
			KubeconfigMetadata:   kubeconfigMetadataPath,
			BootstrapStdout:      stdoutPath,
			BootstrapStderr:      stderrPath,
			KubectlOutput:        kubectlOut,
			BootstrapFixture:     bootstrapFixture,
			EvidenceDir:          evidenceDir,
			CNIFixtures:          cniFixtures,
			ImageFixtures:        imageFixtures,
			KubernetesBundle:     kubernetesBundle,
			BootSelectionsBefore: bootSelectionsBefore,
			NodeStatus:           nodeStatus,
		})
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("katlctl cluster bootstrap failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	cpEvidenceDir := filepath.Join(evidenceDir, "cp-1")
	workerEvidenceDir := filepath.Join(evidenceDir, "worker-1")
	cpRecordPath, cpRecord, err := collectOperationEvidence(ctx, cpNode, cpEvidenceDir, "bootstrap-init")
	if err != nil {
		collectKubectlDiagnosticsForFailure(ctx, cpNode, kubeconfigPath, result.RunDir)
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("collect control-plane operation evidence: %v", err)
	}
	workerRecordPath, workerRecord, err := collectOperationEvidence(ctx, workerNode, workerEvidenceDir, "bootstrap-join-worker")
	if err != nil {
		collectKubectlDiagnosticsForFailure(ctx, cpNode, kubeconfigPath, result.RunDir)
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("collect worker operation evidence: %v", err)
	}
	initConfigRef := "control-plane"
	if !proveUpgrade {
		initConfigRef = "node-cp-1"
	}
	assertOperationBackedInitRecord(t, cpRecord, canonicalEndpoint, bootstrapSources["cp-1"].GetCurrentGenerationId(), initConfigRef)
	assertOperationBackedWorkerRecord(t, workerRecord, canonicalEndpoint, bootstrapSources["worker-1"].GetCurrentGenerationId())
	for _, record := range []operation.OperationRecord{cpRecord, workerRecord} {
		name := record.BootstrapRequest.InventoryNodeName
		if record.ExpectedClusterIntentDigest != "" && record.ExpectedClusterIntentDigest != bootstrapIntentDigests[name] {
			t.Fatalf("%s bootstrap installation provenance changed: got intent digest %s, want %s", name, record.ExpectedClusterIntentDigest, bootstrapIntentDigests[name])
		}
		if !proveUpgrade {
			material, err := configbundle.ReadSelectedNodeFile(filepath.Join(result.RunDir, "bootstrap-kubelet/cluster.katlcfg"), configbundle.ReadOptions{NodeName: name, AllowMissingKatlosImage: true})
			if err != nil {
				t.Fatal(err)
			}
			ref := material.InstallManifest.Node.Kubernetes.Kubeadm.ConfigRef
			selected, err := kubeadmconfig.ForNode(material.KubeadmConfigs[ref], material.InstallManifest.Node)
			if err != nil {
				t.Fatal(err)
			}
			digest, err := selected.InputDigest()
			if err != nil || record.BootstrapRequest.KubeadmInputDigest != digest {
				t.Fatalf("%s bootstrap did not pin the staged generation input: got %s, want %s (%v)", name, record.BootstrapRequest.KubeadmInputDigest, digest, err)
			}
		}
	}
	assertOperationJournalOrder(t, cpEvidenceDir, "bootstrap-runtime-ready-complete", "kubeadm-init-complete", "post-kubeadm-health-start", "operation-complete")
	assertOperationJournalOrder(t, workerEvidenceDir, "bootstrap-runtime-ready-complete", "kubeadm-join-worker-complete", "post-kubeadm-health-start", "operation-complete")
	assertOperationBackedNodeBootstrapPhases(t, stdout.String())
	cpGenerationPath, cpGenerationRecord, err := collectGenerationEvidence(ctx, cpNode, cpEvidenceDir, cpRecord.CandidateGenerationID)
	if err != nil {
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("collect control-plane generation evidence: %v", err)
	}
	assertActiveGeneration(t, cpGenerationRecord, cpRecord.CandidateGenerationID, bootstrapSources["cp-1"].GetCurrentGenerationId())
	workerGenerationPath, workerGenerationRecord, err := collectGenerationEvidence(ctx, workerNode, workerEvidenceDir, workerRecord.CandidateGenerationID)
	if err != nil {
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("collect worker generation evidence: %v", err)
	}
	assertActiveGeneration(t, workerGenerationRecord, workerRecord.CandidateGenerationID, bootstrapSources["worker-1"].GetCurrentGenerationId())
	cpSelectionPath, cpSelection, err := collectBootSelectionEvidence(ctx, cpNode, cpEvidenceDir)
	if err != nil {
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("collect control-plane boot selection evidence: %v", err)
	}
	assertPostBootstrapSelection(t, cpSelection, cpRecord.CandidateGenerationID)
	workerSelectionPath, workerSelection, err := collectBootSelectionEvidence(ctx, workerNode, workerEvidenceDir)
	if err != nil {
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("collect worker boot selection evidence: %v", err)
	}
	assertPostBootstrapSelection(t, workerSelection, workerRecord.CandidateGenerationID)
	nodeStatus := collectNodeStatusDiagnostics(ctx, evidenceDir, nodes...)
	if !proveUpgrade {
		assertNodeAPIProxyAccess(t, ctx, cpNode, canonicalEndpoint, cpAddress+":6443", true)
		assertNodeAPIProxyAccess(t, ctx, workerNode, canonicalEndpoint, cpAddress+":6443", false)
	}
	evidenceArtifacts := operationBackedArtifacts{
		Inventory:            inventoryPath,
		Kubeconfig:           kubeconfigPath,
		KubeconfigMetadata:   kubeconfigMetadataPath,
		BootstrapStdout:      stdoutPath,
		BootstrapStderr:      stderrPath,
		KubectlOutput:        kubectlOut,
		BootstrapFixture:     bootstrapFixture,
		EvidenceDir:          evidenceDir,
		CNIFixtures:          cniFixtures,
		ImageFixtures:        imageFixtures,
		KubernetesBundle:     kubernetesBundle,
		BootSelectionsBefore: bootSelectionsBefore,
		BootSelectionsAfter:  map[string]string{"cp-1": cpSelectionPath, "worker-1": workerSelectionPath},
		OperationRecords:     map[string]string{"cp-1": cpRecordPath, "worker-1": workerRecordPath},
		OperationJournals: map[string]string{
			"cp-1":     filepath.Join(cpEvidenceDir, "operation-journal-files.txt"),
			"worker-1": filepath.Join(workerEvidenceDir, "operation-journal-files.txt"),
		},
		GenerationMetadata: map[string]string{"cp-1": cpGenerationPath, "worker-1": workerGenerationPath},
		NodeStatus:         nodeStatus,
	}
	if err := writeOperationBackedArtifactManifest(artifactManifestPath, result, inputs, nodes, evidenceArtifacts); err != nil {
		t.Fatal(err)
	}
	if !proveUpgrade {
		if err := assertBootstrapKubeletConfig(ctx, smoke, addresses, kubeconfigPath); err != nil {
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("fresh-bootstrap native kubelet input: %v", err)
		}
	}
	// Power cuts run only in the bootstrap proof; the other proofs reuse this journey.
	// So does the live extension change, on the node that no power cut restarts.
	var powerCutNode, extensionNode *vmtest.RunningInstalledRuntimeNode
	if proof == bootstrapProof {
		powerCutNode, extensionNode = &cpNode, &workerNode
	}
	if err := runPreCNIClusterApply(t, ctx, smoke, contextPath, addresses, kubeconfigPath, kubernetesBundle, powerCutNode, extensionNode); err != nil {
		collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("public configuration before CNI: %v", err)
	}
	nodes[0] = cpNode
	// The pre-CNI journey reboots cp-1; later online steps must keep this boot.
	if bootIDs, err = captureNodeBootIDs(ctx, nodes...); err != nil {
		t.Fatalf("capture boot IDs after pre-CNI configuration: %v", err)
	}
	if proof == preCNIUpgradeProof {
		if err := runPreCNIKubernetesUpgradeProof(t, ctx, smoke, cpNode, workerNode, cpAddress, workerAddress, kubeconfigPath, evidenceDir, bootIDs); err != nil {
			collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("Kubernetes upgrade before CNI: %v", err)
		}
		collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusPassed, "")
		return
	}
	cniFixtures, err = stageTwoNodeCNIFixtures(ctx, katlRepoRoot(t), cpNode, workerNode, cpAddress, workerAddress)
	if err != nil {
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("stage test CNI fixtures: %v", err)
	}
	evidenceArtifacts.CNIFixtures = cniFixtures
	if err := writeOperationBackedArtifactManifest(artifactManifestPath, result, inputs, nodes, evidenceArtifacts); err != nil {
		t.Fatal(err)
	}
	// Resume the original bootstrap only after CNI is installed. This preserves
	// its workload manifests and waits without making them bootstrap prerequisites.
	beforeResume, err := readTwoNodeEnrollments(ctx, cpAddress, workerAddress)
	if err != nil {
		t.Fatalf("read configured generations before bootstrap resume: %v", err)
	}
	var resumedStdout, resumedStderr bytes.Buffer
	err = runKatlctlCommand(t, ctx, katlctl, katlRepoRoot(t), appendBootstrapFixtureArgs(slices.Clone(bootstrapArgs), bootstrapFixture), &resumedStdout, &resumedStderr)
	_ = os.WriteFile(filepath.Join(result.RunDir, "katlctl-bootstrap-workloads.stdout"), resumedStdout.Bytes(), 0o644)
	_ = os.WriteFile(filepath.Join(result.RunDir, "katlctl-bootstrap-workloads.stderr"), resumedStderr.Bytes(), 0o644)
	if err != nil {
		collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("resume bootstrap workload fixtures: %v\n%s\n%s", err, &resumedStdout, &resumedStderr)
	}
	assertOperationBackedNodeBootstrapPhases(t, resumedStdout.String())
	if !strings.Contains(resumedStdout.String(), "phase=user-bootstrap status=passed") {
		t.Fatalf("resumed bootstrap did not complete workload fixtures:\n%s", resumedStdout.String())
	}
	for _, expected := range []struct {
		node   vmtest.RunningInstalledRuntimeNode
		kind   string
		record operation.OperationRecord
	}{{cpNode, "bootstrap-init", cpRecord}, {workerNode, "bootstrap-join-worker", workerRecord}} {
		_, resumed, err := collectOperationEvidence(ctx, expected.node, filepath.Join(evidenceDir, expected.node.Name, "resumed"), expected.kind)
		if err != nil {
			t.Fatalf("read %s resumed operation: %v", expected.node.Name, err)
		}
		if resumed.OperationID != expected.record.OperationID {
			t.Fatalf("%s bootstrap resume created operation %s instead of retaining %s", expected.node.Name, resumed.OperationID, expected.record.OperationID)
		}
		if len(resumed.Invocations) != len(expected.record.Invocations) || len(resumed.MutatingToolInvocations) != len(expected.record.MutatingToolInvocations) {
			t.Fatalf("%s bootstrap resume ran additional operation tools", expected.node.Name)
		}
	}
	afterResume, err := readTwoNodeEnrollments(ctx, cpAddress, workerAddress)
	if err != nil {
		t.Fatalf("read configured generations after bootstrap resume: %v", err)
	}
	for _, node := range nodes {
		if afterResume[node.Name].GetCurrentGenerationId() != beforeResume[node.Name].GetCurrentGenerationId() {
			t.Fatalf("%s bootstrap resume replaced its configured generation", node.Name)
		}
	}
	if err := assertNodeBootIDsUnchanged(ctx, bootIDs, nodes...); err != nil {
		t.Fatalf("bootstrap resume rebooted a node: %v", err)
	}
	output, err := waitForKubectlNodes(ctx, kubeconfigPath, kubectlOut, 3*time.Minute, "node/cp-1", "node/worker-1")
	if err != nil {
		collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("kubectl nodes did not converge: %v\n%s", err, output)
	}
	if err := assertCertificateExpiryStatus(t, ctx, katlctl, result.RunDir); err != nil {
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("certificate expiry status: %v", err)
	}
	if err := verifyKubernetesNodeOSImages(ctx, kubeconfigPath, filepath.Join(result.RunDir, "kubectl-node-os-images.json"), inputs.SSHPrivateKey, nodes, map[string]string{
		"cp-1":     cpGenerationRecord.Spec.RuntimeVersion,
		"worker-1": workerGenerationRecord.Spec.RuntimeVersion,
	}); err != nil {
		collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("Kubernetes node OS identity: %v", err)
	}
	if err := assertControlPlaneDashboard(ctx, inputs.SSHPrivateKey, cpAddress, inputs.KubernetesVersion); err != nil {
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("control-plane dashboard: %v", err)
	}
	canonicalHost, _, _ := net.SplitHostPort(canonicalEndpoint)
	assertKubeconfigOutput(t, kubeconfigPath, kubeconfigMetadataPath, "https://"+cpAddress+":7445", canonicalHost)
	assertKubeProxyLocalAPIAccess(t, ctx, kubeconfigPath, canonicalHost)
	current, err := readTwoNodeEnrollments(ctx, cpAddress, workerAddress)
	if err != nil {
		t.Fatalf("read configured generations before reboot: %v", err)
	}
	for _, node := range []struct {
		running    vmtest.RunningInstalledRuntimeNode
		generation string
	}{{cpNode, current["cp-1"].GetCurrentGenerationId()}, {workerNode, current["worker-1"].GetCurrentGenerationId()}} {
		if err := rebootIntoGeneration(ctx, node.running, node.generation); err != nil {
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("reboot %s into configured generation: %v", node.running.Name, err)
		}
		if err := activateNodeCNIFixture(ctx, node.running, cniFixtures[node.running.Name]); err != nil {
			t.Fatalf("reactivate %s CNI fixture after bootstrap reboot: %v", node.running.Name, err)
		}
		if err := waitForBootstrapRuntimeAfterReboot(ctx, node.running, node.generation); err != nil {
			t.Fatalf("verify %s bootstrap runtime after reboot: %v", node.running.Name, err)
		}
		if err := assertOperatorSSH(ctx, inputs.SSHPrivateKey, node.running.Result.IPAddress); err != nil {
			t.Fatalf("%s operator SSH after reboot: %v", node.running.Name, err)
		}
	}
	if _, err := waitForKubectlNodes(ctx, kubeconfigPath, filepath.Join(result.RunDir, "kubectl-after-bootstrap-reboot.txt"), 5*time.Minute, "node/cp-1", "node/worker-1"); err != nil {
		collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
		collectTwoNodeDiagnostics("", nodes...)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("cluster did not return after bootstrap generation reboot: %v", err)
	}
	for _, node := range nodes {
		// Cached Ready may survive a reboot until kubelet publishes this boot's
		// status. Require independently observed current-boot configuration.
		observeCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		_, err := waitForConfiguredKubelet(observeCtx, filepath.Join(result.RunDir, "pre-cni-apply"), "reboot", inputs.SSHPrivateKey, addresses[node.Name], node.Name, kubeconfigPath, 111, true)
		cancel()
		if err != nil {
			t.Fatalf("%s kubelet configuration after reboot: %v", node.Name, err)
		}
	}
	if proof == bootstrapProof {
		if err := runWorkerActivationRecovery(t, ctx, smoke, contextPath, workerNode, workerAddress, kubeconfigPath, kubernetesBundle, cniFixtures["worker-1"]); err != nil {
			collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("worker failed-activation recovery: %v", err)
		}
	}
	if proof == readdressProof {
		if err := runWorkerDHCPReaddress(t, ctx, smoke, contextPath, nodes, addresses, kubeconfigPath, kubernetesBundle, cniFixtures); err != nil {
			collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("worker DHCP re-address: %v", err)
		}
		if err := runWorkerReaddress(t, ctx, smoke, contextPath, nodes, addresses, kubeconfigPath, kubernetesBundle, cniFixtures); err != nil {
			collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("worker static re-address: %v", err)
		}
	}
	if proveUpgrade {
		if err := runTwoNodeKubeadmUpgradeProof(t, ctx, smoke, cpNode, workerNode, cpAddress, workerAddress, kubeconfigPath, evidenceDir); err != nil {
			collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
			collectTwoNodeDiagnostics("", nodes...)
			finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
			t.Fatalf("Kubernetes upgrade proof failed: %v", err)
		}
	}
	collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
	if err := writeOperationBackedArtifactManifest(artifactManifestPath, result, inputs, nodes, evidenceArtifacts); err != nil {
		t.Fatal(err)
	}
	finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusPassed, "")
}

func runTwoNodeKubeadmUpgradeProof(t *testing.T, ctx context.Context, smoke operationBackedSmokeRun, cpNode, workerNode vmtest.RunningInstalledRuntimeNode, cpAddress, workerAddress, kubeconfigPath, evidenceDir string) error {
	t.Helper()
	if _, err := waitForKubectlNodes(ctx, kubeconfigPath, filepath.Join(evidenceDir, "kubectl-before-upgrade.txt"), 5*time.Minute, "node/cp-1", "node/worker-1"); err != nil {
		return err
	}
	bootIDs, err := captureNodeBootIDs(ctx, cpNode, workerNode)
	if err != nil {
		return err
	}
	return runKubernetesUpgradeCLIProof(t, ctx, katlRepoRoot(t), strings.TrimSpace(os.Getenv("KATL_VMTEST_KUBERNETES_UPGRADE_BUNDLE")), smoke.Inputs.KubernetesVersion, cpNode, workerNode, cpAddress, workerAddress, kubeconfigPath, evidenceDir, bootIDs)
}

func upgradeFixtureVersion(repo string) (string, error) {
	if strings.TrimSpace(os.Getenv("KATL_VMTEST_KUBERNETES_UPGRADE_BUNDLE")) != "" {
		return publishedKubernetesUpgradeVersion(os.Getenv("KATL_VMTEST_KUBERNETES_UPGRADE_VERSION"))
	}
	buildDir, err := vmtest.MkosiDir(repo)
	if err != nil {
		return "", err
	}
	metadata, err := artifact.ReadLocal(filepath.Join(buildDir, "katl-kubernetes-upgrade.raw.json"))
	if err != nil {
		return "", err
	}
	return metadata.PayloadVersion, nil
}

type twoNodeUpgradeInput struct {
	configPath, contextPath, targetVersion string
	artifactArgs                           []string
	localMetadata                          artifact.LocalMeta
}

// writeTwoNodeUpgradeInput writes the ClusterConfig and katlctl context that
// select the upgrade fixture for the two-node cluster.
func writeTwoNodeUpgradeInput(ctx context.Context, repoRoot, bundle, evidenceDir, cpAddress, workerAddress string) (twoNodeUpgradeInput, error) {
	configPath := filepath.Join(evidenceDir, "cluster-upgrade.yaml")
	contextPath := filepath.Join(evidenceDir, "katlctl-upgrade-context.yaml")
	enrollments, err := readTwoNodeEnrollments(ctx, cpAddress, workerAddress)
	if err != nil {
		return twoNodeUpgradeInput{}, err
	}
	targetVersion, err := upgradeFixtureVersion(repoRoot)
	if err != nil {
		return twoNodeUpgradeInput{}, err
	}
	artifactArgs := []string{"--bundle", bundle}
	var localMetadata artifact.LocalMeta
	if bundle == "" {
		buildDir, err := vmtest.MkosiDir(repoRoot)
		if err != nil {
			return twoNodeUpgradeInput{}, err
		}
		localArtifact := filepath.Join(buildDir, "katl-kubernetes-upgrade.raw")
		localMetadata, err = artifact.ReadLocal(localArtifact + ".json")
		if err != nil {
			return twoNodeUpgradeInput{}, err
		}
		artifactArgs = []string{"--artifact", localArtifact}
	}

	cpStatus, workerStatus := enrollments["cp-1"], enrollments["worker-1"]
	contextConfig := fmt.Sprintf("currentContext: vmtest\ncontexts:\n  - name: vmtest\n    cluster: upgrade\nclusters:\n  - name: upgrade\n    controlPlaneEndpoint: %s:6443\n    nodes:\n      - name: cp-1\n        managementEndpoint: %s:9443\n        systemRole: control-plane\n        enrollmentID: %s\n        machineID: %s\n      - name: worker-1\n        managementEndpoint: %s:9443\n        systemRole: worker\n        enrollmentID: %s\n        machineID: %s\n", cpAddress, cpAddress, cpStatus.GetEnrollmentId(), cpStatus.GetMachineId(), workerAddress, workerStatus.GetEnrollmentId(), workerStatus.GetMachineId())
	management, err := vmtestManagementContextYAML()
	if err != nil {
		return twoNodeUpgradeInput{}, err
	}
	contextConfig = strings.Replace(contextConfig, "    nodes:\n", management+"    nodes:\n", 1)
	if err := os.WriteFile(contextPath, []byte(contextConfig), 0o600); err != nil {
		return twoNodeUpgradeInput{}, fmt.Errorf("write katlctl upgrade context: %w", err)
	}
	clusterConfig := fmt.Sprintf("apiVersion: config.katl.dev/v1alpha1\nkind: ClusterConfig\nmetadata:\n  name: upgrade\nspec:\n  managementAuthentication: mtls\n  controlPlaneEndpoint:\n    host: %s\n    port: 6443\n  kubernetes:\n    version: %s\n  defaults:\n    install:\n      systemDisk:\n        minSizeMiB: 32768\n    access:\n      ssh:\n        authorizedKeys:\n          - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm vmtest@katl\n  nodes:\n    - name: cp-1\n      controlPlane: true\n      management:\n        address: %s\n      install:\n        systemDisk:\n          byID: /dev/disk/by-id/virtio-katl-cp-root\n    - name: worker-1\n      management:\n        address: %s\n      install:\n        systemDisk:\n          byID: /dev/disk/by-id/virtio-katl-worker-root\n", cpAddress, targetVersion, cpAddress, workerAddress)
	if err := os.WriteFile(configPath, []byte(clusterConfig), 0o600); err != nil {
		return twoNodeUpgradeInput{}, fmt.Errorf("write Kubernetes upgrade ClusterConfig: %w", err)
	}
	return twoNodeUpgradeInput{configPath, contextPath, targetVersion, artifactArgs, localMetadata}, nil
}

func runKubernetesUpgradeCLIProof(t *testing.T, ctx context.Context, repoRoot, bundle, sourceVersion string, cpNode, workerNode vmtest.RunningInstalledRuntimeNode, cpAddress, workerAddress, kubeconfigPath, evidenceDir string, bootIDs map[string]string) error {
	input, err := writeTwoNodeUpgradeInput(ctx, repoRoot, bundle, evidenceDir, cpAddress, workerAddress)
	if err != nil {
		return err
	}
	configPath, contextPath, targetVersion, artifactArgs, localMetadata := input.configPath, input.contextPath, input.targetVersion, input.artifactArgs, input.localMetadata
	for _, name := range []string{"cp-1", "worker-1"} {
		state, err := kubectlOutput(ctx, kubeconfigPath, "get", "node", name, "-o", "jsonpath={.spec.unschedulable}")
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(state)) == "true" {
			return fmt.Errorf("%s must start schedulable for the upgrade cordon proof", name)
		}
	}
	if _, err := kubectlOutput(ctx, kubeconfigPath, "cordon", "worker-1"); err != nil {
		return err
	}
	katlctl := buildKatlctlCommand(t, ctx, repoRoot, contextPath)
	args := []string{"kubernetes", "upgrade", "--config", configPath, "--context-file", contextPath, "--timeout", "25m", "--output", "json"}
	args = append(args, artifactArgs...)
	mergedMounts := map[string]string{}
	for _, item := range []vmtest.RunningInstalledRuntimeNode{cpNode, workerNode} {
		id, err := mergeUnrelatedSysext(ctx, item)
		if err != nil {
			return err
		}
		mergedMounts[item.Name] = id
	}
	failedOperationID, err := proveFailedKubernetesUpgrade(ctx, katlctl, repoRoot, args, evidenceDir, cpNode)
	if err != nil {
		return err
	}
	if err := verifyKubernetesVersions(ctx, kubeconfigPath, evidenceDir, sourceVersion); err != nil {
		return err
	}
	if err := assertUpgradeKeptMounts(ctx, mergedMounts, cpNode, workerNode); err != nil {
		return fmt.Errorf("after the failed upgrade: %w", err)
	}
	// Older upgrade snapshots and kubeadm backups, as earlier releases left
	// them, and an operator file let the rollout prove that retention prunes by
	// age and leaves files it did not create. The failed attempt's snapshot
	// would otherwise count as a recent one.
	planted, err := runNodeCommand(ctx, cpNode, []string{"systemd-run", "--quiet", "--collect", "--wait", "--unit=katl-vmtest-plant-etcd-snapshots", "/bin/sh", "-c", "rm -f /var/lib/katl/etcd-snapshots/*.db && install -d -m 0700 /var/lib/etcd/katl-snapshots && cd /var/lib/etcd/katl-snapshots && touch -d '-3 hours' kubeadm-upgrade-vmtest-oldest.db manual-vmtest.db && touch -d '-2 hours' kubeadm-upgrade-vmtest-older.db && touch -d '-4 hours' ../katl-upgrade-kubeadm-upgrade-vmtest-legacy.db && for age in 3 2 1; do dir=/etc/kubernetes/tmp/kubeadm-backup-etcd-2026-01-0$age-00-00-00; mkdir -p $dir/etcd/member/snap $dir/etcd/katl-snapshots && touch $dir/etcd/member/snap/db $dir/etcd/katl-snapshots/kubeadm-upgrade-vmtest-copy.db && touch -d \"-$age hours\" $dir || exit 1; done"}, 4<<10)
	if err != nil || planted.ExitStatus != 0 {
		return fmt.Errorf("plant earlier etcd snapshots: %w", errors.Join(err, commandErrorDetail(planted)))
	}
	// Processes with their own copy of the host's mounts, as pods holding the
	// host root have, must still find a kubelet there after the upgrade.
	for _, node := range []vmtest.RunningInstalledRuntimeNode{cpNode, workerNode} {
		for _, propagation := range hostRootPropagations {
			if err := runNodeScript(ctx, node, "systemd-run --quiet --collect --unit="+hostRootUnit(propagation)+" /usr/bin/unshare --mount --propagation "+propagation+" /usr/bin/sleep infinity"); err != nil {
				return fmt.Errorf("%s: hold a %s copy of the host root: %w", node.Name, propagation, err)
			}
		}
	}
	command, err := katlctl.command(ctx, append(args, "--cordon", "--kubeconfig", kubeconfigPath)...)
	if err != nil {
		return err
	}
	command.Dir = repoRoot
	stdout, err := command.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			_ = os.WriteFile(filepath.Join(evidenceDir, "katlctl-kubernetes-upgrade.stderr"), exitErr.Stderr, 0o600)
		}
		return fmt.Errorf("katlctl Kubernetes upgrade rollout: %w", err)
	}
	if err := os.WriteFile(filepath.Join(evidenceDir, "katlctl-kubernetes-upgrade.json"), stdout, 0o600); err != nil {
		return err
	}
	var report struct {
		SourceVersion string `json:"sourceVersion"`
		TargetVersion string `json:"targetVersion"`
		Nodes         []struct {
			Name   string `json:"name"`
			Result string `json:"result"`
			Phase  string `json:"phase"`
			Etcd   struct {
				RetainedSnapshots []string `json:"retained_snapshots"`
			} `json:"etcd"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(stdout, &report); err != nil {
		return fmt.Errorf("decode katlctl Kubernetes upgrade report: %w", err)
	}
	if report.SourceVersion != sourceVersion || report.TargetVersion != targetVersion || len(report.Nodes) != 2 {
		return fmt.Errorf("unexpected katlctl Kubernetes upgrade report: %+v", report)
	}
	for i, want := range []string{"cp-1", "worker-1"} {
		if report.Nodes[i].Name != want || report.Nodes[i].Result != operation.ResultSucceeded || report.Nodes[i].Phase != "healthy" {
			return fmt.Errorf("unexpected katlctl Kubernetes upgrade node report %d: %+v", i, report.Nodes[i])
		}
	}
	if _, err := waitForKubectlNodes(ctx, kubeconfigPath, filepath.Join(evidenceDir, "kubectl-after-upgrade.txt"), 5*time.Minute, "node/cp-1", "node/worker-1"); err != nil {
		return err
	}
	if err := verifyKubernetesVersions(ctx, kubeconfigPath, evidenceDir, targetVersion); err != nil {
		return err
	}
	for _, item := range []struct {
		name          string
		unschedulable bool
	}{{"cp-1", false}, {"worker-1", true}} {
		state, err := kubectlOutput(ctx, kubeconfigPath, "get", "node", item.name, "-o", "jsonpath={.spec.unschedulable}")
		if err != nil {
			return err
		}
		if got := strings.TrimSpace(string(state)) == "true"; got != item.unschedulable {
			return fmt.Errorf("%s schedulability changed across upgrade: unschedulable=%v", item.name, got)
		}
	}
	if err := assertNodeBootIDsUnchanged(ctx, bootIDs, cpNode, workerNode); err != nil {
		return err
	}
	if err := assertUpgradeKeptMounts(ctx, mergedMounts, cpNode, workerNode); err != nil {
		return fmt.Errorf("after the upgrade: %w", err)
	}
	postUpgradeStatus, err := readTwoNodeEnrollments(ctx, cpAddress, workerAddress)
	if err != nil {
		return fmt.Errorf("read node status after live Kubernetes upgrade: %w", err)
	}
	for _, item := range []vmtest.RunningInstalledRuntimeNode{cpNode, workerNode} {
		dir := filepath.Join(evidenceDir, item.Name, "upgrade")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		_, record, err := collectOperationEvidence(ctx, item, dir, "kubeadm-upgrade", failedOperationID)
		if err != nil {
			return err
		}
		if bundle != "" {
			if err := verifyUpgradeBundle(bundle, record.KubernetesSysextUpdate); err != nil {
				return fmt.Errorf("%s upgrade bundle evidence: %w", item.Name, err)
			}
		} else if record.KubernetesSysextUpdate == nil || record.KubernetesSysextUpdate.TargetSysextSHA256 != localMetadata.SHA256 || record.KubernetesSysextUpdate.TargetPayloadVersion != targetVersion {
			return fmt.Errorf("%s did not activate the selected local artifact", item.Name)
		}
		if item.Name == cpNode.Name && (record.KubernetesSysextUpdate.SnapshotDigest == "" || record.KubernetesSysextUpdate.SnapshotStorageLocation == "") {
			return fmt.Errorf("%s upgrade did not capture etcd snapshot evidence", item.Name)
		}
		if item.Name == cpNode.Name {
			if err := verifyRetainedRecoveryPoints(ctx, item, record.KubernetesSysextUpdate.SnapshotStorageLocation, report.Nodes[0].Etcd.RetainedSnapshots); err != nil {
				return err
			}
		}
		// A private copy keeps the payload it was made with, and one that
		// receives the host's mounts follows the upgrade.
		for i, want := range []string{sourceVersion, targetVersion} {
			propagation := hostRootPropagations[i]
			unit := hostRootUnit(propagation)
			if err := runNodeScript(ctx, item, fmt.Sprintf("test \"$(systemd-run --quiet --collect --wait --pipe /usr/bin/nsenter --target \"$(systemctl show --property=MainPID --value %s)\" --mount /usr/bin/kubelet --version)\" = 'Kubernetes %s' && systemctl stop %s", unit, want, unit)); err != nil {
				return fmt.Errorf("%s: kubelet in a %s copy of the host root, want %s: %w", item.Name, propagation, want, err)
			}
		}
		// The source payload is detached and, with nothing left running from
		// it, its loop device is gone.
		loops, err := runNodeCommand(ctx, item, []string{"losetup", "--list", "--noheadings", "--output", "BACK-FILE"}, 64<<10)
		if err != nil || loops.ExitStatus != 0 {
			return fmt.Errorf("list %s loop devices: %w", item.Name, errors.Join(err, commandErrorDetail(loops)))
		}
		// Each line is one device's backing file, which may name Kubernetes in
		// its generation directory too.
		if got := strings.Count(string(loops.Stdout), "/kubernetes.raw"); got != 1 {
			return fmt.Errorf("%s holds %d Kubernetes payload loop devices after upgrade, want 1: %s", item.Name, got, loops.Stdout)
		}
		nodeStatus := postUpgradeStatus[item.Name]
		if nodeStatus.GetCurrentGenerationId() != record.CandidateGenerationID || nodeStatus.GetBootHealthState() != "healthy" || nodeStatus.GetBootHealthDiagnostic() != "" {
			return fmt.Errorf("%s live-promoted generation is not current and healthy: current=%s candidate=%s bootHealth=%s diagnostic=%q", item.Name, nodeStatus.GetCurrentGenerationId(), record.CandidateGenerationID, nodeStatus.GetBootHealthState(), nodeStatus.GetBootHealthDiagnostic())
		}
	}
	return verifyEtcdSnapshotDownload(ctx, katlctl, repoRoot, configPath, evidenceDir, cpNode)
}

// proveFailedKubernetesUpgrade runs an upgrade that fails on the control plane
// after it has mounted the target payload and before kubeadm changes the node,
// and returns the ID of the failed operation.
func proveFailedKubernetesUpgrade(ctx context.Context, katlctl katlctlRunner, repoRoot string, args []string, evidenceDir string, node vmtest.RunningInstalledRuntimeNode) (string, error) {
	// A directory where the agent writes its kubelet gate fails that write.
	const gate = "/run/systemd/system/kubelet.service.d/20-katl-upgrade-gate.conf"
	created, err := runNodeCommand(ctx, node, []string{"install", "-d", gate}, 4<<10)
	if err != nil || created.ExitStatus != 0 {
		return "", fmt.Errorf("obstruct %s kubelet gate: %w", node.Name, errors.Join(err, commandErrorDetail(created)))
	}
	command, err := katlctl.command(ctx, args...)
	if err != nil {
		return "", err
	}
	command.Dir = repoRoot
	output, err := command.CombinedOutput()
	if writeErr := os.WriteFile(filepath.Join(evidenceDir, "katlctl-kubernetes-upgrade-failed.log"), output, 0o600); writeErr != nil {
		return "", writeErr
	}
	if err == nil || !strings.Contains(string(output), filepath.Base(gate)) {
		return "", fmt.Errorf("Kubernetes upgrade with an obstructed kubelet gate = %v: %s", err, output)
	}
	// The failure restore removes the gate, here the empty directory.
	left, err := runNodeCommand(ctx, node, []string{"test", "!", "-e", gate}, 4<<10)
	if err != nil || left.ExitStatus != 0 {
		return "", fmt.Errorf("%s kubelet gate was left behind: %w", node.Name, errors.Join(err, commandErrorDetail(left)))
	}
	_, record, err := collectOperationEvidence(ctx, node, filepath.Join(evidenceDir, node.Name, "failed-upgrade"), "kubeadm-upgrade")
	if err != nil {
		return "", err
	}
	return record.OperationID, nil
}

// mergeUnrelatedSysext merges a system extension of its own on node and returns
// the mount ID of the merged /usr. A process holds that mount open, so that a
// later mount cannot reuse the ID.
func mergeUnrelatedSysext(ctx context.Context, node vmtest.RunningInstalledRuntimeNode) (string, error) {
	const merge = "cd /run/extensions && install -d katl-vmtest-merged/usr/lib/extension-release.d katl-vmtest-merged/usr/share/katl-vmtest-merged && echo ID=_any > katl-vmtest-merged/usr/lib/extension-release.d/extension-release.katl-vmtest-merged && systemctl restart systemd-sysext.service"
	for _, argv := range [][]string{
		{"systemd-run", "--quiet", "--collect", "--wait", "--unit=katl-vmtest-merge", "/bin/sh", "-c", merge},
		{"systemd-run", "--quiet", "--collect", "--unit=katl-vmtest-merge-pin", "--working-directory=/usr/share/katl-vmtest-merged", "sleep", "infinity"},
	} {
		result, err := runNodeCommand(ctx, node, argv, 16<<10)
		if err != nil || result.ExitStatus != 0 {
			return "", fmt.Errorf("merge a system extension on %s: %w", node.Name, errors.Join(err, commandErrorDetail(result)))
		}
	}
	return usrOverlayMountID(ctx, node)
}

func usrOverlayMountID(ctx context.Context, node vmtest.RunningInstalledRuntimeNode) (string, error) {
	result, err := runNodeCommand(ctx, node, []string{"findmnt", "--noheadings", "--output", "ID,FSTYPE", "--mountpoint", "/usr"}, 4<<10)
	if err != nil || result.ExitStatus != 0 {
		return "", fmt.Errorf("read %s /usr mount: %w", node.Name, errors.Join(err, commandErrorDetail(result)))
	}
	// The last mount at /usr is the visible one.
	lines := strings.Split(strings.TrimSpace(string(result.Stdout)), "\n")
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) != 2 || fields[1] != "overlay" {
		return "", fmt.Errorf("%s has no overlay on /usr: %s", node.Name, result.Stdout)
	}
	return fields[0], nil
}

// assertUpgradeKeptMounts checks that each node still has the merged /usr it had
// and only the Kubernetes payload it runs from mounted.
func assertUpgradeKeptMounts(ctx context.Context, merged map[string]string, nodes ...vmtest.RunningInstalledRuntimeNode) error {
	for _, node := range nodes {
		id, err := usrOverlayMountID(ctx, node)
		if err != nil {
			return err
		}
		if id != merged[node.Name] {
			return fmt.Errorf("%s /usr overlay mount ID = %s, want %s: the merge was refreshed", node.Name, id, merged[node.Name])
		}
		mounted, err := runNodeCommand(ctx, node, []string{"find", "/run/katl/extensions/kubernetes", "-mindepth", "1", "-maxdepth", "1"}, 16<<10)
		if err != nil || mounted.ExitStatus != 0 {
			return fmt.Errorf("list %s Kubernetes payloads: %w", node.Name, errors.Join(err, commandErrorDetail(mounted)))
		}
		dirs := strings.Fields(string(mounted.Stdout))
		if len(dirs) != 1 {
			return fmt.Errorf("%s holds Kubernetes payloads %v, want only the one it runs from", node.Name, dirs)
		}
		if err := runNodeScript(ctx, node, fmt.Sprintf("test \"$(findmnt -no MAJ:MIN --mountpoint %s)\" = \"$(findmnt -no MAJ:MIN --mountpoint /run/katl/kubernetes)\"", dirs[0])); err != nil {
			return fmt.Errorf("%s does not run from its only Kubernetes payload %s: %w", node.Name, dirs[0], err)
		}
	}
	return nil
}

var hostRootPropagations = []string{"private", "slave"}

func hostRootUnit(propagation string) string {
	return "katl-vmtest-host-root-" + propagation + ".service"
}

func runNodeScript(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, script string) error {
	result, err := runNodeCommand(ctx, node, []string{"systemd-run", "--quiet", "--collect", "--wait", "--pipe", "/bin/sh", "-c", script}, 4<<10)
	if err != nil || result.ExitStatus != 0 {
		return errors.Join(err, commandErrorDetail(result))
	}
	return nil
}

// verifyRetainedRecoveryPoints checks what an upgrade of a control plane with
// planted older snapshots and kubeadm backups reports and leaves on disk. The
// target kubeadm adds a backup of its own only when it changes etcd.
func verifyRetainedRecoveryPoints(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, snapshot string, retained []string) error {
	wantSnapshots := []string{snapshot, "/var/lib/etcd/katl-snapshots/kubeadm-upgrade-vmtest-older.db"}
	if filepath.Dir(snapshot) != "/var/lib/katl/etcd-snapshots" {
		return fmt.Errorf("%s saved its pre-upgrade snapshot at %s, want it outside the etcd data directory", node.Name, snapshot)
	}
	if len(retained) != 4 || !slices.Equal(retained[:2], wantSnapshots) {
		return fmt.Errorf("%s reported retained recovery points %v, want %v and two kubeadm backups", node.Name, retained, wantSnapshots)
	}
	list := func(argv ...string) ([]string, error) {
		result, err := runNodeCommand(ctx, node, argv, 64<<10)
		if err != nil || result.ExitStatus != 0 {
			return nil, fmt.Errorf("list %s recovery points: %w", node.Name, errors.Join(err, commandErrorDetail(result)))
		}
		files := strings.Fields(string(result.Stdout))
		slices.Sort(files)
		return files, nil
	}
	files, err := list("find", "/var/lib/katl/etcd-snapshots", "/var/lib/etcd", "-name", "*.db", "-not", "-path", "*/member/*", "-not", "-path", "*/katl-snapshot-export/*")
	if err != nil {
		return err
	}
	wantFiles := append(slices.Clone(wantSnapshots), "/var/lib/etcd/katl-snapshots/manual-vmtest.db")
	slices.Sort(wantFiles)
	if !slices.Equal(files, wantFiles) {
		return fmt.Errorf("%s snapshots after upgrade = %v, want %v", node.Name, files, wantFiles)
	}
	backups, err := list("find", "/etc/kubernetes/tmp", "-mindepth", "1", "-maxdepth", "1", "-name", "*kubeadm-backup-etcd-*")
	if err != nil {
		return err
	}
	reported := slices.Sorted(slices.Values(retained[2:]))
	if !slices.Equal(backups, reported) || !slices.Contains(backups, "/etc/kubernetes/tmp/kubeadm-backup-etcd-2026-01-01-00-00-00") {
		return fmt.Errorf("%s etcd backups after upgrade = %v, reported %v, want two including the newest planted one", node.Name, backups, reported)
	}
	copies, err := list("find", "/etc/kubernetes/tmp", "-name", filepath.Base(snapshot))
	if err != nil {
		return err
	}
	if len(copies) != 0 {
		return fmt.Errorf("%s kubeadm backup copied the current snapshot: %v", node.Name, copies)
	}
	return nil
}

// verifyEtcdSnapshotDownload saves a snapshot through the public command and
// checks the downloaded file against its own embedded checksum rather than
// only the digest the node reported.
func verifyEtcdSnapshotDownload(ctx context.Context, katlctl katlctlRunner, repoRoot, configPath, evidenceDir string, cpNode vmtest.RunningInstalledRuntimeNode) error {
	output := filepath.Join(evidenceDir, "etcd-snapshot.db")
	command, err := katlctl.command(ctx, "cluster", "etcd", "snapshot", "--config", configPath, "--output", output, "--timeout", "10m")
	if err != nil {
		return err
	}
	command.Dir = repoRoot
	var stderr bytes.Buffer
	command.Stderr = &stderr
	stdout, err := command.Output()
	_ = os.WriteFile(filepath.Join(evidenceDir, "katlctl-etcd-snapshot.stderr"), stderr.Bytes(), 0o600)
	if err != nil {
		return fmt.Errorf("katlctl cluster etcd snapshot: %w\n%s", err, stderr.String())
	}
	data, err := os.ReadFile(output)
	if err != nil {
		return fmt.Errorf("read downloaded etcd snapshot: %w", err)
	}
	if info, err := os.Stat(output); err != nil {
		return err
	} else if info.Mode().Perm() != 0o600 {
		return fmt.Errorf("downloaded etcd snapshot mode = %v, want 0600", info.Mode().Perm())
	}
	digest := sha256.Sum256(data)
	if !strings.Contains(string(stdout), " node=cp-1 ") || !strings.Contains(string(stdout), fmt.Sprintf(" size=%d sha256=%s\n", len(data), hex.EncodeToString(digest[:]))) {
		return fmt.Errorf("etcd snapshot report %q does not describe the %d byte download", stdout, len(data))
	}
	if len(data) <= sha256.Size || len(data)%512 != sha256.Size {
		return fmt.Errorf("downloaded etcd snapshot has no embedded checksum (%d bytes)", len(data))
	}
	if embedded := sha256.Sum256(data[:len(data)-sha256.Size]); !bytes.Equal(embedded[:], data[len(data)-sha256.Size:]) {
		return errors.New("downloaded etcd snapshot embedded checksum mismatch")
	}
	leftover, err := runNodeCommand(ctx, cpNode, []string{"test", "!", "-e", "/var/lib/etcd/katl-snapshot-export"}, 4<<10)
	if err != nil || leftover.ExitStatus != 0 {
		return fmt.Errorf("etcd snapshot export left node-local files on %s: %w", cpNode.Name, errors.Join(err, commandErrorDetail(leftover)))
	}
	return nil
}

func verifyUpgradeBundle(requested string, update *operation.KubernetesSysextUpdate) error {
	if update == nil || update.BundleManifestDigest == "" || update.TargetSysextSHA256 == "" {
		return fmt.Errorf("missing bundle or extension digest evidence: %+v", update)
	}
	want, err := kubernetesbundle.ParseImageReference(requested)
	if err != nil {
		return err
	}
	got, err := kubernetesbundle.ParseImageReference(update.KubernetesBundleRef)
	if err != nil {
		return err
	}
	if payloadbundle.Source(got) != payloadbundle.Source(want) || payloadbundle.ManifestDigest(got) == "" {
		return fmt.Errorf("resolved bundle %q must pin the requested repository %q", got, want)
	}
	if pin := payloadbundle.ManifestDigest(want); pin != "" && payloadbundle.ManifestDigest(got) != pin {
		return fmt.Errorf("resolved bundle %q differs from requested pin %q", got, want)
	}
	return nil
}

// Observe Kubernetes itself rather than trusting the upgrade operation's report.
func verifyKubernetesVersions(ctx context.Context, kubeconfigPath, evidenceDir, targetVersion string) error {
	for _, query := range []struct {
		name string
		args []string
	}{
		{"server", []string{"get", "--raw=/version"}},
		{"cp-1", []string{"get", "node", "cp-1", "-o", "json"}},
		{"worker-1", []string{"get", "node", "worker-1", "-o", "json"}},
	} {
		args := append([]string{"--kubeconfig", kubeconfigPath}, query.args...)
		output, err := exec.CommandContext(ctx, selectedKubectl(), args...).CombinedOutput()
		if writeErr := os.WriteFile(filepath.Join(evidenceDir, "kubernetes-version-"+query.name+".json"), output, 0o600); writeErr != nil {
			return writeErr
		}
		if err != nil {
			return fmt.Errorf("read %s Kubernetes version: %w: %s", query.name, err, output)
		}
		var observed struct {
			GitVersion string `json:"gitVersion"`
			Status     struct {
				NodeInfo struct {
					KubeletVersion string `json:"kubeletVersion"`
				} `json:"nodeInfo"`
			} `json:"status"`
		}
		if err := json.Unmarshal(output, &observed); err != nil {
			return fmt.Errorf("decode %s Kubernetes version: %w", query.name, err)
		}
		version := observed.GitVersion
		if query.name != "server" {
			version = observed.Status.NodeInfo.KubeletVersion
		}
		if version != targetVersion {
			return fmt.Errorf("%s runs Kubernetes %q, want %q", query.name, version, targetVersion)
		}
	}
	return nil
}

func publishedKubernetesUpgradeVersion(value string) (string, error) {
	version := strings.TrimSpace(value)
	if sysextcatalog.KubernetesMinor(version) == "" {
		return "", fmt.Errorf("KATL_VMTEST_KUBERNETES_UPGRADE_VERSION must specify the target Kubernetes version separately from its bundle reference")
	}
	return version, nil
}

func TestKubernetesVersionObservation(t *testing.T) {
	for _, test := range []struct {
		name, server, controlPlane, worker string
		wantError                          bool
	}{
		{name: "upgraded", server: "v1.36.2", controlPlane: "v1.36.2", worker: "v1.36.2"},
		{name: "old API", server: "v1.36.1", controlPlane: "v1.36.2", worker: "v1.36.2", wantError: true},
		{name: "old control plane kubelet", server: "v1.36.2", controlPlane: "v1.36.1", worker: "v1.36.2", wantError: true},
		{name: "old worker kubelet", server: "v1.36.2", controlPlane: "v1.36.2", worker: "v1.36.1", wantError: true},
		{name: "missing worker version", server: "v1.36.2", controlPlane: "v1.36.2", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			kubectl := filepath.Join(dir, "kubectl")
			script := `#!/bin/sh
case "$*" in
  *--raw=/version*) printf '{"gitVersion":"%s"}' "$SERVER_VERSION" ;;
  *'node cp-1'*) printf '{"status":{"nodeInfo":{"kubeletVersion":"%s"}}}' "$CP_VERSION" ;;
  *'node worker-1'*) printf '{"status":{"nodeInfo":{"kubeletVersion":"%s"}}}' "$WORKER_VERSION" ;;
  *) exit 1 ;;
esac
`
			if err := os.WriteFile(kubectl, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("KATL_VMTEST_KUBECTL", kubectl)
			t.Setenv("SERVER_VERSION", test.server)
			t.Setenv("CP_VERSION", test.controlPlane)
			t.Setenv("WORKER_VERSION", test.worker)

			err := verifyKubernetesVersions(context.Background(), "kubeconfig", dir, "v1.36.2")
			if (err != nil) != test.wantError {
				t.Fatalf("version observation error = %v, want error %v", err, test.wantError)
			}
		})
	}
}

func TestPublishedKubernetesUpgradeVersion(t *testing.T) {
	version, err := publishedKubernetesUpgradeVersion("v1.36.1")
	if err != nil || version != "v1.36.1" {
		t.Fatalf("version = %q, %v", version, err)
	}
	for _, value := range []string{"", "ghcr.io/katl-dev/kubernetes:v1.36.1-1", "v1.36.1-1"} {
		if _, err := publishedKubernetesUpgradeVersion(value); err == nil {
			t.Fatalf("accepted version %q", value)
		}
	}
}

type upgradeSnapshotEvidence struct{ Ref, Digest, Revision, CreatedAt, MemberListDigest, EtcdVersion, Location string }

func createUpgradeSnapshotEvidence(ctx context.Context, node vmtest.RunningInstalledRuntimeNode) (upgradeSnapshotEvidence, error) {
	id, err := vmtest.AwaitState(ctx, 2*time.Minute, 2*time.Second, func(ctx context.Context) ([]string, bool, error) {
		container, err := runNodeCommand(ctx, node, []string{"crictl", "ps", "--state", "Running", "--name", "etcd", "-q"}, 16<<10)
		if err != nil {
			return nil, false, err
		}
		if container.ExitStatus != 0 {
			return nil, false, commandErrorDetail(container)
		}
		id := strings.Fields(string(container.Stdout))
		if len(id) != 1 {
			return nil, false, fmt.Errorf("expected one running etcd container, got %q", container.Stdout)
		}
		return id, true, nil
	})
	if err != nil {
		return upgradeSnapshotEvidence{}, fmt.Errorf("locate etcd container: %w", err)
	}
	location := "/var/lib/etcd/katl-upgrade-v1361.db"
	etcdArgs := []string{"crictl", "exec", id[0], "etcdctl", "--endpoints=https://127.0.0.1:2379", "--cacert=/etc/kubernetes/pki/etcd/ca.crt", "--cert=/etc/kubernetes/pki/etcd/healthcheck-client.crt", "--key=/etc/kubernetes/pki/etcd/healthcheck-client.key"}
	saved, err := runNodeCommand(ctx, node, append(append([]string(nil), etcdArgs...), "snapshot", "save", location), 64<<10)
	if err != nil || saved.ExitStatus != 0 {
		return upgradeSnapshotEvidence{}, fmt.Errorf("save etcd snapshot: %w", errors.Join(err, commandErrorDetail(saved)))
	}
	hashResult, err := runNodeCommand(ctx, node, []string{"sha256sum", location}, 4<<10)
	if err != nil || hashResult.ExitStatus != 0 {
		return upgradeSnapshotEvidence{}, fmt.Errorf("hash etcd snapshot: %w", errors.Join(err, commandErrorDetail(hashResult)))
	}
	digest := strings.Fields(string(hashResult.Stdout))
	if len(digest) == 0 {
		return upgradeSnapshotEvidence{}, fmt.Errorf("empty etcd snapshot digest")
	}
	members, err := runNodeCommand(ctx, node, append(append([]string(nil), etcdArgs...), "member", "list"), 64<<10)
	if err != nil || members.ExitStatus != 0 {
		return upgradeSnapshotEvidence{}, fmt.Errorf("list etcd members: %w", errors.Join(err, commandErrorDetail(members)))
	}
	memberDigest := sha256.Sum256(members.Stdout)
	return upgradeSnapshotEvidence{Ref: "vmtest-cp1-v1360-before-v1361", Digest: digest[0], CreatedAt: time.Now().UTC().Format(time.RFC3339), MemberListDigest: hex.EncodeToString(memberDigest[:]), Location: location}, nil
}

func submitKubeadmUpgrade(ctx context.Context, nodeName, address string, request *agentapi.KubernetesSysextUpdateOperationRequest) (*agentapi.OperationStatus, error) {
	connector, err := vmtest.VMTestAgentConnector(vmtest.VMTestManagementClusterName)
	if err != nil {
		return nil, err
	}
	connector.DialTimeout = 10 * time.Second
	conn, err := connector.Connect(ctx, agentNode(nodeName, address))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	nodeStatus, err := conn.Client.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
	if err != nil {
		return nil, err
	}
	accepted, err := conn.Client.SubmitOperation(ctx, &agentapi.SubmitOperationRequest{ApiVersion: operation.APIVersion, Kind: "SubmitOperationRequest", ClientRequestId: "vmtest-" + request.CandidateGenerationId, OperationKind: "kubeadm-upgrade", Actor: "vmtest:kubeadm-upgrade", ExpectedEnrollmentId: nodeStatus.EnrollmentId, ExpectedInventoryNodeName: nodeStatus.InventoryNodeName, ExpectedMachineId: nodeStatus.MachineId, ExpectedCurrentGenerationId: nodeStatus.CurrentGenerationId, KubernetesSysextUpdate: request})
	if err != nil {
		return nil, err
	}
	status, err := vmtest.AwaitState(ctx, 20*time.Minute, time.Second, func(ctx context.Context) (*agentapi.OperationStatus, bool, error) {
		status, err := conn.Client.GetOperation(ctx, &agentapi.GetOperationRequest{OperationId: accepted.OperationId, ExpectedRequestDigest: accepted.RequestDigest, IncludeDiagnostics: "normal"})
		return status, err == nil && status.Terminal, err
	})
	if err != nil {
		return status, fmt.Errorf("operation %s did not finish before deadline: %w", accepted.OperationId, err)
	}
	return status, nil
}

func assertSuccessfulUpgradeStatus(status *agentapi.OperationStatus, candidate string) error {
	if status == nil || !status.Terminal || status.Result != operation.ResultSucceeded || status.RecoveryRequired || status.CandidateGenerationId != candidate || status.GenerationCommitState != operation.GenerationCommitCommitted || status.PostKubeadmHealthState != operation.PostKubeadmHealthPassed || status.BootHealthPending || status.ActivationState != operation.ActivationStateActiveLive {
		return fmt.Errorf("upgrade operation did not commit healthy candidate %s: %+v", candidate, status)
	}
	return nil
}

func captureNodeBootIDs(ctx context.Context, nodes ...vmtest.RunningInstalledRuntimeNode) (map[string]string, error) {
	result := make(map[string]string, len(nodes))
	for _, node := range nodes {
		bootID, err := nodeBootID(ctx, node)
		if err != nil {
			return nil, fmt.Errorf("read %s boot id before operation: %w", node.Name, err)
		}
		result[node.Name] = bootID
	}
	return result, nil
}

func assertNodeBootIDsUnchanged(ctx context.Context, before map[string]string, nodes ...vmtest.RunningInstalledRuntimeNode) error {
	for _, node := range nodes {
		after, err := nodeBootID(ctx, node)
		if err != nil {
			return fmt.Errorf("read %s boot id after operation: %w", node.Name, err)
		}
		if after == "" || after != before[node.Name] {
			return fmt.Errorf("node %s rebooted during online operation: boot id %q -> %q", node.Name, before[node.Name], after)
		}
	}
	return nil
}

func nodeBootID(ctx context.Context, node vmtest.RunningInstalledRuntimeNode) (string, error) {
	health, err := withDirectAgent(ctx, node, 10*time.Second, func(opCtx context.Context, client *vmtest.AgentClient) (*vmtestpb.HealthResponse, error) {
		return client.Health(opCtx)
	})
	if err != nil {
		return "", err
	}
	if bootID := strings.TrimSpace(health.BootId); bootID != "" {
		return bootID, nil
	}
	return "", fmt.Errorf("vmtest agent returned an empty boot id")
}

func rebootIntoGeneration(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, generationID string) error {
	previousBootID, err := nodeBootID(ctx, node)
	if err != nil {
		return fmt.Errorf("read boot ID before reboot: %w", err)
	}
	result, err := runNodeCommand(ctx, node, []string{
		"systemd-run", "--quiet", "--collect", "--no-block", "--unit=katl-vmtest-reboot-into-generation",
		"/usr/bin/systemctl", "reboot", "--no-block",
	}, 4<<10)
	if err != nil {
		return fmt.Errorf("schedule reboot: %w", err)
	}
	if result.ExitStatus != 0 {
		return fmt.Errorf("schedule reboot: %w", commandErrorDetail(result))
	}
	_, err = vmtest.AwaitState(ctx, 5*time.Minute, 2*time.Second, func(ctx context.Context) (struct{}, bool, error) {
		health, err := withDirectAgent(ctx, node, 10*time.Second, func(opCtx context.Context, client *vmtest.AgentClient) (*vmtestpb.HealthResponse, error) {
			return client.Health(opCtx)
		})
		if err != nil {
			return struct{}{}, false, err
		}
		if bootID := strings.TrimSpace(health.BootId); bootID == "" || bootID == previousBootID {
			return struct{}{}, false, fmt.Errorf("boot ID %q has not changed from %q", bootID, previousBootID)
		}
		data, err := readNodeFile(ctx, node, "/proc/cmdline", 64<<10)
		if err != nil {
			return struct{}{}, false, err
		}
		if !strings.Contains(string(data), "katl.generation="+generationID) {
			return struct{}{}, false, fmt.Errorf("kernel command line is not generation %s: %s", generationID, bytes.TrimSpace(data))
		}
		return struct{}{}, true, nil
	})
	if err != nil {
		return fmt.Errorf("node %s did not boot generation %s: %w", node.Name, generationID, err)
	}
	return nil
}

func waitForBootstrapRuntimeAfterReboot(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, generationID string) error {
	_, err := vmtest.AwaitState(ctx, 3*time.Minute, 500*time.Millisecond, func(ctx context.Context) (struct{}, bool, error) {
		result, err := runNodeCommand(ctx, node, []string{
			"systemctl", "is-active", "kubelet.service", "containerd.service", "katlc-agent.service", "sshd.service",
		}, 16<<10)
		if err != nil {
			return struct{}{}, false, err
		}
		if result.ExitStatus != 0 {
			return struct{}{}, false, errors.New(strings.TrimSpace(string(result.Stdout) + " " + string(result.Stderr)))
		}
		status, err := readAgentNodeStatus(ctx, node.Name, node.Result.IPAddress)
		if err != nil {
			return struct{}{}, false, err
		}
		if status.GetCurrentGenerationId() != generationID {
			return struct{}{}, false, fmt.Errorf("current generation %q, want %q", status.GetCurrentGenerationId(), generationID)
		}
		return struct{}{}, true, nil
	})
	if err != nil {
		return fmt.Errorf("Kubernetes services and generation did not become active: %w", err)
	}
	return nil
}

func operationBackedVMConfigForRun(run operationBackedSmokeRun, network vmtest.VMNetworkConfig, cid uint32) vmtest.VMConfig {
	config := twoNodeVMConfig(run.Options.KVM, cid)
	config.LibvirtURI = run.LibvirtURI
	config.Network = network
	return config
}

func stageOperationBackedKubernetesPayloadBundle(repo string, result vmtest.Result, gateway, kubernetesVersion string, upgrade bool) (threeControlPlaneKubernetesPayloadBundle, guestReachableBundleServer, error) {
	if value := strings.TrimSpace(os.Getenv("KATL_VMTEST_KUBERNETES_BUNDLE")); value != "" {
		image, err := kubernetesbundle.ParseImageReference(value)
		if err != nil {
			return threeControlPlaneKubernetesPayloadBundle{}, guestReachableBundleServer{}, err
		}
		selection, err := kubernetescompat.ResolveImage(context.Background(), image, kubernetescompat.Request{KubernetesVersion: kubernetesVersion})
		if err != nil {
			return threeControlPlaneKubernetesPayloadBundle{}, guestReachableBundleServer{}, err
		}
		image, err = kubernetesbundle.ParseImageReference(selection.Bundle)
		if err != nil {
			return threeControlPlaneKubernetesPayloadBundle{}, guestReachableBundleServer{}, err
		}
		bundle := threeControlPlaneKubernetesPayloadBundle{
			Source:         payloadbundle.Source(image),
			Ref:            image.String(),
			PayloadVersion: kubernetesVersion,
			LogPath:        filepath.Join(result.RunDir, "kubernetes-payload-bundle.log"),
		}
		if err := writeKubernetesBundleSourceLog(bundle.LogPath, bundle); err != nil {
			return threeControlPlaneKubernetesPayloadBundle{}, guestReachableBundleServer{}, err
		}
		return bundle, guestReachableBundleServer{}, nil
	}
	bundle, err := stageThreeControlPlaneKubernetesPayloadBundles(repo, result, kubernetesVersion, upgrade)
	if err != nil {
		return threeControlPlaneKubernetesPayloadBundle{}, guestReachableBundleServer{}, err
	}
	server, err := startGuestReachableKubernetesBundleServer(gateway, bundle)
	if err != nil {
		return threeControlPlaneKubernetesPayloadBundle{}, guestReachableBundleServer{}, err
	}
	bundle.Source = server.Source
	bundle.Ref = server.Ref
	bundle.BundleManifestDigest = server.BundleManifestDigest
	bundle.CACertPEM = server.CACertPEM
	bundle.CACertPath = filepath.Join(result.ManifestDir, "kubernetes-bundle-ca.pem")
	bundle.CACertGuestPath = "/var/lib/katl/test-artifacts/kubernetes-bundle-ca.pem"
	bundle.LogPath = filepath.Join(result.RunDir, "kubernetes-payload-bundle.log")
	if err := os.WriteFile(bundle.CACertPath, bundle.CACertPEM, 0o644); err != nil {
		server.Close()
		return threeControlPlaneKubernetesPayloadBundle{}, guestReachableBundleServer{}, err
	}
	if err := writeKubernetesBundleSourceLog(bundle.LogPath, bundle); err != nil {
		server.Close()
		return threeControlPlaneKubernetesPayloadBundle{}, guestReachableBundleServer{}, err
	}
	return bundle, server, nil
}

type twoNodeSmokeRun struct {
	WorldScenario *vmtest.WorldScenario
	Options       vmtest.Options
	Runner        vmtest.Runner
	Scenario      vmtest.Scenario
	Result        vmtest.Result
	Inputs        twoNodeSmokeInputs
	LibvirtURI    string
	Network       string
}

func twoNodeWorldSmokeRun(t *testing.T) (twoNodeSmokeRun, bool) {
	t.Helper()
	if strings.TrimSpace(os.Getenv(vmtest.WorldManifestEnv)) == "" {
		return twoNodeSmokeRun{}, false
	}
	world := vmtest.RequireWorld(t)
	repo := katlRepoRoot(t)
	kvm := vmtest.DefaultOptions().KVM
	if err := ensurePublishedRuntimeFixturesForWorld(world, repo, twoNodeWorldRuntimeSpecs(), kvm, ""); err != nil {
		failWorldFixtureSetup(t, world, "installed-runtime-two-node-kubeadm-join", err)
	}
	run, err := planTwoNodeWorldSmokeRun(world, repo, firstString(os.Getenv("KATL_KUBERNETES_VERSION"), "v1.36.1"), kvm)
	if run.WorldScenario != nil {
		t.Cleanup(run.WorldScenario.Release)
	}
	if err != nil {
		failTwoNodeWorldSetup(t, run.WorldScenario, err)
	}
	requireScenarioHostTools(t, run.Runner, run.Scenario, run.Result, "two-node kubeadm join smoke prerequisites missing")
	return run, true
}

func twoNodeWorldRuntimeSpecs() []vmtest.NodeSpec {
	return []vmtest.NodeSpec{
		{Name: "cp-1", Role: vmtest.ControlPlane},
		{Name: "worker-1", Role: vmtest.Worker},
	}
}

func planTwoNodeWorldSmokeRun(world vmtest.World, repo, kubernetesVersion string, kvm vmtest.KVMPolicy) (twoNodeSmokeRun, error) {
	scenario, err := world.PlanScenario("installed-runtime-two-node-kubeadm-join", vmtest.Nodes(2))
	if err != nil {
		return twoNodeSmokeRun{}, err
	}
	run := twoNodeSmokeRun{WorldScenario: scenario}
	buildRoots := publishedRuntimeBuildRoots(world, repo)
	cp, err := vmtest.AddPublishedInstalledRuntimeNodeFromBuildRoots(scenario, buildRoots, vmtest.NodeSpec{Name: "cp-1", Role: vmtest.ControlPlane})
	if err != nil {
		_ = scenario.WriteSetupFailure(err)
		return run, err
	}
	worker, err := vmtest.AddPublishedInstalledRuntimeNodeFromBuildRoots(scenario, buildRoots, vmtest.NodeSpec{Name: "worker-1", Role: vmtest.Worker})
	if err != nil {
		_ = scenario.WriteSetupFailure(err)
		return run, err
	}
	options := vmtest.Options{
		Enabled:   true,
		StateRoot: filepath.Join(scenario.Dir, "vm-runs"),
		Keep:      vmtest.KeepFailed,
		KVM:       kvm,
		Missing:   vmtest.MissingFails,
	}
	runner := vmtest.NewRunner(options)
	vmScenario := vmtest.Scenario{Name: "installed-runtime-two-node-kubeadm-join"}
	result, err := runner.Plan(vmScenario)
	if err != nil {
		_ = scenario.WriteSetupFailure(err)
		return run, err
	}
	result.Started = time.Now().UTC()
	return twoNodeSmokeRun{
		WorldScenario: scenario,
		Options:       options,
		Runner:        runner,
		Scenario:      vmScenario,
		Result:        result,
		LibvirtURI:    world.Libvirt.URI,
		Network:       scenario.World.Network.Name,
		Inputs: twoNodeSmokeInputs{
			ControlPlaneDisk:       cp.Config.Disk,
			ControlPlaneDiskFormat: string(cp.Config.DiskFormat),
			ControlPlaneESP:        cp.Config.ESPArtifacts,
			ControlPlaneFixture:    cp.Config.FixtureManifest,
			ControlPlaneMetadata:   cp.Config.NodeMetadata,
			ControlPlaneAddress:    cp.Node.Address,
			ControlPlaneNetwork:    cp.Node.VMNetwork(),
			WorkerDisk:             worker.Config.Disk,
			WorkerDiskFormat:       string(worker.Config.DiskFormat),
			WorkerESP:              worker.Config.ESPArtifacts,
			WorkerFixture:          worker.Config.FixtureManifest,
			WorkerMetadata:         worker.Config.NodeMetadata,
			WorkerAddress:          worker.Node.Address,
			WorkerNetwork:          worker.Node.VMNetwork(),
			KubernetesVersion:      firstString(kubernetesVersion, "v1.36.1"),
			WorldProvenance:        twoNodeWorldProvenance(world, repo),
		},
	}, nil
}

func failTwoNodeWorldSetup(t *testing.T, scenario *vmtest.WorldScenario, err error) {
	t.Helper()
	if scenario == nil {
		t.Fatalf("%v", err)
	}
	if writeErr := scenario.WriteSetupFailure(err); writeErr != nil {
		t.Fatalf("write VM world setup failure: %v; original error: %v", writeErr, err)
	}
	t.Fatalf("%v\nworld scenario dir: %s", err, scenario.Dir)
}

func twoNodeVMConfig(kvm vmtest.KVMPolicy, cid uint32) vmtest.VMConfig {
	return vmtest.VMConfig{
		KVM:     kvm,
		RAMMiB:  2048,
		CPUs:    2,
		Timeout: 25 * time.Minute,
		VSock: vmtest.VSockConfig{
			Enabled:  true,
			GuestCID: cid,
		},
	}
}

func twoNodeVMConfigForRun(run twoNodeSmokeRun, network vmtest.VMNetworkConfig, cid uint32) vmtest.VMConfig {
	config := twoNodeVMConfig(run.Options.KVM, cid)
	config.LibvirtURI = run.LibvirtURI
	config.Network = network
	return config
}

type twoNodeSmokeInputs struct {
	ControlPlaneDisk       string
	ControlPlaneDiskFormat string
	ControlPlaneESP        string
	ControlPlaneFixture    string
	ControlPlaneMetadata   string
	ControlPlaneAddress    string
	ControlPlaneNetwork    vmtest.VMNetworkConfig
	WorkerDisk             string
	WorkerDiskFormat       string
	WorkerESP              string
	WorkerFixture          string
	WorkerMetadata         string
	WorkerAddress          string
	WorkerNetwork          vmtest.VMNetworkConfig
	KubernetesVersion      string
	WorldProvenance        multiNodeWorldProvenancePaths
}

type multiNodeWorldProvenancePaths struct {
	VMTestRun                string
	WorldManifest            string
	HostCapabilities         string
	ResourceManifest         string
	ResourceManifestSHA256   string
	MkosiArtifactIndex       string
	NetworkLeaseFile         string
	FixtureProducerScenarios map[string]string
	FixtureProducerResults   map[string]string
}

func multiNodeWorldProvenanceForSpecs(world vmtest.World, repo string, specs []vmtest.NodeSpec) multiNodeWorldProvenancePaths {
	provenance := multiNodeWorldProvenancePaths{
		VMTestRun:              firstString(world.RunIndex, filepath.Join(world.RunDir, "run.json")),
		WorldManifest:          filepath.Join(world.RunDir, "world.json"),
		HostCapabilities:       filepath.Join(world.RunDir, "host-capabilities.json"),
		ResourceManifest:       world.ResourceManifest,
		ResourceManifestSHA256: world.ResourceDigest,
		MkosiArtifactIndex:     os.Getenv("KATL_MKOSI_ARTIFACT_INDEX"),
		NetworkLeaseFile:       world.Network.LeaseFile,
	}
	if len(specs) == 0 {
		return provenance
	}
	provenance.FixtureProducerScenarios = make(map[string]string, len(specs))
	provenance.FixtureProducerResults = make(map[string]string, len(specs))
	for _, spec := range specs {
		name := strings.TrimSpace(spec.Name)
		if name == "" {
			continue
		}
		scenarioID := vmtest.FirstInstallRuntimeFixtureScenarioName(spec)
		scenarioDir := filepath.Join(world.ScenarioDir, scenarioID)
		provenance.FixtureProducerScenarios[name] = filepath.Join(scenarioDir, "scenario.json")
		provenance.FixtureProducerResults[name] = filepath.Join(scenarioDir, "result.json")
	}
	return provenance
}

func twoNodeWorldProvenance(world vmtest.World, repo string) multiNodeWorldProvenancePaths {
	return multiNodeWorldProvenanceForSpecs(world, repo, twoNodeWorldRuntimeSpecs())
}

func planStartedVMResult(t *testing.T, runner vmtest.Runner, scenario vmtest.Scenario) vmtest.Result {
	t.Helper()
	result, err := runner.Plan(scenario)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	result.Started = time.Now().UTC()
	return result
}

func requireScenarioHostTools(t *testing.T, runner vmtest.Runner, scenario vmtest.Scenario, result vmtest.Result, prefix string) {
	t.Helper()
	missing := twoNodeHostToolPrereqs(workstationtest.LookupTool, sysextimage.CheckExtractor)
	requireSmokePrereqs(t, runner, scenario, result, prefix, missing)
}

func twoNodeHostToolPrereqs(lookPath func(string) (string, error), checkExtractor func(context.Context) error) []vmtest.MissingPrerequisite {
	var missing []vmtest.MissingPrerequisite
	if _, err := lookPath(selectedKubectl()); err != nil {
		missing = append(missing, vmtest.MissingPrerequisite{
			Name:   "kubectl",
			Detail: "required for host-side kubeconfig verification: " + err.Error(),
		})
	}
	// kubeadm, read from the Kubernetes sysext, lists the images to stage.
	if err := checkExtractor(context.Background()); err != nil {
		missing = append(missing, vmtest.MissingPrerequisite{
			Name:   "fsck.erofs",
			Detail: "required to read kubeadm from the Kubernetes sysext: " + err.Error(),
		})
	}
	if _, err := lookPath("skopeo"); err != nil {
		missing = append(missing, vmtest.MissingPrerequisite{
			Name:   "skopeo",
			Detail: "required to stage Kubernetes VM image fixtures: " + err.Error(),
		})
	}
	return missing
}

func selectedKubectl() string {
	return firstString(os.Getenv("KATL_VMTEST_KUBECTL"), "kubectl")
}

func katlRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	return root
}

func requireVMHost(t *testing.T, runner vmtest.Runner, scenario vmtest.Scenario, result vmtest.Result, requirements vmtest.HostRequirements) {
	t.Helper()
	err := runner.CheckHost(requirements)
	if err == nil {
		return
	}
	missing := []vmtest.MissingPrerequisite{{Name: "host prerequisites", Detail: err.Error()}}
	var prereq vmtest.PrereqError
	if errors.As(err, &prereq) {
		missing = prereq.Missing
	}
	if runner.Options.Missing == vmtest.MissingSkips {
		skipVMResult(t, runner, scenario, result, err.Error(), missing)
	}
	result.Missing = append(result.Missing, missing...)
	finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
	t.Fatalf("%v\nvmtest run dir: %s", err, result.RunDir)
}

func requireSmokePrereqs(t *testing.T, runner vmtest.Runner, scenario vmtest.Scenario, result vmtest.Result, prefix string, missing []vmtest.MissingPrerequisite) {
	t.Helper()
	if len(missing) == 0 {
		return
	}
	message := prefix + ": " + missingPrerequisiteSummary(missing)
	if runner.Options.Missing == vmtest.MissingSkips {
		skipVMResult(t, runner, scenario, result, message, missing)
	}
	result.Missing = append(result.Missing, missing...)
	finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, message)
	t.Fatalf("%s\nvmtest run dir: %s", message, result.RunDir)
}

func skipVMResult(t *testing.T, runner vmtest.Runner, scenario vmtest.Scenario, result vmtest.Result, message string, missing []vmtest.MissingPrerequisite) {
	t.Helper()
	result.Missing = append(result.Missing, missing...)
	finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusSkipped, message)
	t.Skip(message)
}

func missingPrerequisiteSummary(missing []vmtest.MissingPrerequisite) string {
	parts := make([]string, 0, len(missing))
	for _, item := range missing {
		if item.Detail == "" {
			parts = append(parts, item.Name)
			continue
		}
		parts = append(parts, item.Name+": "+item.Detail)
	}
	return strings.Join(parts, "; ")
}

func writeTwoNodeInventory(path string, kubernetesVersion string, cpNode vmtest.RunningInstalledRuntimeNode, workerNode vmtest.RunningInstalledRuntimeNode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data := `controlPlaneEndpoint: ""
kubernetesVersion: ` + kubernetesVersion + `
nodes:
- name: cp-1
  systemRole: control-plane
  access:
    method: agent
    credentialRef: vsock:` + uint32String(cpNode.VSock.GuestCID) + `:` + uint32String(cpNode.VSock.Port) + `
  kubeadmConfig:
    ref: control-plane
    path: /etc/katl/kubeadm/control-plane/config.yaml
    intent: control-plane
  kubernetesVersion: ` + kubernetesVersion + `
- name: worker-1
  systemRole: worker
  access:
    method: agent
    credentialRef: vsock:` + uint32String(workerNode.VSock.GuestCID) + `:` + uint32String(workerNode.VSock.Port) + `
  kubeadmConfig:
    ref: worker
    path: /etc/katl/kubeadm/worker/config.yaml
    intent: worker
  kubernetesVersion: ` + kubernetesVersion + `
`
	return os.WriteFile(path, []byte(data), 0o644)
}

func writeOperationBackedInventory(path, kubernetesVersion string, kubernetesBundle threeControlPlaneKubernetesPayloadBundle, cpAddress, workerAddress string, enrollments map[string]*agentapi.NodeStatus) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	cp := enrollments["cp-1"]
	worker := enrollments["worker-1"]
	if cp == nil || worker == nil {
		return errors.New("cp-1 and worker-1 enrollment status are required")
	}
	data := `controlPlaneEndpoint: ` + cpAddress + `:6443
kubernetesVersion: ` + kubernetesVersion + `
kubernetesBundle: ` + strconv.Quote(kubernetesBundle.Ref) + `
nodes:
- name: cp-1
  address: ` + cpAddress + `
  systemRole: control-plane
  access:
    method: agent
  kubeadmConfig:
    ref: control-plane
    path: /etc/katl/kubeadm/control-plane/config.yaml
    intent: control-plane
  kubernetesVersion: ` + kubernetesVersion + `
  enrollmentID: ` + strconv.Quote(cp.GetEnrollmentId()) + `
  machineID: ` + strconv.Quote(cp.GetMachineId()) + `
- name: worker-1
  address: ` + workerAddress + `
  systemRole: worker
  access:
    method: agent
  kubeadmConfig:
    ref: worker
    path: /etc/katl/kubeadm/worker/config.yaml
    intent: worker
  kubernetesVersion: ` + kubernetesVersion + `
  enrollmentID: ` + strconv.Quote(worker.GetEnrollmentId()) + `
  machineID: ` + strconv.Quote(worker.GetMachineId()) + `
`
	return os.WriteFile(path, []byte(data), 0o644)
}

func readTwoNodeEnrollments(ctx context.Context, cpAddress, workerAddress string) (map[string]*agentapi.NodeStatus, error) {
	statuses := make(map[string]*agentapi.NodeStatus, 2)
	for _, node := range []struct {
		name    string
		address string
	}{{name: "cp-1", address: cpAddress}, {name: "worker-1", address: workerAddress}} {
		status, err := readAgentNodeStatus(ctx, node.name, node.address)
		if err != nil {
			return nil, fmt.Errorf("read %s status: %w", node.name, err)
		}
		if status.GetInventoryNodeName() != node.name || status.GetEnrollmentId() == "" || status.GetMachineId() == "" || status.GetCurrentGenerationId() == "" {
			return nil, fmt.Errorf("%s returned incomplete or mismatched enrollment status: %+v", node.name, status)
		}
		statuses[node.name] = status
	}
	return statuses, nil
}

func writeTwoNodeWorkstationContext(path string, addresses map[string]string, enrollments map[string]*agentapi.NodeStatus) error {
	var nodes strings.Builder
	for _, node := range []struct {
		name string
		role string
	}{{name: "cp-1", role: "control-plane"}, {name: "worker-1", role: "worker"}} {
		status := enrollments[node.name]
		if status == nil {
			return fmt.Errorf("node %s enrollment status is required", node.name)
		}
		fmt.Fprintf(&nodes, "      - name: %s\n        managementEndpoint: %s\n        systemRole: %s\n        enrollmentID: %s\n        machineID: %s\n", node.name, net.JoinHostPort(addresses[node.name], "9443"), node.role, status.GetEnrollmentId(), status.GetMachineId())
	}
	management, err := vmtestManagementContextYAML()
	if err != nil {
		return err
	}
	data := "currentContext: vmtest\ncontexts:\n  - name: vmtest\n    cluster: two-node\nclusters:\n  - name: two-node\n" + management + "    nodes:\n" + nodes.String()
	return os.WriteFile(path, []byte(data), 0o600)
}

func assertSwappedEnrollmentRefused(t *testing.T, ctx context.Context, katlctl katlctlRunner, runDir, kubernetesVersion string, kubernetesBundle threeControlPlaneKubernetesPayloadBundle, cpAddress, workerAddress string, enrollments map[string]*agentapi.NodeStatus) {
	t.Helper()
	path := filepath.Join(runDir, "swapped-bootstrap-inventory.yaml")
	if err := writeOperationBackedInventory(path, kubernetesVersion, kubernetesBundle, workerAddress, cpAddress, enrollments); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := runKatlctlCommand(t, ctx, katlctl, katlRepoRoot(t), []string{"cluster", "bootstrap", "--inventory", path, "--init-node", "cp-1", "--dry-run"}, &stdout, &stderr)
	if err == nil || !strings.Contains(stderr.String(), "certificate for another node") {
		t.Fatalf("swapped enrollment bootstrap plan error = %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
}

type operationBackedArtifacts struct {
	Inventory            string `json:"inventory"`
	Kubeconfig           string `json:"kubeconfig"`
	KubeconfigMetadata   string `json:"kubeconfigMetadata,omitempty"`
	BootstrapStdout      string `json:"bootstrapStdout"`
	BootstrapStderr      string `json:"bootstrapStderr"`
	KubectlOutput        string `json:"kubectlOutput"`
	BootstrapFixture     bootstrapFixtureInputs
	CNIFixtures          map[string]nodeCNIFixture
	ImageFixtures        map[string][]nodeImageFixture
	KubernetesBundle     threeControlPlaneKubernetesPayloadBundle
	EvidenceDir          string            `json:"evidenceDir"`
	BootSelectionsBefore map[string]string `json:"bootSelectionsBefore,omitempty"`
	BootSelectionsAfter  map[string]string `json:"bootSelectionsAfter,omitempty"`
	OperationRecords     map[string]string `json:"operationRecords,omitempty"`
	OperationJournals    map[string]string `json:"operationJournals,omitempty"`
	GenerationMetadata   map[string]string `json:"generationMetadata,omitempty"`
	NodeStatus           map[string]string `json:"nodeStatus,omitempty"`
}

type operationBackedArtifactManifest struct {
	VMTestRun                string                                    `json:"vmtestRun,omitempty"`
	WorldManifest            string                                    `json:"worldManifest,omitempty"`
	HostCapabilities         string                                    `json:"hostCapabilities,omitempty"`
	ResourceManifest         string                                    `json:"resourceManifest,omitempty"`
	ResourceManifestSHA256   string                                    `json:"resourceManifestSHA256,omitempty"`
	MkosiArtifactIndex       string                                    `json:"mkosiArtifactIndex,omitempty"`
	ControlPlaneRunDir       string                                    `json:"controlPlaneRunDir"`
	WorkerRunDir             string                                    `json:"workerRunDir,omitempty"`
	NodeScenarios            map[string]string                         `json:"nodeScenarios,omitempty"`
	NodeResults              map[string]string                         `json:"nodeResults,omitempty"`
	LaunchCommands           map[string]string                         `json:"launchCommands,omitempty"`
	DomainXMLs               map[string]string                         `json:"domainXMLs,omitempty"`
	InstalledRuntimeInputs   map[string]string                         `json:"installedRuntimeInputs,omitempty"`
	VSockTranscripts         map[string]string                         `json:"vsockTranscripts,omitempty"`
	LibvirtLeases            map[string]string                         `json:"libvirtLeases,omitempty"`
	NodeDomains              map[string]string                         `json:"nodeDomains,omitempty"`
	NodeMACs                 map[string]string                         `json:"nodeMACs,omitempty"`
	NodeIPs                  map[string]string                         `json:"nodeIPs,omitempty"`
	FixtureInputs            map[string]nodeFixtureInput               `json:"fixtureInputs,omitempty"`
	FixtureProducerScenarios map[string]string                         `json:"fixtureProducerScenarios,omitempty"`
	FixtureProducerResults   map[string]string                         `json:"fixtureProducerResults,omitempty"`
	Inventory                string                                    `json:"inventory"`
	Kubeconfig               string                                    `json:"kubeconfig"`
	KubeconfigMetadata       string                                    `json:"kubeconfigMetadata,omitempty"`
	BootstrapStdout          string                                    `json:"bootstrapStdout"`
	BootstrapStderr          string                                    `json:"bootstrapStderr"`
	KubectlOutput            string                                    `json:"kubectlOutput"`
	BootstrapFixture         *bootstrapFixtureInputs                   `json:"bootstrapFixture,omitempty"`
	KubernetesPayloadBundle  *threeControlPlaneKubernetesPayloadBundle `json:"kubernetesPayloadBundle,omitempty"`
	CNIFixtures              map[string]nodeCNIFixture                 `json:"cniFixtures,omitempty"`
	ImageFixtures            map[string][]nodeImageFixture             `json:"imageFixtures,omitempty"`
	EvidenceDir              string                                    `json:"evidenceDir"`
	BootSelectionsBefore     map[string]string                         `json:"bootSelectionsBefore,omitempty"`
	BootSelectionsAfter      map[string]string                         `json:"bootSelectionsAfter,omitempty"`
	OperationRecords         map[string]string                         `json:"operationRecords,omitempty"`
	OperationJournals        map[string]string                         `json:"operationJournals,omitempty"`
	GenerationMetadata       map[string]string                         `json:"generationMetadata,omitempty"`
	NodeStatus               map[string]string                         `json:"nodeStatus,omitempty"`
	KubectlDiagnostics       map[string]string                         `json:"kubectlDiagnostics,omitempty"`
	SerialLogs               map[string]string                         `json:"serialLogs,omitempty"`
	NetworkLeases            string                                    `json:"networkLeases,omitempty"`
	Diagnostics              map[string]string                         `json:"diagnostics,omitempty"`
}

func operationBackedFixtureInputs(inputs operationBackedSmokeInputs) map[string]nodeFixtureInput {
	return map[string]nodeFixtureInput{
		"cp-1":     fixtureInput(inputs.ControlPlaneDisk, inputs.ControlPlaneDiskFormat, inputs.ControlPlaneESP, inputs.ControlPlaneFixture, inputs.ControlPlaneMetadata),
		"worker-1": fixtureInput(inputs.WorkerDisk, inputs.WorkerDiskFormat, inputs.WorkerESP, inputs.WorkerFixture, inputs.WorkerMetadata),
	}
}

func nodeRunDir(nodes []vmtest.RunningInstalledRuntimeNode, name string) string {
	for _, node := range nodes {
		if node.Name == name {
			return node.Result.RunDir
		}
	}
	return ""
}

func writeOperationBackedArtifactManifest(path string, result vmtest.Result, inputs operationBackedSmokeInputs, nodes []vmtest.RunningInstalledRuntimeNode, artifacts operationBackedArtifacts) error {
	var bundle *threeControlPlaneKubernetesPayloadBundle
	if strings.TrimSpace(artifacts.KubernetesBundle.Source) != "" || strings.TrimSpace(artifacts.KubernetesBundle.Ref) != "" {
		value := artifacts.KubernetesBundle
		bundle = &value
	}
	return writeTwoNodeDiagnosticJSON(path, operationBackedArtifactManifest{
		VMTestRun:                inputs.WorldProvenance.VMTestRun,
		WorldManifest:            inputs.WorldProvenance.WorldManifest,
		HostCapabilities:         inputs.WorldProvenance.HostCapabilities,
		ResourceManifest:         inputs.WorldProvenance.ResourceManifest,
		ResourceManifestSHA256:   inputs.WorldProvenance.ResourceManifestSHA256,
		MkosiArtifactIndex:       inputs.WorldProvenance.MkosiArtifactIndex,
		ControlPlaneRunDir:       nodeRunDir(nodes, "cp-1"),
		WorkerRunDir:             nodeRunDir(nodes, "worker-1"),
		NodeScenarios:            nodeScenarioPaths(nodes),
		NodeResults:              nodeResultPaths(nodes),
		LaunchCommands:           launchCommandPaths(nodes),
		DomainXMLs:               domainXMLPaths(nodes),
		InstalledRuntimeInputs:   installedRuntimeInputPaths(nodes),
		VSockTranscripts:         vsockTranscriptPaths(nodes),
		LibvirtLeases:            libvirtLeasePaths(nodes),
		NodeDomains:              nodeDomainNames(nodes),
		NodeMACs:                 nodeMACAddresses(nodes),
		NodeIPs:                  nodeIPAddresses(nodes),
		FixtureInputs:            operationBackedFixtureInputs(inputs),
		FixtureProducerScenarios: inputs.WorldProvenance.FixtureProducerScenarios,
		FixtureProducerResults:   inputs.WorldProvenance.FixtureProducerResults,
		Inventory:                artifacts.Inventory,
		Kubeconfig:               artifacts.Kubeconfig,
		KubeconfigMetadata:       artifacts.KubeconfigMetadata,
		BootstrapStdout:          artifacts.BootstrapStdout,
		BootstrapStderr:          artifacts.BootstrapStderr,
		KubectlOutput:            artifacts.KubectlOutput,
		BootstrapFixture:         artifacts.BootstrapFixture.manifestValue(),
		KubernetesPayloadBundle:  bundle,
		CNIFixtures:              artifacts.CNIFixtures,
		ImageFixtures:            artifacts.ImageFixtures,
		EvidenceDir:              artifacts.EvidenceDir,
		BootSelectionsBefore:     artifacts.BootSelectionsBefore,
		BootSelectionsAfter:      artifacts.BootSelectionsAfter,
		OperationRecords:         artifacts.OperationRecords,
		OperationJournals:        artifacts.OperationJournals,
		GenerationMetadata:       artifacts.GenerationMetadata,
		NodeStatus:               artifacts.NodeStatus,
		KubectlDiagnostics:       kubectlDiagnosticPaths(result.RunDir),
		SerialLogs:               serialLogPaths(nodes),
		NetworkLeases:            inputs.WorldProvenance.NetworkLeaseFile,
		Diagnostics:              diagnosticSummaryPaths(nodes),
	})
}

type twoNodeArtifactManifest struct {
	VMTestRun                string                        `json:"vmtestRun,omitempty"`
	WorldManifest            string                        `json:"worldManifest,omitempty"`
	HostCapabilities         string                        `json:"hostCapabilities,omitempty"`
	ResourceManifest         string                        `json:"resourceManifest,omitempty"`
	ResourceManifestSHA256   string                        `json:"resourceManifestSHA256,omitempty"`
	MkosiArtifactIndex       string                        `json:"mkosiArtifactIndex,omitempty"`
	ControlPlaneRunDir       string                        `json:"controlPlaneRunDir"`
	WorkerRunDir             string                        `json:"workerRunDir"`
	NodeScenarios            map[string]string             `json:"nodeScenarios,omitempty"`
	NodeResults              map[string]string             `json:"nodeResults,omitempty"`
	LaunchCommands           map[string]string             `json:"launchCommands,omitempty"`
	DomainXMLs               map[string]string             `json:"domainXMLs,omitempty"`
	InstalledRuntimeInputs   map[string]string             `json:"installedRuntimeInputs,omitempty"`
	VSockTranscripts         map[string]string             `json:"vsockTranscripts,omitempty"`
	LibvirtLeases            map[string]string             `json:"libvirtLeases,omitempty"`
	NodeDomains              map[string]string             `json:"nodeDomains,omitempty"`
	NodeMACs                 map[string]string             `json:"nodeMACs,omitempty"`
	NodeIPs                  map[string]string             `json:"nodeIPs,omitempty"`
	FixtureInputs            map[string]nodeFixtureInput   `json:"fixtureInputs,omitempty"`
	FixtureProducerScenarios map[string]string             `json:"fixtureProducerScenarios,omitempty"`
	FixtureProducerResults   map[string]string             `json:"fixtureProducerResults,omitempty"`
	Inventory                string                        `json:"inventory"`
	Kubeconfig               string                        `json:"kubeconfig"`
	KubeconfigMetadata       string                        `json:"kubeconfigMetadata,omitempty"`
	BootstrapStdout          string                        `json:"bootstrapStdout"`
	BootstrapStderr          string                        `json:"bootstrapStderr"`
	BootstrapFixture         *bootstrapFixtureInputs       `json:"bootstrapFixture,omitempty"`
	CNIFixtures              map[string]nodeCNIFixture     `json:"cniFixtures,omitempty"`
	ImageFixtures            map[string][]nodeImageFixture `json:"imageFixtures,omitempty"`
	KubectlOutput            string                        `json:"kubectlOutput"`
	KubectlDiagnostics       map[string]string             `json:"kubectlDiagnostics,omitempty"`
	ControlPlaneTranscript   string                        `json:"controlPlaneTranscript"`
	WorkerTranscript         string                        `json:"workerTranscript"`
	SerialLogs               map[string]string             `json:"serialLogs,omitempty"`
	NetworkLeases            string                        `json:"networkLeases,omitempty"`
	Diagnostics              map[string]string             `json:"diagnostics,omitempty"`
}

func writeTwoNodeSmokeArtifactManifest(result vmtest.Result, inputs twoNodeSmokeInputs, transcriptDir string, nodes []vmtest.RunningInstalledRuntimeNode, bootstrapFixture bootstrapFixtureInputs, cniFixtures map[string]nodeCNIFixture, imageFixtures map[string][]nodeImageFixture) error {
	nodeByName := nodeMap(nodes)
	return writeTwoNodeArtifactManifest(filepath.Join(result.ManifestDir, "two-node-artifacts.json"), twoNodeArtifactManifest{
		VMTestRun:                inputs.WorldProvenance.VMTestRun,
		WorldManifest:            inputs.WorldProvenance.WorldManifest,
		HostCapabilities:         inputs.WorldProvenance.HostCapabilities,
		ResourceManifest:         inputs.WorldProvenance.ResourceManifest,
		ResourceManifestSHA256:   inputs.WorldProvenance.ResourceManifestSHA256,
		MkosiArtifactIndex:       inputs.WorldProvenance.MkosiArtifactIndex,
		ControlPlaneRunDir:       nodeByName["cp-1"].Result.RunDir,
		WorkerRunDir:             nodeByName["worker-1"].Result.RunDir,
		NodeScenarios:            nodeScenarioPaths(nodes),
		NodeResults:              nodeResultPaths(nodes),
		LaunchCommands:           launchCommandPaths(nodes),
		DomainXMLs:               domainXMLPaths(nodes),
		InstalledRuntimeInputs:   installedRuntimeInputPaths(nodes),
		VSockTranscripts:         vsockTranscriptPaths(nodes),
		LibvirtLeases:            libvirtLeasePaths(nodes),
		NodeDomains:              nodeDomainNames(nodes),
		NodeMACs:                 nodeMACAddresses(nodes),
		NodeIPs:                  nodeIPAddresses(nodes),
		FixtureInputs:            twoNodeFixtureInputs(inputs.ControlPlaneDisk, inputs.ControlPlaneDiskFormat, inputs.WorkerDisk, inputs.WorkerDiskFormat, inputs.ControlPlaneESP, inputs.WorkerESP, inputs.ControlPlaneFixture, inputs.WorkerFixture, inputs.ControlPlaneMetadata, inputs.WorkerMetadata),
		FixtureProducerScenarios: inputs.WorldProvenance.FixtureProducerScenarios,
		FixtureProducerResults:   inputs.WorldProvenance.FixtureProducerResults,
		Inventory:                filepath.Join(result.ManifestDir, "bootstrap-inventory.yaml"),
		Kubeconfig:               filepath.Join(result.RunDir, "operator-kubeconfig.yaml"),
		KubeconfigMetadata:       filepath.Join(result.RunDir, "operator-kubeconfig-metadata.json"),
		BootstrapStdout:          filepath.Join(result.RunDir, "katlctl-bootstrap.stdout"),
		BootstrapStderr:          filepath.Join(result.RunDir, "katlctl-bootstrap.stderr"),
		BootstrapFixture:         bootstrapFixture.manifestValue(),
		CNIFixtures:              cniFixtures,
		ImageFixtures:            imageFixtures,
		KubectlOutput:            filepath.Join(result.RunDir, "kubectl-get-nodes.txt"),
		KubectlDiagnostics:       kubectlDiagnosticPaths(result.RunDir),
		ControlPlaneTranscript:   twoNodeBootstrapTranscriptPath(transcriptDir, "cp-1"),
		WorkerTranscript:         twoNodeBootstrapTranscriptPath(transcriptDir, "worker-1"),
		SerialLogs:               serialLogPaths(nodes),
		NetworkLeases:            inputs.WorldProvenance.NetworkLeaseFile,
		Diagnostics:              diagnosticSummaryPaths(nodes),
	})
}

type nodeFixtureInput struct {
	Disk            string `json:"disk"`
	DiskFormat      string `json:"diskFormat"`
	ESPArtifacts    string `json:"espArtifacts"`
	FixtureManifest string `json:"fixtureManifest"`
	NodeMetadata    string `json:"nodeMetadata"`
}

type bootstrapFixtureInputs struct {
	Manifests []string `json:"manifests,omitempty"`
	PreWaits  []string `json:"preWaits,omitempty"`
	Waits     []string `json:"waits,omitempty"`
}

type nodeCNIFixture struct {
	Source       string `json:"source"`
	GuestSource  string `json:"guestSource"`
	GuestTarget  string `json:"guestTarget"`
	PodSubnet    string `json:"podSubnet"`
	PodGateway   string `json:"podGateway"`
	PeerSubnet   string `json:"peerSubnet"`
	PeerAddress  string `json:"peerAddress"`
	PluginSource string `json:"pluginSource"`
	PluginTarget string `json:"pluginTarget"`
}

type nodeImageFixture struct {
	Image     string `json:"image"`
	Source    string `json:"source"`
	GuestPath string `json:"guestPath"`
}

func (i bootstrapFixtureInputs) empty() bool {
	return len(i.Manifests) == 0 && len(i.PreWaits) == 0 && len(i.Waits) == 0
}

func (i bootstrapFixtureInputs) manifestValue() *bootstrapFixtureInputs {
	if i.empty() {
		return nil
	}
	return &i
}

func bootstrapFixtureInputsFromEnv() bootstrapFixtureInputs {
	return bootstrapFixtureInputs{
		Manifests: bootstrapManifestInputsFromEnv(),
		Waits:     bootstrapWaitInputsFromEnv(),
	}
}

func bootstrapFixtureInputsForRun(repo string) bootstrapFixtureInputs {
	inputs := usableClusterBootstrapFixtureInputs(repo)
	env := bootstrapFixtureInputsFromEnv()
	inputs.Manifests = append(inputs.Manifests, env.Manifests...)
	inputs.Waits = append(inputs.Waits, env.Waits...)
	return inputs
}

func usableClusterBootstrapFixtureInputs(repo string) bootstrapFixtureInputs {
	root := filepath.Join(repo, "internal", "vmtest", "scenarios", "testdata", "bootstrap")
	return bootstrapFixtureInputs{
		Manifests: []string{
			filepath.Join(root, "cross-node-workload.yaml"),
		},
		PreWaits: []string{
			"nodes-ready",
		},
		Waits: []string{
			"rollout-status:katl-vmtest:deployment/net-server",
			"condition:katl-vmtest:job/net-client:Complete",
		},
	}
}

func stageTwoNodeCNIFixtures(ctx context.Context, repo string, cpNode, workerNode vmtest.RunningInstalledRuntimeNode, cpAddress, workerAddress string) (map[string]nodeCNIFixture, error) {
	source := filepath.Join(repo, "internal", "vmtest", "scenarios", "testdata", "bootstrap", "bridge-cni.conflist")
	fixtures := map[string]nodeCNIFixture{}
	cp, err := stageNodeCNIFixture(ctx, cpNode, source, "10.244.0.0/24", "10.244.0.1", "10.244.1.0/24", workerAddress)
	if err != nil {
		return nil, fmt.Errorf("stage cp-1 CNI: %w", err)
	}
	worker, err := stageNodeCNIFixture(ctx, workerNode, source, "10.244.1.0/24", "10.244.1.1", "10.244.0.0/24", cpAddress)
	if err != nil {
		return nil, fmt.Errorf("stage worker-1 CNI: %w", err)
	}
	fixtures["cp-1"] = cp
	fixtures["worker-1"] = worker
	return fixtures, nil
}

func stageNodeCNIFixture(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, source, podSubnet, podGateway, peerSubnet, peerAddress string) (nodeCNIFixture, error) {
	data, err := os.ReadFile(source)
	if err != nil {
		return nodeCNIFixture{}, err
	}
	text := strings.ReplaceAll(string(data), "__POD_SUBNET__", podSubnet)
	text = strings.ReplaceAll(text, "__POD_GATEWAY__", podGateway)
	data = []byte(text)
	fixture := nodeCNIFixture{
		Source:       source,
		GuestSource:  "/var/lib/katl/test-artifacts/bootstrap-cni/source/10-katl-vmtest-bridge.conflist",
		GuestTarget:  "/var/lib/katl/kubernetes/cni/net.d/10-katl-vmtest-bridge.conflist",
		PodSubnet:    podSubnet,
		PodGateway:   podGateway,
		PeerSubnet:   peerSubnet,
		PeerAddress:  peerAddress,
		PluginSource: "/usr/libexec/cni",
		PluginTarget: "/var/lib/katl/kubernetes/cni/bin",
	}
	if err := writeNodeFile(ctx, node, fixture.GuestSource, data, 0o644, false); err != nil {
		return nodeCNIFixture{}, err
	}
	for _, plugin := range []string{"bridge", "host-local", "portmap", "loopback"} {
		argv := []string{"install", "-D", "-m", "0755", filepath.Join(fixture.PluginSource, plugin), filepath.Join(fixture.PluginTarget, plugin)}
		if result, err := runNodeCommand(ctx, node, argv, 32<<10); err != nil {
			return nodeCNIFixture{}, fmt.Errorf("install CNI plugin %s: %w", plugin, err)
		} else if result.ExitStatus != 0 {
			return nodeCNIFixture{}, fmt.Errorf("%s exited %d: %s", strings.Join(argv, " "), result.ExitStatus, strings.TrimSpace(string(result.Stderr)))
		}
	}
	if result, err := runNodeCommand(ctx, node, []string{"install", "-D", "-m", "0644", fixture.GuestSource, fixture.GuestTarget}, 32<<10); err != nil {
		return nodeCNIFixture{}, err
	} else if result.ExitStatus != 0 {
		return nodeCNIFixture{}, fmt.Errorf("install CNI config exited %d: %s", result.ExitStatus, strings.TrimSpace(string(result.Stderr)))
	}
	if err := activateNodeCNIFixture(ctx, node, fixture); err != nil {
		return nodeCNIFixture{}, err
	}

	// Image fixtures are imported before kubeadm starts the node runtime.
	result, err := runNodeCommand(ctx, node, []string{"systemctl", "start", "containerd.service"}, 32<<10)
	if err != nil {
		return nodeCNIFixture{}, fmt.Errorf("start containerd for image fixtures: %w", err)
	}
	if result.ExitStatus != 0 {
		return nodeCNIFixture{}, fmt.Errorf("start containerd for image fixtures: %s", commandErrorDetail(result))
	}
	return fixture, nil
}

func activateNodeCNIFixture(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, fixture nodeCNIFixture) error {
	// Networkd removes foreign routes while configuring the link after boot.
	if result, err := runNodeCommand(ctx, node, []string{"systemctl", "start", "systemd-networkd-wait-online.service"}, 32<<10); err != nil {
		return err
	} else if result.ExitStatus != 0 {
		return fmt.Errorf("wait for node network: %s", commandErrorDetail(result))
	}

	if result, err := runNodeCommand(ctx, node, []string{"sysctl", "-w", "net.ipv4.ip_forward=1"}, 32<<10); err != nil {
		return err
	} else if result.ExitStatus != 0 {
		return fmt.Errorf("enable IPv4 forwarding: %s", commandErrorDetail(result))
	}
	route := []string{"ip", "route", "replace", fixture.PeerSubnet, "via", fixture.PeerAddress}
	_, err := vmtest.AwaitState(ctx, time.Minute, time.Second, func(ctx context.Context) (struct{}, bool, error) {
		result, err := runNodeCommand(ctx, node, route, 32<<10)
		if err != nil {
			return struct{}{}, false, err
		}
		if result.ExitStatus != 0 {
			return struct{}{}, false, fmt.Errorf("%s: %s", strings.Join(route, " "), commandErrorDetail(result))
		}
		return struct{}{}, true, nil
	})
	return err
}

type kubernetesImageCacheManifest struct {
	KubernetesVersion string   `json:"kubernetesVersion"`
	Images            []string `json:"images"`
	ArchiveSHA256     string   `json:"archiveSHA256"`
	ArchiveSize       int64    `json:"archiveSize"`
}

func stageKubernetesImageFixtures(ctx context.Context, repo, kubernetesVersion string, nodes ...vmtest.RunningInstalledRuntimeNode) (map[string][]nodeImageFixture, error) {
	fixture, err := ensureKubernetesImageFixture(ctx, repo, kubernetesVersion)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(fixture.Source)
	if err != nil {
		return nil, fmt.Errorf("read Kubernetes image fixture %s: %w", fixture.Source, err)
	}
	staged := map[string][]nodeImageFixture{}
	for _, node := range nodes {
		nodeFixture := fixture
		nodeFixture.GuestPath = filepath.Join("/var/lib/katl/test-artifacts/bootstrap-images", filepath.Base(fixture.Source))
		if err := importNodeImageArchive(ctx, node, nodeFixture.GuestPath, data, 0o644); err != nil {
			return nil, fmt.Errorf("stage Kubernetes %s image fixture on %s: %w", kubernetesVersion, node.Name, err)
		}
		if err := writeNodeFile(ctx, node, nodeFixture.GuestPath, nil, 0o644, true); err != nil {
			return nil, fmt.Errorf("truncate imported Kubernetes image fixture on %s: %w", node.Name, err)
		}
		staged[node.Name] = append(staged[node.Name], nodeFixture)
	}
	return staged, nil
}

func ensureKubernetesImageFixture(ctx context.Context, repo, kubernetesVersion string) (nodeImageFixture, error) {
	images, err := kubernetesImageReferences(ctx, repo, kubernetesVersion)
	if err != nil {
		return nodeImageFixture{}, err
	}
	cacheDir := filepath.Join(repo, "_build", "vmtest", "kubernetes-images", strings.TrimPrefix(kubernetesVersion, "v"))
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nodeImageFixture{}, err
	}
	lock, err := os.OpenFile(filepath.Join(cacheDir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nodeImageFixture{}, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return nodeImageFixture{}, fmt.Errorf("lock Kubernetes image fixture cache: %w", err)
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()

	archivePath := filepath.Join(cacheDir, "kubernetes-images.oci.tar")
	manifestPath := filepath.Join(cacheDir, "manifest.json")
	if valid, err := validKubernetesImageFixture(archivePath, manifestPath, kubernetesVersion, images); err != nil {
		return nodeImageFixture{}, err
	} else if !valid {
		if err := buildKubernetesImageFixture(ctx, repo, archivePath, manifestPath, kubernetesVersion, images); err != nil {
			return nodeImageFixture{}, err
		}
	}
	return nodeImageFixture{Image: "kubeadm-required-images:" + kubernetesVersion, Source: archivePath}, nil
}

func kubernetesImageReferences(ctx context.Context, repo, version string) ([]string, error) {
	buildDir, err := vmtest.MkosiDir(repo)
	if err != nil {
		return nil, err
	}
	paths, err := filepath.Glob(filepath.Join(buildDir, "katl-kubernetes*.raw.json"))
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		metadata, err := artifact.ReadLocal(path)
		if err != nil || metadata.PayloadVersion != version {
			continue
		}
		image := strings.TrimSuffix(path, ".json")
		if err := metadata.VerifyFile(image); err != nil {
			return nil, err
		}
		directory, err := os.MkdirTemp("", "katl-kubeadm-images-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(directory)
		root := filepath.Join(directory, "root")
		if err := sysextimage.Extract(ctx, image, root); err != nil {
			return nil, fmt.Errorf("read %s sysext: %w", version, err)
		}
		return kubeadmImageReferences(ctx, filepath.Join(root, "usr/bin/kubeadm"), version)
	}
	return nil, fmt.Errorf("no local Kubernetes sysext supplies kubeadm %s; build the source and target artifacts for this VM journey", version)
}

func kubeadmImageReferences(ctx context.Context, kubeadm, version string) ([]string, error) {
	command := exec.CommandContext(ctx, kubeadm, "config", "images", "list", "--kubernetes-version", version)
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("query kubeadm %s images: %w", version, err)
	}
	images := strings.Fields(string(output))
	if len(images) == 0 {
		return nil, fmt.Errorf("kubeadm %s returned no images", version)
	}
	return images, nil
}

func validKubernetesImageFixture(archivePath, manifestPath, kubernetesVersion string, images []string) (bool, error) {
	data, err := os.ReadFile(manifestPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var manifest kubernetesImageCacheManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return false, nil
	}
	if manifest.KubernetesVersion != kubernetesVersion || strings.Join(manifest.Images, "\n") != strings.Join(images, "\n") {
		return false, nil
	}
	info, err := os.Stat(archivePath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Size() == 0 || info.Size() != manifest.ArchiveSize {
		return false, nil
	}
	digest, err := fileSHA256Hex(archivePath)
	if err != nil {
		return false, err
	}
	return digest == manifest.ArchiveSHA256, nil
}

func buildKubernetesImageFixture(ctx context.Context, repo, archivePath, manifestPath, kubernetesVersion string, images []string) error {
	work, err := os.MkdirTemp(filepath.Dir(archivePath), ".oci-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	layout := filepath.Join(work, "layout")
	policy := filepath.Join(repo, "containers-policy.json")
	for _, image := range images {
		// Keep the full kubeadm reference on each descriptor so ctr imports
		// the image under the name the guest will request.
		cmd := exec.CommandContext(ctx, "skopeo", "--policy", policy, "--override-os", "linux", "--override-arch", "amd64",
			"copy", "--quiet", "--src-no-creds", "--retry-times", "3", "docker://"+image, "oci:"+layout+":"+image)
		if output, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("cache Kubernetes image %s: %w\n%s", image, err, output)
		}
	}
	temporaryArchive := filepath.Join(work, "images.tar")
	cmd := exec.CommandContext(ctx, "tar", "-C", layout, "-cf", temporaryArchive, "oci-layout", "index.json", "blobs")
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("save Kubernetes %s image fixture: %w\n%s", kubernetesVersion, err, output)
	}
	if err := os.Chmod(temporaryArchive, 0o644); err != nil {
		return err
	}
	info, err := os.Stat(temporaryArchive)
	if err != nil {
		return err
	}
	digest, err := fileSHA256Hex(temporaryArchive)
	if err != nil {
		return err
	}
	if err := os.Rename(temporaryArchive, archivePath); err != nil {
		return err
	}
	manifest := kubernetesImageCacheManifest{
		KubernetesVersion: kubernetesVersion,
		Images:            images,
		ArchiveSHA256:     digest,
		ArchiveSize:       info.Size(),
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	temporaryManifest := filepath.Join(work, "manifest.json")
	if err := os.WriteFile(temporaryManifest, data, 0o644); err != nil {
		return err
	}
	return os.Rename(temporaryManifest, manifestPath)
}

func fileSHA256Hex(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func mergeNodeImageFixtures(target, source map[string][]nodeImageFixture) {
	for node, fixtures := range source {
		target[node] = append(target[node], fixtures...)
	}
}

func stageTwoNodeImageFixtures(ctx context.Context, repo, workDir string, nodes ...vmtest.RunningInstalledRuntimeNode) (map[string][]nodeImageFixture, error) {
	fixtures, err := buildBootstrapImageFixtures(ctx, repo, filepath.Join(workDir, "bootstrap-images"))
	if err != nil {
		return nil, err
	}
	staged := map[string][]nodeImageFixture{}
	for _, node := range nodes {
		for _, fixture := range fixtures {
			data, err := os.ReadFile(fixture.Source)
			if err != nil {
				return nil, fmt.Errorf("read image fixture %s: %w", fixture.Source, err)
			}
			nodeFixture := fixture
			nodeFixture.GuestPath = filepath.Join("/var/lib/katl/test-artifacts/bootstrap-images", filepath.Base(fixture.Source))
			if err := importNodeImageArchive(ctx, node, nodeFixture.GuestPath, data, 0o644); err != nil {
				return nil, fmt.Errorf("stage %s image fixture on %s: %w", fixture.Image, node.Name, err)
			}
			staged[node.Name] = append(staged[node.Name], nodeFixture)
		}
	}
	return staged, nil
}

func buildBootstrapImageFixtures(ctx context.Context, repo, workDir string) ([]nodeImageFixture, error) {
	specs := []struct {
		image      string
		pkg        string
		binaryName string
		entrypoint string
		archive    string
	}{
		{
			image:      "localhost/katl-vmtest/net-server:latest",
			pkg:        "./internal/vmtest/testcmd/net-server",
			binaryName: "net-server",
			entrypoint: "/net-server",
			archive:    "net-server.tar",
		},
		{
			image:      "localhost/katl-vmtest/net-client:latest",
			pkg:        "./internal/vmtest/testcmd/net-client",
			binaryName: "net-client",
			entrypoint: "/net-client",
			archive:    "net-client.tar",
		},
		{
			image:      "localhost/katl-vmtest/gateway-proxy:latest",
			pkg:        "./internal/vmtest/testcmd/gateway-proxy",
			binaryName: "gateway-proxy",
			entrypoint: "/gateway-proxy",
			archive:    "gateway-proxy.tar",
		},
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, err
	}
	fixtures := make([]nodeImageFixture, 0, len(specs))
	for _, spec := range specs {
		binaryPath := filepath.Join(workDir, spec.binaryName)
		cmd := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-trimpath", "-ldflags", "-s -w", "-o", binaryPath, spec.pkg)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
		output, err := cmd.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("build %s fixture binary: %w\n%s", spec.binaryName, err, output)
		}
		archivePath := filepath.Join(workDir, spec.archive)
		if err := vmtest.WriteDockerArchive(archivePath, spec.image, binaryPath, spec.entrypoint); err != nil {
			return nil, fmt.Errorf("write %s image archive: %w", spec.image, err)
		}
		fixtures = append(fixtures, nodeImageFixture{
			Image:  spec.image,
			Source: archivePath,
		})
	}
	return fixtures, nil
}

func stageBootstrapFixtureInputs(manifestDir string, inputs bootstrapFixtureInputs) (bootstrapFixtureInputs, error) {
	if inputs.empty() {
		return inputs, nil
	}
	dir := filepath.Join(manifestDir, "bootstrap-fixtures")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return bootstrapFixtureInputs{}, err
	}
	staged := bootstrapFixtureInputs{
		PreWaits: append([]string(nil), inputs.PreWaits...),
		Waits:    append([]string(nil), inputs.Waits...),
	}
	for index, source := range inputs.Manifests {
		source = strings.TrimSpace(source)
		if source == "" {
			continue
		}
		data, err := os.ReadFile(source)
		if err != nil {
			return bootstrapFixtureInputs{}, fmt.Errorf("read bootstrap fixture %s: %w", source, err)
		}
		target := filepath.Join(dir, fmt.Sprintf("%02d-%s", index+1, filepath.Base(source)))
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return bootstrapFixtureInputs{}, fmt.Errorf("stage bootstrap fixture %s: %w", source, err)
		}
		staged.Manifests = append(staged.Manifests, target)
	}
	return staged, nil
}

func bootstrapManifestInputsFromEnv() []string {
	return compactStrings(append(splitPathList(os.Getenv("KATL_BOOTSTRAP_MANIFESTS")), os.Getenv("KATL_BOOTSTRAP_MANIFEST")))
}

func bootstrapWaitInputsFromEnv() []string {
	return compactStrings(append(splitLines(os.Getenv("KATL_BOOTSTRAP_WAITS")), os.Getenv("KATL_BOOTSTRAP_WAIT")))
}

func appendBootstrapFixtureArgs(args []string, inputs bootstrapFixtureInputs) []string {
	for _, manifest := range inputs.Manifests {
		args = append(args, "--bootstrap-manifest", manifest)
	}
	for _, wait := range inputs.PreWaits {
		args = append(args, "--bootstrap-pre-wait", wait)
	}
	for _, wait := range inputs.Waits {
		args = append(args, "--bootstrap-wait", wait)
	}
	return args
}

func splitPathList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return filepath.SplitList(value)
}

func splitLines(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return strings.Split(value, "\n")
}

func compactStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		out = append(out, value)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func writeTwoNodeArtifactManifest(path string, manifest twoNodeArtifactManifest) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

func twoNodeFixtureInputs(cpDisk, cpFormat, workerDisk, workerFormat, cpESP, workerESP, cpFixture, workerFixture, cpMetadata, workerMetadata string) map[string]nodeFixtureInput {
	return map[string]nodeFixtureInput{
		"cp-1":     fixtureInput(cpDisk, cpFormat, cpESP, cpFixture, cpMetadata),
		"worker-1": fixtureInput(workerDisk, workerFormat, workerESP, workerFixture, workerMetadata),
	}
}

func fixtureInput(disk, format, esp, fixture, metadata string) nodeFixtureInput {
	return nodeFixtureInput{
		Disk:            disk,
		DiskFormat:      firstString(format, string(vmtest.DiskRaw)),
		ESPArtifacts:    esp,
		FixtureManifest: fixture,
		NodeMetadata:    metadata,
	}
}

func assertBootstrapPhases(t *testing.T, output string) {
	t.Helper()
	for _, want := range []string{
		"katlctl cluster bootstrap init-node=cp-1",
		"phase=kubeadm-init node=cp-1 status=passed",
		"phase=worker-join node=worker-1 status=passed",
		"phase=worker-ready node=worker-1 status=passed",
		"phase=user-bootstrap status=passed",
		"phase=kubeconfig status=passed",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("katlctl output missing %q:\n%s", want, output)
		}
	}
	for _, forbidden := range []string{
		"phase=kubeadm-init node=worker-1",
		"phase=worker-join node=cp-1",
	} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("katlctl output contains forbidden phase %q:\n%s", forbidden, output)
		}
	}
}

func assertOperationBackedNodeBootstrapPhases(t *testing.T, output string) {
	t.Helper()
	for _, want := range []string{
		"katlctl cluster bootstrap init-node=cp-1",
		"phase=bootstrap-init node=cp-1 status=passed",
		"phase=worker-join node=worker-1 status=passed",
		"phase=kubeconfig status=passed",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("katlctl output missing %q:\n%s", want, output)
		}
	}
	for _, forbidden := range []string{
		"--vmtest-transcript-dir",
		"phase=bootstrap-init node=worker-1",
		"phase=worker-join node=cp-1",
		"phase=control-plane-join",
	} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("katlctl output contains forbidden operation-backed bootstrap text %q:\n%s", forbidden, output)
		}
	}
}

func bootstrapCommandError(err error, output string) error {
	if err != nil {
		return err
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "phase=") && strings.Contains(line, " status=failed") {
			return fmt.Errorf("katlctl reported failed bootstrap phase: %s", line)
		}
	}
	return nil
}

func assertOperatorSSH(ctx context.Context, privateKey, address string) error {
	privateKey = strings.TrimSpace(privateKey)
	address = strings.TrimSpace(address)
	if privateKey == "" || address == "" {
		return fmt.Errorf("SSH private key and node address are required")
	}
	_, err := vmtest.AwaitState(ctx, 2*time.Minute, time.Second, func(ctx context.Context) (struct{}, bool, error) {
		command := exec.CommandContext(
			ctx, "ssh",
			"-o", "BatchMode=yes",
			"-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=no",
			"-o", "UserKnownHostsFile=/dev/null",
			"-o", "ConnectTimeout=5",
			"-i", privateKey,
			"root@"+address,
			"test \"$(id -u)\" = 0 && "+
				"test -r /etc/ssh/authorized_keys/root && test ! -w /etc/ssh/authorized_keys/root && "+
				"grep -Fxq 'runtime-endpoint: unix:///run/containerd/containerd.sock' /etc/crictl.yaml && "+
				"journalctl --list-boots --quiet >/dev/null && "+
				"systemctl is-active --quiet katlc-agent.service",
		)
		output, err := command.CombinedOutput()
		if err != nil {
			return struct{}{}, false, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
		}
		return struct{}{}, true, nil
	})
	if err != nil {
		return fmt.Errorf("SSH login failed: %w", err)
	}
	return nil
}

func assertControlPlaneDashboard(ctx context.Context, privateKey, address, version string) error {
	privateKey = strings.TrimSpace(privateKey)
	address = strings.TrimSpace(address)
	if privateKey == "" || address == "" {
		return fmt.Errorf("SSH private key and control-plane address are required")
	}
	want := []string{"State:Controlplanehealthy", "/2nodesready", "APIserver:" + version + "(Healthy)", "Controller:" + version + "(Running)", "Scheduler:" + version + "(Running)"}
	_, err := vmtest.AwaitState(ctx, time.Minute, time.Second, func(ctx context.Context) (struct{}, bool, error) {
		command := exec.CommandContext(
			ctx, "ssh",
			"-o", "BatchMode=yes",
			"-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=no",
			"-o", "UserKnownHostsFile=/dev/null",
			"-o", "ConnectTimeout=5",
			"-i", privateKey,
			"root@"+address,
			"cat /run/katl/console/rendered.txt",
		)
		output, err := command.CombinedOutput()
		if err != nil {
			return struct{}{}, false, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
		}
		for _, text := range want {
			if !consoletest.Contains(string(output), text) {
				return struct{}{}, false, fmt.Errorf("missing dashboard observation %q: %s", text, strings.TrimSpace(string(output)))
			}
		}
		return struct{}{}, true, nil
	})
	if err != nil {
		return fmt.Errorf("dashboard did not report healthy control-plane containers: %w", err)
	}
	return nil
}

func readNodeFileWithRetry(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, path string, maxBytes uint32, timeout time.Duration) ([]byte, error) {
	return vmtest.AwaitState(ctx, timeout, 250*time.Millisecond, func(ctx context.Context) ([]byte, bool, error) {
		data, err := readNodeFile(ctx, node, path, maxBytes)
		return data, err == nil, err
	})
}

func readNodeFile(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, path string, maxBytes uint32) ([]byte, error) {
	result, err := withDirectAgent(ctx, node, 10*time.Second, func(opCtx context.Context, client *vmtest.AgentClient) (*vmtestpb.FileResult, error) {
		return client.ReadFile(opCtx, &vmtestpb.ReadFileRequest{
			Path:      path,
			MaxBytes:  maxBytes,
			Sensitive: true,
		})
	})
	if err != nil {
		return nil, err
	}
	if result.Truncated {
		return nil, fmt.Errorf("guest file %s exceeded %d bytes", path, maxBytes)
	}
	return result.Content, nil
}

func writeNodeFile(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, path string, content []byte, mode uint32, sensitive bool) error {
	_, err := withDirectAgent(ctx, node, 10*time.Second, func(opCtx context.Context, client *vmtest.AgentClient) (*vmtestpb.WriteFileResult, error) {
		return client.WriteFile(opCtx, &vmtestpb.WriteFileRequest{
			Path:      path,
			Content:   content,
			Mode:      mode,
			Sensitive: sensitive,
		})
	})
	return err
}

var dialNodeAgent = vmtest.DialAgent

func withDirectAgent[T any](ctx context.Context, node vmtest.RunningInstalledRuntimeNode, timeout time.Duration, op func(context.Context, *vmtest.AgentClient) (T, error)) (T, error) {
	var zero T
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		opCtx, cancel := context.WithTimeout(ctx, timeout)
		client, err := dialNodeAgent(opCtx, node.VSock.GuestCID, node.VSock.Port, node.Result.Artifacts.VSockTranscript)
		if err != nil {
			cancel()
			lastErr = err
		} else {
			result, err := op(opCtx, client)
			_ = client.Close()
			cancel()
			// Once dispatched, a lost response is uncertainty. Only connection
			// establishment can retry; commands and writes must never replay.
			return result, err
		}
		if attempt == 2 || !transientAgentTransportError(lastErr) {
			return zero, lastErr
		}
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return zero, lastErr
}

func writeNodeFileChunked(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, path string, content []byte, mode uint32) error {
	const chunkSize = 512 << 10
	for offset := 0; offset < len(content); offset += chunkSize {
		end := offset + chunkSize
		if end > len(content) {
			end = len(content)
		}
		_, err := withDirectAgent(ctx, node, 10*time.Second, func(opCtx context.Context, client *vmtest.AgentClient) (*vmtestpb.WriteFileResult, error) {
			return client.WriteFile(opCtx, &vmtestpb.WriteFileRequest{
				Path:      path,
				Content:   content[offset:end],
				Mode:      mode,
				Sensitive: true,
				Offset:    uint64(offset),
				Truncate:  offset == 0,
			})
		})
		if err != nil {
			return fmt.Errorf("write chunk %d: %w", offset/chunkSize, err)
		}
	}
	if len(content) == 0 {
		return writeNodeFile(ctx, node, path, nil, mode, true)
	}
	return nil
}

// minImageImportRate is the slowest containerd image import, in bytes per
// second, that a healthy guest sustains. ctr copies the archive into the
// content store and unpacks every layer, so the import's duration grows with
// the archive; the Kubernetes image fixture alone is about 440 MB.
const minImageImportRate = 4 << 20

// importNodeImageArchive writes an image archive to path on the node and
// imports it into containerd's k8s.io namespace. The import's deadline adds
// the archive's size at minImageImportRate to the probe deadline, so it still
// stops a hung agent without cutting off a large import.
func importNodeImageArchive(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, path string, archive []byte, mode uint32) error {
	if err := writeNodeFileChunked(ctx, node, path, archive, mode); err != nil {
		return err
	}

	timeout := nodeCommandTimeout + time.Duration(len(archive))*time.Second/minImageImportRate
	result, err := runNodeCommandWithin(ctx, node, timeout, []string{"ctr", "-n", "k8s.io", "images", "import", path}, 128<<10)
	if err == nil && result.ExitStatus != 0 {
		err = commandErrorDetail(result)
	}
	if err != nil {
		return fmt.Errorf("import %s: %w", path, err)
	}
	return nil
}

// nodeCommandTimeout bounds a guest command whose work does not grow with
// its input.
const nodeCommandTimeout = 30 * time.Second

func runNodeCommand(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, argv []string, stdoutLimit uint32) (*vmtestpb.CommandResult, error) {
	return runNodeCommandWithin(ctx, node, nodeCommandTimeout, argv, stdoutLimit)
}

// runNodeCommandWithin runs argv on the node; the agent stops the command when
// timeout expires.
func runNodeCommandWithin(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, timeout time.Duration, argv []string, stdoutLimit uint32) (*vmtestpb.CommandResult, error) {
	return withDirectAgent(ctx, node, timeout, func(opCtx context.Context, client *vmtest.AgentClient) (*vmtestpb.CommandResult, error) {
		return client.RunCommand(opCtx, &vmtestpb.RunCommandRequest{
			Argv:        argv,
			StdoutLimit: stdoutLimit,
			StderrLimit: 32 << 10,
		})
	})
}

func waitForKatlcAgentTCP(ctx context.Context, nodeName, address string, timeout time.Duration) error {
	if strings.TrimSpace(address) == "" {
		return fmt.Errorf("%s has no node address", nodeName)
	}
	parsed, err := netip.ParseAddr(strings.TrimSpace(address))
	if err != nil {
		return fmt.Errorf("%s node address: %w", nodeName, err)
	}
	return vmtest.WaitManagementEndpoint(ctx, nodeName, netip.AddrPortFrom(parsed, 9443), timeout)
}

func liveNodeIPv4Address(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, fallback string) (string, error) {
	result, err := runNodeCommand(ctx, node, []string{"ip", "-4", "-o", "addr", "show", "scope", "global"}, 16<<10)
	if err != nil {
		if strings.TrimSpace(fallback) != "" {
			return strings.TrimSpace(fallback), nil
		}
		return "", err
	}
	if result.ExitStatus != 0 {
		if strings.TrimSpace(fallback) != "" {
			return strings.TrimSpace(fallback), nil
		}
		return "", commandErrorDetail(result)
	}
	address, err := parseIPAddrShowIPv4(result.Stdout)
	if err != nil {
		if strings.TrimSpace(fallback) != "" {
			return strings.TrimSpace(fallback), nil
		}
		return "", err
	}
	return address, nil
}

func parseIPAddrShowIPv4(output []byte) (string, error) {
	for _, field := range strings.Fields(string(output)) {
		if !strings.Contains(field, "/") {
			continue
		}
		address, _, ok := strings.Cut(field, "/")
		if !ok || net.ParseIP(address).To4() == nil {
			continue
		}
		return address, nil
	}
	return "", fmt.Errorf("no global IPv4 address found")
}

func commandErrorDetail(result *vmtestpb.CommandResult) error {
	if result == nil {
		return errors.New("command failed without a result")
	}
	return fmt.Errorf("exit=%d stdout=%q stderr=%q", result.GetExitStatus(), result.GetStdout(), result.GetStderr())
}

func assertGeneration0Selection(t *testing.T, data []byte) {
	t.Helper()
	selection, err := decodeBootSelection(data)
	if err != nil {
		t.Fatalf("decode initial boot selection: %v", err)
	}
	if selection.DefaultGenerationID != "0" ||
		selection.TargetBootGenerationID != "" ||
		selection.TrialGenerationID != "" ||
		selection.PendingHealthValidation {
		t.Fatalf("initial boot selection = %#v, want generation 0 persistent default with no pending transaction", selection)
	}
	if selection.PersistentDefaultPromotion != "" && selection.PersistentDefaultPromotion != generation.DefaultPromotionDone {
		t.Fatalf("initial default promotion = %q, want empty or promoted", selection.PersistentDefaultPromotion)
	}
}

func collectOperationEvidence(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, evidenceDir, expectedKind string, earlierIDs ...string) (string, operation.OperationRecord, error) {
	return collectOperationEvidenceForRollout(ctx, node, evidenceDir, expectedKind, "", earlierIDs...)
}

func collectOperationEvidenceForRollout(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, evidenceDir, expectedKind, expectedRolloutID string, earlierIDs ...string) (string, operation.OperationRecord, error) {
	if err := os.MkdirAll(evidenceDir, 0o755); err != nil {
		return "", operation.OperationRecord{}, err
	}
	result, err := runNodeCommand(ctx, node, []string{"find", "/var/lib/katl/operations", "-name", "record.json", "-print"}, 64<<10)
	if err != nil {
		return "", operation.OperationRecord{}, err
	}
	if result.ExitStatus != 0 {
		return "", operation.OperationRecord{}, fmt.Errorf("find operation records exited %d: %s", result.ExitStatus, strings.TrimSpace(string(result.Stderr)))
	}
	var selectedPath string
	var selected operation.OperationRecord
	var found []string
	for _, path := range strings.Fields(string(result.Stdout)) {
		data, err := readOperationSnapshot(ctx, node, path)
		if err != nil {
			return "", operation.OperationRecord{}, err
		}
		record, err := decodeOperationRecord(data)
		if err != nil {
			return "", operation.OperationRecord{}, fmt.Errorf("decode %s: %w", path, err)
		}
		found = append(found, record.OperationID+"="+record.OperationKind)
		if err := os.WriteFile(filepath.Join(evidenceDir, "operation-record-"+firstString(record.OperationID, filepath.Base(filepath.Dir(path)))+".json"), data, 0o600); err != nil {
			return "", operation.OperationRecord{}, err
		}
		if record.OperationKind != expectedKind || slices.Contains(earlierIDs, record.OperationID) || expectedRolloutID != "" && (record.KubeadmControlPlaneConfig == nil || record.KubeadmControlPlaneConfig.RolloutID != expectedRolloutID) {
			continue
		}
		if selectedPath != "" {
			return "", operation.OperationRecord{}, fmt.Errorf("multiple %s records found: %s and %s", expectedKind, selectedPath, path)
		}
		selectedPath = path
		selected = record
	}
	if selectedPath == "" {
		qualifier := ""
		if expectedRolloutID != "" {
			qualifier = " for rollout " + expectedRolloutID
		}
		return "", operation.OperationRecord{}, fmt.Errorf("%s operation record%s not found; found records: %s", expectedKind, qualifier, strings.Join(found, ", "))
	}
	hostRecord := filepath.Join(evidenceDir, expectedKind+"-record.json")
	data, err := readOperationSnapshot(ctx, node, selectedPath)
	if err != nil {
		return "", operation.OperationRecord{}, err
	}
	if err := os.WriteFile(hostRecord, data, 0o600); err != nil {
		return "", operation.OperationRecord{}, err
	}
	selected, err = decodeOperationRecord(data)
	if err != nil {
		return "", operation.OperationRecord{}, fmt.Errorf("decode selected operation record: %w", err)
	}
	if err := collectOperationJournalEvidence(ctx, node, evidenceDir, selected.OperationID); err != nil {
		return "", operation.OperationRecord{}, err
	}
	if err := collectOperationDiagnosticArtifacts(ctx, node, evidenceDir, selected); err != nil {
		return "", operation.OperationRecord{}, err
	}
	return hostRecord, selected, nil
}

func collectOperationBackedFailureEvidence(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, evidenceDir, expectedKind string) {
	hostRecord, record, err := collectOperationEvidence(ctx, node, evidenceDir, expectedKind)
	if err != nil {
		_ = os.WriteFile(filepath.Join(evidenceDir, "operation-evidence-error.txt"), []byte(err.Error()+"\n"), 0o644)
		return
	}
	if record.CandidateGenerationID != "" {
		_, _, _ = collectGenerationEvidence(ctx, node, evidenceDir, record.CandidateGenerationID)
	}
	_, _, _ = collectBootSelectionEvidence(ctx, node, evidenceDir)
	_ = os.WriteFile(filepath.Join(evidenceDir, "failure-evidence-manifest.txt"), []byte(hostRecord+"\n"), 0o644)
}

func readOperationSnapshot(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, recordPath string) ([]byte, error) {
	return vmtest.AwaitOperationSnapshot(ctx, recordPath,
		func(ctx context.Context, journalDir string) ([]string, error) {
			result, err := runNodeCommand(ctx, node, []string{"find", journalDir, "-type", "f", "-name", "*.json"}, 256<<10)
			if err != nil {
				return nil, err
			}
			if result.ExitStatus != 0 {
				return nil, fmt.Errorf("find operation journal exited %d: %s", result.ExitStatus, strings.TrimSpace(string(result.Stderr)))
			}
			return strings.Fields(string(result.Stdout)), nil
		},
		func(ctx context.Context, path string) ([]byte, error) {
			return readNodeFile(ctx, node, path, 2<<20)
		})
}

func decodeOperationRecord(data []byte) (operation.OperationRecord, error) {
	if envelope, err := persistedrecord.DecodeEnvelope(data); err == nil {
		snapshot, err := persistedrecord.DecodePayload[operation.Snapshot](envelope)
		if err != nil {
			return operation.OperationRecord{}, err
		}
		return snapshot.Record, nil
	}
	var record operation.OperationRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return operation.OperationRecord{}, err
	}
	if record.Kind == operation.RecordKind {
		return record, nil
	}
	var snapshot struct {
		Record operation.OperationRecord `json:"record"`
	}
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return operation.OperationRecord{}, err
	}
	return snapshot.Record, nil
}

func collectOperationJournalEvidence(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, evidenceDir string, operationID string) error {
	journalDir := "/var/lib/katl/operations/" + operationID + "/journal"
	result, err := runNodeCommand(ctx, node, []string{"find", journalDir, "-type", "f", "-name", "*.json", "-print"}, 256<<10)
	if err != nil {
		return err
	}
	if result.ExitStatus != 0 {
		return fmt.Errorf("find operation journal exited %d: %s", result.ExitStatus, strings.TrimSpace(string(result.Stderr)))
	}
	paths := strings.Fields(string(result.Stdout))
	if len(paths) == 0 {
		return fmt.Errorf("operation %s journal has no events", operationID)
	}
	manifestPath := filepath.Join(evidenceDir, "operation-journal-files.txt")
	if err := os.WriteFile(manifestPath, []byte(strings.Join(paths, "\n")+"\n"), 0o644); err != nil {
		return err
	}
	hostDir := filepath.Join(evidenceDir, "operation-journal")
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		return err
	}
	for _, guestPath := range paths {
		data, err := readNodeFileWithRetry(ctx, node, guestPath, 2<<20, 30*time.Second)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(hostDir, filepath.Base(guestPath)), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func collectOperationDiagnosticArtifacts(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, evidenceDir string, record operation.OperationRecord) error {
	if len(record.DiagnosticArtifacts) == 0 {
		return nil
	}
	hostDir := filepath.Join(evidenceDir, "operation-diagnostics")
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		return err
	}
	for _, artifact := range record.DiagnosticArtifacts {
		if !artifact.Redacted {
			return fmt.Errorf("diagnostic artifact %s is not marked redacted", artifact.ArtifactID)
		}
		if strings.TrimSpace(artifact.ArtifactID) == "" || strings.TrimSpace(artifact.Path) == "" {
			return fmt.Errorf("diagnostic artifact is missing id or path: %#v", artifact)
		}
		guestPath := "/var/lib/katl/operations/" + record.OperationID + "/" + filepath.ToSlash(artifact.Path)
		data, err := readNodeFileWithRetry(ctx, node, guestPath, 2<<20, 30*time.Second)
		if err != nil {
			return err
		}
		name := artifact.ArtifactID + filepath.Ext(artifact.Path)
		if err := os.WriteFile(filepath.Join(hostDir, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func assertOperationBackedInitRecord(t *testing.T, record operation.OperationRecord, endpoint, sourceGeneration, configRef string) {
	t.Helper()
	if record.OperationKind != "bootstrap-init" ||
		record.ExpectedCurrentGenerationID != sourceGeneration ||
		record.CandidateGenerationID == "" ||
		record.CandidateGenerationID == "0" {
		t.Fatalf("operation identity = kind %q current %q candidate %q", record.OperationKind, record.ExpectedCurrentGenerationID, record.CandidateGenerationID)
	}
	if !record.Terminal || record.Result != operation.ResultSucceeded || record.Phase != operation.HostBookkeepingCompletionPhase {
		t.Fatalf("operation terminal state = terminal %v result %q phase %q failure %q", record.Terminal, record.Result, record.Phase, record.FailureReason)
	}
	if record.ActivationState != operation.ActivationStateActiveLive ||
		record.GenerationCommitState != operation.GenerationCommitCommitted ||
		record.PostKubeadmHealthState != operation.PostKubeadmHealthPassed ||
		record.BootHealthPending {
		t.Fatalf("operation lifecycle = activation %q commit %q health %q pending %v", record.ActivationState, record.GenerationCommitState, record.PostKubeadmHealthState, record.BootHealthPending)
	}
	if record.BootstrapRequest == nil ||
		record.BootstrapRequest.InventoryNodeName != "cp-1" ||
		record.BootstrapRequest.SystemRole != "control-plane" ||
		record.BootstrapRequest.ControlPlaneEndpoint != endpoint {
		t.Fatalf("bootstrap request = %#v, want cp-1 control-plane endpoint %s", record.BootstrapRequest, endpoint)
	}
	if record.ExecutorPlan == nil ||
		record.ExecutorPlan.Phase != "kubeadm-init" ||
		!stringSliceEqual(record.ExecutorPlan.Argv, []string{"/usr/bin/kubeadm", "init", "--config", kubeadmconfig.BootstrapInitConfigPath}) {
		t.Fatalf("executor plan = %#v, want kubeadm init through katlc agent executor", record.ExecutorPlan)
	}
	if !record.ExternalMutationStarted || !record.MutatingToolRan || len(record.PreExecMutationMarkers) == 0 {
		t.Fatalf("mutation tracking = external %v tool %v markers %d", record.ExternalMutationStarted, record.MutatingToolRan, len(record.PreExecMutationMarkers))
	}
	if !containsAllStrings(record.ResourceLocks, "generation-state.lock", "kubeadm-state.lock") {
		t.Fatalf("resource locks = %#v", record.ResourceLocks)
	}
	if !containsAllStrings(record.MutationScopes, "etc-kubernetes", "kubelet-state", "etcd-state", "cluster-objects") {
		t.Fatalf("mutation scopes = %#v", record.MutationScopes)
	}
	if !containsAllStrings(record.CompletedPhases, "accepted", "prepare-bootstrap-runtime", "bootstrap-runtime-ready", "kubeadm-init", "post-kubeadm-health", operation.HostBookkeepingCompletionPhase) {
		t.Fatalf("completed phases = %#v", record.CompletedPhases)
	}
	if !phaseOrder(record.CompletedPhases, "accepted", "prepare-bootstrap-runtime", "bootstrap-runtime-ready", "kubeadm-init", "post-kubeadm-health", operation.HostBookkeepingCompletionPhase) {
		t.Fatalf("completed phases out of order = %#v", record.CompletedPhases)
	}
	if !hasSuccessfulInvocation(record.Invocations, "/usr/bin/kubeadm", "init") {
		t.Fatalf("invocations missing successful kubeadm init: %#v", record.Invocations)
	}
	if len(record.DiagnosticArtifacts) == 0 {
		t.Fatalf("operation diagnostic artifacts are missing")
	}
	for _, artifact := range record.DiagnosticArtifacts {
		if !artifact.Redacted {
			t.Fatalf("diagnostic artifact %s is not marked redacted", artifact.ArtifactID)
		}
	}
}

func assertOperationBackedWorkerRecord(t *testing.T, record operation.OperationRecord, endpoint, sourceGeneration string) {
	t.Helper()
	if record.OperationKind != "bootstrap-join-worker" ||
		record.ExpectedCurrentGenerationID != sourceGeneration ||
		record.CandidateGenerationID == "" ||
		record.CandidateGenerationID == "0" {
		t.Fatalf("worker operation identity = kind %q current %q candidate %q", record.OperationKind, record.ExpectedCurrentGenerationID, record.CandidateGenerationID)
	}
	if !record.Terminal || record.Result != operation.ResultSucceeded || record.Phase != operation.HostBookkeepingCompletionPhase {
		t.Fatalf("worker operation terminal state = terminal %v result %q phase %q failure %q", record.Terminal, record.Result, record.Phase, record.FailureReason)
	}
	if record.ActivationState != operation.ActivationStateActiveLive ||
		record.GenerationCommitState != operation.GenerationCommitCommitted ||
		record.PostKubeadmHealthState != operation.PostKubeadmHealthPassed ||
		record.BootHealthPending {
		t.Fatalf("worker operation lifecycle = activation %q commit %q health %q pending %v", record.ActivationState, record.GenerationCommitState, record.PostKubeadmHealthState, record.BootHealthPending)
	}
	if record.BootstrapRequest == nil ||
		record.BootstrapRequest.InventoryNodeName != "worker-1" ||
		record.BootstrapRequest.SystemRole != "worker" ||
		record.BootstrapRequest.ControlPlaneEndpoint != endpoint ||
		record.BootstrapRequest.JoinMaterialRef == "" ||
		record.BootstrapRequest.JoinMaterialDigest == "" ||
		record.BootstrapRequest.JoinMaterialExpiresAt == "" ||
		!strings.HasPrefix(record.BootstrapRequest.TemporaryJoinConfigPath, "/run/katl/bootstrap-join/") {
		t.Fatalf("worker bootstrap request = %#v, want worker join material evidence for endpoint %s", record.BootstrapRequest, endpoint)
	}
	if record.ExecutorPlan == nil ||
		record.ExecutorPlan.Phase != "kubeadm-join-worker" ||
		!stringSliceEqual(record.ExecutorPlan.Argv, []string{"/usr/bin/kubeadm", "join", "--config", record.BootstrapRequest.TemporaryJoinConfigPath}) {
		t.Fatalf("worker executor plan = %#v, want kubeadm join through temporary config", record.ExecutorPlan)
	}
	if !record.ExternalMutationStarted || !record.MutatingToolRan || len(record.PreExecMutationMarkers) == 0 {
		t.Fatalf("worker mutation tracking = external %v tool %v markers %d", record.ExternalMutationStarted, record.MutatingToolRan, len(record.PreExecMutationMarkers))
	}
	if !containsAllStrings(record.ResourceLocks, "generation-state.lock", "kubeadm-state.lock") {
		t.Fatalf("worker resource locks = %#v", record.ResourceLocks)
	}
	if !containsAllStrings(record.MutationScopes, "etc-kubernetes", "kubelet-state", "etcd-state", "cluster-objects") {
		t.Fatalf("worker mutation scopes = %#v", record.MutationScopes)
	}
	if !containsAllStrings(record.CompletedPhases, "accepted", "prepare-bootstrap-runtime", "bootstrap-runtime-ready", "kubeadm-join-worker", "post-kubeadm-health", operation.HostBookkeepingCompletionPhase) {
		t.Fatalf("worker completed phases = %#v", record.CompletedPhases)
	}
	if !phaseOrder(record.CompletedPhases, "accepted", "prepare-bootstrap-runtime", "bootstrap-runtime-ready", "kubeadm-join-worker", "post-kubeadm-health", operation.HostBookkeepingCompletionPhase) {
		t.Fatalf("worker completed phases out of order = %#v", record.CompletedPhases)
	}
	if !hasSuccessfulInvocation(record.Invocations, "/usr/bin/kubeadm", "join") {
		t.Fatalf("worker invocations missing successful kubeadm join: %#v", record.Invocations)
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal worker operation record: %v", err)
	}
	if strings.Contains(string(data), "--token") || strings.Contains(string(data), "discovery-token-ca-cert-hash") {
		t.Fatalf("worker operation record contains raw kubeadm join material")
	}
	if len(record.DiagnosticArtifacts) == 0 {
		t.Fatalf("worker operation diagnostic artifacts are missing")
	}
	for _, artifact := range record.DiagnosticArtifacts {
		if !artifact.Redacted {
			t.Fatalf("worker diagnostic artifact %s is not marked redacted", artifact.ArtifactID)
		}
	}
}

func assertOperationJournalOrder(t *testing.T, evidenceDir string, events ...string) {
	t.Helper()
	ids, err := operationJournalEventIDs(filepath.Join(evidenceDir, "operation-journal"))
	if err != nil {
		t.Fatalf("read operation journal evidence: %v", err)
	}
	positions := make(map[string]int)
	for i, id := range ids {
		positions[id] = i
	}
	last := -1
	for _, event := range events {
		position, ok := positions[event]
		if !ok {
			t.Fatalf("operation journal missing event %q in %v", event, positions)
		}
		if position <= last {
			t.Fatalf("operation journal event %q is out of order: %v", event, positions)
		}
		last = position
	}
}

// operationJournalEventIDs returns the event IDs of the journal files in dir
// in sequence order. Identity and sequence come from the decoded content, as
// the operation store reads them, because the file name carries only the
// sequence.
func operationJournalEventIDs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var events []operation.JournalEvent
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		event, err := operation.DecodeJournalEvent(data)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", entry.Name(), err)
		}
		events = append(events, event)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].Sequence < events[j].Sequence })
	ids := make([]string, 0, len(events))
	for _, event := range events {
		ids = append(ids, event.EventID)
	}
	return ids, nil
}

func phaseOrder(phases []string, wants ...string) bool {
	last := -1
	for _, want := range wants {
		found := -1
		for i, phase := range phases {
			if phase == want {
				found = i
				break
			}
		}
		if found <= last {
			return false
		}
		last = found
	}
	return true
}

type operationBackedGenerationRecord struct {
	Spec   generation.GenerationSpec   `json:"spec"`
	Status generation.GenerationStatus `json:"status"`
}

func collectGenerationEvidence(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, evidenceDir, generationID string) (string, operationBackedGenerationRecord, error) {
	specData, err := readNodeFileWithRetry(ctx, node, "/var/lib/katl/generations/"+generationID+"/spec.json", 2<<20, 30*time.Second)
	if err != nil {
		return "", operationBackedGenerationRecord{}, err
	}
	statusData, err := readNodeFileWithRetry(ctx, node, "/var/lib/katl/generations/"+generationID+"/status.json", 2<<20, 30*time.Second)
	if err != nil {
		return "", operationBackedGenerationRecord{}, err
	}
	var record operationBackedGenerationRecord
	record.Spec, err = decodePersistedOrLegacy[generation.GenerationSpec](specData)
	if err != nil {
		return "", operationBackedGenerationRecord{}, fmt.Errorf("decode generation spec: %w", err)
	}
	record.Status, err = decodePersistedOrLegacy[generation.GenerationStatus](statusData)
	if err != nil {
		return "", operationBackedGenerationRecord{}, fmt.Errorf("decode generation status: %w", err)
	}
	hostPath := filepath.Join(evidenceDir, "generation-"+generationID+".json")
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return "", operationBackedGenerationRecord{}, err
	}
	if err := os.WriteFile(hostPath, append(data, '\n'), 0o600); err != nil {
		return "", operationBackedGenerationRecord{}, err
	}
	return hostPath, record, nil
}

func decodePersistedOrLegacy[T any](data []byte) (T, error) {
	var zero T
	envelope, err := persistedrecord.DecodeEnvelope(data)
	if err == nil {
		return persistedrecord.DecodePayload[T](envelope)
	}
	var record T
	if legacyErr := json.Unmarshal(data, &record); legacyErr != nil {
		return zero, errors.Join(err, legacyErr)
	}
	return record, nil
}

func assertActiveGeneration(t *testing.T, record operationBackedGenerationRecord, generationID, sourceGeneration string) {
	t.Helper()
	if record.Spec.GenerationID != generationID || record.Status.GenerationID != generationID {
		t.Fatalf("generation IDs = spec %q status %q want %q", record.Spec.GenerationID, record.Status.GenerationID, generationID)
	}
	if record.Status.CommitState != generation.CommitStateCommitted ||
		record.Status.BootState != generation.BootStateGood ||
		record.Status.HealthState != generation.HealthStateHealthy ||
		record.Status.CommittedAt == nil ||
		record.Status.CommittedByOperation == "" {
		t.Fatalf("generation status = %#v, want committed healthy active generation", record.Status)
	}
	if record.Spec.PreviousGenerationID != sourceGeneration {
		t.Fatalf("generation previous ID = %q, want %s", record.Spec.PreviousGenerationID, sourceGeneration)
	}
	if len(record.Spec.Sysexts) == 0 || len(record.Spec.Confexts) == 0 {
		t.Fatalf("generation spec missing sysext/confext refs: sysexts=%d confexts=%d", len(record.Spec.Sysexts), len(record.Spec.Confexts))
	}
	if record.Spec.Boot.LoaderEntryPath != "loader/entries/katl-"+generationID+".conf" {
		t.Fatalf("loader entry = %q, want generation %s loader entry", record.Spec.Boot.LoaderEntryPath, generationID)
	}
}

func collectBootSelectionEvidence(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, evidenceDir string) (string, generation.BootSelectionRecord, error) {
	data, err := readNodeFileWithRetry(ctx, node, "/var/lib/katl/boot/selection.json", 128<<10, 30*time.Second)
	if err != nil {
		return "", generation.BootSelectionRecord{}, err
	}
	selection, err := decodeBootSelection(data)
	if err != nil {
		return "", generation.BootSelectionRecord{}, fmt.Errorf("decode boot selection: %w", err)
	}
	hostPath := filepath.Join(evidenceDir, "boot-selection-after.json")
	if err := os.WriteFile(hostPath, data, 0o600); err != nil {
		return "", generation.BootSelectionRecord{}, err
	}
	return hostPath, selection, nil
}

func decodeBootSelection(data []byte) (generation.BootSelectionRecord, error) {
	envelope, err := persistedrecord.DecodeEnvelope(data)
	if err == nil {
		return persistedrecord.DecodePayload[generation.BootSelectionRecord](envelope)
	}
	var selection generation.BootSelectionRecord
	if legacyErr := json.Unmarshal(data, &selection); legacyErr != nil {
		return generation.BootSelectionRecord{}, errors.Join(err, legacyErr)
	}
	return selection, nil
}

type nodeLocalStatusEvidence struct {
	Node    string                         `json:"node"`
	Results map[string]nodeCommandEvidence `json:"results"`
	Files   map[string]nodeFileEvidence    `json:"files,omitempty"`
}

type nodeCommandEvidence struct {
	Argv       []string `json:"argv"`
	ExitStatus int32    `json:"exitStatus"`
	Stdout     string   `json:"stdout,omitempty"`
	Stderr     string   `json:"stderr,omitempty"`
}

type nodeFileEvidence struct {
	Path      string `json:"path"`
	SizeBytes int    `json:"sizeBytes,omitempty"`
	Error     string `json:"error,omitempty"`
}

func collectNodeLocalStatusEvidence(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, evidenceDir string) (string, error) {
	if err := os.MkdirAll(evidenceDir, 0o755); err != nil {
		return "", err
	}
	commands := map[string][]string{
		"katlcAgent":       {"systemctl", "is-active", "katlc-agent.service"},
		"kubelet":          {"systemctl", "is-active", "kubelet.service"},
		"kubeadmReady":     {"systemctl", "is-active", "katl-kubeadm-ready.target"},
		"operationRecords": {"find", "/var/lib/katl/operations", "-maxdepth", "3", "-type", "f", "-name", "record.json", "-print"},
		"operationLocks":   {"find", "/var/lib/katl/operations", "-maxdepth", "2", "-type", "f", "-name", "*.lock", "-print"},
	}
	evidence := nodeLocalStatusEvidence{
		Node:    node.Name,
		Results: make(map[string]nodeCommandEvidence, len(commands)),
		Files:   map[string]nodeFileEvidence{},
	}
	for name, path := range map[string]string{
		"machineID":         "/etc/machine-id",
		"kubeletKubeconfig": "/etc/kubernetes/kubelet.conf",
	} {
		data, err := readNodeFile(ctx, node, path, 256<<10)
		file := nodeFileEvidence{Path: path}
		if err != nil {
			file.Error = err.Error()
		} else {
			file.SizeBytes = len(data)
		}
		evidence.Files[name] = file
	}
	for name, argv := range commands {
		result, err := runNodeCommand(ctx, node, argv, 128<<10)
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
		evidence.Results[name] = nodeCommandEvidence{
			Argv:       argv,
			ExitStatus: result.ExitStatus,
			Stdout:     string(result.Stdout),
			Stderr:     string(result.Stderr),
		}
	}
	hostPath := filepath.Join(evidenceDir, "node-local-status.json")
	return hostPath, writeTwoNodeDiagnosticJSON(hostPath, evidence)
}

func collectNodeStatusDiagnostics(ctx context.Context, evidenceDir string, nodes ...vmtest.RunningInstalledRuntimeNode) map[string]string {
	paths := map[string]string{}
	for _, node := range nodes {
		nodeEvidenceDir := filepath.Join(evidenceDir, node.Name)
		path, err := collectNodeLocalStatusEvidence(ctx, node, nodeEvidenceDir)
		if err != nil {
			errorPath := filepath.Join(nodeEvidenceDir, "node-local-status-error.txt")
			_ = os.MkdirAll(filepath.Dir(errorPath), 0o755)
			_ = os.WriteFile(errorPath, []byte(err.Error()+"\n"), 0o644)
			paths[node.Name] = errorPath
			continue
		}
		paths[node.Name] = path
	}
	if len(paths) == 0 {
		return nil
	}
	return paths
}

// assertPostBootstrapSelection checks the selection after bootstrap promoted
// candidate live. The node booted generation 0 and bootstrap does not reboot
// it, so generation 0 is the previous known-good, with its own entry: live
// promotion records the running known-good generation, which the boot menu can
// return to, even when a live apply before bootstrap made another generation
// the default.
func assertPostBootstrapSelection(t *testing.T, selection generation.BootSelectionRecord, candidate string) {
	t.Helper()
	if selection.DefaultGenerationID != candidate ||
		selection.TargetBootGenerationID != "" ||
		selection.TrialGenerationID != "" ||
		selection.PreviousKnownGoodGenerationID != "0" ||
		selection.PreviousKnownGoodBootEntry != "loader/entries/katl-0.conf" ||
		selection.Generation0FallbackID != "0" ||
		selection.ActiveGenerationID != candidate ||
		selection.BootedGenerationID != "0" ||
		selection.PendingHealthValidation ||
		selection.PersistentDefaultPromotion != generation.DefaultPromotionDone {
		t.Fatalf("post-bootstrap selection = %#v, want generation %s active and persistent with gen0 fallback", selection, candidate)
	}
	entry := "loader/entries/katl-" + candidate + ".conf"
	if selection.PendingTransactionID != "" ||
		selection.DefaultBootEntry != entry ||
		selection.BootedBootEntry == entry {
		t.Fatalf("post-bootstrap boot selection = %#v", selection)
	}
}

func containsAllStrings(values []string, wants ...string) bool {
	for _, want := range wants {
		found := false
		for _, value := range values {
			if value == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func stringSliceEqual(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func hasSuccessfulInvocation(invocations []operation.InvocationRecord, argv ...string) bool {
	for _, invocation := range invocations {
		if invocation.ExitStatus != 0 {
			continue
		}
		if len(invocation.ChildProcess) < len(argv) {
			continue
		}
		matched := true
		for i, want := range argv {
			if invocation.ChildProcess[i] != want {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func assertKubeconfigOutput(t *testing.T, kubeconfigPath, metadataPath, server, tlsName string) {
	t.Helper()
	var metadata kubeconfigMetadata
	data, err := os.ReadFile(metadataPath)
	if err != nil {
		t.Fatalf("read kubeconfig metadata: %v", err)
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		t.Fatalf("decode kubeconfig metadata: %v", err)
	}
	if metadata.Path != kubeconfigPath || !metadata.Exists || metadata.SizeBytes == 0 || metadata.Mode != "0600" || metadata.StatError != "" {
		t.Fatalf("kubeconfig metadata = %#v", metadata)
	}
	kubeconfig, err := os.ReadFile(kubeconfigPath)
	if err != nil {
		t.Fatalf("read kubeconfig: %v", err)
	}
	if !strings.Contains(string(kubeconfig), "server: "+server) {
		t.Fatalf("kubeconfig does not target %s", server)
	}
	if !strings.Contains(string(kubeconfig), "tls-server-name: "+tlsName) {
		t.Fatalf("kubeconfig does not verify the API as %s", tlsName)
	}
}

func assertNodeAPIProxyAccess(t *testing.T, ctx context.Context, node vmtest.RunningInstalledRuntimeNode, canonicalEndpoint, backendAddress string, admin bool) {
	t.Helper()
	configData, err := readNodeFileWithRetry(ctx, node, apiproxy.ConfigPath, 256<<10, time.Minute)
	if err != nil {
		t.Fatalf("read %s API proxy config: %v", node.Name, err)
	}
	var config apiproxy.Config
	if err := json.Unmarshal(configData, &config); err != nil {
		t.Fatalf("decode %s API proxy config: %v", node.Name, err)
	}
	config, err = apiproxy.Normalize(config)
	if err != nil {
		t.Fatalf("normalize %s API proxy config: %v", node.Name, err)
	}
	if config.CanonicalEndpoint != canonicalEndpoint || !slices.ContainsFunc(config.Backends, func(backend apiproxy.Backend) bool {
		return backend.Address == backendAddress
	}) {
		t.Fatalf("%s API proxy config = %#v, want canonical %s and backend %s", node.Name, config, canonicalEndpoint, backendAddress)
	}

	if _, err := vmtest.AwaitState(ctx, time.Minute, 250*time.Millisecond, func(ctx context.Context) (apiproxy.Status, bool, error) {
		statusData, err := readNodeFile(ctx, node, apiproxy.StatusPath, 256<<10)
		if err != nil {
			return apiproxy.Status{}, false, err
		}
		var status apiproxy.Status
		if err := json.Unmarshal(statusData, &status); err != nil {
			return status, false, err
		}
		eligible := slices.ContainsFunc(status.Backends, func(backend apiproxy.BackendStatus) bool { return backend.Eligible })
		if !eligible || status.Canonical.Endpoint != canonicalEndpoint || status.Canonical.State != "unreachable" {
			return status, false, fmt.Errorf("status = %#v", status)
		}
		return status, true, nil
	}); err != nil {
		t.Fatalf("%s API proxy status did not show eligible local access and unreachable canonical endpoint: %v", node.Name, err)
	}

	paths := []string{"/etc/kubernetes/kubelet.conf"}
	if admin {
		paths = append(paths, "/etc/kubernetes/admin.conf")
		result, err := runNodeCommand(ctx, node, []string{"kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "--server", "https://127.0.0.1:7445", "--tls-server-name", "127.0.0.1", "get", "--raw=/readyz"}, 32<<10)
		if err != nil {
			t.Fatalf("connect to %s API through loopback: %v", node.Name, err)
		}
		if result.ExitStatus != 0 || strings.TrimSpace(string(result.Stdout)) != "ok" {
			t.Fatalf("%s loopback API readiness: exit=%d stdout=%s stderr=%s", node.Name, result.ExitStatus, result.Stdout, result.Stderr)
		}
	}
	for _, path := range paths {
		data, err := readNodeFileWithRetry(ctx, node, path, 256<<10, time.Minute)
		if err != nil {
			t.Fatalf("read %s %s: %v", node.Name, path, err)
		}
		content := string(data)
		if !strings.Contains(content, "server: https://127.0.0.1:7445") || !strings.Contains(content, "tls-server-name: api.unpublished.katl.test") {
			t.Fatalf("%s %s does not use node-local API access with canonical TLS identity", node.Name, path)
		}
	}
}

func assertDirectJoinPathCleaned(t *testing.T, ctx context.Context, node vmtest.RunningInstalledRuntimeNode) {
	t.Helper()
	result, err := runNodeCommand(ctx, node, []string{"findmnt", "--noheadings", "--mountpoint", "/etc/hosts"}, 32<<10)
	if err != nil {
		t.Fatalf("inspect %s /etc/hosts mount: %v", node.Name, err)
	}
	if result.ExitStatus == 0 {
		t.Fatalf("%s /etc/hosts remains a direct-join bind mount: %s", node.Name, strings.TrimSpace(string(result.Stdout)))
	}
}

func assertKubeProxyLocalAPIAccess(t *testing.T, ctx context.Context, kubeconfigPath, tlsName string) {
	t.Helper()
	cmd := exec.CommandContext(ctx, selectedKubectl(), "--kubeconfig", kubeconfigPath, "--namespace", "kube-system", "get", "configmap", "kube-proxy", "--output", "jsonpath={.data.kubeconfig\\.conf}")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("read kube-proxy kubeconfig: %v: %s", err, output)
	}
	content := string(output)
	if !strings.Contains(content, "server: https://127.0.0.1:7445") || !strings.Contains(content, "tls-server-name: "+tlsName) {
		t.Fatalf("kube-proxy does not use node-local API access with canonical TLS identity: %s", content)
	}
}

func verifyTwoNodeBootstrapTranscripts(transcriptDir string) error {
	for _, node := range []string{"cp-1", "worker-1"} {
		path := twoNodeBootstrapTranscriptPath(transcriptDir, node)
		entries, err := readTranscriptFile(path)
		if err != nil {
			return fmt.Errorf("%s transcript %s: %w", node, path, err)
		}
		var runCommand, readFile, writeFile, sensitiveCommand, sensitiveFile, sensitiveWriteFile bool
		for _, entry := range entries {
			switch entry.Method {
			case "RunCommand":
				runCommand = true
				if entry.SensitiveOutput || entry.Redaction == "output" {
					sensitiveCommand = true
				}
			case "ReadFile":
				readFile = true
				if entry.SensitiveOutput || (entry.Redaction != "" && entry.Redaction != "none") {
					sensitiveFile = true
				}
			case "WriteFile":
				writeFile = true
				if entry.SensitiveOutput || (entry.Redaction != "" && entry.Redaction != "none") {
					sensitiveWriteFile = true
				}
			}
		}
		if !runCommand {
			return fmt.Errorf("%s transcript has no RunCommand entry", node)
		}
		if !readFile {
			return fmt.Errorf("%s transcript has no ReadFile entry", node)
		}
		if !sensitiveCommand {
			return fmt.Errorf("%s transcript has no redacted sensitive command entry", node)
		}
		if !sensitiveFile {
			return fmt.Errorf("%s transcript has no sensitive file entry", node)
		}
		if node == "worker-1" {
			if !writeFile {
				return fmt.Errorf("%s transcript has no WriteFile entry", node)
			}
			if !sensitiveWriteFile {
				return fmt.Errorf("%s transcript has no sensitive write file entry", node)
			}
		}
		if err := verifyTwoNodeKubeadmTranscript(node, entries); err != nil {
			return fmt.Errorf("%s transcript: %w", node, err)
		}
	}
	return nil
}

func verifyTwoNodeKubeadmTranscript(node string, entries []transcriptEntry) error {
	switch node {
	case "cp-1":
		if transcriptHasCommand(entries, "kubeadm", "join") {
			return errors.New("unexpected kubeadm join command on init node")
		}
		if !transcriptHasCommand(entries, "kubeadm", "init") {
			return errors.New("missing kubeadm init command")
		}
		if !transcriptHasCommandFlagValue(entries, "kubeadm", "init", "--config", "/var/lib/katl/test-artifacts/kubeadm-init-cp-1.yaml") {
			return errors.New("kubeadm init command missing generated control-plane config path")
		}
	case "worker-1":
		if transcriptHasCommand(entries, "kubeadm", "init") {
			return errors.New("unexpected kubeadm init command on worker node")
		}
		if !transcriptHasCommand(entries, "kubeadm", "join") {
			return errors.New("missing kubeadm join command")
		}
		if !transcriptHasCommandFlagValue(entries, "kubeadm", "join", "--config", "/var/lib/katl/test-artifacts/kubeadm-join-worker-1.yaml") {
			return errors.New("worker kubeadm join command missing generated worker config path")
		}
		if transcriptHasCommandArg(entries, "kubeadm", "join", "--control-plane") {
			return errors.New("worker kubeadm join command must not include --control-plane")
		}
	}
	return nil
}

func transcriptHasCommand(entries []transcriptEntry, prefix ...string) bool {
	for _, entry := range entries {
		if entry.Method != "RunCommand" || len(entry.Argv) < len(prefix) {
			continue
		}
		matched := true
		for i, want := range prefix {
			if entry.Argv[i] != want {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func transcriptHasCommandFlagValue(entries []transcriptEntry, first, second, flag, value string) bool {
	for _, entry := range entries {
		if entry.Method != "RunCommand" || len(entry.Argv) < 2 || entry.Argv[0] != first || entry.Argv[1] != second {
			continue
		}
		for i := 2; i < len(entry.Argv); i++ {
			if entry.Argv[i] == flag && i+1 < len(entry.Argv) && entry.Argv[i+1] == value {
				return true
			}
			if entry.Argv[i] == flag+"="+value {
				return true
			}
		}
	}
	return false
}

func readTranscriptFile(path string) ([]transcriptEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, errors.New("empty transcript")
	}
	lines := bytes.Split(data, []byte("\n"))
	entries := make([]transcriptEntry, 0, len(lines))
	for i, line := range lines {
		var entry transcriptEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func collectTwoNodeDiagnostics(transcriptDir string, nodes ...vmtest.RunningInstalledRuntimeNode) {
	diagCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	for _, node := range nodes {
		if !node.VSock.Enabled {
			continue
		}
		summary := twoNodeDiagnosticSummaryFor(transcriptDir, node)
		client, err := vmtest.DialAgent(diagCtx, node.VSock.GuestCID, node.VSock.Port, node.Result.Artifacts.VSockTranscript)
		if err != nil {
			summary.DialError = err.Error()
			writeTwoNodeDiagnosticError(node, "dial-agent-error.txt", err, summary)
			_ = writeTwoNodeDiagnosticJSON(filepath.Join(node.Result.Artifacts.GuestDir, "diagnostics-summary.json"), summary)
			continue
		}
		guest := vmtest.NewGuestControl(node.Result, client)
		report := guest.CollectDiagnostics(diagCtx, bootstrapDiagnostics(node.Name))
		if len(report.Errors) > 0 {
			summary.DiagnosticErrors = filepath.Join(node.Result.Artifacts.GuestDir, "diagnostics-errors.json")
			summary.CollectionErrors = append(summary.CollectionErrors, report.Errors...)
			_ = writeTwoNodeDiagnosticJSON(summary.DiagnosticErrors, report.Errors)
		}
		_ = writeTwoNodeDiagnosticJSON(filepath.Join(node.Result.Artifacts.GuestDir, "diagnostics-summary.json"), summary)
		_ = client.Close()
	}
}

type kubectlDiagnosticCommand struct {
	Name string
	Argv []string
}

func collectKubectlDiagnostics(kubeconfigPath, runDir string) {
	diagCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	paths := kubectlDiagnosticPaths(runDir)
	for _, diagnostic := range kubectlDiagnosticCommands(kubeconfigPath) {
		outputPath, ok := paths[diagnostic.Name]
		if !ok {
			continue
		}
		commandCtx, commandCancel := context.WithTimeout(diagCtx, 20*time.Second)
		cmd := exec.CommandContext(commandCtx, diagnostic.Argv[0], diagnostic.Argv[1:]...)
		output, err := cmd.CombinedOutput()
		commandCancel()
		if err != nil {
			output = append(output, []byte("\ncommand error: "+err.Error()+"\n")...)
		}
		if len(output) == 0 {
			output = []byte("\n")
		}
		_ = os.MkdirAll(filepath.Dir(outputPath), 0o755)
		_ = os.WriteFile(outputPath, output, 0o644)
	}
}

func collectKubectlDiagnosticsIfKubeconfigExists(kubeconfigPath, runDir string) bool {
	if strings.TrimSpace(kubeconfigPath) == "" {
		return false
	}
	if _, err := os.Stat(kubeconfigPath); err != nil {
		return false
	}
	collectKubectlDiagnostics(kubeconfigPath, runDir)
	return true
}

func collectKubectlDiagnosticsForFailure(ctx context.Context, initNode vmtest.RunningInstalledRuntimeNode, kubeconfigPath, runDir string) bool {
	if collectKubectlDiagnosticsIfKubeconfigExists(kubeconfigPath, runDir) {
		return true
	}
	if strings.TrimSpace(kubeconfigPath) == "" {
		return false
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
	defer cancel()
	data, err := readNodeFileWithRetry(readCtx, initNode, "/etc/kubernetes/admin.conf", 2<<20, 30*time.Second)
	if err != nil {
		_ = os.WriteFile(filepath.Join(runDir, "kubectl-diagnostics-error.txt"), []byte("read admin kubeconfig: "+err.Error()+"\n"), 0o644)
		return false
	}
	if err := os.WriteFile(kubeconfigPath, data, 0o600); err != nil {
		_ = os.WriteFile(filepath.Join(runDir, "kubectl-diagnostics-error.txt"), []byte("write diagnostic kubeconfig: "+err.Error()+"\n"), 0o644)
		return false
	}
	collectKubectlDiagnostics(kubeconfigPath, runDir)
	return true
}

func waitForKubectlNodes(ctx context.Context, kubeconfigPath, outputPath string, timeout time.Duration, wants ...string) ([]byte, error) {
	var last []byte
	_, err := vmtest.AwaitState(ctx, timeout, time.Second, func(ctx context.Context) (struct{}, bool, error) {
		readyOutput, readyErr := exec.CommandContext(ctx, selectedKubectl(), "--kubeconfig", kubeconfigPath, "wait", "--for=condition=Ready", "nodes", "--all", "--timeout=10s").CombinedOutput()
		output, err := exec.CommandContext(ctx, selectedKubectl(), "--kubeconfig", kubeconfigPath, "get", "nodes", "-o", "name").CombinedOutput()
		if len(output) > 0 {
			last = output
			_ = os.WriteFile(outputPath, output, 0o644)
		}
		switch {
		case readyErr != nil:
			return struct{}{}, false, fmt.Errorf("nodes are not Ready: %s: %w", strings.TrimSpace(string(readyOutput)), readyErr)
		case err != nil:
			return struct{}{}, false, err
		case !containsAllText(string(output), wants...):
			return struct{}{}, false, fmt.Errorf("missing nodes: %s", strings.Join(missingText(string(output), wants...), ", "))
		}
		return struct{}{}, true, nil
	})
	if err != nil {
		if len(last) == 0 {
			last = []byte("\n")
			_ = os.WriteFile(outputPath, last, 0o644)
		}
		return last, fmt.Errorf("wait for Kubernetes nodes %s: %w", strings.Join(wants, ", "), err)
	}
	return last, nil
}

func verifyKubernetesNodeOSImages(ctx context.Context, kubeconfigPath, outputPath, sshKey string, nodes []vmtest.RunningInstalledRuntimeNode, runtimeVersions map[string]string) error {
	cmd := exec.CommandContext(ctx, selectedKubectl(), "--kubeconfig", kubeconfigPath, "get", "nodes", "-o", "json")
	output, err := cmd.CombinedOutput()
	if len(output) > 0 {
		if writeErr := os.WriteFile(outputPath, output, 0o644); writeErr != nil {
			return writeErr
		}
	}
	if err != nil {
		return fmt.Errorf("read Kubernetes node OS images: %s: %w", strings.TrimSpace(string(output)), err)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				NodeInfo struct {
					OSImage string `json:"osImage"`
				} `json:"nodeInfo"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(output, &list); err != nil {
		return fmt.Errorf("decode Kubernetes node OS images: %w", err)
	}
	observed := make(map[string]string, len(list.Items))
	for _, node := range list.Items {
		observed[node.Metadata.Name] = strings.TrimSpace(node.Status.NodeInfo.OSImage)
	}
	for _, node := range nodes {
		// Observe the OS's declared identity independently of Kubernetes.
		release, err := readKubeletNode(ctx, sshKey, node.Result.IPAddress, node.Name, `. /usr/lib/os-release && printf '%s\n%s' "$VERSION_ID" "$PRETTY_NAME"`)
		if err != nil {
			return fmt.Errorf("read %s OS identity: %w", node.Name, err)
		}
		identity := strings.SplitN(strings.TrimSpace(string(release)), "\n", 2)
		if len(identity) != 2 || identity[0] != runtimeVersions[node.Name] || identity[1] == "" {
			return fmt.Errorf("node %s OS identity %q does not match runtime %q", node.Name, release, runtimeVersions[node.Name])
		}
		if observed[node.Name] != identity[1] {
			return fmt.Errorf("node %s reports OS image %q, running OS reports %q", node.Name, observed[node.Name], identity[1])
		}
	}
	return nil
}

func containsAllText(text string, wants ...string) bool {
	return len(missingText(text, wants...)) == 0
}

func missingText(text string, wants ...string) []string {
	var missing []string
	for _, want := range wants {
		if !strings.Contains(text, want) {
			missing = append(missing, want)
		}
	}
	return missing
}

func kubectlDiagnosticPaths(runDir string) map[string]string {
	if strings.TrimSpace(runDir) == "" {
		return nil
	}
	return map[string]string{
		"clusterInfo":    filepath.Join(runDir, "kubectl-cluster-info.txt"),
		"events":         filepath.Join(runDir, "kubectl-get-events.txt"),
		"kubeSystemPods": filepath.Join(runDir, "kubectl-get-pods-kube-system.txt"),
		"nodesWide":      filepath.Join(runDir, "kubectl-get-nodes-wide.txt"),
		"workloadJob":    filepath.Join(runDir, "kubectl-get-job-net-client.txt"),
		"workloadLogs":   filepath.Join(runDir, "kubectl-logs-net-client.txt"),
		"workloadPods":   filepath.Join(runDir, "kubectl-get-pods-katl-vmtest.txt"),
	}
}

func kubectlDiagnosticCommands(kubeconfigPath string) []kubectlDiagnosticCommand {
	kubectl := selectedKubectl()
	return []kubectlDiagnosticCommand{
		{Name: "nodesWide", Argv: []string{kubectl, "--kubeconfig", kubeconfigPath, "get", "nodes", "-o", "wide"}},
		{Name: "kubeSystemPods", Argv: []string{kubectl, "--kubeconfig", kubeconfigPath, "-n", "kube-system", "get", "pods", "-o", "wide"}},
		{Name: "workloadPods", Argv: []string{kubectl, "--kubeconfig", kubeconfigPath, "-n", "katl-vmtest", "get", "pods", "-o", "wide"}},
		{Name: "workloadJob", Argv: []string{kubectl, "--kubeconfig", kubeconfigPath, "-n", "katl-vmtest", "get", "job/net-client", "-o", "wide"}},
		{Name: "workloadLogs", Argv: []string{kubectl, "--kubeconfig", kubeconfigPath, "-n", "katl-vmtest", "logs", "-l", "app=net-client", "--all-containers=true", "--prefix"}},
		{Name: "events", Argv: []string{kubectl, "--kubeconfig", kubeconfigPath, "get", "events", "-A", "--sort-by=.lastTimestamp"}},
		{Name: "clusterInfo", Argv: []string{kubectl, "--kubeconfig", kubeconfigPath, "cluster-info"}},
	}
}

func bootstrapDiagnostics(node string) vmtest.GuestDiagnostics {
	kubeadmRef := kubeadmRefForNode(node)
	plan := vmtest.GuestDiagnostics{
		Timeout: 20 * time.Second,
		Commands: []vmtest.GuestCommandRequest{
			{Name: "kubeadm-ready", Argv: []string{"systemctl", "status", "katl-kubeadm-ready.target"}},
			{Name: "containerd", Argv: []string{"systemctl", "status", "containerd.service"}},
			{Name: "kubelet", Argv: []string{"systemctl", "status", "kubelet.service"}},
			{Name: "crictl-ps", Argv: []string{"crictl", "ps", "-a"}},
			{Name: "crictl-pods", Argv: []string{"crictl", "pods"}},
			{Name: "etc-kubernetes-mount", Argv: []string{"findmnt", "--target", "/etc/kubernetes", "--output", "SOURCE,TARGET,FSTYPE,OPTIONS"}},
			{Name: "network-addresses", Argv: []string{"ip", "addr"}},
			{Name: "network-routes", Argv: []string{"ip", "route"}},
			{Name: "ip-forward", Argv: []string{"sysctl", "net.ipv4.ip_forward"}, AllowFailure: true},
			{Name: "kube-proxy-helper-conntrack", Argv: []string{"test", "-x", "/usr/bin/conntrack"}, AllowFailure: true},
			{Name: "kube-proxy-helper-iptables-nft", Argv: []string{"test", "-x", "/usr/bin/iptables-nft"}, AllowFailure: true},
			{Name: "kube-proxy-helper-ipvsadm", Argv: []string{"test", "-x", "/usr/bin/ipvsadm"}, AllowFailure: true},
			{Name: "kube-proxy-helper-ipset", Argv: []string{"test", "-x", "/usr/bin/ipset"}, AllowFailure: true},
			{Name: "kube-proxy-modules-loaded", Argv: []string{"lsmod"}, AllowFailure: true, StdoutLimit: 512 << 10},
			{Name: "kube-proxy-ipvs-module", Argv: []string{"modprobe", "-n", "-v", "ip_vs"}, AllowFailure: true},
			{Name: "kube-proxy-br-netfilter-module", Argv: []string{"modprobe", "-n", "-v", "br_netfilter"}, AllowFailure: true},
			{Name: "cni-fixture-config", Argv: []string{"find", "/var/lib/katl/test-artifacts/bootstrap-cni", "-maxdepth", "4", "-type", "f", "-printf", "%M %u %g %s %p\n"}, AllowFailure: true},
			{Name: "kubeadm-version", Argv: []string{"kubeadm", "version", "-o", "short"}},
			{Name: "kubeadm-journal", Argv: []string{"journalctl", "--no-pager", "--output=short-monotonic", "-b", "_COMM=kubeadm"}},
			{Name: "kubeadm-pki", Argv: []string{"find", "/etc/kubernetes/pki", "-maxdepth", "2", "-type", "f", "-printf", "%M %u %g %s %p\n"}},
			{Name: "kubelet-state", Argv: []string{"find", "/var/lib/kubelet", "-maxdepth", "2", "-printf", "%M %u %g %s %p\n"}},
			{Name: "kubernetes-logs", Argv: []string{"find", "/var/log/containers", "/var/log/pods", "-maxdepth", "2", "-printf", "%M %u %g %s %p\n"}, AllowFailure: true},
			{Name: "kubernetes-log-tail", Argv: []string{"find", "/var/log/pods", "-maxdepth", "4", "-type", "f", "-name", "*.log", "-print", "-exec", "tail", "-n", "120", "{}", ";"}, StdoutLimit: 1 << 20, AllowFailure: true},
		},
		Files: []vmtest.GuestFileRequest{
			{Name: "node-metadata", Path: "/etc/katl/node.json"},
			{Name: "kubeadm-config", Path: "/etc/katl/kubeadm/" + kubeadmRef + "/config.yaml"},
			{Name: "kubelet-kubeconfig", Path: "/etc/kubernetes/kubelet.conf"},
		},
		Journals: []vmtest.GuestJournalRequest{{
			Name:     "runtime-handoff",
			Units:    []string{"katl-kubeadm-ready.target", "katl-generation-activate.service", "katl-boot-health.service", "containerd.service", "kubelet.service"},
			MaxBytes: 1 << 20,
		}, {
			Name:     "container-runtime",
			Units:    []string{"containerd.service", "kubelet.service"},
			MaxBytes: 1 << 20,
		}, {
			Name:     "katlc-agent",
			Units:    []string{"katlc-agent.service"},
			MaxBytes: 1 << 20,
		}},
	}
	if kubeadmRef == "control-plane" {
		plan.Files = append(
			plan.Files,
			vmtest.GuestFileRequest{Name: "admin-kubeconfig", Path: "/etc/kubernetes/admin.conf"},
			vmtest.GuestFileRequest{Name: "kube-apiserver-manifest", Path: "/etc/kubernetes/manifests/kube-apiserver.yaml"},
			vmtest.GuestFileRequest{Name: "kube-controller-manager-manifest", Path: "/etc/kubernetes/manifests/kube-controller-manager.yaml"},
			vmtest.GuestFileRequest{Name: "kube-scheduler-manifest", Path: "/etc/kubernetes/manifests/kube-scheduler.yaml"},
			vmtest.GuestFileRequest{Name: "etcd-manifest", Path: "/etc/kubernetes/manifests/etcd.yaml"},
		)
	}
	return plan
}

type twoNodeDiagnosticSummary struct {
	Node                 string   `json:"node"`
	BootstrapTranscript  string   `json:"bootstrapTranscript,omitempty"`
	DiagnosticTranscript string   `json:"diagnosticTranscript,omitempty"`
	GuestDiagnostics     string   `json:"guestDiagnostics,omitempty"`
	DiagnosticErrors     string   `json:"diagnosticErrors,omitempty"`
	DialError            string   `json:"dialError,omitempty"`
	CollectionErrors     []string `json:"collectionErrors,omitempty"`
}

func twoNodeDiagnosticSummaryFor(transcriptDir string, node vmtest.RunningInstalledRuntimeNode) twoNodeDiagnosticSummary {
	return twoNodeDiagnosticSummary{
		Node:                 node.Name,
		BootstrapTranscript:  twoNodeBootstrapTranscriptPath(transcriptDir, node.Name),
		DiagnosticTranscript: node.Result.Artifacts.VSockTranscript,
		GuestDiagnostics:     filepath.Join(node.Result.Artifacts.GuestDir, "diagnostics.json"),
	}
}

func twoNodeBootstrapTranscriptPath(transcriptDir, node string) string {
	if transcriptDir == "" {
		return ""
	}
	return filepath.Join(transcriptDir, node+".jsonl")
}

func writeTwoNodeDiagnosticError(node vmtest.RunningInstalledRuntimeNode, name string, err error, summary twoNodeDiagnosticSummary) {
	_ = os.MkdirAll(node.Result.Artifacts.GuestDir, 0o755)
	lines := []string{err.Error()}
	if summary.BootstrapTranscript != "" {
		lines = append(lines, "bootstrapTranscript="+summary.BootstrapTranscript)
	}
	if summary.DiagnosticTranscript != "" {
		lines = append(lines, "diagnosticTranscript="+summary.DiagnosticTranscript)
	}
	if summary.GuestDiagnostics != "" {
		lines = append(lines, "guestDiagnostics="+summary.GuestDiagnostics)
	}
	_ = os.WriteFile(filepath.Join(node.Result.Artifacts.GuestDir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

func writeTwoNodeDiagnosticJSON(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

type kubeconfigMetadata struct {
	Path      string `json:"path"`
	Exists    bool   `json:"exists"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
	Mode      string `json:"mode,omitempty"`
	Modified  string `json:"modified,omitempty"`
	StatError string `json:"statError,omitempty"`
}

func writeKubeconfigMetadata(kubeconfigPath, metadataPath string) error {
	metadata := kubeconfigMetadata{Path: kubeconfigPath}
	info, err := os.Stat(kubeconfigPath)
	switch {
	case err == nil:
		metadata.Exists = true
		metadata.SizeBytes = info.Size()
		metadata.Mode = fmt.Sprintf("%#o", info.Mode().Perm())
		metadata.Modified = info.ModTime().UTC().Format(time.RFC3339Nano)
	case errors.Is(err, os.ErrNotExist):
		metadata.Exists = false
	default:
		metadata.StatError = err.Error()
	}
	return writeTwoNodeDiagnosticJSON(metadataPath, metadata)
}

func kubeadmRefForNode(name string) string {
	if name == "worker-1" {
		return "worker"
	}
	return "control-plane"
}

func finishTwoNodeResult(t *testing.T, runner vmtest.Runner, scenario vmtest.Scenario, result vmtest.Result, status vmtest.Status, failure string) {
	t.Helper()
	result.Status = status
	result.FailureSummary = failure
	result.Finished = time.Now().UTC()
	if !result.Started.IsZero() {
		result.DurationMS = result.Finished.Sub(result.Started).Milliseconds()
	}
	result.Phases = append(result.Phases, vmtest.PhaseResult{
		Name:           "multi-node-smoke",
		Status:         status,
		Started:        result.Started,
		Finished:       result.Finished,
		DurationMS:     result.DurationMS,
		FailureSummary: failure,
	})
	if err := runner.Write(scenario, result); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
}

func stopNode(t *testing.T, node vmtest.RunningInstalledRuntimeNode) {
	t.Helper()
	if t.Failed() {
		if err := node.StopFailure("parent scenario failed"); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("preserve failed %s: %v", node.Name, err)
		}
		return
	}
	if err := node.Stop(); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("stop %s: %v", node.Name, err)
	}
}

func firstString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func compactStringMap(values map[string]string) map[string]string {
	out := make(map[string]string)
	for key, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func uint32String(value uint32) string {
	return strconv.FormatUint(uint64(value), 10)
}

func diagnosticSummaryPaths(nodes []vmtest.RunningInstalledRuntimeNode) map[string]string {
	out := make(map[string]string, len(nodes))
	for _, node := range nodes {
		if node.Name == "" || node.Result.Artifacts.GuestDir == "" {
			continue
		}
		out[node.Name] = filepath.Join(node.Result.Artifacts.GuestDir, "diagnostics-summary.json")
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func nodeResultPaths(nodes []vmtest.RunningInstalledRuntimeNode) map[string]string {
	return nodeArtifactPaths(nodes, func(paths vmtest.ArtifactPaths) string {
		return paths.Result
	})
}

func nodeScenarioPaths(nodes []vmtest.RunningInstalledRuntimeNode) map[string]string {
	return nodeArtifactPaths(nodes, func(paths vmtest.ArtifactPaths) string {
		return paths.Scenario
	})
}

func launchCommandPaths(nodes []vmtest.RunningInstalledRuntimeNode) map[string]string {
	return nodeArtifactPaths(nodes, func(paths vmtest.ArtifactPaths) string {
		return paths.LaunchCommand
	})
}

func domainXMLPaths(nodes []vmtest.RunningInstalledRuntimeNode) map[string]string {
	return nodeArtifactPaths(nodes, func(paths vmtest.ArtifactPaths) string {
		return paths.DomainXML
	})
}

func installedRuntimeInputPaths(nodes []vmtest.RunningInstalledRuntimeNode) map[string]string {
	return nodeArtifactPaths(nodes, func(paths vmtest.ArtifactPaths) string {
		return paths.InstalledRuntime
	})
}

func vsockTranscriptPaths(nodes []vmtest.RunningInstalledRuntimeNode) map[string]string {
	return nodeArtifactPaths(nodes, func(paths vmtest.ArtifactPaths) string {
		return paths.VSockTranscript
	})
}

func libvirtLeasePaths(nodes []vmtest.RunningInstalledRuntimeNode) map[string]string {
	return nodeArtifactPaths(nodes, func(paths vmtest.ArtifactPaths) string {
		return paths.LibvirtLease
	})
}

func serialLogPaths(nodes []vmtest.RunningInstalledRuntimeNode) map[string]string {
	return nodeArtifactPaths(nodes, func(paths vmtest.ArtifactPaths) string {
		return paths.RuntimeSerial
	})
}

func nodeDomainNames(nodes []vmtest.RunningInstalledRuntimeNode) map[string]string {
	return nodeResultValues(nodes, func(result vmtest.Result) string {
		return result.DomainName
	})
}

func nodeMACAddresses(nodes []vmtest.RunningInstalledRuntimeNode) map[string]string {
	return nodeResultValues(nodes, func(result vmtest.Result) string {
		return result.MACAddress
	})
}

func nodeIPAddresses(nodes []vmtest.RunningInstalledRuntimeNode) map[string]string {
	return nodeResultValues(nodes, func(result vmtest.Result) string {
		return result.IPAddress
	})
}

func nodeArtifactPaths(nodes []vmtest.RunningInstalledRuntimeNode, path func(vmtest.ArtifactPaths) string) map[string]string {
	return nodeResultValues(nodes, func(result vmtest.Result) string {
		return path(result.Artifacts)
	})
}

func nodeResultValues(nodes []vmtest.RunningInstalledRuntimeNode, value func(vmtest.Result) string) map[string]string {
	out := make(map[string]string, len(nodes))
	for _, node := range nodes {
		got := value(node.Result)
		if node.Name == "" || got == "" {
			continue
		}
		out[node.Name] = got
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func TestTwoNodeArtifactManifestRecordsWorldInputs(t *testing.T) {
	inputs := twoNodeFixtureInputs("cp.qcow2", "qcow2", "worker.raw", string(vmtest.DiskRaw), "cp-esp", "worker-esp", "cp-fixture.json", "worker-fixture.json", "cp-node.json", "worker-node.json")
	if inputs["cp-1"].DiskFormat != "qcow2" || inputs["worker-1"].DiskFormat != string(vmtest.DiskRaw) {
		t.Fatalf("fixture input formats = %#v", inputs)
	}
	path := filepath.Join(t.TempDir(), "two-node-artifacts.json")
	if err := writeTwoNodeArtifactManifest(path, twoNodeArtifactManifest{
		VMTestRun:          "/tmp/run.json",
		WorldManifest:      "/tmp/world.json",
		HostCapabilities:   "/tmp/host-capabilities.json",
		MkosiArtifactIndex: "/tmp/mkosi-artifacts.json",
		ControlPlaneRunDir: "/tmp/cp-run",
		WorkerRunDir:       "/tmp/worker-run",
		NodeResults: map[string]string{
			"cp-1":     "/tmp/cp-run/result.json",
			"worker-1": "/tmp/worker-run/result.json",
		},
		NodeScenarios: map[string]string{
			"cp-1":     "/tmp/cp-run/scenario.json",
			"worker-1": "/tmp/worker-run/scenario.json",
		},
		LaunchCommands: map[string]string{
			"cp-1":     "/tmp/cp-run/vm/launch-command.txt",
			"worker-1": "/tmp/worker-run/vm/launch-command.txt",
		},
		DomainXMLs: map[string]string{
			"cp-1":     "/tmp/cp-run/vm/domain.xml",
			"worker-1": "/tmp/worker-run/vm/domain.xml",
		},
		InstalledRuntimeInputs: map[string]string{
			"cp-1":     "/tmp/cp-run/manifests/installed-runtime.json",
			"worker-1": "/tmp/worker-run/manifests/installed-runtime.json",
		},
		VSockTranscripts: map[string]string{
			"cp-1":     "/tmp/cp-run/vm/vsock-transcript.jsonl",
			"worker-1": "/tmp/worker-run/vm/vsock-transcript.jsonl",
		},
		FixtureInputs:            inputs,
		FixtureProducerScenarios: map[string]string{"cp-1": "/tmp/fixture-cp/scenario.json", "worker-1": "/tmp/fixture-worker/scenario.json"},
		FixtureProducerResults:   map[string]string{"cp-1": "/tmp/fixture-cp/result.json", "worker-1": "/tmp/fixture-worker/result.json"},
		KubeconfigMetadata:       "/tmp/run/operator-kubeconfig-metadata.json",
		BootstrapFixture:         (&bootstrapFixtureInputs{Manifests: []string{"/tmp/cni.yaml"}, Waits: []string{"nodes-ready"}}).manifestValue(),
		SerialLogs:               map[string]string{"cp-1": "/tmp/cp-run/vm/runtime-serial.log", "worker-1": "/tmp/worker-run/vm/runtime-serial.log"},
		Diagnostics:              map[string]string{"cp-1": "/tmp/cp-guest/diagnostics-summary.json", "worker-1": "/tmp/worker-guest/diagnostics-summary.json"},
		KubectlDiagnostics:       map[string]string{"nodesWide": "/tmp/run/kubectl-get-nodes-wide.txt"},
	}); err != nil {
		t.Fatalf("writeTwoNodeArtifactManifest() error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read artifact manifest: %v", err)
	}
	var manifest twoNodeArtifactManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("decode artifact manifest: %v", err)
	}
	if manifest.FixtureInputs["cp-1"].FixtureManifest != "cp-fixture.json" || manifest.FixtureInputs["worker-1"].NodeMetadata != "worker-node.json" {
		t.Fatalf("artifact manifest fixture inputs = %#v", manifest.FixtureInputs)
	}
	if manifest.VMTestRun != "/tmp/run.json" || manifest.WorldManifest != "/tmp/world.json" || manifest.HostCapabilities != "/tmp/host-capabilities.json" || manifest.MkosiArtifactIndex != "/tmp/mkosi-artifacts.json" {
		t.Fatalf("artifact manifest world provenance = %q %q %q %q", manifest.VMTestRun, manifest.WorldManifest, manifest.HostCapabilities, manifest.MkosiArtifactIndex)
	}
	if manifest.FixtureProducerScenarios["cp-1"] != "/tmp/fixture-cp/scenario.json" || manifest.FixtureProducerResults["worker-1"] != "/tmp/fixture-worker/result.json" {
		t.Fatalf("artifact manifest fixture provenance = %#v %#v", manifest.FixtureProducerScenarios, manifest.FixtureProducerResults)
	}
	if manifest.Diagnostics["cp-1"] != "/tmp/cp-guest/diagnostics-summary.json" || manifest.Diagnostics["worker-1"] != "/tmp/worker-guest/diagnostics-summary.json" {
		t.Fatalf("artifact manifest diagnostics = %#v", manifest.Diagnostics)
	}
	if manifest.SerialLogs["cp-1"] != "/tmp/cp-run/vm/runtime-serial.log" || manifest.SerialLogs["worker-1"] != "/tmp/worker-run/vm/runtime-serial.log" {
		t.Fatalf("artifact manifest serial logs = %#v", manifest.SerialLogs)
	}
	if manifest.NodeResults["cp-1"] != "/tmp/cp-run/result.json" || manifest.LaunchCommands["worker-1"] != "/tmp/worker-run/vm/launch-command.txt" {
		t.Fatalf("artifact manifest node artifacts = %#v %#v", manifest.NodeResults, manifest.LaunchCommands)
	}
	if manifest.DomainXMLs["cp-1"] != "/tmp/cp-run/vm/domain.xml" || manifest.DomainXMLs["worker-1"] != "/tmp/worker-run/vm/domain.xml" {
		t.Fatalf("artifact manifest domain XMLs = %#v", manifest.DomainXMLs)
	}
	if manifest.NodeScenarios["cp-1"] != "/tmp/cp-run/scenario.json" || manifest.NodeScenarios["worker-1"] != "/tmp/worker-run/scenario.json" {
		t.Fatalf("artifact manifest node scenarios = %#v", manifest.NodeScenarios)
	}
	if manifest.InstalledRuntimeInputs["cp-1"] != "/tmp/cp-run/manifests/installed-runtime.json" || manifest.VSockTranscripts["worker-1"] != "/tmp/worker-run/vm/vsock-transcript.jsonl" {
		t.Fatalf("artifact manifest runtime artifacts = %#v %#v", manifest.InstalledRuntimeInputs, manifest.VSockTranscripts)
	}
	if manifest.KubeconfigMetadata != "/tmp/run/operator-kubeconfig-metadata.json" {
		t.Fatalf("artifact manifest kubeconfig metadata = %q", manifest.KubeconfigMetadata)
	}
	if manifest.BootstrapFixture == nil || !stringSlicesEqual(manifest.BootstrapFixture.Manifests, []string{"/tmp/cni.yaml"}) || !stringSlicesEqual(manifest.BootstrapFixture.Waits, []string{"nodes-ready"}) {
		t.Fatalf("artifact manifest bootstrap fixture = %#v", manifest.BootstrapFixture)
	}
	if manifest.KubectlDiagnostics["nodesWide"] != "/tmp/run/kubectl-get-nodes-wide.txt" {
		t.Fatalf("artifact manifest kubectl diagnostics = %#v", manifest.KubectlDiagnostics)
	}
}

func TestPlanTwoNodeWorldSmokeRunWritesSetupFailureForMissingPublishedFixture(t *testing.T) {
	world := twoNodeTestWorld(t)
	run, err := planTwoNodeWorldSmokeRun(world, t.TempDir(), "v1.36.1", vmtest.KVMOff)
	if err == nil || !strings.Contains(err.Error(), "published installed runtime fixture is missing") {
		t.Fatalf("planTwoNodeWorldSmokeRun() error = %v, want missing published fixture", err)
	}
	if run.WorldScenario == nil {
		t.Fatal("planTwoNodeWorldSmokeRun() did not return world scenario on setup failure")
	}
	data, err := os.ReadFile(run.WorldScenario.ResultPath)
	if err != nil {
		t.Fatalf("read world setup result: %v", err)
	}
	var result struct {
		Status         vmtest.WorldStatus `json:"status"`
		FailureSummary string             `json:"failureSummary"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("decode world setup result: %v", err)
	}
	if result.Status != vmtest.WorldStatusSetupFailed || !strings.Contains(result.FailureSummary, "published installed runtime fixture is missing") {
		t.Fatalf("world setup result = %#v", result)
	}
}

func TestPlanTwoNodeWorldSmokeRunPrefersWorldPublishedFixtures(t *testing.T) {
	world := twoNodeTestWorld(t)
	world.RunIndex = filepath.Join(world.RunDir, "custom-run.json")
	repo := t.TempDir()
	writeKatlctlPublishedInstalledRuntimeFixture(t, vmtest.DefaultVMTestCacheDir(repo), "repo-cp", "cp-1", vmtest.ControlPlane)
	writeKatlctlPublishedInstalledRuntimeFixture(t, vmtest.DefaultVMTestCacheDir(repo), "repo-worker", "worker-1", vmtest.Worker)
	writeKatlctlPublishedInstalledRuntimeFixture(t, world.CacheDir, "world-cp", "cp-1", vmtest.ControlPlane)
	writeKatlctlPublishedInstalledRuntimeFixture(t, world.CacheDir, "world-worker", "worker-1", vmtest.Worker)
	world.ResourceManifest = filepath.Join(world.RunDir, "resource-test-manifest.json")
	world.ResourceDigest = strings.Repeat("a", 64)

	run, err := planTwoNodeWorldSmokeRun(world, repo, "v1.36.1", vmtest.KVMOff)
	if err != nil {
		t.Fatalf("planTwoNodeWorldSmokeRun() error = %v", err)
	}
	assertFileContent(t, run.Inputs.ControlPlaneDisk, "disk-world-cp")
	assertFileContent(t, run.Inputs.WorkerDisk, "disk-world-worker")
	if !hasPathPrefix(run.Inputs.ControlPlaneFixture, run.WorldScenario.Dir) || !hasPathPrefix(run.Inputs.WorkerFixture, run.WorldScenario.Dir) {
		t.Fatalf("fixtures were not staged into world scenario: cp=%q worker=%q", run.Inputs.ControlPlaneFixture, run.Inputs.WorkerFixture)
	}
	if run.Inputs.WorldProvenance.VMTestRun != filepath.Join(world.RunDir, "custom-run.json") || run.Inputs.WorldProvenance.WorldManifest != filepath.Join(world.RunDir, "world.json") || run.Inputs.WorldProvenance.HostCapabilities != filepath.Join(world.RunDir, "host-capabilities.json") {
		t.Fatalf("world provenance = %#v", run.Inputs.WorldProvenance)
	}
	if run.Inputs.WorldProvenance.ResourceManifest != world.ResourceManifest || run.Inputs.WorldProvenance.ResourceManifestSHA256 != world.ResourceDigest {
		t.Fatalf("world resource provenance = %#v", run.Inputs.WorldProvenance)
	}
	if run.Inputs.WorldProvenance.FixtureProducerResults["cp-1"] != filepath.Join(world.ScenarioDir, "first-install-installed-runtime-fixture-cp-1-control-plane", "result.json") {
		t.Fatalf("fixture producer results = %#v", run.Inputs.WorldProvenance.FixtureProducerResults)
	}
}

func TestPlanTwoNodeWorldSmokeRunRejectsRepoOnlyPublishedFixtures(t *testing.T) {
	world := twoNodeTestWorld(t)
	repo := t.TempDir()
	writeKatlctlPublishedInstalledRuntimeFixture(t, vmtest.DefaultVMTestCacheDir(repo), "repo-cp", "cp-1", vmtest.ControlPlane)
	writeKatlctlPublishedInstalledRuntimeFixture(t, vmtest.DefaultVMTestCacheDir(repo), "repo-worker", "worker-1", vmtest.Worker)

	run, err := planTwoNodeWorldSmokeRun(world, repo, "v1.36.1", vmtest.KVMOff)
	if err == nil || !strings.Contains(err.Error(), "published installed runtime fixture is missing") {
		t.Fatalf("planTwoNodeWorldSmokeRun() error = %v, want missing world fixture", err)
	}
	if run.WorldScenario == nil {
		t.Fatal("planTwoNodeWorldSmokeRun() did not return world scenario on setup failure")
	}
	data, err := os.ReadFile(run.WorldScenario.ResultPath)
	if err != nil {
		t.Fatalf("read world setup result: %v", err)
	}
	var result struct {
		Status         vmtest.WorldStatus `json:"status"`
		FailureSummary string             `json:"failureSummary"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("decode world setup result: %v", err)
	}
	if result.Status != vmtest.WorldStatusSetupFailed || !strings.Contains(result.FailureSummary, "published installed runtime fixture is missing") {
		t.Fatalf("world setup result = %#v", result)
	}
}

func twoNodeTestWorld(t *testing.T) vmtest.World {
	t.Helper()
	root := t.TempDir()
	leaseFile := filepath.Join(root, "network", "leases.json")
	if err := os.MkdirAll(filepath.Dir(leaseFile), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(leaseFile, []byte(`{}`), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	return vmtest.World{
		APIVersion:  vmtest.WorldAPIVersion,
		Kind:        vmtest.WorldKind,
		RunID:       "run-1",
		RunDir:      root,
		CacheDir:    filepath.Join(root, "cache"),
		ArtifactDir: filepath.Join(root, "artifacts"),
		ScenarioDir: filepath.Join(root, "scenarios"),
		Network: vmtest.WorldNetwork{
			Backend:   vmtest.NetworkLibvirt,
			Name:      "katl-default",
			CIDR:      "10.77.0.0/24",
			Gateway:   "10.77.0.1",
			LeaseFile: leaseFile,
		},
		Libvirt: vmtest.WorldLibvirt{
			URI:          "qemu:///system",
			Network:      "katl-default",
			StoragePool:  "default",
			StoragePath:  "/var/lib/libvirt/images",
			DomainPrefix: "katl-run-1",
		},
		Capabilities: map[string]vmtest.WorldStatus{"libvirt": vmtest.WorldStatusPassed},
	}
}

func TestTwoNodeHostToolPrereqsUseSelectedKubectl(t *testing.T) {
	t.Setenv("KATL_VMTEST_KUBECTL", "/tmp/selected-kubectl")
	var checked []string
	missing := twoNodeHostToolPrereqs(func(name string) (string, error) {
		checked = append(checked, name)
		return name, nil
	}, func(context.Context) error { return nil })
	if len(missing) != 0 {
		t.Fatalf("missing prereqs = %#v", missing)
	}
	if !slices.Contains(checked, "/tmp/selected-kubectl") {
		t.Fatalf("checked tools = %q", checked)
	}
}

func TestTwoNodeHostToolPrereqsReportExtractor(t *testing.T) {
	missing := twoNodeHostToolPrereqs(func(name string) (string, error) { return name, nil }, func(context.Context) error {
		return errors.New("fsck.erofs cannot extract images")
	})
	if len(missing) != 1 || missing[0].Name != "fsck.erofs" || !strings.Contains(missing[0].Detail, "cannot extract images") {
		t.Fatalf("missing prereqs = %#v, want the extractor failure", missing)
	}
}

func TestKubeadmImageReferences(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "kubeadm")
	content := `#!/bin/sh
case "$*" in
  "config images list --kubernetes-version v1.37.0")
    echo registry.k8s.io/kube-apiserver:v1.37.0
    echo registry.k8s.io/etcd:3.7.0-0
    ;;
  "config images list --kubernetes-version v9.2.0")
    echo registry.example/control-plane:v9.2.0
    echo registry.example/etcd:future-image
    ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(binary, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		version string
		want    []string
	}{
		{"v1.37.0", []string{"registry.k8s.io/kube-apiserver:v1.37.0", "registry.k8s.io/etcd:3.7.0-0"}},
		{"v9.2.0", []string{"registry.example/control-plane:v9.2.0", "registry.example/etcd:future-image"}},
	} {
		got, err := kubeadmImageReferences(context.Background(), binary, tc.version)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("kubeadm images for %s = %v, %v, want %v", tc.version, got, err, tc.want)
		}
	}
}

func TestValidKubernetesImageFixtureRejectsChangedArchive(t *testing.T) {
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "images.tar")
	manifestPath := filepath.Join(dir, "manifest.json")
	images := []string{"registry.example/kube-apiserver:v1.36.0", "registry.example/etcd:fixture"}
	archive := []byte("complete image archive")
	if err := os.WriteFile(archivePath, archive, 0o644); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(archive)
	manifest := kubernetesImageCacheManifest{
		KubernetesVersion: "v1.36.0",
		Images:            images,
		ArchiveSHA256:     hex.EncodeToString(digest[:]),
		ArchiveSize:       int64(len(archive)),
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	valid, err := validKubernetesImageFixture(archivePath, manifestPath, "v1.36.0", images)
	if err != nil || !valid {
		t.Fatalf("valid fixture = %t, error = %v", valid, err)
	}
	if err := os.WriteFile(archivePath, []byte("truncated"), 0o644); err != nil {
		t.Fatal(err)
	}
	valid, err = validKubernetesImageFixture(archivePath, manifestPath, "v1.36.0", images)
	if err != nil || valid {
		t.Fatalf("changed fixture = %t, error = %v", valid, err)
	}
}

func TestRequireSmokePrereqsWritesSkippedResult(t *testing.T) {
	stateRoot := t.TempDir()
	runner := vmtest.NewRunner(vmtest.Options{
		Enabled:   true,
		StateRoot: stateRoot,
		RunID:     "skip-run",
		Missing:   vmtest.MissingSkips,
	})
	scenario := vmtest.Scenario{Name: "missing-prereq-smoke"}
	t.Run("skip", func(t *testing.T) {
		result := planStartedVMResult(t, runner, scenario)
		requireSmokePrereqs(t, runner, scenario, result, "missing prereqs", []vmtest.MissingPrerequisite{{
			Name:   "KATL_REQUIRED_INPUT",
			Detail: "set test input",
		}})
		t.Fatal("requireSmokePrereqs returned without skipping")
	})

	data, err := os.ReadFile(filepath.Join(stateRoot, "skip-run", "result.json"))
	if err != nil {
		t.Fatalf("read skipped result: %v", err)
	}
	var result vmtest.Result
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("decode skipped result: %v", err)
	}
	if result.Status != vmtest.StatusSkipped || !strings.Contains(result.FailureSummary, "missing prereqs") {
		t.Fatalf("result status = %q summary = %q", result.Status, result.FailureSummary)
	}
	if len(result.Missing) != 1 || result.Missing[0].Name != "KATL_REQUIRED_INPUT" {
		t.Fatalf("result missing prerequisites = %#v", result.Missing)
	}
}

func TestFinishTwoNodeResultWritesSmokePhase(t *testing.T) {
	stateRoot := t.TempDir()
	runner := vmtest.NewRunner(vmtest.Options{
		Enabled:   true,
		StateRoot: stateRoot,
		RunID:     "failed-run",
	})
	scenario := vmtest.Scenario{Name: "two-node"}
	result := planStartedVMResult(t, runner, scenario)
	finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, "bootstrap failed")

	data, err := os.ReadFile(filepath.Join(stateRoot, "failed-run", "result.json"))
	if err != nil {
		t.Fatalf("read result: %v", err)
	}
	var written vmtest.Result
	if err := json.Unmarshal(data, &written); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if written.Status != vmtest.StatusFailed || written.FailureSummary != "bootstrap failed" {
		t.Fatalf("result = %#v", written)
	}
	if len(written.Phases) != 1 || written.Phases[0].Name != "multi-node-smoke" || written.Phases[0].Status != vmtest.StatusFailed || written.Phases[0].FailureSummary != "bootstrap failed" {
		t.Fatalf("result phases = %#v", written.Phases)
	}
}

func TestTwoNodeSmokeArtifactManifestUsesPlannedNodeArtifacts(t *testing.T) {
	result, err := vmtest.NewRunner(vmtest.Options{
		StateRoot: t.TempDir(),
		RunID:     "run-1",
	}).Plan(vmtest.Scenario{Name: "two-node"})
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	cpResult, err := vmtest.PlannedInstalledRuntimeNodeResult(result, "cp-1")
	if err != nil {
		t.Fatalf("plan cp-1: %v", err)
	}
	workerResult, err := vmtest.PlannedInstalledRuntimeNodeResult(result, "worker-1")
	if err != nil {
		t.Fatalf("plan worker-1: %v", err)
	}
	cpResult.DomainName = "katl-cp-1"
	cpResult.MACAddress = "52:54:00:00:00:01"
	cpResult.IPAddress = "192.0.2.11"
	workerResult.DomainName = "katl-worker-1"
	workerResult.MACAddress = "52:54:00:00:00:02"
	workerResult.IPAddress = "192.0.2.12"
	nodes := []vmtest.RunningInstalledRuntimeNode{
		{Name: "cp-1", Result: cpResult},
		{Name: "worker-1", Result: workerResult},
	}
	if err := writeTwoNodeSmokeArtifactManifest(result, twoNodeSmokeInputs{
		ControlPlaneDisk:     "cp.raw",
		ControlPlaneESP:      "esp",
		ControlPlaneFixture:  "cp-fixture.json",
		ControlPlaneMetadata: "cp-node.json",
		WorkerDisk:           "worker.raw",
		WorkerESP:            "esp",
		WorkerFixture:        "worker-fixture.json",
		WorkerMetadata:       "worker-node.json",
		WorldProvenance: multiNodeWorldProvenancePaths{
			WorldManifest:            "/tmp/world.json",
			HostCapabilities:         "/tmp/host-capabilities.json",
			MkosiArtifactIndex:       "/tmp/mkosi-artifacts.json",
			NetworkLeaseFile:         "/tmp/network-leases.json",
			FixtureProducerScenarios: map[string]string{"cp-1": "/tmp/fixture-cp/scenario.json"},
			FixtureProducerResults:   map[string]string{"worker-1": "/tmp/fixture-worker/result.json"},
		},
	}, filepath.Join(result.RunDir, "agent-transcripts"), nodes, bootstrapFixtureInputs{}, nil, nil); err != nil {
		t.Fatalf("writeTwoNodeSmokeArtifactManifest() error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(result.ManifestDir, "two-node-artifacts.json"))
	if err != nil {
		t.Fatalf("read artifact manifest: %v", err)
	}
	var manifest twoNodeArtifactManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("decode artifact manifest: %v", err)
	}
	if manifest.ControlPlaneRunDir != cpResult.RunDir || manifest.WorkerRunDir != workerResult.RunDir {
		t.Fatalf("run dirs = %q %q", manifest.ControlPlaneRunDir, manifest.WorkerRunDir)
	}
	if manifest.SerialLogs["cp-1"] != cpResult.Artifacts.RuntimeSerial || manifest.LaunchCommands["worker-1"] != workerResult.Artifacts.LaunchCommand || manifest.DomainXMLs["cp-1"] != cpResult.Artifacts.DomainXML {
		t.Fatalf("planned artifact indexes = serial %#v launch %#v domain %#v", manifest.SerialLogs, manifest.LaunchCommands, manifest.DomainXMLs)
	}
	if manifest.NodeScenarios["cp-1"] != cpResult.Artifacts.Scenario || manifest.NodeScenarios["worker-1"] != workerResult.Artifacts.Scenario {
		t.Fatalf("planned node scenario indexes = %#v", manifest.NodeScenarios)
	}
	if manifest.NodeDomains["cp-1"] != "katl-cp-1" || manifest.NodeMACs["worker-1"] != "52:54:00:00:00:02" || manifest.NodeIPs["cp-1"] != "192.0.2.11" {
		t.Fatalf("planned node identity = domains %#v macs %#v ips %#v", manifest.NodeDomains, manifest.NodeMACs, manifest.NodeIPs)
	}
	if manifest.InstalledRuntimeInputs["worker-1"] != workerResult.Artifacts.InstalledRuntime || manifest.VSockTranscripts["cp-1"] != cpResult.Artifacts.VSockTranscript {
		t.Fatalf("planned runtime indexes = installed %#v vsock %#v", manifest.InstalledRuntimeInputs, manifest.VSockTranscripts)
	}
	if manifest.LibvirtLeases["cp-1"] != cpResult.Artifacts.LibvirtLease || manifest.LibvirtLeases["worker-1"] != workerResult.Artifacts.LibvirtLease {
		t.Fatalf("planned libvirt lease artifacts = %#v", manifest.LibvirtLeases)
	}
	if manifest.WorldManifest != "/tmp/world.json" || manifest.NetworkLeases != "/tmp/network-leases.json" || manifest.FixtureProducerScenarios["cp-1"] != "/tmp/fixture-cp/scenario.json" {
		t.Fatalf("planned provenance = %#v", manifest)
	}
}

func TestNodeArtifactPaths(t *testing.T) {
	nodes := []vmtest.RunningInstalledRuntimeNode{
		{
			Name: "cp-1",
			Result: vmtest.Result{Artifacts: vmtest.ArtifactPaths{
				Scenario:         "/tmp/cp-1/scenario.json",
				Result:           "/tmp/cp-1/result.json",
				LaunchCommand:    "/tmp/cp-1/vm/launch-command.txt",
				DomainXML:        "/tmp/cp-1/vm/domain.xml",
				InstalledRuntime: "/tmp/cp-1/manifests/installed-runtime.json",
				RuntimeSerial:    "/tmp/cp-1/vm/runtime-serial.log",
				VSockTranscript:  "/tmp/cp-1/vm/vsock-transcript.jsonl",
			}},
		},
		{
			Name: "",
			Result: vmtest.Result{Artifacts: vmtest.ArtifactPaths{
				Scenario: "/tmp/ignored/scenario.json",
				Result:   "/tmp/ignored/result.json",
			}},
		},
		{
			Name: "worker-1",
			Result: vmtest.Result{Artifacts: vmtest.ArtifactPaths{
				Scenario:         "/tmp/worker-1/scenario.json",
				Result:           "/tmp/worker-1/result.json",
				LaunchCommand:    "/tmp/worker-1/vm/launch-command.txt",
				DomainXML:        "/tmp/worker-1/vm/domain.xml",
				InstalledRuntime: "/tmp/worker-1/manifests/installed-runtime.json",
				RuntimeSerial:    "/tmp/worker-1/vm/runtime-serial.log",
				VSockTranscript:  "/tmp/worker-1/vm/vsock-transcript.jsonl",
			}},
		},
	}

	if got := nodeResultPaths(nodes); got["cp-1"] != "/tmp/cp-1/result.json" || got["worker-1"] != "/tmp/worker-1/result.json" || len(got) != 2 {
		t.Fatalf("node result paths = %#v", got)
	}
	if got := nodeScenarioPaths(nodes); got["cp-1"] != "/tmp/cp-1/scenario.json" || got["worker-1"] != "/tmp/worker-1/scenario.json" || len(got) != 2 {
		t.Fatalf("node scenario paths = %#v", got)
	}
	if got := launchCommandPaths(nodes); got["cp-1"] != "/tmp/cp-1/vm/launch-command.txt" || got["worker-1"] != "/tmp/worker-1/vm/launch-command.txt" || len(got) != 2 {
		t.Fatalf("launch command paths = %#v", got)
	}
	if got := domainXMLPaths(nodes); got["cp-1"] != "/tmp/cp-1/vm/domain.xml" || got["worker-1"] != "/tmp/worker-1/vm/domain.xml" || len(got) != 2 {
		t.Fatalf("domain XML paths = %#v", got)
	}
	if got := installedRuntimeInputPaths(nodes); got["cp-1"] != "/tmp/cp-1/manifests/installed-runtime.json" || got["worker-1"] != "/tmp/worker-1/manifests/installed-runtime.json" || len(got) != 2 {
		t.Fatalf("installed runtime input paths = %#v", got)
	}
	if got := serialLogPaths(nodes); got["cp-1"] != "/tmp/cp-1/vm/runtime-serial.log" || got["worker-1"] != "/tmp/worker-1/vm/runtime-serial.log" || len(got) != 2 {
		t.Fatalf("serial log paths = %#v", got)
	}
	if got := vsockTranscriptPaths(nodes); got["cp-1"] != "/tmp/cp-1/vm/vsock-transcript.jsonl" || got["worker-1"] != "/tmp/worker-1/vm/vsock-transcript.jsonl" || len(got) != 2 {
		t.Fatalf("vsock transcript paths = %#v", got)
	}
	if got := launchCommandPaths([]vmtest.RunningInstalledRuntimeNode{{Name: "cp-1"}}); got != nil {
		t.Fatalf("empty launch command paths = %#v", got)
	}
	if got := domainXMLPaths([]vmtest.RunningInstalledRuntimeNode{{Name: "cp-1"}}); got != nil {
		t.Fatalf("empty domain XML paths = %#v", got)
	}
}

func TestWriteKubeconfigMetadata(t *testing.T) {
	dir := t.TempDir()
	kubeconfigPath := filepath.Join(dir, "operator-kubeconfig.yaml")
	metadataPath := filepath.Join(dir, "metadata", "operator-kubeconfig-metadata.json")
	if err := os.WriteFile(kubeconfigPath, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	if err := writeKubeconfigMetadata(kubeconfigPath, metadataPath); err != nil {
		t.Fatalf("writeKubeconfigMetadata() error = %v", err)
	}
	var metadata kubeconfigMetadata
	data, err := os.ReadFile(metadataPath)
	if err != nil {
		t.Fatalf("read metadata: %v", err)
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if metadata.Path != kubeconfigPath || !metadata.Exists || metadata.SizeBytes == 0 || metadata.Mode != "0600" || metadata.Modified == "" || metadata.StatError != "" {
		t.Fatalf("metadata = %#v", metadata)
	}
	if strings.Contains(string(data), "apiVersion") || strings.Contains(string(data), "Config") {
		t.Fatalf("metadata leaked kubeconfig content:\n%s", data)
	}

	missingPath := filepath.Join(dir, "missing.yaml")
	missingMetadataPath := filepath.Join(dir, "missing-metadata.json")
	if err := writeKubeconfigMetadata(missingPath, missingMetadataPath); err != nil {
		t.Fatalf("write missing kubeconfig metadata: %v", err)
	}
	data, err = os.ReadFile(missingMetadataPath)
	if err != nil {
		t.Fatalf("read missing metadata: %v", err)
	}
	metadata = kubeconfigMetadata{}
	if err := json.Unmarshal(data, &metadata); err != nil {
		t.Fatalf("decode missing metadata: %v", err)
	}
	if metadata.Path != missingPath || metadata.Exists || metadata.SizeBytes != 0 || metadata.Mode != "" || metadata.Modified != "" || metadata.StatError != "" {
		t.Fatalf("missing metadata = %#v", metadata)
	}
}

func TestBootstrapFixtureInputsFromEnv(t *testing.T) {
	t.Setenv("KATL_BOOTSTRAP_MANIFESTS", strings.Join([]string{"/tmp/01-cni.yaml", " /tmp/02-workload.yaml "}, string(os.PathListSeparator)))
	t.Setenv("KATL_BOOTSTRAP_MANIFEST", " /tmp/03-extra.yaml ")
	t.Setenv("KATL_BOOTSTRAP_WAITS", "\napi-ready\npods-ready:kube-system:k8s-app=kube-dns\n")
	t.Setenv("KATL_BOOTSTRAP_WAIT", " nodes-ready ")

	got := bootstrapFixtureInputsFromEnv()
	if !stringSlicesEqual(got.Manifests, []string{"/tmp/01-cni.yaml", "/tmp/02-workload.yaml", "/tmp/03-extra.yaml"}) {
		t.Fatalf("bootstrap manifests = %#v", got.Manifests)
	}
	if !stringSlicesEqual(got.Waits, []string{"api-ready", "pods-ready:kube-system:k8s-app=kube-dns", "nodes-ready"}) {
		t.Fatalf("bootstrap waits = %#v", got.Waits)
	}
	if got.empty() {
		t.Fatalf("bootstrap fixture reported empty: %#v", got)
	}
	if got.manifestValue() == nil {
		t.Fatalf("bootstrap fixture manifest value is nil for non-empty fixture")
	}

	t.Setenv("KATL_BOOTSTRAP_MANIFESTS", "")
	t.Setenv("KATL_BOOTSTRAP_MANIFEST", "")
	t.Setenv("KATL_BOOTSTRAP_WAITS", "")
	t.Setenv("KATL_BOOTSTRAP_WAIT", "")
	if got := bootstrapFixtureInputsFromEnv(); !got.empty() || got.manifestValue() != nil {
		t.Fatalf("empty bootstrap fixture = %#v", got)
	}
}

func TestUsableClusterBootstrapFixtureInputs(t *testing.T) {
	repo := katlRepoRoot(t)
	got := usableClusterBootstrapFixtureInputs(repo)
	if !stringSlicesEqual(got.Manifests, []string{
		filepath.Join(repo, "internal", "vmtest", "scenarios", "testdata", "bootstrap", "cross-node-workload.yaml"),
	}) {
		t.Fatalf("usable fixture manifests = %#v", got.Manifests)
	}
	if !stringSlicesEqual(got.PreWaits, []string{
		"nodes-ready",
	}) {
		t.Fatalf("usable fixture pre-waits = %#v", got.PreWaits)
	}
	if !stringSlicesEqual(got.Waits, []string{
		"rollout-status:katl-vmtest:deployment/net-server",
		"condition:katl-vmtest:job/net-client:Complete",
	}) {
		t.Fatalf("usable fixture waits = %#v", got.Waits)
	}
	for _, path := range got.Manifests {
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			t.Fatalf("usable fixture manifest %s stat = %v, info = %#v", path, err, info)
		}
	}
	cniConfig, err := os.ReadFile(filepath.Join(repo, "internal", "vmtest", "scenarios", "testdata", "bootstrap", "bridge-cni.conflist"))
	if err != nil {
		t.Fatalf("read test CNI fixture: %v", err)
	}
	if !strings.Contains(string(cniConfig), `"type": "bridge"`) || !strings.Contains(string(cniConfig), `"gateway": "__POD_GATEWAY__"`) {
		t.Fatalf("test CNI fixture must make the per-node pod gateway explicit:\n%s", cniConfig)
	}
}

func TestBootstrapFixtureInputsForRunStartsWithRepoFixtureAndAppendsEnv(t *testing.T) {
	repo := katlRepoRoot(t)
	t.Setenv("KATL_BOOTSTRAP_MANIFEST", "/tmp/extra.yaml")
	t.Setenv("KATL_BOOTSTRAP_WAIT", "resource-exists:katl-vmtest:job/net-client")

	got := bootstrapFixtureInputsForRun(repo)
	if len(got.Manifests) != 2 || got.Manifests[1] != "/tmp/extra.yaml" {
		t.Fatalf("fixture manifests = %#v", got.Manifests)
	}
	if !stringSlicesEqual(got.PreWaits, []string{"nodes-ready"}) {
		t.Fatalf("fixture pre-waits = %#v", got.PreWaits)
	}
	if len(got.Waits) != 3 || got.Waits[2] != "resource-exists:katl-vmtest:job/net-client" {
		t.Fatalf("fixture waits = %#v", got.Waits)
	}
	if !strings.Contains(got.Manifests[0], "testdata/bootstrap/cross-node-workload.yaml") {
		t.Fatalf("fixture does not start with repo workload manifest: %#v", got.Manifests)
	}
}

func TestStageBootstrapFixtureInputs(t *testing.T) {
	sourceDir := t.TempDir()
	manifestOne := filepath.Join(sourceDir, "01-cni.yaml")
	manifestTwo := filepath.Join(sourceDir, "02-workload.yaml")
	if err := os.WriteFile(manifestOne, []byte("kind: ConfigMap\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestTwo, []byte("kind: Job\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := stageBootstrapFixtureInputs(t.TempDir(), bootstrapFixtureInputs{
		Manifests: []string{manifestOne, manifestTwo},
		PreWaits:  []string{"nodes-ready"},
		Waits:     []string{"condition:default:job/smoke:Complete"},
	})
	if err != nil {
		t.Fatalf("stageBootstrapFixtureInputs() error = %v", err)
	}
	if len(got.Manifests) != 2 || filepath.Base(got.Manifests[0]) != "01-01-cni.yaml" || filepath.Base(got.Manifests[1]) != "02-02-workload.yaml" {
		t.Fatalf("staged manifests = %#v", got.Manifests)
	}
	if !stringSlicesEqual(got.PreWaits, []string{"nodes-ready"}) {
		t.Fatalf("staged pre-waits = %#v", got.PreWaits)
	}
	if !stringSlicesEqual(got.Waits, []string{"condition:default:job/smoke:Complete"}) {
		t.Fatalf("staged waits = %#v", got.Waits)
	}
	data, err := os.ReadFile(got.Manifests[1])
	if err != nil {
		t.Fatalf("read staged fixture: %v", err)
	}
	if string(data) != "kind: Job\n" {
		t.Fatalf("staged fixture content = %q", data)
	}
}

func TestAppendBootstrapFixtureArgs(t *testing.T) {
	got := appendBootstrapFixtureArgs([]string{"cluster", "bootstrap"}, bootstrapFixtureInputs{
		Manifests: []string{"/tmp/01-cni.yaml", "/tmp/02-workload.yaml"},
		PreWaits:  []string{"nodes-ready"},
		Waits:     []string{"pods-ready:kube-system:k8s-app=kube-dns", "nodes-ready"},
	})
	want := []string{
		"cluster", "bootstrap",
		"--bootstrap-manifest", "/tmp/01-cni.yaml",
		"--bootstrap-manifest", "/tmp/02-workload.yaml",
		"--bootstrap-pre-wait", "nodes-ready",
		"--bootstrap-wait", "pods-ready:kube-system:k8s-app=kube-dns",
		"--bootstrap-wait", "nodes-ready",
	}
	if !stringSlicesEqual(got, want) {
		t.Fatalf("bootstrap args = %#v, want %#v", got, want)
	}
}

func stringSlicesEqual(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestKubectlDiagnosticPathsAndCommands(t *testing.T) {
	paths := kubectlDiagnosticPaths("/tmp/run")
	for name, want := range map[string]string{
		"clusterInfo":    "/tmp/run/kubectl-cluster-info.txt",
		"events":         "/tmp/run/kubectl-get-events.txt",
		"kubeSystemPods": "/tmp/run/kubectl-get-pods-kube-system.txt",
		"nodesWide":      "/tmp/run/kubectl-get-nodes-wide.txt",
		"workloadJob":    "/tmp/run/kubectl-get-job-net-client.txt",
		"workloadLogs":   "/tmp/run/kubectl-logs-net-client.txt",
		"workloadPods":   "/tmp/run/kubectl-get-pods-katl-vmtest.txt",
	} {
		if paths[name] != want {
			t.Fatalf("kubectl diagnostic path %s = %q, want %q in %#v", name, paths[name], want, paths)
		}
	}
	if got := kubectlDiagnosticPaths(""); got != nil {
		t.Fatalf("kubectlDiagnosticPaths(\"\") = %#v, want nil", got)
	}

	commands := kubectlDiagnosticCommands("/tmp/kubeconfig.yaml")
	if len(commands) != 7 {
		t.Fatalf("kubectl diagnostic command count = %d, want 7: %#v", len(commands), commands)
	}
	for _, command := range commands {
		if len(command.Argv) < 3 || command.Argv[0] != "kubectl" || command.Argv[1] != "--kubeconfig" || command.Argv[2] != "/tmp/kubeconfig.yaml" {
			t.Fatalf("kubectl diagnostic command %s argv = %#v", command.Name, command.Argv)
		}
	}
	if !kubectlDiagnosticCommandHasArgs(commands, "nodesWide", "get", "nodes", "-o", "wide") {
		t.Fatalf("nodesWide diagnostic command missing expected args: %#v", commands)
	}
	if !kubectlDiagnosticCommandHasArgs(commands, "kubeSystemPods", "-n", "kube-system", "get", "pods", "-o", "wide") {
		t.Fatalf("kubeSystemPods diagnostic command missing expected args: %#v", commands)
	}
	if !kubectlDiagnosticCommandHasArgs(commands, "workloadPods", "-n", "katl-vmtest", "get", "pods", "-o", "wide") {
		t.Fatalf("workloadPods diagnostic command missing expected args: %#v", commands)
	}
	if !kubectlDiagnosticCommandHasArgs(commands, "workloadJob", "-n", "katl-vmtest", "get", "job/net-client", "-o", "wide") {
		t.Fatalf("workloadJob diagnostic command missing expected args: %#v", commands)
	}
	if !kubectlDiagnosticCommandHasArgs(commands, "workloadLogs", "-n", "katl-vmtest", "logs", "-l", "app=net-client", "--all-containers=true", "--prefix") {
		t.Fatalf("workloadLogs diagnostic command missing expected args: %#v", commands)
	}
	if !kubectlDiagnosticCommandHasArgs(commands, "events", "get", "events", "-A", "--sort-by=.lastTimestamp") {
		t.Fatalf("events diagnostic command missing expected args: %#v", commands)
	}
	if !kubectlDiagnosticCommandHasArgs(commands, "clusterInfo", "cluster-info") {
		t.Fatalf("clusterInfo diagnostic command missing expected args: %#v", commands)
	}

	t.Setenv("KATL_VMTEST_KUBECTL", "/tmp/selected-kubectl")
	for _, command := range kubectlDiagnosticCommands("/tmp/kubeconfig.yaml") {
		if len(command.Argv) == 0 || command.Argv[0] != "/tmp/selected-kubectl" {
			t.Fatalf("kubectl diagnostic command %s argv = %#v, want selected kubectl", command.Name, command.Argv)
		}
	}
}

func TestCollectKubectlDiagnosticsIfKubeconfigExistsSkipsMissingKubeconfig(t *testing.T) {
	runDir := t.TempDir()
	if collectKubectlDiagnosticsIfKubeconfigExists("", runDir) {
		t.Fatalf("collectKubectlDiagnosticsIfKubeconfigExists() collected for empty kubeconfig")
	}
	if collectKubectlDiagnosticsIfKubeconfigExists(filepath.Join(runDir, "missing.yaml"), runDir) {
		t.Fatalf("collectKubectlDiagnosticsIfKubeconfigExists() collected for missing kubeconfig")
	}
	if _, err := os.Stat(filepath.Join(runDir, "kubectl-get-nodes-wide.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected kubectl diagnostics file for missing kubeconfig: %v", err)
	}
}

func kubectlDiagnosticCommandHasArgs(commands []kubectlDiagnosticCommand, name string, args ...string) bool {
	for _, command := range commands {
		if command.Name != name {
			continue
		}
		for i := 0; i <= len(command.Argv)-len(args); i++ {
			matched := true
			for j, want := range args {
				if command.Argv[i+j] != want {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
		}
	}
	return false
}

func TestDiagnosticSummaryPaths(t *testing.T) {
	got := diagnosticSummaryPaths([]vmtest.RunningInstalledRuntimeNode{
		{Name: "cp-1", Result: vmtest.Result{Artifacts: vmtest.ArtifactPaths{GuestDir: "/tmp/cp-guest"}}},
		{Name: "worker-1", Result: vmtest.Result{Artifacts: vmtest.ArtifactPaths{GuestDir: "/tmp/worker-guest"}}},
		{Name: "ignored"},
	})
	if got["cp-1"] != "/tmp/cp-guest/diagnostics-summary.json" || got["worker-1"] != "/tmp/worker-guest/diagnostics-summary.json" {
		t.Fatalf("diagnostic summary paths = %#v", got)
	}
}

func TestSerialLogPaths(t *testing.T) {
	got := serialLogPaths([]vmtest.RunningInstalledRuntimeNode{
		{Name: "cp-1", Result: vmtest.Result{Artifacts: vmtest.ArtifactPaths{RuntimeSerial: "/tmp/cp-run/vm/runtime-serial.log"}}},
		{Name: "worker-1", Result: vmtest.Result{Artifacts: vmtest.ArtifactPaths{RuntimeSerial: "/tmp/worker-run/vm/runtime-serial.log"}}},
		{Name: "ignored"},
	})
	if got["cp-1"] != "/tmp/cp-run/vm/runtime-serial.log" || got["worker-1"] != "/tmp/worker-run/vm/runtime-serial.log" {
		t.Fatalf("serial log paths = %#v", got)
	}
}

func TestBootstrapDiagnosticsAreNodeAware(t *testing.T) {
	cp := bootstrapDiagnostics("cp-1")
	if !diagnosticCommand(cp, "etc-kubernetes-mount") || !diagnosticCommand(cp, "kubeadm-version") {
		t.Fatalf("control-plane diagnostics commands = %#v", cp.Commands)
	}
	for _, want := range []string{"crictl-pods", "network-addresses", "network-routes", "kube-proxy-helper-conntrack", "kube-proxy-helper-iptables-nft", "kube-proxy-helper-ipvsadm", "kube-proxy-helper-ipset", "kube-proxy-modules-loaded", "kube-proxy-ipvs-module", "kube-proxy-br-netfilter-module", "cni-fixture-config", "kubeadm-journal", "kubeadm-pki", "kubelet-state", "kubernetes-logs", "kubernetes-log-tail"} {
		if !diagnosticCommand(cp, want) {
			t.Fatalf("control-plane diagnostics commands = %#v, want %s", cp.Commands, want)
		}
	}
	if !diagnosticFile(cp, "admin-kubeconfig", "/etc/kubernetes/admin.conf") {
		t.Fatalf("control-plane diagnostics files = %#v, want admin kubeconfig", cp.Files)
	}
	if !diagnosticFile(cp, "kube-apiserver-manifest", "/etc/kubernetes/manifests/kube-apiserver.yaml") || !diagnosticFile(cp, "etcd-manifest", "/etc/kubernetes/manifests/etcd.yaml") {
		t.Fatalf("control-plane diagnostics files = %#v, want static pod manifests", cp.Files)
	}
	if !diagnosticJournalUnit(cp, "runtime-handoff", "katl-boot-health.service") || !diagnosticJournalUnit(cp, "container-runtime", "containerd.service") || !diagnosticJournalUnit(cp, "katlc-agent", "katlc-agent.service") {
		t.Fatalf("control-plane diagnostics journals = %#v", cp.Journals)
	}

	joiningCP := bootstrapDiagnostics("cp-2")
	if !diagnosticFile(joiningCP, "kubeadm-config", "/etc/katl/kubeadm/control-plane/config.yaml") {
		t.Fatalf("joining control-plane diagnostics files = %#v, want control-plane kubeadm config", joiningCP.Files)
	}
	if !diagnosticFile(joiningCP, "admin-kubeconfig", "/etc/kubernetes/admin.conf") || !diagnosticFile(joiningCP, "etcd-manifest", "/etc/kubernetes/manifests/etcd.yaml") {
		t.Fatalf("joining control-plane diagnostics files = %#v, want control-plane artifacts", joiningCP.Files)
	}

	worker := bootstrapDiagnostics("worker-1")
	if !diagnosticFile(worker, "kubeadm-config", "/etc/katl/kubeadm/worker/config.yaml") {
		t.Fatalf("worker diagnostics files = %#v, want worker kubeadm config", worker.Files)
	}
	for _, want := range []string{"crictl-pods", "network-addresses", "network-routes", "kube-proxy-helper-conntrack", "kube-proxy-helper-iptables-nft", "kube-proxy-helper-ipvsadm", "kube-proxy-helper-ipset", "kube-proxy-modules-loaded", "kube-proxy-ipvs-module", "kube-proxy-br-netfilter-module", "cni-fixture-config", "kubeadm-journal", "kubeadm-pki", "kubelet-state", "kubernetes-logs", "kubernetes-log-tail"} {
		if !diagnosticCommand(worker, want) {
			t.Fatalf("worker diagnostics commands = %#v, want %s", worker.Commands, want)
		}
	}
	if diagnosticFile(worker, "admin-kubeconfig", "/etc/kubernetes/admin.conf") {
		t.Fatalf("worker diagnostics files = %#v, must not read control-plane admin kubeconfig", worker.Files)
	}
	if diagnosticFile(worker, "kube-apiserver-manifest", "/etc/kubernetes/manifests/kube-apiserver.yaml") {
		t.Fatalf("worker diagnostics files = %#v, must not expect control-plane static pods", worker.Files)
	}
}

func diagnosticCommand(plan vmtest.GuestDiagnostics, name string) bool {
	for _, command := range plan.Commands {
		if command.Name == name {
			return true
		}
	}
	return false
}

func diagnosticFile(plan vmtest.GuestDiagnostics, name, path string) bool {
	for _, file := range plan.Files {
		if file.Name == name && file.Path == path {
			return true
		}
	}
	return false
}

func diagnosticJournalUnit(plan vmtest.GuestDiagnostics, name, unit string) bool {
	for _, journal := range plan.Journals {
		if journal.Name != name {
			continue
		}
		for _, got := range journal.Units {
			if got == unit {
				return true
			}
		}
	}
	return false
}

func TestVerifyTwoNodeBootstrapTranscriptsChecksKubeadmRoles(t *testing.T) {
	dir := t.TempDir()
	writeTranscriptEntries(t, twoNodeBootstrapTranscriptPath(dir, "cp-1"), []transcriptEntry{
		{Method: "RunCommand", Argv: []string{"systemctl", "is-active", "--quiet", "katl-kubeadm-ready.target"}},
		{Method: "ReadFile", Redaction: "sensitive", SensitiveOutput: true},
		{Method: "RunCommand", Argv: []string{"kubeadm", "init", "--config", "/var/lib/katl/test-artifacts/kubeadm-init-cp-1.yaml"}, Redaction: "output", SensitiveOutput: true},
		{Method: "RunCommand", Argv: []string{"kubeadm", "token", "create", "--print-join-command"}, Redaction: "output", SensitiveOutput: true},
	})
	writeTranscriptEntries(t, twoNodeBootstrapTranscriptPath(dir, "worker-1"), []transcriptEntry{
		{Method: "RunCommand", Argv: []string{"systemctl", "is-active", "--quiet", "katl-kubeadm-ready.target"}},
		{Method: "ReadFile", Redaction: "sensitive", SensitiveOutput: true},
		{Method: "WriteFile", Redaction: "sensitive", SensitiveOutput: true, WriteBytes: 256},
		{Method: "RunCommand", Argv: []string{"kubeadm", "join", "--config", "/var/lib/katl/test-artifacts/kubeadm-join-worker-1.yaml"}, Redaction: "output", SensitiveOutput: true},
	})
	if err := verifyTwoNodeBootstrapTranscripts(dir); err != nil {
		t.Fatalf("verifyTwoNodeBootstrapTranscripts() error = %v", err)
	}

	writeTranscriptEntries(t, twoNodeBootstrapTranscriptPath(dir, "worker-1"), []transcriptEntry{
		{Method: "RunCommand", Argv: []string{"kubeadm", "init", "--config", "/etc/katl/kubeadm/control-plane/config.yaml"}, Redaction: "output", SensitiveOutput: true},
		{Method: "ReadFile", Redaction: "sensitive", SensitiveOutput: true},
		{Method: "WriteFile", Redaction: "sensitive", SensitiveOutput: true, WriteBytes: 256},
	})
	err := verifyTwoNodeBootstrapTranscripts(dir)
	if err == nil || !strings.Contains(err.Error(), "unexpected kubeadm init command on worker node") {
		t.Fatalf("verifyTwoNodeBootstrapTranscripts() error = %v, want worker init rejection", err)
	}

	writeTranscriptEntries(t, twoNodeBootstrapTranscriptPath(dir, "worker-1"), []transcriptEntry{
		{Method: "RunCommand", Argv: []string{"systemctl", "is-active", "--quiet", "katl-kubeadm-ready.target"}},
		{Method: "ReadFile", Redaction: "sensitive", SensitiveOutput: true},
		{Method: "WriteFile", Redaction: "sensitive", SensitiveOutput: true, WriteBytes: 256},
		{Method: "RunCommand", Argv: []string{"kubeadm", "join", "--config", "/var/lib/katl/test-artifacts/kubeadm-join-worker-1.yaml", "--control-plane"}, Redaction: "output", SensitiveOutput: true},
	})
	err = verifyTwoNodeBootstrapTranscripts(dir)
	if err == nil || !strings.Contains(err.Error(), "worker kubeadm join command must not include --control-plane") {
		t.Fatalf("verifyTwoNodeBootstrapTranscripts() error = %v, want worker control-plane join rejection", err)
	}

	writeTranscriptEntries(t, twoNodeBootstrapTranscriptPath(dir, "worker-1"), []transcriptEntry{
		{Method: "RunCommand", Argv: []string{"systemctl", "is-active", "--quiet", "katl-kubeadm-ready.target"}},
		{Method: "ReadFile", Redaction: "sensitive", SensitiveOutput: true},
		{Method: "WriteFile", Redaction: "sensitive", SensitiveOutput: true, WriteBytes: 256},
		{Method: "RunCommand", Argv: []string{"kubeadm", "join", "--config", "/var/lib/katl/test-artifacts/kubeadm-join-cp-1.yaml"}, Redaction: "output", SensitiveOutput: true},
	})
	err = verifyTwoNodeBootstrapTranscripts(dir)
	if err == nil || !strings.Contains(err.Error(), "worker kubeadm join command missing generated worker config path") {
		t.Fatalf("verifyTwoNodeBootstrapTranscripts() error = %v, want generated worker config path rejection", err)
	}
}

func writeTranscriptEntries(t *testing.T, path string, entries []transcriptEntry) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir transcript dir: %v", err)
	}
	var data bytes.Buffer
	for _, entry := range entries {
		if err := json.NewEncoder(&data).Encode(entry); err != nil {
			t.Fatalf("encode transcript entry: %v", err)
		}
	}
	if err := os.WriteFile(path, data.Bytes(), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
}
