package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/extensionmount"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/kubernetesbundle"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/persistedrecord"
	"gopkg.in/yaml.v3"
)

const (
	kubeadmUpgradeTimeout = 30 * time.Minute
	// kubeadm keeps the API server running while its local stacked-etcd member
	// restarts. Draining for the upstream-recommended interval closes existing
	// client connections before they can stall against the unavailable member.
	kubeAPIServerDrainDelay = 20 * time.Second
	// externalWorkerActivation identifies the invocation of an upgrade that
	// runs no kubeadm.
	externalWorkerActivation = "external-worker-activation"
)

func (e *Executor) executeKubeadmUpgrade(ctx context.Context, record operation.OperationRecord) error {
	var err error
	record, err = e.resolveKubernetesUpgradePayload(ctx, record)
	if err != nil {
		return e.failKubeadmUpgrade(record, "resolve-target", err, false)
	}
	if record.KubernetesSysextUpdate != nil {
		defer func(request operation.KubernetesSysextUpdate) {
			_ = cleanupManagedKubernetesUpgradeArtifact(e.Root, request)
		}(*record.KubernetesSysextUpdate)
	}
	if record.KubernetesSysextUpdate != nil && record.KubernetesSysextUpdate.PreparedOperationID != "" {
		record, err = e.usePreparedUpgrade(record)
		if err != nil {
			return e.failKubeadmUpgrade(record, "etcd-prepare", err, false)
		}
	}
	request := record.KubernetesSysextUpdate
	if request == nil || request.UpgradeRole == "" {
		return fmt.Errorf("executable kubeadm upgrade request is required")
	}
	currentID, err := currentGenerationID(e.Root)
	if err != nil {
		return e.failKubeadmUpgrade(record, "staged", err, false)
	}
	currentSpec, _, err := generation.ReadGeneration(e.Root, currentID)
	if err != nil {
		return e.failKubeadmUpgrade(record, "staged", err, false)
	}
	currentRef, ok := kubernetesRef(currentSpec.Sysexts)
	if !ok {
		return e.failKubeadmUpgrade(record, "staged", fmt.Errorf("current generation has no Kubernetes sysext"), false)
	}
	if currentRef.PayloadVersion != request.SourcePayloadVersion {
		return e.failKubeadmUpgrade(record, "staged", fmt.Errorf("current Kubernetes payload %q does not match requested source %q", currentRef.PayloadVersion, request.SourcePayloadVersion), false)
	}
	// Health after the upgrade may leave the node without a CNI only if it had
	// none before.
	required, err := e.upgradeHealthRequirement(ctx)
	if err != nil {
		return e.failKubeadmUpgrade(record, "staged", err, false)
	}
	if request.ExternalWorker {
		if _, err := externalAPIServerVersion(ctx, e.Root, e.toolRunner(), request.TargetPayloadVersion); err != nil {
			return e.failKubeadmUpgrade(record, "staged", err, false)
		}
	}
	patchesDir, err := e.prepareKubeadmPatches(record.OperationID, currentID)
	if err != nil {
		return e.failKubeadmUpgrade(record, "staged", err, false)
	}
	if err := verifyFileDigest(rootedRuntimePath(e.Root, request.TargetSysextPath), request.TargetSysextSHA256, request.TargetSysextSize); err != nil {
		return e.failKubeadmUpgrade(record, "staged", fmt.Errorf("verify target Kubernetes sysext: %w", err), false)
	}

	candidateRef, err := e.stageKubernetesCandidate(ctx, currentSpec, currentRef, *request, record.OperationID)
	if err != nil {
		return e.failKubeadmUpgrade(record, "staged", err, false)
	}
	toolMount, releaseTool, err := e.mountTargetKubernetes(ctx, candidateRef)
	// After kubeadm has changed the node, a failed upgrade keeps the target
	// programs mounted for repair.
	retainToolView := false
	defer func() {
		if !retainToolView {
			releaseTool()
		}
	}()
	if err != nil {
		return e.failKubeadmUpgrade(record, "staged", fmt.Errorf("mount target Kubernetes payload: %w", err), false)
	}
	toolRoot := rootedRuntimePath(e.Root, toolMount)
	targetKubeadm := filepath.Join(toolRoot, "usr/bin/kubeadm")
	versionArgs := []string{targetKubeadm, "version", "-o", "short"}
	if request.ExternalWorker {
		versionArgs = []string{filepath.Join(toolRoot, "usr/bin/kubelet"), "--version"}
	}
	versionResult := e.toolRunner()(ctx, versionArgs, nil)
	if versionResult.Err != nil || versionResult.ExitStatus != 0 {
		return e.failKubeadmUpgrade(record, "staged", fmt.Errorf("inspect target Kubernetes executable: %s", toolFailure(versionResult)), false)
	}
	observedVersion := strings.TrimSpace(string(versionResult.Stdout))
	observedVersion = strings.TrimPrefix(observedVersion, "Kubernetes ")
	if observedVersion != request.TargetPayloadVersion {
		return e.failKubeadmUpgrade(record, "staged", fmt.Errorf("target Kubernetes executable reported %q, want %q", observedVersion, request.TargetPayloadVersion), false)
	}
	if request.UpgradeRole != "worker" {
		if request.PreparedOperationID == "" {
			record, err = e.prepareUpgradeEtcd(ctx, record, targetKubeadm)
			if err != nil {
				return e.failKubeadmUpgrade(record, "etcd-prepare", err, false)
			}
			request = record.KubernetesSysextUpdate
		} else {
			actual, inspectErr := e.inspectEtcdUpgrade(ctx, record, targetKubeadm)
			evidence := record.KubeadmUpgradeEvidence.Etcd
			if inspectErr != nil || actual.SourceImage != evidence.SourceImage || actual.TargetImage != evidence.TargetImage {
				return e.failKubeadmUpgrade(record, "etcd-prepare", errors.Join(inspectErr, fmt.Errorf("etcd image selection changed after preparation; replan")), false)
			}
		}
		if err := verifyFileDigest(rootedRuntimePath(e.Root, request.SnapshotStorageLocation), request.SnapshotDigest, 0); err != nil {
			return e.failKubeadmUpgrade(record, "snapshot", fmt.Errorf("verify referenced etcd snapshot: %w", err), false)
		}
		if err := verifyEtcdSnapshot(rootedRuntimePath(e.Root, request.SnapshotStorageLocation)); err != nil {
			return e.failKubeadmUpgrade(record, "snapshot", fmt.Errorf("verify referenced etcd snapshot: %w", err), false)
		}
		if err := e.checkUpgradeEtcd(ctx, record, false); err != nil {
			return e.failKubeadmUpgrade(record, "etcd-pre-restart", err, false)
		}
	}
	gatePath := filepath.ToSlash(filepath.Join("/run/katl/operation-gates", record.OperationID, "target-kubelet-released"))
	gateUnit := upgradeGateUnit
	// Failures release in failKubeadmUpgrade, before they are recorded. This
	// covers an exit that could not record one.
	defer func() {
		if latest, err := e.Store.Read(record.OperationID); err != nil || !latest.Terminal {
			if err := e.releaseUpgradeRuntime(context.Background()); err != nil {
				log.Printf("release unfinished Kubernetes upgrade: %v", err)
			}
		}
	}()
	if err := e.installKubeletGate(gatePath, gateUnit); err != nil {
		return e.failKubeadmUpgrade(record, "staged", err, false)
	}
	if result := e.toolRunner()(ctx, []string{"systemctl", "daemon-reload"}, nil); result.Err != nil || result.ExitStatus != 0 {
		return e.failKubeadmUpgrade(record, "staged", fmt.Errorf("load target kubelet activation gate: %s", toolFailure(result)), false)
	}
	record, err = e.update(record.OperationID, "kubeadm-upgrade-staged", "staged", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "staged"
		current.CompletePhase("accepted")
		current.CompletePhase("staged")
		current.PhaseIndex = len(current.CompletedPhases)
		current.PreviousGenerationID = currentID
		current.CandidateGenerationID = request.CandidateGenerationID
		if !request.ExternalWorker {
			current.KubeadmUpgradeEvidence.TargetKubeadmArtifactPath = toolMount
			current.KubeadmUpgradeEvidence.TargetKubeadmArtifactDigest = request.TargetSysextSHA256
			current.KubeadmUpgradeEvidence.TargetKubeadmObservedVersion = observedVersion
		}
		current.KubeadmUpgradeEvidence.KubeletGateTokenPath = gatePath
		current.KubeadmUpgradeEvidence.KubeletGateEnforcementUnit = gateUnit
		current.UpdatedAt = e.clock()
		current.NextAction = "run target kubeadm while source kubelet remains active"
		if request.ExternalWorker {
			current.NextAction = "activate the verified worker runtime and validate the target kubelet"
		}
		return current, nil
	})
	if err != nil {
		return err
	}

	var preflightArgs []string
	if request.UpgradeRole == "apply" {
		preflightArgs, err = e.kubeadmUpgradePreflightArgs(ctx)
		if err != nil {
			return e.failKubeadmUpgrade(record, "kubeadm-plan-running", err, false)
		}
		argv := append([]string{targetKubeadm, "upgrade", "plan", request.TargetPayloadVersion}, preflightArgs...)
		if err := e.runKubeadmUpgradeCommand(ctx, record, "kubeadm-plan-running", argv, false); err != nil {
			return err
		}
		if _, err := e.update(record.OperationID, "kubeadm-plan-complete", "kubeadm-plan-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
			current.Phase = "kubeadm-plan-complete"
			current.CompletePhase("kubeadm-plan-running")
			current.CompletePhase("kubeadm-plan-complete")
			current.PhaseIndex = len(current.CompletedPhases)
			current.UpdatedAt = e.clock()
			return current, nil
		}); err != nil {
			return err
		}
	}

	endpointPaused := false
	apiDrain := kubeAPIServerDrain{}
	kubeletAPIHandoffActive := false
	if request.UpgradeRole != "worker" {
		endpointPaused, err = pauseManagedEndpoint(ctx, e.Root, e.toolRunner())
		if err != nil {
			return e.failKubeadmUpgrade(record, "endpoint-withdraw-running", err, false)
		}
		apiDrain, err = e.drainKubeAPIServerConnections(ctx, record)
		if err != nil {
			return err
		}
		defer cleanupKubeAPIServerDrain(e.Root, apiDrain)
		kubeletAPIHandoffActive = apiDrain.KubeletDropIn != ""
	}

	retainToolView = true
	if request.UpgradeRole == "apply" {
		argv := []string{targetKubeadm, "upgrade", "apply", "--yes", request.TargetPayloadVersion}
		argv = append(argv, preflightArgs...)
		if patchesDir != "" {
			argv = append(argv, "--patches", patchesDir)
		}
		if apiDrain.KubeadmConfig != "" {
			argv = append(argv, "--kubeconfig", apiDrain.KubeadmConfig)
		}
		if err := e.runKubeadmUpgradeCommand(ctx, record, "kubeadm-apply-running", argv, true); err != nil {
			return err
		}
	} else if !request.ExternalWorker {
		argv := []string{targetKubeadm, "upgrade", "node"}
		if patchesDir != "" {
			argv = append(argv, "--patches", patchesDir)
		}
		if apiDrain.KubeadmConfig != "" {
			argv = append(argv, "--kubeconfig", apiDrain.KubeadmConfig)
		}
		if err := e.runKubeadmUpgradeCommand(ctx, record, "kubeadm-node-running", argv, true); err != nil {
			return err
		}
	}

	if _, err := e.update(record.OperationID, "stop-source-kubelet", "kubelet-stop-running", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "kubelet-stop-running"
		current.ActivationState = operation.ActivationStateActivating
		current.KubeadmUpgradeEvidence.KubeletGateState = "released"
		if request.ExternalWorker {
			// The native worker upgrade owns only the local runtime transition.
			current.ExternalMutationStarted = true
			current.MutationScopes = appendMissing(current.MutationScopes, "kubelet-state", "kubernetes-sysext")
		}
		current.UpdatedAt = e.clock()
		if request.ExternalWorker {
			// Promotion recovery reads the boot that activated the payload
			// from the last invocation, and no kubeadm command records one here.
			current.Invocations = append(current.Invocations, operation.InvocationRecord{InvocationID: externalWorkerActivation, AgentStartID: e.AgentStartID, ExecutorAttemptID: e.AgentStartID, BootID: currentBootID(), StartedAt: current.UpdatedAt, Result: "started"})
		}
		return current, nil
	}); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(rootedRuntimePath(e.Root, gatePath)), 0o700); err != nil {
		return e.failKubeadmUpgrade(record, "kubelet-stop-running", err, true)
	}
	if err := os.WriteFile(rootedRuntimePath(e.Root, gatePath), []byte(record.OperationID+"\n"), 0o600); err != nil {
		return e.failKubeadmUpgrade(record, "kubelet-stop-running", err, true)
	}
	if kubeletAPIHandoffActive {
		if err := e.deactivateKubeletAPIHandoff(ctx, apiDrain); err != nil {
			return e.failKubeadmUpgrade(record, "kubelet-stop-running", err, true)
		}
	}
	if result := e.toolRunner()(ctx, []string{"systemctl", "stop", "kubelet.service"}, nil); result.Err != nil || result.ExitStatus != 0 {
		return e.failKubeadmUpgrade(record, "kubelet-stop-running", fmt.Errorf("stop source kubelet: %s", toolFailure(result)), true)
	}
	if _, err := e.update(record.OperationID, "refresh-kubernetes-sysext", "sysext-refresh-running", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "sysext-refresh-running"
		current.CompletePhase("kubelet-stop-running")
		current.PhaseIndex = len(current.CompletedPhases)
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return e.failKubeadmUpgrade(record, "sysext-refresh-running", err, true)
	}
	if err := e.activateKubernetesCandidate(ctx, candidateRef); err != nil {
		return e.failKubeadmUpgrade(record, "sysext-refresh-running", err, true)
	}
	if _, err := e.update(record.OperationID, "restart-target-kubelet", "kubelet-restart-running", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "kubelet-restart-running"
		current.CompletePhase("sysext-refresh-running")
		current.PhaseIndex = len(current.CompletedPhases)
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return e.failKubeadmUpgrade(record, "kubelet-restart-running", err, true)
	}
	if result := e.toolRunner()(ctx, []string{"systemctl", "restart", "kubelet.service"}, nil); result.Err != nil || result.ExitStatus != 0 {
		return e.failKubeadmUpgrade(record, "kubelet-restart-running", fmt.Errorf("restart target kubelet: %s", toolFailure(result)), true)
	}
	if err := e.checkKubeadmUpgradeHealth(ctx, *request, required); err != nil {
		return e.failKubeadmUpgrade(record, "health-check-running", err, true)
	}
	if request.UpgradeRole != "worker" {
		if err := e.waitUpgradeEtcd(ctx, record); err != nil {
			return e.failKubeadmUpgrade(record, "etcd-rejoin", err, true)
		}
	}
	if endpointPaused {
		if err := resumeManagedEndpoint(ctx, e.Root, e.toolRunner()); err != nil {
			return e.failKubeadmUpgrade(record, "endpoint-resume-running", err, true)
		}
	}
	if err := e.completeKubeadmUpgrade(ctx, record); err != nil {
		return err
	}
	retainToolView = false
	return nil
}

func (e *Executor) kubeadmUpgradePreflightArgs(ctx context.Context) ([]string, error) {
	result := e.toolRunner()(ctx, []string{"/usr/bin/kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "--request-timeout=30s", "-n", "kube-system", "get", "configmap", "kubeadm-config", "-o", "jsonpath={.data.ClusterConfiguration}"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return nil, fmt.Errorf("read live kubeadm ClusterConfiguration: %s", toolFailure(result))
	}
	var config struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		DNS        struct {
			Disabled bool `yaml:"disabled"`
		} `yaml:"dns"`
	}
	if err := yaml.Unmarshal(result.Stdout, &config); err != nil {
		return nil, fmt.Errorf("decode live kubeadm ClusterConfiguration: %w", err)
	}
	if config.APIVersion != "kubeadm.k8s.io/v1beta4" || config.Kind != "ClusterConfiguration" {
		return nil, fmt.Errorf("live kubeadm config must be a kubeadm.k8s.io/v1beta4 ClusterConfiguration")
	}
	// kubeadm runs DNS migration preflights even when its addon phase honors
	// dns.disabled. Only the live cluster setting establishes addon ownership.
	var ignored []string
	if config.DNS.Disabled {
		ignored = append(ignored, "CoreDNSUnsupportedPlugins", "CoreDNSMigration")
	}
	pending, err := e.controlPlanesOnlyLackCNI(ctx)
	if err != nil {
		return nil, err
	}
	// Without a CNI, kubeadm's Ready check fails, and its test Job cannot
	// schedule on a NotReady node.
	if pending {
		ignored = append(ignored, "CreateJob", "ControlPlaneNodesReady")
	}
	if len(ignored) == 0 {
		return nil, nil
	}
	return []string{"--ignore-preflight-errors=" + strings.Join(ignored, ",")}, nil
}

func cleanupManagedKubernetesUpgradeArtifact(root string, request operation.KubernetesSysextUpdate) error {
	digest := strings.TrimSpace(request.TargetSysextSHA256)
	if validateArtifactSHA256(digest) != nil {
		return nil
	}
	logicalPath := filepath.ToSlash(filepath.Clean(request.TargetSysextPath))
	expected := filepath.ToSlash(filepath.Join("/var/lib/katl/artifacts", kubernetesUpgradeUploadDirectory, digest+".raw"))
	if logicalPath != expected {
		return nil
	}
	if err := os.Remove(rootedRuntimePath(root, logicalPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove uploaded Kubernetes artifact: %w", err)
	}
	return nil
}

type kubeAPIServerEndpoint struct {
	Address netip.Addr
	Port    uint16
}

type kubeAPIServerDrain struct {
	KubeadmConfig string
	KubeletConfig string
	KubeletDropIn string
}

func (e kubeAPIServerEndpoint) String() string {
	return net.JoinHostPort(e.Address.String(), fmt.Sprintf("%d", e.Port))
}

func (e kubeAPIServerEndpoint) URL() string {
	return "https://" + e.String()
}

func (e *Executor) drainKubeAPIServerConnections(ctx context.Context, record operation.OperationRecord) (kubeAPIServerDrain, error) {
	if _, err := e.update(record.OperationID, "apiserver-drain-start", "apiserver-drain-running", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "apiserver-drain-running"
		current.UpdatedAt = e.clock()
		current.NextAction = "inspect API endpoints before restarting stacked etcd"
		return current, nil
	}); err != nil {
		return kubeAPIServerDrain{}, err
	}
	localEndpoint, err := localKubeAPIServerEndpoint(e.Root)
	if err != nil {
		return kubeAPIServerDrain{}, e.failKubeadmUpgrade(record, "apiserver-drain-running", fmt.Errorf("identify local Kubernetes API endpoint: %w", err), false)
	}
	result := e.toolRunner()(ctx, []string{"/usr/bin/kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "--server", localEndpoint.URL(), "-n", "default", "get", "endpoints", "kubernetes", "-o", "json"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return kubeAPIServerDrain{}, e.failKubeadmUpgrade(record, "apiserver-drain-running", fmt.Errorf("inspect Kubernetes API endpoints: %s", toolFailure(result)), false)
	}
	endpoints, err := parseKubeAPIServerEndpoints(result.Stdout)
	if err != nil {
		return kubeAPIServerDrain{}, e.failKubeadmUpgrade(record, "apiserver-drain-running", fmt.Errorf("inspect Kubernetes API endpoints: %w", err), false)
	}
	if len(endpoints) < 2 {
		return kubeAPIServerDrain{}, e.completeKubeAPIServerDrain(record, "run kubeadm without draining the only API endpoint", "")
	}
	var peer *kubeAPIServerEndpoint
	for i := range endpoints {
		if endpoints[i].Address == localEndpoint.Address {
			continue
		}
		probe := e.toolRunner()(ctx, []string{"/usr/bin/kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "--server", endpoints[i].URL(), "--request-timeout=10s", "get", "--raw=/readyz"}, nil)
		if probe.Err == nil && probe.ExitStatus == 0 {
			peer = &endpoints[i]
			break
		}
	}
	if peer == nil {
		return kubeAPIServerDrain{}, e.failKubeadmUpgrade(record, "apiserver-drain-running", fmt.Errorf("no alternate Kubernetes API endpoint passed authenticated readiness; keep the local API server available and retry after restoring another control plane"), false)
	}
	kubeconfigPath, err := writeKubeadmPeerConfig(e.Root, record.OperationID, peer.URL())
	if err != nil {
		return kubeAPIServerDrain{}, e.failKubeadmUpgrade(record, "apiserver-drain-running", fmt.Errorf("prepare alternate Kubernetes API access: %w", err), false)
	}
	drain := kubeAPIServerDrain{KubeadmConfig: kubeconfigPath}
	keepConfigs := false
	defer func() {
		if !keepConfigs {
			_ = cleanupKubeAPIServerDrain(e.Root, drain)
		}
	}()
	probe := e.toolRunner()(ctx, []string{"/usr/bin/kubectl", "--kubeconfig", kubeconfigPath, "--request-timeout=10s", "get", "--raw=/readyz"}, nil)
	if probe.Err != nil || probe.ExitStatus != 0 {
		return kubeAPIServerDrain{}, e.failKubeadmUpgrade(record, "apiserver-drain-running", fmt.Errorf("verify alternate Kubernetes API access: %s", toolFailure(probe)), false)
	}
	drain.KubeletConfig, err = writeKubeletPeerConfig(e.Root, record.OperationID, peer.URL())
	if err != nil {
		return kubeAPIServerDrain{}, e.failKubeadmUpgrade(record, "apiserver-drain-running", fmt.Errorf("prepare alternate kubelet API access: %w", err), false)
	}
	drain.KubeletDropIn = upgradeHandoffDropIn
	if err := e.activateKubeletAPIHandoff(ctx, drain); err != nil {
		return kubeAPIServerDrain{}, e.failKubeadmUpgrade(record, "apiserver-drain-running", err, false)
	}
	result = e.toolRunner()(ctx, []string{"/usr/bin/killall", "-s", "SIGTERM", "kube-apiserver"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return kubeAPIServerDrain{}, e.failKubeadmUpgrade(record, "apiserver-drain-running", fmt.Errorf("gracefully terminate kube-apiserver: %s", toolFailure(result)), false)
	}
	wait := e.WaitBeforeKubeadm
	if wait == nil {
		wait = waitForContext
	}
	if err := wait(ctx, kubeAPIServerDrainDelay); err != nil {
		return kubeAPIServerDrain{}, e.failKubeadmUpgrade(record, "apiserver-drain-running", fmt.Errorf("wait for kube-apiserver connections to drain: %w", err), false)
	}
	if err := e.completeKubeAPIServerDrain(record, "run kubeadm through alternate API endpoint "+peer.String()+" after local connections have closed", peer.String()); err != nil {
		return kubeAPIServerDrain{}, err
	}
	keepConfigs = true
	return drain, nil
}

func parseKubeAPIServerEndpoints(data []byte) ([]kubeAPIServerEndpoint, error) {
	var object struct {
		Subsets []struct {
			Addresses []struct {
				IP string `json:"ip"`
			} `json:"addresses"`
			Ports []struct {
				Name     string `json:"name"`
				Port     int    `json:"port"`
				Protocol string `json:"protocol"`
			} `json:"ports"`
		} `json:"subsets"`
	}
	if err := json.Unmarshal(data, &object); err != nil {
		return nil, fmt.Errorf("decode endpoints: %w", err)
	}
	unique := map[string]kubeAPIServerEndpoint{}
	for _, subset := range object.Subsets {
		for _, port := range subset.Ports {
			if port.Port < 1 || port.Port > 65535 || (port.Protocol != "" && port.Protocol != "TCP") || (len(subset.Ports) > 1 && port.Name != "https") {
				continue
			}
			for _, address := range subset.Addresses {
				ip, err := netip.ParseAddr(strings.TrimSpace(address.IP))
				if err != nil {
					return nil, fmt.Errorf("invalid endpoint address %q", address.IP)
				}
				endpoint := kubeAPIServerEndpoint{Address: ip.Unmap(), Port: uint16(port.Port)}
				unique[endpoint.String()] = endpoint
			}
		}
	}
	endpoints := make([]kubeAPIServerEndpoint, 0, len(unique))
	for _, endpoint := range unique {
		endpoints = append(endpoints, endpoint)
	}
	sort.Slice(endpoints, func(i, j int) bool { return endpoints[i].String() < endpoints[j].String() })
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no ready HTTPS endpoint addresses")
	}
	return endpoints, nil
}

func localKubeAPIServerEndpoint(root string) (kubeAPIServerEndpoint, error) {
	command, err := staticPodCommand(root, "kube-apiserver")
	if err != nil {
		return kubeAPIServerEndpoint{}, err
	}
	var address netip.Addr
	port := uint16(inventory.KubernetesPort)
	for _, arg := range command {
		if value, found := strings.CutPrefix(arg, "--advertise-address="); found {
			parsed, err := netip.ParseAddr(strings.TrimSpace(value))
			if err != nil {
				return kubeAPIServerEndpoint{}, fmt.Errorf("invalid --advertise-address %q", value)
			}
			address = parsed.Unmap()
		}
		if value, found := strings.CutPrefix(arg, "--secure-port="); found {
			parsed, err := strconv.ParseUint(strings.TrimSpace(value), 10, 16)
			if err != nil || parsed == 0 {
				return kubeAPIServerEndpoint{}, fmt.Errorf("invalid --secure-port %q", value)
			}
			port = uint16(parsed)
		}
	}
	if !address.IsValid() {
		return kubeAPIServerEndpoint{}, fmt.Errorf("kube-apiserver static pod has no --advertise-address")
	}
	return kubeAPIServerEndpoint{Address: address, Port: port}, nil
}

// staticPodCommand returns the command of the container named name in the
// static pod manifest of the same name.
func staticPodCommand(root, name string) ([]string, error) {
	data, err := os.ReadFile(rootedRuntimePath(root, "/etc/kubernetes/manifests/"+name+".yaml"))
	if err != nil {
		return nil, err
	}
	var pod struct {
		Spec struct {
			Containers []struct {
				Name    string   `yaml:"name"`
				Command []string `yaml:"command"`
			} `yaml:"containers"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(data, &pod); err != nil {
		return nil, fmt.Errorf("decode static pod manifest: %w", err)
	}
	for _, container := range pod.Spec.Containers {
		if container.Name == name {
			return container.Command, nil
		}
	}
	return nil, fmt.Errorf("static pod manifest has no %s container", name)
}

func writeKubeadmPeerConfig(root, operationID, server string) (string, error) {
	return writePeerKubeconfig(root, "/etc/kubernetes/admin.conf", operationID, kubeadmPeerConfigName, server)
}

func writeKubeletPeerConfig(root, operationID, server string) (string, error) {
	return writePeerKubeconfig(root, "/etc/kubernetes/kubelet.conf", operationID, kubeletPeerConfigName, server)
}

func writePeerKubeconfig(root, sourcePath, operationID, name, server string) (string, error) {
	data, err := os.ReadFile(rootedRuntimePath(root, sourcePath))
	if err != nil {
		return "", err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return "", fmt.Errorf("decode admin kubeconfig: %w", err)
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return "", fmt.Errorf("admin kubeconfig is not a YAML mapping")
	}
	clusters := kubeconfigMappingValue(document.Content[0], "clusters")
	if clusters == nil || clusters.Kind != yaml.SequenceNode || len(clusters.Content) != 1 {
		return "", fmt.Errorf("admin kubeconfig must contain exactly one cluster")
	}
	cluster := kubeconfigMappingValue(clusters.Content[0], "cluster")
	serverNode := kubeconfigMappingValue(cluster, "server")
	if cluster == nil || cluster.Kind != yaml.MappingNode || serverNode == nil || serverNode.Kind != yaml.ScalarNode {
		return "", fmt.Errorf("admin kubeconfig cluster has no server")
	}
	serverNode.Value = server
	serverNode.Tag = "!!str"
	output, err := yaml.Marshal(&document)
	if err != nil {
		return "", fmt.Errorf("encode alternate kubeconfig: %w", err)
	}
	logicalPath := filepath.ToSlash(filepath.Join("/var/lib/katl/operations", operationID, name))
	hostPath := rootedRuntimePath(root, logicalPath)
	if err := os.Remove(hostPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	file, err := os.OpenFile(hostPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := file.Write(output); err != nil {
		_ = file.Close()
		_ = os.Remove(hostPath)
		return "", err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(hostPath)
		return "", err
	}
	return logicalPath, nil
}

func (e *Executor) activateKubeletAPIHandoff(ctx context.Context, drain kubeAPIServerDrain) error {
	dropIn := rootedRuntimePath(e.Root, drain.KubeletDropIn)
	if err := os.MkdirAll(filepath.Dir(dropIn), 0o755); err != nil {
		return fmt.Errorf("prepare alternate kubelet API handoff: %w", err)
	}
	content := "[Unit]\nConditionPathExists=\n\n[Service]\nEnvironment=\"KUBELET_KUBECONFIG_ARGS=--bootstrap-kubeconfig=/etc/kubernetes/bootstrap-kubelet.conf --kubeconfig=" + drain.KubeletConfig + "\"\n"
	if err := os.WriteFile(dropIn, []byte(content), 0o644); err != nil {
		return fmt.Errorf("prepare alternate kubelet API handoff: %w", err)
	}
	for _, argv := range [][]string{
		{"systemctl", "daemon-reload"},
		{"systemctl", "restart", "kubelet.service"},
		{"systemctl", "is-active", "--quiet", "kubelet.service"},
	} {
		result := e.toolRunner()(ctx, argv, nil)
		if result.Err != nil || result.ExitStatus != 0 {
			return fmt.Errorf("activate alternate kubelet API access with %s: %s", strings.Join(argv, " "), toolFailure(result))
		}
	}
	result := e.toolRunner()(ctx, []string{"systemctl", "show", "--property=Environment", "--value", "kubelet.service"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("inspect alternate kubelet API access: %s", toolFailure(result))
	}
	if !strings.Contains(string(result.Stdout), "--kubeconfig="+drain.KubeletConfig) {
		return fmt.Errorf("alternate kubelet API access was not loaded by systemd")
	}
	return nil
}

func (e *Executor) deactivateKubeletAPIHandoff(ctx context.Context, drain kubeAPIServerDrain) error {
	if err := os.Remove(rootedRuntimePath(e.Root, drain.KubeletDropIn)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove alternate kubelet API handoff: %w", err)
	}
	result := e.toolRunner()(ctx, []string{"systemctl", "daemon-reload"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("remove alternate kubelet API handoff: %s", toolFailure(result))
	}
	return nil
}

func cleanupKubeAPIServerDrain(root string, drain kubeAPIServerDrain) error {
	var cleanupErr error
	for _, path := range []string{drain.KubeadmConfig, drain.KubeletConfig} {
		if path == "" {
			continue
		}
		if err := os.Remove(rootedRuntimePath(root, path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}

func kubeconfigMappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func (e *Executor) completeKubeAPIServerDrain(record operation.OperationRecord, nextAction, alternateEndpoint string) error {
	_, err := e.update(record.OperationID, "apiserver-drain-complete", "apiserver-drain-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "apiserver-drain-complete"
		current.CompletePhase("apiserver-drain-running")
		current.CompletePhase("apiserver-drain-complete")
		current.PhaseIndex = len(current.CompletedPhases)
		if current.KubeadmUpgradeEvidence != nil {
			current.KubeadmUpgradeEvidence.AlternateAPIEndpoint = alternateEndpoint
		}
		current.UpdatedAt = e.clock()
		current.NextAction = nextAction
		return current, nil
	})
	return err
}

func (e *Executor) resolveKubernetesUpgradePayload(ctx context.Context, record operation.OperationRecord) (operation.OperationRecord, error) {
	request := record.KubernetesSysextUpdate
	if request == nil {
		return record, fmt.Errorf("Kubernetes upgrade request is missing")
	}
	if strings.TrimSpace(request.TargetSysextPath) != "" && strings.TrimSpace(request.TargetSysextSHA256) != "" {
		return record, nil
	}
	if strings.TrimSpace(request.KubernetesBundleSource) == "" || strings.TrimSpace(request.KubernetesBundleRef) == "" {
		return record, fmt.Errorf("Kubernetes bundle reference is missing")
	}
	record, err := e.update(record.OperationID, "kubernetes-upgrade-target-resolving", "target-resolving", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "target-resolving"
		current.UpdatedAt = e.clock()
		current.NextAction = "download and verify the target Kubernetes bundle"
		return current, nil
	})
	if err != nil {
		return record, err
	}
	request = record.KubernetesSysextUpdate
	cacheDir := rootedRuntimePath(e.Root, filepath.ToSlash(filepath.Join("/var/lib/katl/artifacts/kubernetes-upgrades", record.OperationID)))
	staged, err := kubernetesbundle.FetchAndStage(ctx, kubernetesbundle.Request{
		PayloadVersion:   request.TargetPayloadVersion,
		Source:           request.KubernetesBundleSource,
		Ref:              request.KubernetesBundleRef,
		CacheDir:         cacheDir,
		RuntimeInterface: "katl-runtime-1",
		Architecture:     "x86_64",
		Client:           e.BundleClient,
	})
	if err != nil {
		return record, fmt.Errorf("fetch Kubernetes bundle: %w", err)
	}
	if staged.PayloadVersion != request.TargetPayloadVersion {
		return record, fmt.Errorf("fetched Kubernetes payload %s does not match requested target %s", staged.PayloadVersion, request.TargetPayloadVersion)
	}
	logicalPath, err := runtimeLogicalPath(e.Root, staged.SysextPath)
	if err != nil {
		return record, err
	}
	info, err := os.Stat(staged.SysextPath)
	if err != nil {
		return record, fmt.Errorf("stat fetched Kubernetes sysext: %w", err)
	}
	return e.update(record.OperationID, "kubernetes-upgrade-target-resolved", "target-resolved", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.KubernetesSysextUpdate.TargetSysextPath = logicalPath
		current.KubernetesSysextUpdate.TargetSysextSHA256 = strings.TrimPrefix(staged.SysextPayloadDigest, "sha256:")
		current.KubernetesSysextUpdate.TargetSysextSize = uint64(info.Size())
		current.KubernetesSysextUpdate.BundleManifestDigest = staged.BundleManifestDigest
		current.Phase = "target-resolved"
		current.CompletePhase("accepted")
		current.CompletePhase("target-resolved")
		current.PhaseIndex = len(current.CompletedPhases)
		current.UpdatedAt = e.clock()
		current.NextAction = "capture pre-upgrade etcd evidence when required"
		return current, nil
	})
}

func (e *Executor) prepareKubeadmUpgradeSnapshot(ctx context.Context, record operation.OperationRecord) (operation.OperationRecord, error) {
	request := record.KubernetesSysextUpdate
	if request == nil || request.UpgradeRole == "worker" {
		return record, nil
	}
	if record.KubeadmUpgradeEvidence == nil || record.KubeadmUpgradeEvidence.Etcd == nil || record.KubeadmUpgradeEvidence.Etcd.Before == nil {
		return record, errors.New("snapshot requires verified pre-upgrade etcd membership")
	}
	result := e.toolRunner()(ctx, []string{"crictl", "ps", "--state", "Running", "--name", "etcd", "-q"}, nil)
	containers := strings.Fields(string(result.Stdout))
	if result.Err != nil || result.ExitStatus != 0 || len(containers) != 1 {
		return record, fmt.Errorf("locate unique running etcd container: %s", toolFailure(result))
	}
	location := request.SnapshotStorageLocation
	var status etcdSnapshotStatus
	if location == "" {
		staged := path.Join(upgradeSnapshotStagingDirectory, record.OperationID+".db"+stagedSnapshotSuffix)
		location = path.Join(upgradeSnapshotDirectory, record.OperationID+".db")
		for _, snapshot := range []string{staged, location} {
			if err := os.MkdirAll(filepath.Dir(rootedRuntimePath(e.Root, snapshot)), 0o700); err != nil {
				return record, err
			}
		}
		endpoint := LocalEtcdEndpoint
		if evidence := record.KubeadmUpgradeEvidence.Etcd; evidence != nil && evidence.Before != nil {
			for _, m := range evidence.Before.Members {
				if m.ID == evidence.Before.LeaderID {
					endpoint = m.Endpoint
				}
			}
		}
		if _, err := RunEtcdctl(ctx, e.toolRunner(), containers[0], endpoint, "snapshot", "save", staged); err != nil {
			return record, fmt.Errorf("save pre-upgrade cluster snapshot: %w", err)
		}
		// The etcd container cannot open the snapshot after it moves.
		var err error
		if status, err = e.inspectEtcdSnapshot(ctx, containers[0], staged); err != nil {
			return record, err
		}
		digest, _, err := fileDigest(rootedRuntimePath(e.Root, staged))
		if err != nil {
			return record, err
		}
		if err := copySnapshot(rootedRuntimePath(e.Root, staged), rootedRuntimePath(e.Root, location), digest); err != nil {
			return record, fmt.Errorf("move pre-upgrade cluster snapshot out of the etcd data directory: %w", err)
		}
		if err := os.Remove(rootedRuntimePath(e.Root, staged)); err != nil {
			return record, err
		}
		record, err = e.update(record.OperationID, "snapshot-captured", "snapshot-captured", func(current operation.OperationRecord) (operation.OperationRecord, error) {
			update := current.KubernetesSysextUpdate
			update.SnapshotRef = "pre-" + record.OperationID
			update.SnapshotDigest = digest
			update.SnapshotStorageLocation = location
			update.SnapshotCreatedAt = e.clock().Format(time.RFC3339)
			update.SnapshotOperatorIdentity = inventory.Redact(current.Actor)
			current.CompletePhase("snapshot-captured")
			if before := current.KubeadmUpgradeEvidence.Etcd.Before; before != nil {
				update.CapturedMemberListDigest = snapshotMembershipDigest(before)
				for _, member := range before.Members {
					if member.ID == before.LocalMemberID {
						update.SourceEtcdVersion = member.Version
					}
				}
			}
			return current, nil
		})
		if err != nil {
			return record, err
		}
	} else {
		if err := verifyFileDigest(rootedRuntimePath(e.Root, location), request.SnapshotDigest, 0); err != nil {
			return record, err
		}
		var err error
		if status, err = e.inspectEtcdSnapshot(ctx, containers[0], location); err != nil {
			return record, err
		}
	}
	return e.recordSnapshotStatus(record, status)
}

func runtimeLogicalPath(root, hostPath string) (string, error) {
	rel, err := filepath.Rel(runtimeRoot(root), hostPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("resolved Kubernetes sysext is outside the runtime root")
	}
	return "/" + filepath.ToSlash(rel), nil
}

func (e *Executor) runKubeadmUpgradeCommand(ctx context.Context, record operation.OperationRecord, phase string, argv []string, mutating bool) error {
	started := e.clock()
	invocationID := strings.TrimSuffix(phase, "-running")
	if mutating {
		if record.KubernetesSysextUpdate != nil && record.KubernetesSysextUpdate.UpgradeRole != "worker" {
			if err := e.checkUpgradeEtcd(ctx, record, false); err != nil {
				return e.failKubeadmUpgrade(record, "etcd-pre-restart", err, false)
			}
		}
		scopes := []string{"kubeadm-state", "kubernetes-api"}
		if record.KubernetesSysextUpdate != nil && record.KubernetesSysextUpdate.UpgradeRole != "worker" {
			scopes = append(scopes, "stacked-etcd")
		}
		marker := operation.PreExecMutationMarker{MarkerID: invocationID, InvocationID: invocationID, Phase: phase, Tool: "kubeadm", ArgvDigest: digestArgv(argv), ExpectedMutationScopes: scopes, MarkedAt: started}
		if _, err := e.update(record.OperationID, invocationID+"-start", "pre-exec-mutation", func(current operation.OperationRecord) (operation.OperationRecord, error) {
			current.Phase = phase
			current.ExternalMutationStarted = true
			current.PreExecMutationMarkers = append(current.PreExecMutationMarkers, marker)
			current.MutationScopes = appendMissing(current.MutationScopes, marker.ExpectedMutationScopes...)
			current.Invocations = append(current.Invocations, operation.InvocationRecord{InvocationID: invocationID, AgentStartID: e.AgentStartID, ExecutorAttemptID: e.AgentStartID, ChildProcess: redactArgv(argv), BootID: currentBootID(), StartedAt: started, Result: "started"})
			current.UpdatedAt = started
			return current, nil
		}); err != nil {
			return err
		}
	} else if _, err := e.update(record.OperationID, invocationID+"-start", phase, func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = phase
		current.Invocations = append(current.Invocations, operation.InvocationRecord{InvocationID: invocationID, AgentStartID: e.AgentStartID, ExecutorAttemptID: e.AgentStartID, ChildProcess: redactArgv(argv), BootID: currentBootID(), StartedAt: started, Result: "started"})
		current.UpdatedAt = started
		return current, nil
	}); err != nil {
		return err
	}
	toolCtx, cancel := context.WithTimeout(ctx, kubeadmUpgradeTimeout)
	defer cancel()
	result := e.toolRunner()(toolCtx, argv, nil)
	completed := e.clock()
	var artifactErr error
	if len(result.Stdout) > 0 {
		_, artifactErr = e.Store.AddDiagnosticArtifact(record.OperationID, invocationID+"-stdout", []byte(inventory.Redact(string(result.Stdout))), completed)
	}
	if len(result.Stderr) > 0 {
		_, err := e.Store.AddDiagnosticArtifact(record.OperationID, invocationID+"-stderr", []byte(inventory.Redact(string(result.Stderr))), completed)
		artifactErr = errors.Join(artifactErr, err)
	}
	if result.Err != nil || result.ExitStatus != 0 {
		return e.failKubeadmCommand(record, phase, errors.Join(fmt.Errorf("target kubeadm failed: %s", toolFailure(result)), artifactErr), mutating)
	}
	if artifactErr != nil {
		return e.failKubeadmCommand(record, phase, fmt.Errorf("record redacted kubeadm diagnostics: %w", artifactErr), mutating)
	}
	_, err := e.update(record.OperationID, invocationID+"-complete", phase+"-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		completeInvocation(current.Invocations, invocationID, completed, operation.ResultSucceeded, result)
		if mutating {
			current.MutatingToolRan = true
			current.MutatingToolInvocations = appendMissing(current.MutatingToolInvocations, inventory.Redact(strings.Join(argv, " ")))
		}
		current.CompletePhase(phase)
		current.PhaseIndex = len(current.CompletedPhases)
		current.UpdatedAt = completed
		return current, nil
	})
	return err
}

func (e *Executor) failKubeadmCommand(record operation.OperationRecord, phase string, cause error, postMutation bool) error {
	if record.KubeadmControlPlaneConfig != nil {
		return e.failControlPlaneConfig(record, phase, cause)
	}
	return e.failKubeadmUpgrade(record, phase, cause, postMutation)
}

func (e *Executor) stageKubernetesCandidate(ctx context.Context, previous generation.GenerationSpec, current generation.ExtensionRef, request operation.KubernetesSysextUpdate, operationID string) (_ generation.ExtensionRef, retErr error) {
	dir, err := generation.GenerationDir(e.Root, request.CandidateGenerationID)
	if err != nil {
		return generation.ExtensionRef{}, err
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, generation.DiscardUnpublished(e.Root, request.CandidateGenerationID))
		}
	}()
	targetLogical := filepath.ToSlash(filepath.Join(generation.GenerationRecordsDir, request.CandidateGenerationID, "sysext", "kubernetes.raw"))
	targetHost := rootedRuntimePath(e.Root, targetLogical)
	if err := os.MkdirAll(filepath.Dir(targetHost), 0o700); err != nil {
		return generation.ExtensionRef{}, err
	}
	if err := copyVerifiedFile(rootedRuntimePath(e.Root, request.TargetSysextPath), targetHost, request.TargetSysextSHA256); err != nil {
		return generation.ExtensionRef{}, err
	}
	ref := current
	ref.Path = targetLogical
	ref.SHA256 = request.TargetSysextSHA256
	ref.PayloadVersion = request.TargetPayloadVersion
	ref.ArtifactVersion = request.TargetPayloadVersion
	sysexts, err := e.inheritCandidateExtensionRefs(previous.GenerationID, request.CandidateGenerationID, "sysext", previous.Sysexts, "kubernetes")
	if err != nil {
		return generation.ExtensionRef{}, err
	}
	bundledConfexts, err := e.inheritCandidateExtensionRefs(previous.GenerationID, request.CandidateGenerationID, "bundled-confext", previous.BundledConfexts, "")
	if err != nil {
		return generation.ExtensionRef{}, err
	}
	spec := previous
	spec.GenerationID = request.CandidateGenerationID
	spec.PreviousGenerationID = previous.GenerationID
	spec.Boot.LoaderEntryPath = "loader/entries/katl-" + request.CandidateGenerationID + ".conf"
	spec.Sysexts = replaceKubernetesRef(sysexts, ref)
	spec.BundledConfexts = bundledConfexts
	spec.KubernetesUpgrade = &generation.KubernetesUpgrade{
		OperationID:             operationID,
		TargetKubeadmAccessMode: kubeadmAccessOperationPrivate,
		KubeletActivationGate:   kubeletGateOperationReleased,
	}
	spec.Confexts = slices.Clone(previous.Confexts)
	if err := e.cloneCandidateConfext(previous.GenerationID, request.CandidateGenerationID, spec.Confexts); err != nil {
		return generation.ExtensionRef{}, err
	}
	for i := range spec.Confexts {
		spec.Confexts[i].Path = filepath.ToSlash(filepath.Join(generation.GenerationRecordsDir, request.CandidateGenerationID, "confext"))
	}
	configuration, err := configapply.ReadGenerationConfiguration(e.Root, previous.GenerationID)
	if err != nil {
		return generation.ExtensionRef{}, err
	}
	if err := e.recordTargetKubernetesVersion(&configuration, spec.Confexts, request.TargetPayloadVersion); err != nil {
		return generation.ExtensionRef{}, err
	}
	spec.CreatedAt = e.clock()
	status, err := generation.NewGenerationStatus(spec, generation.CommitStateCandidate, generation.BootStatePending, generation.HealthStateUnknown, e.clock())
	if err != nil {
		return generation.ExtensionRef{}, err
	}
	records, err := configapply.CarriedExtensionRecords(configapply.CarriedExtensions{
		Root: e.Root, Source: previous, SourceManifest: configuration.Manifest, Node: configuration.Manifest.Node, Target: spec,
		Rerun: "katlctl kubernetes upgrade --config cluster.yaml",
	})
	if err != nil {
		return generation.ExtensionRef{}, err
	}
	records, err = generation.AttachLayers(ctx, e.Root, spec, records, nil)
	if err != nil {
		return generation.ExtensionRef{}, err
	}
	if err := generation.WriteGeneration(e.Root, spec, status, records); err != nil {
		return generation.ExtensionRef{}, fmt.Errorf("write candidate generation %s (%s): %w", request.CandidateGenerationID, dir, err)
	}
	if err := configapply.WriteGenerationConfiguration(e.Root, request.CandidateGenerationID, configuration); err != nil {
		return generation.ExtensionRef{}, err
	}
	return ref, nil
}

// recordTargetKubernetesVersion makes the candidate's kubeadm input, in its
// stored form and in its generated confext, name the version the upgrade
// installs. A cluster apply compares its desired configuration with this
// input, so keeping the source version would plan a kubeadm change nobody made.
// Editing a confext file changes its directory digest, so the digest is
// recorded again.
func (e *Executor) recordTargetKubernetesVersion(configuration *configapply.GenerationConfiguration, confexts []generation.GeneratedConfext, version string) error {
	if configuration.Kubeadm.IsZero() {
		return nil
	}
	input, err := configuration.Kubeadm.WithKubernetesVersion(version)
	if err != nil {
		return err
	}
	configuration.Kubeadm = input
	for i, ref := range confexts {
		if !generation.IsGeneratedConfextName(ref.Name) {
			continue
		}
		dir := rootedRuntimePath(e.Root, ref.Path)
		path := filepath.Join(dir, input.Plan().Config.RenderPath)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if content, err = kubeadmconfig.SetKubernetesVersion(content, version); err != nil {
			return fmt.Errorf("set Kubernetes version in confext %s: %w", ref.Name, err)
		}
		if err := persistedrecord.WriteFileAtomic(path, content, info.Mode().Perm()); err != nil {
			return err
		}
		if confexts[i].SHA256, err = generation.DigestDirectory(dir); err != nil {
			return err
		}
	}
	return nil
}

func (e *Executor) inheritCandidateExtensionRefs(previousID, candidateID, subdir string, refs []generation.ExtensionRef, skipName string) ([]generation.ExtensionRef, error) {
	previousLogical := filepath.ToSlash(filepath.Join(generation.GenerationRecordsDir, previousID, subdir))
	candidateLogical := filepath.ToSlash(filepath.Join(generation.GenerationRecordsDir, candidateID, subdir))
	inherited := append([]generation.ExtensionRef(nil), refs...)
	for i := range inherited {
		ref := &inherited[i]
		if skipName != "" && ref.Name == skipName {
			continue
		}
		cleaned := filepath.ToSlash(filepath.Clean(ref.Path))
		relative, err := filepath.Rel(previousLogical, cleaned)
		if err != nil || relative == "." || relative == ".." || filepath.IsAbs(relative) || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("%s %s path %q does not belong to previous generation %s", subdir, ref.Name, ref.Path, previousID)
		}
		targetLogical := filepath.ToSlash(filepath.Join(candidateLogical, relative))
		targetHost := rootedRuntimePath(e.Root, targetLogical)
		if err := os.MkdirAll(filepath.Dir(targetHost), 0o700); err != nil {
			return nil, err
		}
		if err := copyVerifiedFile(rootedRuntimePath(e.Root, cleaned), targetHost, ref.SHA256); err != nil {
			return nil, fmt.Errorf("inherit %s %s for candidate generation %s: %w", subdir, ref.Name, candidateID, err)
		}
		ref.Path = targetLogical
	}
	return inherited, nil
}

func (e *Executor) cloneCandidateConfext(previousID, candidateID string, refs []generation.GeneratedConfext) error {
	if len(refs) == 0 {
		return nil
	}
	previousLogical := filepath.ToSlash(filepath.Join(generation.GenerationRecordsDir, previousID, "confext"))
	for _, ref := range refs {
		if filepath.ToSlash(filepath.Clean(ref.Path)) != previousLogical {
			return fmt.Errorf("confext %s path %q does not belong to previous generation %s", ref.Name, ref.Path, previousID)
		}
	}
	candidateLogical := filepath.ToSlash(filepath.Join(generation.GenerationRecordsDir, candidateID, "confext"))
	if err := copyUpgradeTree(rootedRuntimePath(e.Root, previousLogical), rootedRuntimePath(e.Root, candidateLogical)); err != nil {
		return fmt.Errorf("inherit confext for candidate generation %s: %w", candidateID, err)
	}
	return nil
}

func (e *Executor) installKubeletGate(gatePath, unit string) error {
	path := rootedRuntimePath(e.Root, "/run/systemd/system/"+unit)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content := "[Unit]\nConditionPathExists=" + gatePath + "\n"
	return os.WriteFile(path, []byte(content), 0o644)
}

func (e *Executor) activateKubernetesCandidate(ctx context.Context, candidate generation.ExtensionRef) error {
	if err := e.mountKubernetes(ctx, candidate); err != nil {
		return err
	}
	result := e.toolRunner()(ctx, []string{"systemctl", "daemon-reload"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("systemctl: %s", toolFailure(result))
	}
	return nil
}

// mountKubernetes has the mount owner replace the payload that the node runs
// from with ref.
func (e *Executor) mountKubernetes(ctx context.Context, ref generation.ExtensionRef) error {
	return extensionmount.ActivateKubernetes(ctx, runtimeRoot(e.Root), ref, toolCommands{run: e.toolRunner()})
}

// mountTargetKubernetes has the mount owner mount ref so that its programs can
// run before the node switches to it. release, which is never nil, unmounts it
// unless the node runs from it by then.
func (e *Executor) mountTargetKubernetes(ctx context.Context, ref generation.ExtensionRef) (mount string, release func(), err error) {
	release = func() {
		if err := extensionmount.ReleaseKubernetes(runtimeRoot(e.Root), ref, toolCommands{run: e.toolRunner()}); err != nil {
			log.Printf("release target Kubernetes payload: %v", err)
		}
	}
	mount, err = extensionmount.MountKubernetes(ctx, runtimeRoot(e.Root), ref, toolCommands{run: e.toolRunner()})
	return mount, release, err
}

// toolCommands runs another owner's commands with the executor's tool runner.
type toolCommands struct{ run ToolRunner }

func (c toolCommands) Run(ctx context.Context, name string, args ...string) error {
	result := c.run(ctx, append([]string{name}, args...), nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return toolError{command: name, result: result}
	}
	return nil
}

type toolError struct {
	command string
	result  ToolResult
}

func (e toolError) Error() string { return e.command + ": " + toolFailure(e.result) }

func (e toolError) ExitCode() int { return e.result.ExitStatus }

func (e *Executor) checkKubeadmUpgradeHealth(ctx context.Context, request operation.KubernetesSysextUpdate, required string) error {
	commands := [][]string{{"systemctl", "is-active", "--quiet", "containerd.service"}, {"systemctl", "is-active", "--quiet", "kubelet.service"}, {"kubelet", "--version"}}
	if request.ExternalWorker {
		node, err := kubernetesNodeName(e.Root)
		if err != nil {
			return err
		}
		base := []string{"/usr/bin/kubectl", "--kubeconfig", rootedRuntimePath(e.Root, "/etc/kubernetes/kubelet.conf"), "wait", "--timeout=" + kubeadmUpgradeHealthTimeout.String(), "node/" + node}
		commands = append(commands, append(base, "--for=jsonpath={.status.nodeInfo.kubeletVersion}="+request.TargetPayloadVersion))
	}
	if request.UpgradeRole != "worker" {
		nodeName, err := kubernetesNodeName(e.Root)
		if err != nil {
			return fmt.Errorf("identify local Kubernetes node: %w", err)
		}
		health, err := localControlPlaneHealthCommands(e.Root, nodeName, kubeadmUpgradeHealthTimeout)
		if err != nil {
			return err
		}
		commands = append(commands, health...)
	}
	for _, argv := range commands {
		result := e.toolRunner()(ctx, argv, nil)
		if result.Err != nil || result.ExitStatus != 0 {
			return fmt.Errorf("health command %s: %s", argv[0], toolFailure(result))
		}
		if argv[0] == "kubelet" && !strings.Contains(string(result.Stdout), strings.TrimPrefix(request.TargetPayloadVersion, "v")) {
			return fmt.Errorf("target kubelet version not observed: %q", strings.TrimSpace(string(result.Stdout)))
		}
	}
	return e.awaitUpgradeNodeHealth(ctx, required)
}

// upgradeHealthRequirement observes the node before the upgrade changes it and
// returns the readiness the upgraded node must reach.
func (e *Executor) upgradeHealthRequirement(ctx context.Context) (string, error) {
	node, err := kubernetesNodeName(e.Root)
	if err != nil {
		return "", fmt.Errorf("identify local Kubernetes node: %w", err)
	}
	// A node that cannot be observed, as after a failed upgrade, may still be
	// upgraded: it only loses the allowance for a missing CNI.
	observed, err := e.awaitKubeletObservation(ctx, node)
	if err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		log.Printf("observe node health before upgrade, requiring Ready afterwards: %v", err)
		return string(kubeletHealthReady), nil
	}
	if observed.state == kubeletHealthCNIUninitialized {
		return string(kubeletHealthCNIUninitialized), nil
	}
	return string(kubeletHealthReady), nil
}

// controlPlanesOnlyLackCNI reports whether some control-plane Nodes are not
// Ready and each of them is waiting only for a CNI.
func (e *Executor) controlPlanesOnlyLackCNI(ctx context.Context) (bool, error) {
	endpoint, err := localKubeAPIServerEndpoint(e.Root)
	if err != nil {
		return false, err
	}
	result := boundedHealthRunner(e.toolRunner())(ctx, []string{"/usr/bin/kubectl", "--kubeconfig", rootedRuntimePath(e.Root, "/etc/kubernetes/admin.conf"), "--server", endpoint.URL(), "get", "nodes", "--selector=node-role.kubernetes.io/control-plane", "-o", "json"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return false, fmt.Errorf("read control-plane nodes: %s", toolFailure(result))
	}
	var nodes struct {
		Items []struct {
			Status struct {
				Conditions []struct{ Type, Status, Reason, Message string } `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(result.Stdout, &nodes); err != nil {
		return false, fmt.Errorf("decode control-plane nodes: %w", err)
	}
	pending := false
	for _, node := range nodes.Items {
		for _, condition := range node.Status.Conditions {
			if condition.Type != "Ready" || condition.Status == "True" {
				continue
			}
			if !soleMissingCNI(condition.Status, condition.Reason, condition.Message) {
				return false, nil
			}
			pending = true
		}
	}
	return pending, nil
}

// awaitUpgradeNodeHealth waits for the upgraded kubelet's Node report to meet
// the requirement, as a kubelet configuration change does.
func (e *Executor) awaitUpgradeNodeHealth(ctx context.Context, required string) error {
	node, err := kubernetesNodeName(e.Root)
	if err != nil {
		return fmt.Errorf("identify local Kubernetes node: %w", err)
	}
	healthCtx, cancel := context.WithTimeout(ctx, kubeadmUpgradeHealthTimeout)
	defer cancel()
	err = e.awaitKubeletHealth(healthCtx, node, func(observed kubeletHealthObservation, err error) (bool, error) {
		if observed.nodeReady {
			required = string(kubeletHealthReady)
		}
		return err == nil && observed.meets(required), err
	})
	if err != nil {
		return fmt.Errorf("node %s health: %w", node, err)
	}
	return nil
}

func (e *Executor) completeKubeadmUpgrade(ctx context.Context, record operation.OperationRecord) error {
	now := e.clock()
	if err := e.removeKubeletGate(ctx, record); err != nil {
		return e.failKubeadmUpgrade(record, "health-check-running", err, true)
	}
	err := e.promoteLiveGeneration(ctx, record, now, "Kubernetes sysext activated live and passed local health checks")
	if err != nil {
		// An unreadable decision may be a promotion, which must not be undone.
		if decided, readErr := e.promotionDecided(record); readErr == nil && !decided {
			return e.failKubeadmUpgrade(record, "health-check-running", err, true)
		}
	} else {
		err = e.recordHealthyKubeadmUpgrade(record.OperationID, now)
	}
	if err != nil {
		// The boot move completes whatever the record says, so the operation
		// stays active until the record agrees.
		log.Printf("finish promotion of operation %s: %v", record.OperationID, err)
		if e.finishPromotionLater != nil {
			e.finishPromotionLater(record, err)
		}
	}
	return nil
}

func (e *Executor) recordHealthyKubeadmUpgrade(operationID string, now time.Time) error {
	record, err := e.Store.Read(operationID)
	if err != nil {
		return err
	}
	// Pruning runs while this operation is still non-terminal, so its own
	// snapshot and kubeadm backup are protected. A healthy upgrade never fails on cleanup.
	var retained []string
	pruneSnapshots := record.KubernetesSysextUpdate != nil && record.KubernetesSysextUpdate.UpgradeRole != "worker"
	if pruneSnapshots {
		retained, err = e.pruneUpgradeRecoveryPoints()
		if err != nil {
			log.Printf("prune etcd recovery points: %v", err)
		}
	}
	_, err = e.update(operationID, "kubeadm-upgrade-healthy", "healthy", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		if pruneSnapshots {
			if current.KubeadmUpgradeEvidence.Etcd == nil {
				current.KubeadmUpgradeEvidence.Etcd = &operation.EtcdUpgradeEvidence{}
			}
			current.KubeadmUpgradeEvidence.Etcd.RetainedSnapshots = retained
		}
		current.Phase = "healthy"
		completeInvocation(current.Invocations, externalWorkerActivation, now, operation.ResultSucceeded, ToolResult{})
		current.CompletePhase("kubelet-stop-running")
		current.CompletePhase("sysext-refresh-running")
		current.CompletePhase("kubelet-restart-running")
		current.CompletePhase("health-check-running")
		current.CompletePhase("healthy")
		current.KubeadmUpgradeEvidence.KubeletGateState = "target-observed"
		current.PostKubeadmHealthState = operation.PostKubeadmHealthPassed
		current.NextAction = "continue the serialized online rollout; the active generation is the persistent boot default"
		current.CompleteLiveGeneration(now)
		return current, nil
	})
	return err
}

func (e *Executor) removeKubeletGate(ctx context.Context, record operation.OperationRecord) error {
	if record.KubeadmUpgradeEvidence == nil || strings.TrimSpace(record.KubeadmUpgradeEvidence.KubeletGateEnforcementUnit) == "" {
		return fmt.Errorf("kubelet activation gate enforcement unit is not recorded")
	}
	path := rootedRuntimePath(e.Root, "/run/systemd/system/"+record.KubeadmUpgradeEvidence.KubeletGateEnforcementUnit)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	result := e.toolRunner()(ctx, []string{"systemctl", "daemon-reload"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("remove completed kubelet activation gate: %s", toolFailure(result))
	}
	return nil
}

func (e *Executor) failKubeadmUpgrade(record operation.OperationRecord, phase string, cause error, postMutation bool) error {
	now := e.clock()
	latest, readErr := e.Store.Read(record.OperationID)
	mutated := postMutation || readErr != nil || latest.NodeChange() == operation.NodeMutated
	if mutated && readErr == nil && latest.KubernetesSysextUpdate != nil && latest.KubernetesSysextUpdate.UpgradeRole != "worker" && latest.KubeadmUpgradeEvidence != nil && latest.KubeadmUpgradeEvidence.Etcd != nil {
		inspectCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = e.checkUpgradeEtcd(inspectCtx, latest, true)
		cancel()
	}
	var cleanupErr, releaseErr error
	if record.OperationKind != OperationKindKubeadmUpgradePrepare {
		if !mutated || latest.KubernetesSysextUpdate != nil && latest.KubernetesSysextUpdate.UpgradeRole == "worker" {
			cleanupErr = e.restoreSourceKubernetesAfterFailure(latest)
		}
		releaseErr = e.releaseUpgradeRuntime(context.Background())
	}
	cause = errors.Join(cause, cleanupErr, releaseErr)
	var abandonErr error
	if !mutated {
		abandonErr = abandonCandidateGeneration(e.Root, record.CandidateGenerationID, record.OperationID, "Kubernetes upgrade failed before kubeadm mutation", now)
	}
	cause = errors.Join(cause, abandonErr)
	_, err := e.update(record.OperationID, "kubeadm-upgrade-failed-"+strings.ReplaceAll(phase, "-", "_"), "kubeadm-upgrade-failed", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = phase
		reason := inventory.Redact(cause.Error())
		if current.KubeadmUpgradeEvidence != nil && current.KubeadmUpgradeEvidence.Etcd != nil {
			current.KubeadmUpgradeEvidence.Etcd.Failure = reason
		}
		current.GenerationCommitState = operation.GenerationCommitAbandoned
		nextAction := "fix the pre-mutation failure and submit a new explicit upgrade operation"
		if abandonErr != nil {
			current.GenerationCommitState = operation.GenerationCommitCandidate
			nextAction = "inspect the candidate generation and repair its status before retrying"
		}
		if releaseErr != nil && current.KubeadmUpgradeEvidence != nil {
			current.KubeadmUpgradeEvidence.KubeletGateState = upgradeGateReleaseFailed
		}
		if mutated {
			current.GenerationCommitState = operation.GenerationCommitCandidate
			nextAction = keptUpgradeNextAction(e.Root, &current)
		} else {
			removable := current.GenerationCommitState == operation.GenerationCommitCandidate && record.CandidateGenerationID != ""
			switch {
			case removable && releaseErr != nil:
				nextAction = releaseFailed + "before retrying, " + generation.CandidateRemovalSteps(e.Root, record.CandidateGenerationID, true) + "; " + nextAction
			case removable:
				nextAction = removeCandidateFirst(e.Root, record.CandidateGenerationID, nextAction)
			case releaseErr != nil:
				nextAction = rebootToRelease(generation.NodeName(e.Root)) + nextAction
			}
		}
		if mutated || abandonErr != nil {
			current.FailNeedsRepair(now, reason, nextAction)
		} else {
			current.Fail(now, reason, nextAction)
		}
		return current, nil
	})
	return errors.Join(cause, readErr, err)
}

// keptUpgradeNextAction records on current that an upgrade which changed the
// node ended with its candidate kept, and returns what the operator does next.
func keptUpgradeNextAction(root string, current *operation.OperationRecord) string {
	current.ActivationState = operation.ActivationStateFailed
	next := "stop the rollout; preserve serving peers and the snapshot; inspect recorded etcd identities, versions, indexes and kubeadm diagnostics to repair or replace this member; host rollback does not repair Kubernetes or etcd state and must not launch an older etcd against this data"
	current.PostMutationRollbackAllowed = false
	current.HostRollback = ""
	if request := current.KubernetesSysextUpdate; request != nil && request.UpgradeRole == "worker" {
		current.PostMutationRollbackAllowed = true
		current.HostRollback = current.PreviousGenerationID
		next = "inspect kubeadm diagnostics and repair the worker before retrying; host rollback does not repair Kubernetes state"
		if request.ExternalWorker {
			next = "inspect source runtime health and the worker's kubelet diagnostics; correct the failure and retry katlctl kubernetes upgrade"
		}
	}
	releaseStuck := current.KubeadmUpgradeEvidence != nil && current.KubeadmUpgradeEvidence.KubeletGateState == upgradeGateReleaseFailed
	switch {
	case current.CandidateGenerationID == "" && releaseStuck:
		return rebootToRelease(generation.NodeName(root)) + next
	case current.CandidateGenerationID == "":
		return next
	case releaseStuck:
		// One reboot releases both kubelet and the candidate.
		return releaseFailed + "before retrying, " + generation.CandidateRemovalSteps(root, current.CandidateGenerationID, true) + "; " + next
	}
	return removeCandidateFirst(root, current.CandidateGenerationID, next)
}

// restoreSourceKubernetesAfterFailure puts the source payload back where the
// upgrade may be undone. releaseUpgradeRuntime then restarts kubelet on it.
func (e *Executor) restoreSourceKubernetesAfterFailure(record operation.OperationRecord) error {
	previous := strings.TrimSpace(record.PreviousGenerationID)
	if previous == "" {
		return nil
	}
	spec, _, err := generation.ReadGeneration(e.Root, previous)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	ref, ok := kubernetesRef(spec.Sysexts)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), upgradeReleaseTimeout)
	defer cancel()
	if err := e.mountKubernetes(ctx, ref); err != nil {
		return fmt.Errorf("restore source Kubernetes payload: %w", err)
	}
	result := e.toolRunner()(ctx, []string{"systemctl", "daemon-reload"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("reload after restoring source Kubernetes: %s", toolFailure(result))
	}
	return nil
}

func kubernetesRef(refs []generation.ExtensionRef) (generation.ExtensionRef, bool) {
	for _, ref := range refs {
		if ref.Name == "kubernetes" {
			return ref, true
		}
	}
	return generation.ExtensionRef{}, false
}

func replaceKubernetesRef(refs []generation.ExtensionRef, next generation.ExtensionRef) []generation.ExtensionRef {
	out := append([]generation.ExtensionRef(nil), refs...)
	for i := range out {
		if out[i].Name == "kubernetes" {
			out[i] = next
			return out
		}
	}
	return append(out, next)
}

func rootedRuntimePath(root, path string) string {
	return filepath.Join(runtimeRoot(root), strings.TrimPrefix(filepath.Clean(path), string(filepath.Separator)))
}

func verifyFileDigest(path, want string, size uint64) error {
	got, n, err := fileDigest(path)
	if err != nil {
		return err
	}
	if size > 0 && uint64(n) != size {
		return fmt.Errorf("size %d, want %d", n, size)
	}
	if got != want {
		return fmt.Errorf("sha256 %s, want %s", got, want)
	}
	return nil
}

func fileDigest(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, file)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hash.Sum(nil)), n, nil
}

// copySnapshot copies rather than renames, because the etcd data directory may
// be its own mount. The snapshot appears under its name only when complete, so
// retention never counts an interrupted copy as a rollback point.
func copySnapshot(source, target, want string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := persistedrecord.WriteReaderAtomic(target, in, 0o600); err != nil {
		return err
	}
	if err := verifyFileDigest(target, want, 0); err != nil {
		return errors.Join(err, os.Remove(target))
	}
	return nil
}

func copyVerifiedFile(source, target, want string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(out, hash), in)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(target)
		return errors.Join(copyErr, closeErr)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != want {
		_ = os.Remove(target)
		return fmt.Errorf("copied file sha256 %s, want %s", got, want)
	}
	return nil
}
