package scenarios

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/retry"
	"github.com/katl-dev/katl/internal/vmtest"
	"gopkg.in/yaml.v3"
)

func runPreCNIClusterApply(t *testing.T, ctx context.Context, smoke operationBackedSmokeRun, contextPath string, addresses map[string]string, kubeconfig string, bundle threeControlPlaneKubernetesPayloadBundle, powerCutNode, extensionNode *vmtest.RunningInstalledRuntimeNode) error {
	t.Helper()
	dir := filepath.Join(smoke.Result.RunDir, "pre-cni-apply")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	source, err := twoNodeInstalledSource(smoke, addresses)
	if err != nil {
		return err
	}
	source.Spec.Kubernetes.Kubeadm = &configbundle.SourceKubeadmInput{ConfigFile: "kubeadm.yaml", PatchesDir: "patches"}
	source.Spec.Defaults.Kubernetes.Kubelet = &configbundle.SourceKubeletConfig{ConfigFile: "kubelet.yaml"}
	live, err := kubectlOutput(ctx, kubeconfig, "-n", "kube-system", "get", "configmap", "kubeadm-config", "-o", "jsonpath={.data.ClusterConfiguration}")
	if err != nil {
		return err
	}
	if err := retainClusterEndpoint(&source, live); err != nil {
		return err
	}
	data, err := yaml.Marshal(source)
	if err != nil {
		return err
	}
	sourcePath := filepath.Join(dir, "cluster.yaml")
	if err := os.WriteFile(sourcePath, data, 0o600); err != nil {
		return err
	}
	live, err = disableAPIServerProfiling(live)
	if err != nil {
		return err
	}
	live = append(live, []byte("\n---\napiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nmaxPods: 108\n")...)
	if err := os.WriteFile(filepath.Join(dir, "kubeadm.yaml"), live, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "kubelet.yaml"), []byte("apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nhealthzPort: 0\n"), 0o600); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "patches"), 0o700); err != nil {
		return err
	}
	// The JSON test requires the new shared base. Every native patch type then
	// contributes to the effective result, before the unrelated node overlay.
	for name, content := range map[string]string{
		"kubeletconfiguration0+json.json":      `[{"op":"test","path":"/maxPods","value":108},{"op":"replace","path":"/maxPods","value":109},{"op":"add","path":"/serializeImagePulls","value":false}]`,
		"kubeletconfiguration1+strategic.yaml": "maxPods: 110\nregistryPullQPS: 7\n",
		"kubeletconfigurationzzzz+merge.yaml":  "maxPods: 111\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, "patches", name), []byte(content), 0o600); err != nil {
			return err
		}
	}
	management, err := vmtest.VMTestManagementPlanning(vmtest.VMTestManagementClusterName, []string{"cp-1", "worker-1"})
	if err != nil {
		return err
	}
	configPath := filepath.Join(dir, "cluster.katlcfg")
	if _, err := configbundle.WriteArchive(configPath, configbundle.BuildRequest{SourcePath: sourcePath, Planning: configbundle.PlanningInputs{KubernetesBundle: bundle.Ref, ManagementIdentities: management}}); err != nil {
		return err
	}

	observeAPIServer := func(label string) (string, bool, error) {
		data, err := kubectlOutput(ctx, kubeconfig, "-n", "kube-system", "get", "pod", "kube-apiserver-cp-1", "-o", "json")
		if err != nil {
			return "", false, err
		}
		if err := os.WriteFile(filepath.Join(dir, label+"-apiserver-pod.json"), data, 0o600); err != nil {
			return "", false, err
		}
		var pod struct {
			Metadata struct{ UID string } `json:"metadata"`
			Spec     struct {
				Containers []struct {
					Name          string
					Command, Args []string
				}
			} `json:"spec"`
		}
		if err := json.Unmarshal(data, &pod); err != nil {
			return "", false, err
		}
		if pod.Metadata.UID == "" {
			return "", false, fmt.Errorf("API server mirror has no identity")
		}
		for _, container := range pod.Spec.Containers {
			if container.Name == "kube-apiserver" {
				return pod.Metadata.UID, slices.Contains(container.Command, "--profiling=false") || slices.Contains(container.Args, "--profiling=false"), nil
			}
		}
		return "", false, fmt.Errorf("API server mirror has no API server container")
	}
	beforeAPIServer, disabled, err := observeAPIServer("before")
	if err != nil {
		return err
	}
	if disabled {
		return fmt.Errorf("fixture already disables API server profiling; apply would not exercise a control-plane change")
	}
	var appliedAPIServer string

	before := map[string]configuredKubelet{}
	for _, name := range []string{"cp-1", "worker-1"} {
		// The apply must settle the node's kubelet health itself, so the fixture
		// records only kubelet identity, which configz serves once the API answers.
		var identity kubeletIdentity
		readCtx, cancel := context.WithTimeout(ctx, time.Minute)
		backoff := retry.NewBackoff(time.Second, 5*time.Second)
		err := backoff.Do(readCtx, func(ctx context.Context) error {
			var err error
			identity, err = observeKubeletIdentity(ctx, dir, "before", smoke.Inputs.SSHPrivateKey, addresses[name], name, kubeconfig)
			return err
		}, func(error) bool { return true })
		cancel()
		if err != nil {
			return fmt.Errorf("%s kubelet identity before apply: %w", name, err)
		}
		observed := identity.configuredKubelet
		if observed.MaxPods == 111 {
			return fmt.Errorf("%s fixture already has the requested maxPods; apply would not exercise a kubelet change", name)
		}
		before[name] = observed
	}
	katlctl := buildKatlctlCommand(t, ctx, katlRepoRoot(t), contextPath)
	var appliedGenerations map[string]string
	agentCursor, err := kubeletNodeJournalCursor(ctx, smoke.Inputs.SSHPrivateKey, addresses[kubeletFaultNode], kubeletFaultNode, "katlc-agent.service")
	if err != nil {
		return err
	}
	for _, label := range []string{"apply", "repeat"} {
		stdout, stderr, err := runProofKatlctl(ctx, katlctl, dir, label, "cluster", "apply", "--config", configPath, "-o", "json")
		if err != nil {
			return fmt.Errorf("pre-CNI %s: %w: %s", label, err, stderr)
		}
		var report struct {
			Result         string `json:"result"`
			RebootRequired bool   `json:"rebootRequired"`
			NodePlans      []struct {
				NoChanges bool `json:"noChanges"`
			} `json:"nodePlans"`
		}
		if err := json.Unmarshal(stdout, &report); err != nil {
			return err
		}
		if report.Result != "succeeded" || report.RebootRequired || len(report.NodePlans) != 2 {
			return fmt.Errorf("unexpected pre-CNI %s result: %s", label, stdout)
		}
		if label == "apply" {
			if err := assertKubeletHealthTimerArmed(ctx, smoke.Inputs.SSHPrivateKey, addresses[kubeletFaultNode], kubeletFaultNode, agentCursor); err != nil {
				return err
			}
		}
		if label == "repeat" {
			for _, plan := range report.NodePlans {
				if !plan.NoChanges {
					return fmt.Errorf("unchanged pre-CNI apply planned another host change: %s", stdout)
				}
			}
		}
		apiserver, disabled, err := observeAPIServer(label)
		if err != nil {
			return err
		}
		if !disabled || apiserver == beforeAPIServer {
			return fmt.Errorf("pre-CNI %s did not replace the API server mirror with profiling=false", label)
		}
		if label == "repeat" && apiserver != appliedAPIServer {
			return fmt.Errorf("unchanged pre-CNI apply replaced the API server mirror")
		}
		appliedAPIServer = apiserver
		current, err := readTwoNodeEnrollments(ctx, addresses["cp-1"], addresses["worker-1"])
		if err != nil {
			return err
		}
		generations := map[string]string{}
		for _, name := range []string{"cp-1", "worker-1"} {
			observed, err := observeConfiguredKubelet(ctx, dir, label, smoke.Inputs.SSHPrivateKey, addresses[name], name, kubeconfig, 111, false)
			if err != nil {
				return err
			}
			configz, err := kubectlOutput(ctx, kubeconfig, "get", "--raw", "/api/v1/nodes/"+name+"/proxy/configz")
			if err != nil {
				return err
			}
			var patched struct {
				Kubelet struct {
					SerializeImagePulls *bool `json:"serializeImagePulls"`
					RegistryPullQPS     int   `json:"registryPullQPS"`
				} `json:"kubeletconfig"`
			}
			if err := json.Unmarshal(configz, &patched); err != nil {
				return err
			}
			if patched.Kubelet.SerializeImagePulls == nil || *patched.Kubelet.SerializeImagePulls || patched.Kubelet.RegistryPullQPS != 7 {
				return fmt.Errorf("%s %s lost a native JSON or strategic patch: %s", name, label, configz)
			}
			if observed.BootID != before[name].BootID {
				return fmt.Errorf("%s pre-CNI %s rebooted the node", name, label)
			}
			if label == "repeat" && observed.Start != before[name].Start {
				return fmt.Errorf("%s unchanged pre-CNI apply restarted kubelet", name)
			}
			before[name] = observed
			generations[name] = current[name].GetCurrentGenerationId()
		}
		if label == "repeat" && !reflect.DeepEqual(generations, appliedGenerations) {
			return fmt.Errorf("unchanged pre-CNI apply changed current generations: %v -> %v", appliedGenerations, generations)
		}
		appliedGenerations = generations
	}
	shared, err := kubectlOutput(ctx, kubeconfig, "-n", "kube-system", "get", "configmap", "kubelet-config", "-o", "jsonpath={.data.kubelet}")
	if err != nil {
		return err
	}
	var sharedConfig struct {
		MaxPods     int `yaml:"maxPods"`
		HealthzPort int `yaml:"healthzPort"`
	}
	if err := yaml.Unmarshal(shared, &sharedConfig); err != nil {
		return err
	}
	if sharedConfig.MaxPods != 108 || sharedConfig.HealthzPort == 0 {
		return fmt.Errorf("shared kubelet configuration contains a local patch or overlay: %s", shared)
	}

	planning := configbundle.PlanningInputs{KubernetesBundle: bundle.Ref, ManagementIdentities: management}
	if extensionNode != nil {
		if err := runLiveExtensionKeepsKubelet(t, ctx, katlctl, dir, source, planning, *extensionNode, addresses[extensionNode.Name]); err != nil {
			return fmt.Errorf("live extension change on %s: %w", extensionNode.Name, err)
		}
	}

	for _, failure := range []struct{ name, input, diagnostic string }{
		{"invalid-policy", "cpuManagerPolicy: katl-invalid\n", "unknown policy"},
		{"checkpoint-policy", "cpuManagerPolicy: static\nreservedSystemCPUs: \"0\"\n", "differs from state checkpoint policy"},
	} {
		// Only the control-plane kubelet is changed, so recovery must pass the
		// unchanged control-plane component before repairing its failed kubelet.
		failedSource := source
		failedSource.Spec.Nodes = append([]configbundle.SourceNode(nil), source.Spec.Nodes...)
		for i := range failedSource.Spec.Nodes {
			if failedSource.Spec.Nodes[i].Name == "cp-1" {
				failedSource.Spec.Nodes[i].Kubernetes.Kubelet = &configbundle.SourceKubeletConfig{ConfigFile: failure.name + ".yaml"}
			}
		}
		badInput := "apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nmaxPods: 111\nhealthzPort: 0\n" + failure.input
		if err := os.WriteFile(filepath.Join(dir, failure.name+".yaml"), []byte(badInput), 0o600); err != nil {
			return err
		}
		badSource, err := yaml.Marshal(failedSource)
		if err != nil {
			return err
		}
		badSourcePath := filepath.Join(dir, failure.name+"-cluster.yaml")
		if err := os.WriteFile(badSourcePath, badSource, 0o600); err != nil {
			return err
		}
		badConfig := filepath.Join(dir, failure.name+".katlcfg")
		if _, err := configbundle.WriteArchive(badConfig, configbundle.BuildRequest{SourcePath: badSourcePath, Planning: configbundle.PlanningInputs{KubernetesBundle: bundle.Ref, ManagementIdentities: management}}); err != nil {
			return err
		}
		if err := runPreCNIKubeletFailure(ctx, katlctl, dir, failure.name, failure.diagnostic, badConfig, configPath, smoke.Inputs.SSHPrivateKey, addresses["cp-1"], kubeconfig); err != nil {
			return err
		}
	}
	apiserver, disabled, err := observeAPIServer("repaired")
	if err != nil {
		return err
	}
	if !disabled || apiserver != appliedAPIServer {
		return fmt.Errorf("kubelet failure/repair changed the desired API server pod")
	}
	if err := runPreCNIApplyAfterReboot(ctx, katlctl, dir, source, planning, configPath, smoke.Inputs.SSHPrivateKey, addresses["cp-1"], kubeconfig); err != nil {
		return err
	}
	if powerCutNode == nil {
		return nil
	}
	return runPowerCutJourney(ctx, katlctl, dir, source, planning, configPath, powerCutNode, addresses["cp-1"])
}

// Boot health does not cover kubelet, so management can answer before kubelet
// has reported this boot's Node status. A live kubelet change submitted as soon
// as the reboot returns must apply without operator retries.
func runPreCNIApplyAfterReboot(ctx context.Context, katlctl katlctlRunner, dir string, source configbundle.SourceConfig, planning configbundle.PlanningInputs, validConfig, privateKey, address, kubeconfig string) error {
	rebootSource := source
	rebootSource.Spec.Nodes = append([]configbundle.SourceNode(nil), source.Spec.Nodes...)
	for i := range rebootSource.Spec.Nodes {
		if rebootSource.Spec.Nodes[i].Name == "cp-1" {
			rebootSource.Spec.Nodes[i].Kubernetes.Kubelet = &configbundle.SourceKubeletConfig{ConfigFile: "after-reboot.yaml"}
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "after-reboot.yaml"), []byte("apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nhealthzPort: 0\nmaxPods: 112\n"), 0o600); err != nil {
		return err
	}
	data, err := yaml.Marshal(rebootSource)
	if err != nil {
		return err
	}
	sourcePath := filepath.Join(dir, "after-reboot-cluster.yaml")
	if err := os.WriteFile(sourcePath, data, 0o600); err != nil {
		return err
	}
	rebootConfig := filepath.Join(dir, "after-reboot.katlcfg")
	if _, err := configbundle.WriteArchive(rebootConfig, configbundle.BuildRequest{SourcePath: sourcePath, Planning: planning}); err != nil {
		return err
	}
	before, err := observeConfiguredKubelet(ctx, dir, "before-reboot", privateKey, address, "cp-1", kubeconfig, 111, false)
	if err != nil {
		return err
	}

	if _, stderr, err := runProofKatlctl(ctx, katlctl, dir, "reboot-before-apply", "node", "reboot", "cp-1", "--config", validConfig); err != nil {
		return fmt.Errorf("reboot cp-1: %w: %s", err, stderr)
	}
	stdout, stderr, err := runProofKatlctl(ctx, katlctl, dir, "apply-after-reboot", "cluster", "apply", "--config", rebootConfig, "--node", "cp-1", "-o", "json")
	if err != nil {
		return fmt.Errorf("apply right after reboot: %w: %s", err, stderr)
	}
	var report struct{ Result string }
	if err := json.Unmarshal(stdout, &report); err != nil {
		return err
	}
	if report.Result != "succeeded" {
		return fmt.Errorf("apply right after reboot: unexpected result: %s", stdout)
	}
	after, err := observeConfiguredKubelet(ctx, dir, "after-reboot", privateKey, address, "cp-1", kubeconfig, 112, false)
	if err != nil {
		return err
	}
	if after.BootID == before.BootID {
		return fmt.Errorf("cp-1 did not reboot before the apply")
	}

	// Later journeys expect the shared configuration on every node.
	if _, stderr, err := runProofKatlctl(ctx, katlctl, dir, "restore-after-reboot", "cluster", "apply", "--config", validConfig, "--node", "cp-1", "-o", "json"); err != nil {
		return fmt.Errorf("restore cp-1 kubelet configuration: %w: %s", err, stderr)
	}
	_, err = observeConfiguredKubelet(ctx, dir, "restored-after-reboot", privateKey, address, "cp-1", kubeconfig, 111, false)
	return err
}

func runPreCNIKubeletFailure(ctx context.Context, katlctl katlctlRunner, dir, name, diagnostic, badConfig, validConfig, privateKey, address, kubeconfig string) error {
	read := func(command string) ([]byte, error) {
		return readKubeletNode(ctx, privateKey, address, "cp-1", command)
	}
	captureControlPlane := func(phase string) error {
		// NodeLifecycle can mark mirror PodReady false on a pre-CNI node while
		// ContainersReady remains true. Preserve both conditions and native
		// events without requiring observation of that transient window.
		for _, probe := range []struct {
			suffix string
			args   []string
		}{
			{"pods", []string{"get", "pods", "etcd-cp-1", "kube-apiserver-cp-1", "kube-controller-manager-cp-1", "kube-scheduler-cp-1", "-o", "json"}},
			{"events", []string{"get", "events", "--field-selector=involvedObject.kind=Pod", "-o", "json"}},
		} {
			probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			data, err := kubectlOutput(probeCtx, kubeconfig, append([]string{"-n", "kube-system"}, probe.args...)...)
			cancel()
			if err != nil {
				return fmt.Errorf("capture %s %s control-plane %s: %w", name, phase, probe.suffix, err)
			}
			if err := os.WriteFile(filepath.Join(dir, name+"-"+phase+"-control-plane-"+probe.suffix+".json"), data, 0o600); err != nil {
				return err
			}
		}
		return nil
	}
	before, err := observeConfiguredKubelet(ctx, dir, name+"-before", privateKey, address, "cp-1", kubeconfig, 111, false)
	if err != nil {
		return err
	}
	if err := captureControlPlane("before"); err != nil {
		return err
	}
	checkpoint, err := read("cat /var/lib/kubelet/cpu_manager_state")
	if err != nil {
		return err
	}
	var cpuState struct {
		PolicyName string `json:"policyName"`
	}
	if err := json.Unmarshal(checkpoint, &cpuState); err != nil || cpuState.PolicyName != "none" {
		return fmt.Errorf("%s requires the native none-policy checkpoint, got %s: %v", name, checkpoint, err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+"-checkpoint-before.json"), checkpoint, 0o600); err != nil {
		return err
	}

	if err := applyPreCNIKubeletFault(ctx, katlctl, dir, name, diagnostic, badConfig, privateKey, address); err != nil {
		return err
	}

	// Preserve the actual failure before repair. A CLI error alone could merely
	// indicate transport trouble and would not exercise the startup contract.
	for _, probe := range []struct{ suffix, command string }{
		{"service.txt", "systemctl show kubelet -p ActiveState -p SubState -p MainPID -p NRestarts -p InvocationID"},
		{"kubelet.yaml", "cat /var/lib/kubelet/config.yaml"},
		{"journal.txt", "journalctl -u kubelet -n 160 --no-pager"},
		{"checkpoint.json", "cat /var/lib/kubelet/cpu_manager_state"},
	} {
		data, err := read(probe.command)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name+"-failed-"+probe.suffix), data, 0o600); err != nil {
			return err
		}
		if probe.suffix == "checkpoint.json" && !bytes.Equal(checkpoint, data) {
			return fmt.Errorf("%s changed the existing CPU-manager checkpoint", name)
		}
	}
	data, err := kubectlOutput(ctx, kubeconfig, "get", "node", "cp-1", "-o", "json")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, name+"-failed-node.json"), data, 0o600); err != nil {
		return err
	}
	if err := captureControlPlane("failed"); err != nil {
		return err
	}

	var repaired configuredKubelet
	var repairedGeneration string
	for _, phase := range []string{"repair", "repeat"} {
		label := name + "-" + phase
		stdout, stderr, err := runProofKatlctl(ctx, katlctl, dir, label, "cluster", "apply", "--config", validConfig, "--node", "cp-1", "-o", "json")
		if err != nil {
			return fmt.Errorf("%s: %w: %s", label, err, stderr)
		}
		var report struct {
			Result         string
			RebootRequired bool
		}
		if err := json.Unmarshal(stdout, &report); err != nil {
			return err
		}
		if report.Result != "succeeded" || report.RebootRequired {
			return fmt.Errorf("%s unexpected result: %s", label, stdout)
		}
		if err := captureControlPlane(phase); err != nil {
			return err
		}
		current, err := observeConfiguredKubelet(ctx, dir, label, privateKey, address, "cp-1", kubeconfig, 111, false)
		if err != nil {
			return err
		}
		if current.BootID != before.BootID {
			return fmt.Errorf("%s rebooted the node", label)
		}
		if !current.Heartbeat.After(before.Heartbeat) {
			return fmt.Errorf("%s retained the pre-failure Node heartbeat", label)
		}
		retained, err := read("cat /var/lib/kubelet/cpu_manager_state")
		if err != nil {
			return err
		}
		if !bytes.Equal(checkpoint, retained) {
			return fmt.Errorf("%s changed the existing CPU-manager checkpoint", label)
		}
		if phase == "repeat" && current.Start != repaired.Start {
			return fmt.Errorf("%s restarted the repaired kubelet", label)
		}
		status, err := readAgentNodeStatus(ctx, "cp-1", address)
		if err != nil {
			return err
		}
		generationID := status.GetCurrentGenerationId()
		if generationID == "" {
			return fmt.Errorf("%s returned no current generation", label)
		}
		if phase == "repeat" && generationID != repairedGeneration {
			return fmt.Errorf("%s changed the repaired generation", label)
		}
		repaired, repairedGeneration = current, generationID
	}
	return nil
}

func readKubeletNode(ctx context.Context, privateKey, address, node, command string) ([]byte, error) {
	probe, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := kubeletNodeCommand(probe, privateKey, address, command)
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("observe %s %s: %w", node, command, err)
	}
	return data, nil
}

func kubeletNodeCommand(ctx context.Context, privateKey, address, command string) *exec.Cmd {
	return exec.CommandContext(ctx, "ssh", "-F", "/dev/null", "-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "ConnectTimeout=5", "-i", privateKey, "root@"+address, command)
}

type configuredKubelet struct {
	BootID    string
	Start     string
	MaxPods   int
	Heartbeat time.Time
}

func waitForConfiguredKubelet(ctx context.Context, dir, label, privateKey, address, node, kubeconfig string, maxPods int, ready bool) (configuredKubelet, error) {
	attempt := 0
	observed, err := vmtest.AwaitState(ctx, 0, time.Second, func(ctx context.Context) (configuredKubelet, bool, error) {
		attemptLabel := fmt.Sprintf("%s-%d", label, attempt)
		attempt++
		observed, err := observeConfiguredKubelet(ctx, dir, attemptLabel, privateKey, address, node, kubeconfig, maxPods, ready)
		if err != nil {
			if writeErr := os.WriteFile(filepath.Join(dir, node+"-"+attemptLabel+"-observation-error.txt"), []byte(err.Error()+"\n"), 0o600); writeErr != nil {
				return observed, false, writeErr
			}
		}
		return observed, err == nil, err
	})
	return observed, err
}

// kubeletIdentity is the native kubelet process identity and configuration,
// observed without judging Node or runtime health.
type kubeletIdentity struct {
	configuredKubelet
	started                          time.Time
	persistedMaxPods                 int
	persistedHealthz, runningHealthz *int
}

func observeConfiguredKubelet(ctx context.Context, dir, label, privateKey, address, node, kubeconfig string, maxPods int, ready bool) (configuredKubelet, error) {
	identity, err := observeKubeletIdentity(ctx, dir, label, privateKey, address, node, kubeconfig)
	observed := identity.configuredKubelet
	if err != nil {
		return observed, err
	}
	if maxPods != 0 && (identity.persistedMaxPods != maxPods || observed.MaxPods != maxPods) {
		return observed, fmt.Errorf("%s maxPods persisted=%d running=%d, want %d", node, identity.persistedMaxPods, observed.MaxPods, maxPods)
	}
	if maxPods != 0 && (identity.persistedHealthz == nil || *identity.persistedHealthz != 0 || identity.runningHealthz == nil || *identity.runningHealthz != 0) {
		return observed, fmt.Errorf("%s disabled native kubelet healthz was not preserved", node)
	}
	data, err := kubectlOutput(ctx, kubeconfig, "get", "node", node, "-o", "json")
	if err != nil {
		return observed, err
	}
	if err := os.WriteFile(filepath.Join(dir, node+"-"+label+"-node.json"), data, 0o600); err != nil {
		return observed, err
	}
	var reported struct {
		Status struct {
			NodeInfo struct {
				BootID string `json:"bootID"`
			} `json:"nodeInfo"`
			Conditions []struct {
				Type              string
				LastHeartbeatTime time.Time
			} `json:"conditions"`
		} `json:"status"`
	}
	if err := json.Unmarshal(data, &reported); err != nil {
		return observed, err
	}
	if reported.Status.NodeInfo.BootID != observed.BootID {
		return observed, fmt.Errorf("%s Node report belongs to an earlier boot", node)
	}
	for _, condition := range reported.Status.Conditions {
		if condition.Type == "Ready" {
			observed.Heartbeat = condition.LastHeartbeatTime
		}
		if condition.Type == "Ready" && (condition.LastHeartbeatTime.Before(identity.started) || condition.LastHeartbeatTime.After(time.Now())) {
			return observed, fmt.Errorf("%s Node Ready heartbeat %s predates native kubelet start %s or is in the future", node, condition.LastHeartbeatTime, identity.started)
		}
	}
	if !ready {
		cri, err := readKubeletNode(ctx, privateKey, address, node, "crictl info -o json")
		if err != nil {
			return observed, err
		}
		if err := os.WriteFile(filepath.Join(dir, node+"-"+label+"-cri.json"), cri, 0o600); err != nil {
			return observed, err
		}
		return observed, verifyPreCNIHealth(data, cri)
	}
	var status struct {
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return observed, err
	}
	for _, condition := range status.Status.Conditions {
		if condition.Type == "Ready" && condition.Status == "True" {
			return observed, nil
		}
	}
	return observed, fmt.Errorf("%s Ready condition is not True: %s", node, data)
}

func observeKubeletIdentity(ctx context.Context, dir, label, privateKey, address, node, kubeconfig string) (kubeletIdentity, error) {
	var observed kubeletIdentity
	read := func(command string) ([]byte, error) {
		return readKubeletNode(ctx, privateKey, address, node, command)
	}
	data, err := read("systemctl is-active kubelet.service")
	if err != nil {
		return observed, err
	}
	if strings.TrimSpace(string(data)) != "active" {
		return observed, fmt.Errorf("%s kubelet is not active: %s", node, data)
	}
	data, err = read("cat /proc/sys/kernel/random/boot_id")
	if err != nil {
		return observed, err
	}
	observed.BootID = strings.TrimSpace(string(data))
	data, err = read("systemctl show kubelet.service -p ExecMainStartTimestampMonotonic --value")
	if err != nil {
		return observed, err
	}
	observed.Start = strings.TrimSpace(string(data))
	if observed.BootID == "" || observed.Start == "" || observed.Start == "0" {
		return observed, fmt.Errorf("%s has incomplete kernel or kubelet process identity", node)
	}
	data, err = read("systemctl show kubelet.service -p ExecMainStartTimestamp --value")
	if err != nil {
		return observed, err
	}
	observed.started, err = time.Parse("Mon 2006-01-02 15:04:05 MST", strings.TrimSpace(string(data)))
	if err != nil {
		return observed, fmt.Errorf("%s native kubelet start timestamp: %w", node, err)
	}
	identity := fmt.Sprintf("bootID=%s\nExecMainStartTimestampMonotonic=%s\nExecMainStartTimestamp=%s\n", observed.BootID, observed.Start, strings.TrimSpace(string(data)))
	if err := os.WriteFile(filepath.Join(dir, node+"-"+label+"-native-identity.txt"), []byte(identity), 0o600); err != nil {
		return observed, err
	}
	data, err = read("cat /var/lib/kubelet/config.yaml")
	if err != nil {
		return observed, err
	}
	if err := os.WriteFile(filepath.Join(dir, node+"-"+label+"-kubelet.yaml"), data, 0o600); err != nil {
		return observed, err
	}
	var persisted struct {
		MaxPods     int  `yaml:"maxPods"`
		HealthzPort *int `yaml:"healthzPort"`
	}
	if err := yaml.Unmarshal(data, &persisted); err != nil {
		return observed, err
	}
	data, err = kubectlOutput(ctx, kubeconfig, "get", "--raw", "/api/v1/nodes/"+node+"/proxy/configz")
	if err != nil {
		return observed, err
	}
	if err := os.WriteFile(filepath.Join(dir, node+"-"+label+"-configz.json"), data, 0o600); err != nil {
		return observed, err
	}
	var running struct {
		Kubelet struct {
			MaxPods     int  `json:"maxPods"`
			HealthzPort *int `json:"healthzPort"`
		} `json:"kubeletconfig"`
	}
	if err := json.Unmarshal(data, &running); err != nil {
		return observed, err
	}
	observed.MaxPods = running.Kubelet.MaxPods
	observed.persistedMaxPods = persisted.MaxPods
	observed.persistedHealthz, observed.runningHealthz = persisted.HealthzPort, running.Kubelet.HealthzPort
	return observed, nil
}

func verifyPreCNIHealth(node, cri []byte) error {
	// These are the native diagnostics independently observed on the installed
	// containerd/Kubernetes fixture, not the agent's configuration-health result.
	const missingCNI = "Network plugin returns error: cni plugin not initialized"
	var status struct {
		Status struct {
			Conditions []struct {
				Type, Status, Reason, Message string
			}
		}
	}
	if err := json.Unmarshal(node, &status); err != nil {
		return err
	}
	readyConditions := 0
	for _, condition := range status.Status.Conditions {
		if condition.Type != "Ready" {
			continue
		}
		readyConditions++
		if condition.Status != "False" || condition.Reason != "KubeletNotReady" || condition.Message != "container runtime network not ready: NetworkReady=false reason:NetworkPluginNotReady message:"+missingCNI {
			return fmt.Errorf("node is not waiting solely for CNI: %s", node)
		}
	}
	if readyConditions != 1 {
		return fmt.Errorf("expected one Node Ready condition, got %d", readyConditions)
	}
	var runtime struct {
		Status struct {
			Conditions []struct {
				Type            string
				Status          *bool
				Reason, Message string
			}
		}
	}
	if err := json.Unmarshal(cri, &runtime); err != nil {
		return err
	}
	runtimeConditions, networkConditions := 0, 0
	for _, condition := range runtime.Status.Conditions {
		switch condition.Type {
		case "RuntimeReady":
			runtimeConditions++
			if condition.Status == nil || !*condition.Status {
				return fmt.Errorf("container runtime is not ready: %s", cri)
			}
		case "NetworkReady":
			networkConditions++
			if condition.Status == nil || *condition.Status || condition.Reason != "NetworkPluginNotReady" || condition.Message != missingCNI {
				return fmt.Errorf("runtime network is not waiting solely for CNI: %s", cri)
			}
		}
	}
	if runtimeConditions != 1 || networkConditions != 1 {
		return fmt.Errorf("expected one RuntimeReady and NetworkReady condition, got %d and %d", runtimeConditions, networkConditions)
	}
	return nil
}

func TestPreCNIHealth(t *testing.T) {
	const node = `{"status":{"conditions":[{"type":"Ready","status":"False","reason":"KubeletNotReady","message":"container runtime network not ready: NetworkReady=false reason:NetworkPluginNotReady message:Network plugin returns error: cni plugin not initialized"}]}}`
	const cri = `{"status":{"conditions":[{"type":"RuntimeReady","status":true},{"type":"NetworkReady","status":false,"reason":"NetworkPluginNotReady","message":"Network plugin returns error: cni plugin not initialized"}]}}`
	for _, tc := range []struct {
		name, node, cri string
		wantError       bool
	}{
		{"sole missing CNI", node, cri, false},
		{"unknown node", strings.Replace(node, `"False"`, `"Unknown"`, 1), cri, true},
		{"additional node failure", strings.Replace(node, `cni plugin not initialized`, `cni plugin not initialized; PLEG is not healthy`, 1), cri, true},
		{"runtime failed", node, strings.Replace(cri, `"status":true`, `"status":false`, 1), true},
		{"different network error", node, strings.Replace(cri, `cni plugin not initialized`, `CNI plugin executable missing`, 1), true},
		{"missing runtime status", node, strings.Replace(cri, `,"status":true`, ``, 1), true},
		{"missing node condition", `{"status":{"conditions":[]}}`, cri, true},
		{"missing CRI conditions", node, `{"status":{"conditions":[]}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := verifyPreCNIHealth([]byte(tc.node), []byte(tc.cri)); (err != nil) != tc.wantError {
				t.Fatalf("health error = %v, want error %v", err, tc.wantError)
			}
		})
	}
}

func disableAPIServerProfiling(data []byte) ([]byte, error) {
	var config map[string]any
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	if config == nil {
		return nil, fmt.Errorf("native ClusterConfiguration is empty")
	}
	api, ok := config["apiServer"].(map[string]any)
	if !ok {
		if config["apiServer"] != nil {
			return nil, fmt.Errorf("native apiServer configuration is not a mapping")
		}
		api = map[string]any{}
		config["apiServer"] = api
	}
	args, ok := api["extraArgs"].([]any)
	if !ok && api["extraArgs"] != nil {
		return nil, fmt.Errorf("native API server extraArgs is not a list")
	}
	found := false
	for _, item := range args {
		arg, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("native API server argument is not a mapping")
		}
		if arg["name"] != "profiling" {
			continue
		}
		if found || arg["value"] == "false" {
			return nil, fmt.Errorf("fixture profiling argument is repeated or already false")
		}
		arg["value"] = "false"
		found = true
	}
	if !found {
		args = append(args, map[string]any{"name": "profiling", "value": "false"})
	}
	api["extraArgs"] = args
	return yaml.Marshal(config)
}

func TestPreCNIControlPlaneInput(t *testing.T) {
	for _, profiling := range []string{"", "  - name: profiling\n    value: \"true\"\n"} {
		t.Run(fmt.Sprintf("profilingPresent=%t", profiling != ""), func(t *testing.T) {
			input := "apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\nnetworking:\n  podSubnet: 10.200.0.0/16\napiServer:\n  extraArgs:\n  - name: audit-log-maxage\n    value: \"30\"\n" + profiling + "  certSANs: [api.example.test]\n"
			data, err := disableAPIServerProfiling([]byte(input))
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				APIVersion string `yaml:"apiVersion"`
				Kind       string `yaml:"kind"`
				Networking struct {
					PodSubnet string `yaml:"podSubnet"`
				}
				APIServer struct {
					ExtraArgs []struct{ Name, Value string } `yaml:"extraArgs"`
					CertSANs  []string                       `yaml:"certSANs"`
				} `yaml:"apiServer"`
			}
			if err := yaml.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if got.APIVersion != "kubeadm.k8s.io/v1beta4" || got.Kind != "ClusterConfiguration" || got.Networking.PodSubnet != "10.200.0.0/16" || !reflect.DeepEqual(got.APIServer.CertSANs, []string{"api.example.test"}) {
				t.Fatalf("native configuration lost: %s", data)
			}
			if len(got.APIServer.ExtraArgs) != 2 || got.APIServer.ExtraArgs[0].Name != "audit-log-maxage" || got.APIServer.ExtraArgs[0].Value != "30" || got.APIServer.ExtraArgs[1].Name != "profiling" || got.APIServer.ExtraArgs[1].Value != "false" {
				t.Fatalf("native arguments lost or not updated: %s", data)
			}
		})
	}
}
