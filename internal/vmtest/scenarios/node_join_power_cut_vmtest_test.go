package scenarios

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/readiness"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/vmtest"
	"gopkg.in/yaml.v3"
)

// TestInstalledRuntimeNodeJoinPowerCut cuts power to a node as soon as the
// katlctl command that bootstrapped it, joined it or applied a kubelet
// configuration to it returns. The Kubernetes state kubeadm and kubelet wrote
// must survive, because Katl flushes the state partition before it reports the
// operation as complete.
//
// The worker join is the discriminating case: nothing runs on the node after
// kubeadm join except Katl's own bookkeeping. The control-plane bootstrap is
// coverage only, because bootstrap does further work after kubeadm init.
//
// The control-plane bootstrap also fails once between kubeadm init and local
// API configuration, and is rebooted before the same command is run again. The
// rerun must finish the bootstrap that kubeadm already ran.
func TestInstalledRuntimeNodeJoinPowerCut(t *testing.T) {
	if run, ok := operationBackedWorldSmokeRun(t, "installed-runtime-node-join-power-cut", false); ok {
		runNodeJoinPowerCut(t, run)
		return
	}

	options := vmtest.DefaultOptions()
	if !options.Enabled {
		t.Skip("run through scripts/vmtest-run to prove node join power-cut durability")
	}
	_ = vmtest.RequireWorld(t)
}

func runNodeJoinPowerCut(t *testing.T, smoke operationBackedSmokeRun) {
	t.Helper()
	runner, scenario, result, inputs := smoke.Runner, smoke.Scenario, smoke.Result, smoke.Inputs
	requireVMHost(t, runner, scenario, result, vmtest.HostRequirements{Libvirt: true, OVMF: true, KVM: smoke.Options.KVM})

	repo := katlRepoRoot(t)
	dir := filepath.Join(result.RunDir, "node-join-power-cut")
	kubeconfigPath := filepath.Join(result.RunDir, "operator-kubeconfig.yaml")
	contextPath := filepath.Join(result.RunDir, "katlctl.yaml")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()

	bundle, bundleServer, err := stageOperationBackedKubernetesPayloadBundle(repo, result, smoke.WorldScenario.World.Network.Gateway, inputs.KubernetesVersion, false)
	if err != nil {
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, err.Error())
		t.Fatalf("stage Kubernetes payload bundle: %v", err)
	}
	defer bundleServer.Close()

	var cpNode, workerNode vmtest.RunningInstalledRuntimeNode
	fatalf := func(format string, args ...any) {
		t.Helper()
		message := fmt.Sprintf(format, args...)
		collectKubectlDiagnostics(kubeconfigPath, result.RunDir)
		collectTwoNodeDiagnostics("", cpNode, workerNode)
		finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusFailed, message)
		t.Fatal(message)
	}

	// Install: both nodes boot their first-installed runtime.
	for _, node := range []struct {
		running *vmtest.RunningInstalledRuntimeNode
		name    string
		disk    string
		format  string
		esp     string
		fixture string
		meta    string
		network vmtest.VMNetworkConfig
	}{
		{&cpNode, "cp-1", inputs.ControlPlaneDisk, inputs.ControlPlaneDiskFormat, inputs.ControlPlaneESP, inputs.ControlPlaneFixture, inputs.ControlPlaneMetadata, inputs.ControlPlaneNetwork},
		{&workerNode, "worker-1", inputs.WorkerDisk, inputs.WorkerDiskFormat, inputs.WorkerESP, inputs.WorkerFixture, inputs.WorkerMetadata, inputs.WorkerNetwork},
	} {
		started, err := vmtest.StartInstalledRuntimeNode(ctx, result, vmtest.InstalledRuntimeNodeConfig{
			Name: node.name,
			Runtime: vmtest.InstalledRuntimeConfig{
				Disk:            node.disk,
				DiskFormat:      vmtest.DiskFormat(node.format),
				ESPArtifacts:    node.esp,
				FixtureManifest: node.fixture,
				NodeMetadata:    node.meta,
				VM:              operationBackedVMConfigForRun(smoke, node.network, 0),
			},
		}, vmtest.VMRunner{})
		if err != nil {
			fatalf("start %s VM: %v", node.name, err)
		}
		*node.running = started
		// The deferred closures read the variables, so they stop the nodes as
		// they are after their power cycles.
		defer func() { stopNode(t, *node.running) }()
	}

	nodes := []vmtest.RunningInstalledRuntimeNode{cpNode, workerNode}
	for _, node := range nodes {
		if err := installKubernetesBundleCA(ctx, node, bundle); err != nil {
			fatalf("install Kubernetes bundle CA on %s: %v", node.Name, err)
		}
		if _, err := guestOutput(ctx, node, "systemctl", "start", "containerd.service"); err != nil {
			fatalf("start %s containerd for image fixtures: %v", node.Name, err)
		}
	}
	cpAddress, err := liveNodeIPv4Address(ctx, cpNode, firstString(cpNode.Result.IPAddress, inputs.ControlPlaneAddress))
	if err != nil {
		fatalf("read cp-1 address: %v", err)
	}
	workerAddress, err := liveNodeIPv4Address(ctx, workerNode, firstString(workerNode.Result.IPAddress, inputs.WorkerAddress))
	if err != nil {
		fatalf("read worker-1 address: %v", err)
	}
	addresses := map[string]string{"cp-1": cpAddress, "worker-1": workerAddress}

	if _, err := stageKubernetesImageFixtures(ctx, repo, inputs.KubernetesVersion, nodes...); err != nil {
		fatalf("stage Kubernetes images: %v", err)
	}
	// The imported images are test setup, not product state under test. Flush
	// them so a power cut cannot make kubelet pull images the test network
	// cannot serve.
	for _, node := range nodes {
		if _, err := guestOutput(ctx, node, "sync"); err != nil {
			fatalf("sync %s image fixtures: %v", node.Name, err)
		}
	}
	for name, address := range addresses {
		if err := waitForKatlcAgentTCP(ctx, name, address, 2*time.Minute); err != nil {
			fatalf("wait for %s management endpoint: %v", name, err)
		}
	}
	enrollments, err := readTwoNodeEnrollments(ctx, cpAddress, workerAddress)
	if err != nil {
		fatalf("read node enrollment identities: %v", err)
	}
	if err := writeTwoNodeWorkstationContext(contextPath, addresses, enrollments); err != nil {
		t.Fatal(err)
	}
	katlctl := buildKatlctlCommand(t, ctx, repo, contextPath)

	// The first cluster lists only cp-1; the second adds worker-1.
	source, err := twoNodeInstalledSource(smoke, addresses)
	if err != nil {
		fatalf("read installed cluster source: %v", err)
	}
	cpConfig, err := writeNodeJoinPowerCutConfig(dir, "cp-only", source, bundle.Ref, "", "", "cp-1")
	if err != nil {
		fatalf("write cp-only config: %v", err)
	}
	clusterConfig, err := writeNodeJoinPowerCutConfig(dir, "cp-and-worker", source, bundle.Ref, "", "", "cp-1", "worker-1")
	if err != nil {
		fatalf("write two-node config: %v", err)
	}

	bootstrapArgs := []string{"cluster", "bootstrap", "--config", cpConfig, "--init-node", "cp-1", "--kubeconfig-out", kubeconfigPath, "--overwrite-kubeconfig"}
	if err := failAgentKubeletRestart(ctx, cpNode); err != nil {
		fatalf("inject cp-1 kubelet restart failure: %v", err)
	}
	stdout, stderr, err := runProofKatlctl(ctx, katlctl, dir, "bootstrap-interrupted", bootstrapArgs...)
	if bootstrapCommandError(err, string(stdout)) == nil {
		fatalf("cluster bootstrap succeeded although local API access could not restart kubelet:\n%s", stdout)
	}
	_, interrupted, err := collectOperationEvidence(ctx, cpNode, filepath.Join(dir, "cp-1-interrupted-operation"), "bootstrap-init")
	if err != nil {
		fatalf("cp-1 interrupted bootstrap-init operation record: %v", err)
	}
	interruptedBoot, err := nodeBootID(ctx, cpNode)
	if err != nil {
		fatalf("read cp-1 boot ID after the interrupted bootstrap: %v", err)
	}
	// The sync leaves what an orderly reboot would; the reboot also removes
	// the injected failure.
	if _, err := guestOutput(ctx, cpNode, "sync"); err != nil {
		fatalf("sync cp-1: %v", err)
	}
	rebooted, err := cpNode.PowerCycle(ctx)
	if err != nil {
		fatalf("reboot cp-1 after the interrupted bootstrap: %v", err)
	}
	cpNode = rebooted
	if _, err := waitPowerCutBoot(ctx, cpNode, interruptedBoot); err != nil {
		fatalf("cp-1 after the interrupted bootstrap: %v", err)
	}
	if err := waitForKatlcAgentTCP(ctx, "cp-1", cpAddress, 2*time.Minute); err != nil {
		fatalf("wait for cp-1 management endpoint: %v", err)
	}

	// Bootstrap: power is cut as soon as katlctl returns, with no guest access in between.
	cpBootBefore, err := nodeBootID(ctx, cpNode)
	if err != nil {
		fatalf("read cp-1 boot ID before bootstrap: %v", err)
	}
	stdout, stderr, err = runProofKatlctl(ctx, katlctl, dir, "bootstrap", bootstrapArgs...)
	err = bootstrapCommandError(err, string(stdout))
	cycled, cycleErr := cpNode.PowerCycle(ctx)
	if err != nil {
		fatalf("katlctl cluster bootstrap: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if cycleErr != nil {
		fatalf("power cycle cp-1 after bootstrap: %v", cycleErr)
	}
	cpNode = cycled

	// This leg is coverage, not the discriminating case: bootstrap does work
	// after kubeadm init, so it would survive a power cut without the flush.
	cpGeneration, err := waitPowerCutBoot(ctx, cpNode, cpBootBefore)
	if err != nil {
		fatalf("cp-1 after bootstrap power cut: %v", err)
	}
	_, initRecord, err := collectOperationEvidence(ctx, cpNode, filepath.Join(dir, "cp-1-operation"), "bootstrap-init", interrupted.OperationID)
	if err != nil {
		fatalf("cp-1 bootstrap-init operation record after power cut: %v", err)
	}
	if err := assertOperationRecordBooted(initRecord, cpGeneration); err != nil {
		fatalf("cp-1 bootstrap-init: %v", err)
	}
	if err := waitNodeStatus(ctx, katlctl, dir, "cp-1-after-bootstrap", cpNode, func(status nodeStatusReport) error {
		if status.APIProxy == nil || !status.APIProxy.LocalAPIEligible {
			return fmt.Errorf("want the local Kubernetes API eligible, observed apiProxy %+v", status.APIProxy)
		}
		return nil
	}); err != nil {
		fatalf("cp-1 local Kubernetes API after bootstrap power cut: %v", err)
	}
	// Routes and forwarding are runtime state; the node network fixture is
	// staged again after each boot, as the bootstrap journey does after a reboot.
	if err := stageNodeJoinPowerCutCNI(ctx, repo, cpNode, cpAddress, workerAddress); err != nil {
		fatalf("stage cp-1 CNI: %v", err)
	}
	if _, err := waitForKubectlNodes(ctx, kubeconfigPath, filepath.Join(dir, "kubectl-cp-1.txt"), 5*time.Minute, "node/cp-1"); err != nil {
		fatalf("Node cp-1 is not Ready after bootstrap power cut: %v", err)
	}

	// Join: power is cut as soon as the join reports success.
	workerBootBefore, err := nodeBootID(ctx, workerNode)
	if err != nil {
		fatalf("read worker-1 boot ID before join: %v", err)
	}
	stdout, stderr, err = runProofKatlctl(ctx, katlctl, dir, "join", "node", "join", "worker-1", "--config", clusterConfig, "-o", "json")
	cycled, cycleErr = workerNode.PowerCycle(ctx)
	if err != nil {
		fatalf("katlctl node join worker-1: %v\nstderr:\n%s", err, stderr)
	}
	if cycleErr != nil {
		fatalf("power cycle worker-1 after join: %v", cycleErr)
	}
	workerNode = cycled
	if got := joinResult(stdout); got != "joined" {
		fatalf("node join worker-1 result = %q, want \"joined\"; stdout:\n%s", got, stdout)
	}

	workerGeneration, err := waitPowerCutBoot(ctx, workerNode, workerBootBefore)
	if err != nil {
		fatalf("worker-1 after join power cut: %v", err)
	}
	// collectOperationEvidence fails unless exactly one record has this kind.
	_, joinRecord, err := collectOperationEvidence(ctx, workerNode, filepath.Join(dir, "worker-1-operation"), "bootstrap-join-worker")
	if err != nil {
		fatalf("worker-1 expected exactly one bootstrap-join-worker record after power cut: %v", err)
	}
	if err := assertOperationRecordBooted(joinRecord, workerGeneration); err != nil {
		fatalf("worker-1 bootstrap-join-worker: %v", err)
	}

	if err := stageNodeJoinPowerCutCNI(ctx, repo, workerNode, cpAddress, workerAddress); err != nil {
		fatalf("stage worker-1 CNI: %v", err)
	}
	if _, err := waitForKubectlNodes(ctx, kubeconfigPath, filepath.Join(dir, "kubectl-nodes.txt"), 5*time.Minute, "node/cp-1", "node/worker-1"); err != nil {
		fatalf("Node worker-1 is not Ready after join power cut: %v", err)
	}
	if err := waitNodeStatus(ctx, katlctl, dir, "worker-1-after-join", workerNode, func(status nodeStatusReport) error {
		if status.Kubernetes == nil || status.Kubernetes.State != "ready" {
			return fmt.Errorf("want Kubernetes state \"ready\", observed %+v", status.Kubernetes)
		}
		return nil
	}); err != nil {
		fatalf("katlctl node status worker-1 after join power cut: %v", err)
	}
	if err := assertKubernetesFilesPersisted(ctx, workerNode); err != nil {
		fatalf("worker-1 after join power cut: %v", err)
	}

	stdout, stderr, err = runProofKatlctl(ctx, katlctl, dir, "join-repeat", "node", "join", "worker-1", "--config", clusterConfig, "-o", "json")
	if err != nil {
		fatalf("repeated katlctl node join worker-1: %v\nstderr:\n%s", err, stderr)
	}
	if got := joinResult(stdout); got != "unchanged" {
		fatalf("repeated node join worker-1 result = %q, want \"unchanged\" for an already joined node; stdout:\n%s", got, stdout)
	}

	// Kubelet apply: power is cut as soon as a live kubelet configuration
	// apply returns.
	if err := runKubeletApplyPowerCut(ctx, repo, dir, katlctl, kubeconfigPath, source, bundle.Ref, cpAddress, workerAddress, &workerNode); err != nil {
		fatalf("worker-1 kubelet apply power cut: %v", err)
	}

	// Layout: Kubernetes state lives on the state partition, not the ESP.
	if err := assertKubernetesStateLayout(ctx, cpNode, "/var/lib/etcd"); err != nil {
		fatalf("cp-1 layout: %v", err)
	}
	if err := assertKubernetesStateLayout(ctx, workerNode); err != nil {
		fatalf("worker-1 layout: %v", err)
	}

	finishTwoNodeResult(t, runner, scenario, result, vmtest.StatusPassed, "")
}

// failAgentKubeletRestart makes the kubelet restart that ends local API
// configuration fail until the node reboots. kubeadm names the unit without
// its suffix, so it is not affected.
func failAgentKubeletRestart(ctx context.Context, node vmtest.RunningInstalledRuntimeNode) error {
	const script = `set -eu
mkdir -p /run/katl-test-fault
cp /usr/bin/systemctl /run/katl-test-fault/systemctl
cat >/run/katl-test-fault/wrapper <<'WRAPPER'
#!/bin/sh
if [ "$*" = "restart kubelet.service" ]; then
	echo "injected kubelet restart failure" >&2
	exit 1
fi
exec /run/katl-test-fault/systemctl "$@"
WRAPPER
chmod 0755 /run/katl-test-fault/wrapper
mount --bind /run/katl-test-fault/wrapper /usr/bin/systemctl`
	_, err := guestOutput(ctx, node, "systemd-run", "--quiet", "--collect", "--wait", "--pipe", "/bin/sh", "-c", script)
	return err
}

// writeNodeJoinPowerCutConfig writes a config bundle that lists only the named
// nodes. An empty kubeadm is the input the bootstrap journey uses. A non-empty
// kubelet becomes the shared kubelet input of every listed node.
func writeNodeJoinPowerCutConfig(dir, label string, source configbundle.SourceConfig, bundleRef, kubeadm, kubelet string, names ...string) (string, error) {
	listed := source
	listed.Spec.Nodes = nil
	for _, node := range source.Spec.Nodes {
		for _, name := range names {
			if node.Name == name {
				listed.Spec.Nodes = append(listed.Spec.Nodes, node)
			}
		}
	}
	if len(listed.Spec.Nodes) != len(names) {
		return "", fmt.Errorf("installed source does not describe all of %v", names)
	}
	listed.Spec.Kubernetes.Kubeadm = &configbundle.SourceKubeadmInput{ConfigFile: "kubeadm.yaml"}
	if kubeadm == "" {
		kubeadm = "apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\nnetworking:\n  podSubnet: 10.244.0.0/16\n  serviceSubnet: 10.96.0.0/12\n---\napiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nmaxPods: 110\nhealthzPort: 10248\n"
	}
	inputs := map[string]string{"kubeadm.yaml": kubeadm}
	if kubelet != "" {
		listed.Spec.Defaults.Kubernetes.Kubelet = &configbundle.SourceKubeletConfig{ConfigFile: "kubelet.yaml"}
		inputs["kubelet.yaml"] = kubelet
	}

	data, err := yaml.Marshal(listed)
	if err != nil {
		return "", err
	}
	inputs["cluster.yaml"] = string(data)
	// The source names its inputs relative to itself, so each config gets its own directory.
	sourceDir := filepath.Join(dir, label)
	if err := os.MkdirAll(sourceDir, 0o700); err != nil {
		return "", err
	}
	sourcePath := filepath.Join(sourceDir, "cluster.yaml")
	for name, content := range inputs {
		if err := os.WriteFile(filepath.Join(sourceDir, name), []byte(content), 0o600); err != nil {
			return "", err
		}
	}
	management, err := vmtest.VMTestManagementPlanning(vmtest.VMTestManagementClusterName, names)
	if err != nil {
		return "", err
	}
	configPath := filepath.Join(dir, label+".katlcfg")
	if _, err := configbundle.WriteArchive(configPath, configbundle.BuildRequest{SourcePath: sourcePath, Planning: configbundle.PlanningInputs{KubernetesBundle: bundleRef, ManagementIdentities: management}}); err != nil {
		return "", err
	}
	return configPath, nil
}

// stageNodeJoinPowerCutCNI installs the test bridge CNI on cp-1 or worker-1.
func stageNodeJoinPowerCutCNI(ctx context.Context, repo string, node vmtest.RunningInstalledRuntimeNode, cpAddress, workerAddress string) error {
	source := filepath.Join(repo, "internal", "vmtest", "scenarios", "testdata", "bootstrap", "bridge-cni.conflist")
	var err error
	switch node.Name {
	case "cp-1":
		_, err = stageNodeCNIFixture(ctx, node, source, "10.244.0.0/24", "10.244.0.1", "10.244.1.0/24", workerAddress)
	case "worker-1":
		_, err = stageNodeCNIFixture(ctx, node, source, "10.244.1.0/24", "10.244.1.1", "10.244.0.0/24", cpAddress)
	default:
		err = fmt.Errorf("no CNI layout for node %s", node.Name)
	}
	return err
}

func joinResult(stdout []byte) string {
	var report struct {
		Result string `json:"result"`
	}
	if json.Unmarshal(stdout, &report) != nil {
		return ""
	}
	return report.Result
}

// waitPowerCutBoot waits for the node to finish booting after a power cut and
// returns the generation it booted. The boot ID must differ from before the
// cut, and the generation on the kernel command line must be the one boot
// selection names as default.
func waitPowerCutBoot(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, bootIDBefore string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, powerCutRecovery)
	defer cancel()

	client, err := dialNodeAgentUntil(ctx, node)
	if err != nil {
		return "", err
	}
	defer client.Close()
	if err := vmtest.NewGuestControl(node.Result, client).WaitBootComplete(ctx); err != nil {
		return "", fmt.Errorf("boot health after power cut: %w", err)
	}

	bootID, err := nodeBootID(ctx, node)
	if err != nil {
		return "", err
	}
	if bootID == "" || bootID == bootIDBefore {
		return "", fmt.Errorf("boot ID after power cut = %q, want a value different from %q", bootID, bootIDBefore)
	}

	cmdline, err := readNodeFile(ctx, node, "/proc/cmdline", 16<<10)
	if err != nil {
		return "", err
	}
	match := cmdlineGeneration.FindStringSubmatch(string(cmdline))
	if match == nil {
		return "", fmt.Errorf("kernel command line has no katl.generation: %s", cmdline)
	}
	selectionData, err := readNodeFileWithRetry(ctx, node, "/var/lib/katl/boot/selection.json", 128<<10, time.Minute)
	if err != nil {
		return "", err
	}
	selection, err := decodeBootSelection(selectionData)
	if err != nil {
		return "", fmt.Errorf("decode boot selection: %w", err)
	}
	if match[1] != selection.DefaultGenerationID {
		return "", fmt.Errorf("booted generation = %s, want the boot selection default %s", match[1], selection.DefaultGenerationID)
	}
	return match[1], nil
}

// assertOperationRecordBooted requires a succeeded operation whose candidate
// generation is the one the node booted after the power cut.
func assertOperationRecordBooted(record operation.OperationRecord, booted string) error {
	if !record.Terminal || record.Result != operation.ResultSucceeded {
		return fmt.Errorf("operation %s terminal = %v result = %q, want a terminal succeeded record (failure %q)", record.OperationID, record.Terminal, record.Result, record.FailureReason)
	}
	if record.CandidateGenerationID == "" || record.CandidateGenerationID != booted {
		return fmt.Errorf("operation %s candidate generation = %q, want the booted generation %q", record.OperationID, record.CandidateGenerationID, booted)
	}
	return nil
}

// assertKubernetesFilesPersisted requires the files kubeadm and kubelet wrote
// to the node's state volume to be non-empty, which a write lost to a power
// cut leaves them not to be.
func assertKubernetesFilesPersisted(ctx context.Context, node vmtest.RunningInstalledRuntimeNode) error {
	for _, path := range []string{"/var/lib/kubelet/config.yaml", "/etc/kubernetes/kubelet.conf", "/etc/kubernetes/pki/ca.crt"} {
		out, err := guestOutput(ctx, node, "stat", "-c", "%s", path)
		if size, parseErr := strconv.Atoi(out); err != nil || parseErr != nil || size == 0 {
			return fmt.Errorf("%s survived the power cut with size %q (error %v), want a non-empty file", path, out, err)
		}
	}
	return nil
}

// runKubeletApplyPowerCut applies a kubelet setting to both nodes and cuts
// power to the worker as soon as the apply returns. The worker must come back
// with kubelet running the setting the apply reported, read from the file on
// its state volume and from the kubelet's own configuration endpoint.
func runKubeletApplyPowerCut(ctx context.Context, repo, dir string, katlctl katlctlRunner, kubeconfigPath string, source configbundle.SourceConfig, bundleRef, cpAddress, workerAddress string, worker *vmtest.RunningInstalledRuntimeNode) error {
	const nodeMaxPods = 111

	// The shared base differs from the node setting, so the persisted value
	// distinguishes the node's configuration from the base and from the old one.
	live, err := kubectlOutput(ctx, kubeconfigPath, "-n", "kube-system", "get", "configmap", "kubeadm-config", "-o", "jsonpath={.data.ClusterConfiguration}")
	if err != nil {
		return fmt.Errorf("read live ClusterConfiguration: %w", err)
	}
	if err := retainClusterEndpoint(&source, live); err != nil {
		return err
	}
	kubeadm := string(live) + "\n---\napiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nmaxPods: 120\n"
	kubelet := fmt.Sprintf("apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nmaxPods: %d\n", nodeMaxPods)
	config, err := writeNodeJoinPowerCutConfig(dir, "kubelet-apply", source, bundleRef, kubeadm, kubelet, "cp-1", "worker-1")
	if err != nil {
		return fmt.Errorf("write kubelet apply config: %w", err)
	}

	before, err := nodeBootID(ctx, *worker)
	if err != nil {
		return fmt.Errorf("read boot ID before apply: %w", err)
	}
	stdout, stderr, err := runProofKatlctl(ctx, katlctl, dir, "kubelet-apply", "cluster", "apply", "--config", config, "-o", "json")
	cycled, cycleErr := worker.PowerCycle(ctx)
	if err != nil {
		return fmt.Errorf("katlctl cluster apply: %w\nstderr:\n%s", err, stderr)
	}
	if cycleErr != nil {
		return fmt.Errorf("power cycle after apply: %w", cycleErr)
	}
	*worker = cycled

	var report struct {
		Result         string `json:"result"`
		RebootRequired bool   `json:"rebootRequired"`
	}
	if err := json.Unmarshal(stdout, &report); err != nil || report.Result != "succeeded" || report.RebootRequired {
		return fmt.Errorf("apply result is not a live success: %s", stdout)
	}

	if _, err := waitPowerCutBoot(ctx, *worker, before); err != nil {
		return err
	}
	if err := stageNodeJoinPowerCutCNI(ctx, repo, *worker, cpAddress, workerAddress); err != nil {
		return fmt.Errorf("stage worker-1 CNI: %w", err)
	}
	if _, err := waitForKubectlNodes(ctx, kubeconfigPath, filepath.Join(dir, "kubectl-after-kubelet-apply.txt"), 5*time.Minute, "node/cp-1", "node/worker-1"); err != nil {
		return fmt.Errorf("nodes are not Ready after the power cut: %w", err)
	}
	if err := assertKubernetesFilesPersisted(ctx, *worker); err != nil {
		return err
	}

	persisted, err := readNodeFile(ctx, *worker, "/var/lib/kubelet/config.yaml", 1<<20)
	if err != nil {
		return err
	}
	var kubeletFile struct {
		MaxPods int `yaml:"maxPods"`
	}
	if err := yaml.Unmarshal(persisted, &kubeletFile); err != nil || kubeletFile.MaxPods != nodeMaxPods {
		return fmt.Errorf("/var/lib/kubelet/config.yaml maxPods = %d (error %v), want %d", kubeletFile.MaxPods, err, nodeMaxPods)
	}
	if err := waitUnitActive(ctx, "kubelet.service", func(ctx context.Context) (string, error) {
		return unitActiveState(ctx, *worker, "kubelet.service")
	}); err != nil {
		return fmt.Errorf("after the power cut: %w", err)
	}
	configz, err := kubectlOutput(ctx, kubeconfigPath, "get", "--raw", "/api/v1/nodes/worker-1/proxy/configz")
	if err != nil {
		return fmt.Errorf("read worker-1 kubelet configuration: %w", err)
	}
	var running struct {
		Kubelet struct {
			MaxPods int `json:"maxPods"`
		} `json:"kubeletconfig"`
	}
	if err := json.Unmarshal(configz, &running); err != nil || running.Kubelet.MaxPods != nodeMaxPods {
		return fmt.Errorf("running kubelet maxPods = %d (error %v), want %d", running.Kubelet.MaxPods, err, nodeMaxPods)
	}
	return nil
}

// nodeStatusReport is the part of `katlctl node status -o json` the test reads.
type nodeStatusReport struct {
	Kubernetes *struct {
		State string `json:"state"`
	} `json:"kubernetes"`
	APIProxy *struct {
		LocalAPIEligible bool `json:"localAPIEligible"`
	} `json:"apiProxy"`
}

// waitNodeStatus polls katlctl node status until accept returns nil.
func waitNodeStatus(ctx context.Context, katlctl katlctlRunner, dir, label string, node vmtest.RunningInstalledRuntimeNode, accept func(nodeStatusReport) error) error {
	_, err := vmtest.AwaitState(ctx, powerCutRecovery, 5*time.Second, func(ctx context.Context) (struct{}, bool, error) {
		probe, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		stdout, stderr, err := runProofKatlctl(probe, katlctl, dir, label+"-status", "node", "status", node.Name, "-o", "json")
		if err != nil {
			return struct{}{}, false, fmt.Errorf("%w: %s", err, stderr)
		}
		var status nodeStatusReport
		if json.Unmarshal(stdout, &status) != nil {
			return struct{}{}, false, fmt.Errorf("node status is not JSON: %s", stdout)
		}
		err = accept(status)
		return struct{}{}, err == nil, err
	})
	if err != nil {
		return fmt.Errorf("not observed within %s: %w", powerCutRecovery, err)
	}
	return nil
}

// assertKubernetesStateLayout requires the Kubernetes state directories, and
// the /etc/kubernetes projection's source, to be on the state partition, apart
// from the ESP.
func assertKubernetesStateLayout(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, extra ...string) error {
	paths := append([]string{"/var/lib/katl", "/var/lib/kubelet", "/var/lib/containerd", readiness.ProjectedKubernetesSource}, extra...)
	state := ""
	for _, path := range paths {
		device, err := guestOutput(ctx, node, "stat", "-c", "%d", path)
		if err != nil {
			return fmt.Errorf("stat %s: %w", path, err)
		}
		if state == "" {
			state = device
		}
		if device != state {
			return fmt.Errorf("%s is on device %s, want the state partition device %s shared by %v", path, device, state, paths)
		}
	}

	source, err := guestOutput(ctx, node, "findmnt", "--noheadings", "--target", "/etc/kubernetes", "--output", "SOURCE")
	if err != nil {
		return fmt.Errorf("findmnt /etc/kubernetes: %w", err)
	}
	if !readiness.ProjectedKubernetesSourceMatches(source, readiness.ProjectedKubernetesSource) {
		return fmt.Errorf("/etc/kubernetes is backed by %q, want %s", source, readiness.ProjectedKubernetesSource)
	}

	esp, err := guestOutput(ctx, node, "stat", "-c", "%d", "/efi")
	if err != nil {
		return fmt.Errorf("stat /efi: %w", err)
	}
	if esp == state {
		return fmt.Errorf("/efi is on device %s, want a device different from the state partition", esp)
	}
	return nil
}

// unitActiveState returns what `systemctl is-active` prints for the unit.
// It exits non-zero for every state but active, so the exit status is not an
// error here; only a failure to run the command is.
func unitActiveState(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, unit string) (string, error) {
	result, err := runNodeCommand(ctx, node, []string{"systemctl", "is-active", unit}, 4<<10)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(result.Stdout)), nil
}

// waitUnitActive polls state until it reports active. A unit that is still
// starting after a power cut reports activating, and the agent may not answer
// yet, so only the deadline ends the wait. The error names the last state
// observed.
func waitUnitActive(ctx context.Context, unit string, state func(context.Context) (string, error)) error {
	last, err := vmtest.AwaitState(ctx, powerCutRecovery, 250*time.Millisecond, func(ctx context.Context) (string, bool, error) {
		got, err := state(ctx)
		return got, got == "active", err
	})
	if err != nil {
		return fmt.Errorf("%s is %q after %s, want active: %w", unit, last, powerCutRecovery, err)
	}
	return nil
}

// guestOutput runs a command on the node and returns its trimmed stdout.
func guestOutput(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, argv ...string) (string, error) {
	result, err := runNodeCommand(ctx, node, argv, 64<<10)
	if err != nil {
		return "", err
	}
	if result.ExitStatus != 0 {
		return "", commandErrorDetail(result)
	}
	return strings.TrimSpace(string(result.Stdout)), nil
}
