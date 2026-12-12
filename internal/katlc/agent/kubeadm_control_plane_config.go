package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/kubeadmplan"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

const OperationKindKubeadmControlPlaneConfig = "kubeadm-control-plane-config"

const (
	kubeadmConfigComponentControlPlane = "component/control-plane"
	kubeadmConfigComponentKubelet      = "component/kubelet"
	kubeadmConfigComponentKubeProxy    = "component/kube-proxy"
)

var supportedControlPlaneConfigFields = map[string]bool{
	"ClusterConfiguration.apiServer.extraArgs.profiling=false":         true,
	"ClusterConfiguration.controllerManager.extraArgs.profiling=false": true,
	"ClusterConfiguration.scheduler.extraArgs.profiling=false":         true,
	kubeadmConfigComponentControlPlane:                                 true,
	kubeadmConfigComponentKubelet:                                      true,
	kubeadmConfigComponentKubeProxy:                                    true,
}

func validateKubeadmControlPlaneConfigRequest(kind string, req *agentapi.KubeadmControlPlaneConfigOperationRequest) error {
	if kind != OperationKindKubeadmControlPlaneConfig {
		return fmt.Errorf("operation kind must be %q", OperationKindKubeadmControlPlaneConfig)
	}
	if strings.TrimSpace(req.GetRolloutId()) == "" {
		return fmt.Errorf("rolloutID is required")
	}
	if req.GetNodeCount() < 1 || req.GetNodePosition() < 1 || req.GetNodePosition() > req.GetNodeCount() {
		return fmt.Errorf("node position must identify one node in the rollout")
	}
	if strings.TrimSpace(req.GetDesiredGenerationId()) == "" {
		return fmt.Errorf("desiredGenerationID is required")
	}
	if strings.TrimSpace(req.GetNodeName()) == "" {
		return fmt.Errorf("nodeName is required")
	}
	name := strings.TrimSpace(req.GetConfigName())
	if name == "" || filepath.Base(name) != name {
		return fmt.Errorf("configName is invalid")
	}
	for field, value := range map[string]string{"desiredConfigSHA256": req.GetDesiredConfigSha256(), "expectedLiveConfigSHA256": req.GetExpectedLiveConfigSha256(), "kubernetesPayloadSHA256": req.GetKubernetesPayloadSha256()} {
		if strings.TrimSpace(value) != "" {
			if err := validateDigestValue(field, value); err != nil {
				return err
			}
		}
	}
	seen := map[string]bool{}
	component := ""
	for _, field := range req.GetSupportedFieldDelta() {
		if !supportedControlPlaneConfigFields[field] || seen[field] {
			return fmt.Errorf("unsupported or repeated field delta %q", field)
		}
		if field == kubeadmConfigComponentControlPlane || field == kubeadmConfigComponentKubelet || field == kubeadmConfigComponentKubeProxy {
			if component != "" {
				return fmt.Errorf("exactly one kubeadm component may be selected")
			}
			component = field
		}
		seen[field] = true
	}
	if (component == kubeadmConfigComponentKubelet || component == kubeadmConfigComponentKubeProxy) && len(seen) != 1 {
		return fmt.Errorf("%s configuration does not accept control-plane field deltas", strings.TrimPrefix(component, "component/"))
	}
	if req.GetNodeLocalKubelet() && component != kubeadmConfigComponentKubelet {
		return fmt.Errorf("nodeLocalKubelet requires the kubelet component")
	}
	return nil
}

func kubeadmConfigComponentFromFields(fields []string) string {
	for _, field := range fields {
		if field == kubeadmConfigComponentKubeProxy {
			return "kube-proxy"
		}
		if field == kubeadmConfigComponentKubelet {
			return "kubelet"
		}
	}
	return "control-plane"
}

func controlPlaneConfigFromProto(req *agentapi.KubeadmControlPlaneConfigOperationRequest) operation.KubeadmControlPlaneConfig {
	component := kubeadmConfigComponentFromFields(req.GetSupportedFieldDelta())
	var fields []string
	for _, field := range req.GetSupportedFieldDelta() {
		if field != kubeadmConfigComponentControlPlane && field != kubeadmConfigComponentKubelet && field != kubeadmConfigComponentKubeProxy {
			fields = append(fields, field)
		}
	}
	return operation.KubeadmControlPlaneConfig{
		Component: component, RolloutID: req.GetRolloutId(), NodePosition: req.GetNodePosition(), NodeCount: req.GetNodeCount(), CoordinatorNode: req.GetCoordinatorNode(), NodeName: req.GetNodeName(), CoordinatorUpload: req.GetCoordinatorUpload(), NodeLocalKubelet: req.GetNodeLocalKubelet(), DesiredGenerationID: req.GetDesiredGenerationId(), ConfigName: req.GetConfigName(), ConfigPath: kubeadmconfig.ConfigPath(req.GetConfigName()), DesiredConfigSHA256: req.GetDesiredConfigSha256(), ExpectedLiveConfigSHA256: req.GetExpectedLiveConfigSha256(), KubernetesPayloadVersion: req.GetKubernetesPayloadVersion(), KubernetesPayloadSHA256: req.GetKubernetesPayloadSha256(), SupportedFieldDelta: fields, SnapshotRef: req.GetSnapshotRef(), SnapshotDigest: req.GetSnapshotDigest(), SnapshotRevision: req.GetSnapshotRevision(), CapturedMemberListDigest: req.GetCapturedMemberListDigest(), SourceEtcdVersion: req.GetSourceEtcdVersion(), SnapshotCreatedAt: req.GetSnapshotCreatedAt(), SnapshotStorageLocation: req.GetSnapshotStorageLocation(), SnapshotOperatorIdentity: req.GetSnapshotOperatorIdentity(),
	}
}

func (s *Server) acceptKubeadmControlPlaneConfigOperation(req *agentapi.SubmitOperationRequest, digest, id string, locks []string, now time.Time) (operation.OperationRecord, *agentapi.OperationAccepted, error) {
	body, err := s.validateKubeadmControlPlaneConfigState(req)
	if err != nil {
		return operation.OperationRecord{}, nil, err
	}
	var phases []string
	if body.Component == "kube-proxy" {
		phases = []string{"accepted", "preflight-complete", "kube-proxy-config-running", "kube-proxy-rollout-complete", operation.HostBookkeepingCompletionPhase}
	} else if body.Component == "kubelet" {
		phases = []string{"accepted", "preflight-complete", "kubelet-config-backup-complete"}
		if body.CoordinatorUpload {
			phases = append(phases, "kubelet-config-upload-running", "kubelet-config-upload-complete")
		}
		phases = append(phases, "kubelet-config-running", "kubelet-config-complete", "kubelet-restart-running", "post-kubelet-health-running", "post-kubelet-health-complete", operation.HostBookkeepingCompletionPhase)
	} else {
		phases = []string{"accepted", "preflight-complete", "cordon-complete", "manifest-backup-complete", "control-plane-manifests-running", "control-plane-manifests-complete", "post-manifest-health-complete"}
		if body.CoordinatorUpload {
			phases = append(phases, "kubeadm-config-upload-running", "kubeadm-config-upload-complete", "post-upload-health-complete")
		}
		phases = append(phases, "uncordon-complete", operation.HostBookkeepingCompletionPhase)
	}
	record := operation.OperationRecord{
		OperationID: id, OperationKind: req.OperationKind, Scope: "kubeadm-state", ClientRequestID: req.ClientRequestId, Actor: req.Actor, ExpectedMachineID: req.ExpectedMachineId, ExpectedCurrentGenerationID: req.ExpectedCurrentGenerationId, ExpectedClusterIntentDigest: req.ExpectedClusterIntentDigest, RequestDigest: digest, Phase: "accepted", PhasePlan: phases, PreviousGenerationID: body.DesiredGenerationID, KubeadmControlPlaneConfig: &body, ActivationMode: operation.ActivationModeLive, ActivationState: operation.ActivationStatePending, GenerationCommitState: operation.GenerationCommitCommitted, ResourceLocks: locks, NextAction: "run bounded kubeadm configuration phases",
	}
	created, err := s.Store.Create(record, "accepted", now)
	if err != nil {
		return operation.OperationRecord{}, nil, err
	}
	return created, nil, nil
}

func (s *Server) validateKubeadmControlPlaneConfigState(req *agentapi.SubmitOperationRequest) (operation.KubeadmControlPlaneConfig, error) {
	body := controlPlaneConfigFromProto(req.GetKubeadmControlPlaneConfig())
	external, err := generationExternalWorker(s.Root, req.GetExpectedCurrentGenerationId())
	if err != nil {
		return body, fmt.Errorf("read selected generation control-plane ownership: %w", err)
	}
	if external {
		if body.Component != "kubelet" || body.CoordinatorUpload || body.CoordinatorNode != "" {
			return body, fmt.Errorf("external workers only apply local kubelet configuration; control-plane and addon configuration belongs to the external cluster")
		}
		body.ExternalWorker = true
	} else if body.CoordinatorNode == "" {
		return body, fmt.Errorf("coordinatorNode is required for a Katl-managed cluster")
	}
	if strings.TrimSpace(req.ExpectedCurrentGenerationId) != body.DesiredGenerationID {
		return body, fmt.Errorf("desired generation must equal expected active generation")
	}
	data, err := readSelectedKubeadmConfig(s.Root, &body)
	if err != nil {
		return body, fmt.Errorf("read selected kubeadm config: %w", err)
	}
	var desiredDigest string
	if body.Component == "kube-proxy" {
		desiredDigest, err = kubeadmplan.CanonicalKubeProxyConfigurationSHA256(data)
	} else if body.Component == "kubelet" {
		desiredDigest, err = kubeadmplan.CanonicalKubeletConfigurationSHA256(data)
	} else {
		desiredDigest, err = kubeadmplan.CanonicalClusterConfigurationSHA256(data)
	}
	if err != nil {
		return body, fmt.Errorf("read selected kubeadm config identity: %w", err)
	}
	if body.DesiredConfigSHA256 != "" && desiredDigest != body.DesiredConfigSHA256 {
		return body, fmt.Errorf("selected kubeadm config digest changed")
	}
	body.DesiredConfigSHA256 = desiredDigest
	spec, _, err := generation.ReadGeneration(s.Root, body.DesiredGenerationID)
	if err != nil {
		return body, fmt.Errorf("read desired generation: %w", err)
	}
	metadata, err := os.ReadFile(rootedRuntimePath(s.Root, "/etc/katl/node.json"))
	if err != nil {
		return body, fmt.Errorf("read active node metadata: %w", err)
	}
	var node struct {
		Kubeadm struct {
			ConfigRef        string `json:"configRef"`
			NodeLocalKubelet bool   `json:"nodeLocalKubelet"`
		} `json:"kubeadm"`
	}
	if err := json.Unmarshal(metadata, &node); err != nil {
		return body, fmt.Errorf("decode active node metadata: %w", err)
	}
	if strings.TrimSpace(node.Kubeadm.ConfigRef) != body.ConfigName {
		return body, fmt.Errorf("active generation does not select kubeadm config %q", body.ConfigName)
	}
	if body.Component == "kubelet" && node.Kubeadm.NodeLocalKubelet != body.NodeLocalKubelet {
		return body, fmt.Errorf("active generation node-local kubelet mode does not match the request")
	}
	if err := validateSharedKubeletBase(s.Root, &body); err != nil {
		return body, err
	}
	applyStatusPath, err := generation.ConfigApplyStatusPath(s.Root, body.DesiredGenerationID)
	if err != nil {
		return body, err
	}
	if applyStatus, readErr := generation.ReadConfigApplyStatus(applyStatusPath); readErr == nil && strings.TrimSpace(applyStatus.Kubeadm.SelectedConfigName) != "" && applyStatus.Kubeadm.SelectedConfigName != body.ConfigName {
		return body, fmt.Errorf("generation status selects kubeadm config %q instead of %q", applyStatus.Kubeadm.SelectedConfigName, body.ConfigName)
	}
	var matchedPayload *generation.ExtensionRef
	for _, ref := range spec.Sysexts {
		if ref.Name == "kubernetes" {
			copy := ref
			matchedPayload = &copy
			break
		}
	}
	if matchedPayload == nil || matchedPayload.PayloadVersion == "" || matchedPayload.SHA256 == "" {
		return body, fmt.Errorf("active generation has no identified Kubernetes payload")
	}
	if body.KubernetesPayloadVersion != "" && body.KubernetesPayloadVersion != matchedPayload.PayloadVersion {
		return body, fmt.Errorf("active Kubernetes payload version does not match request")
	}
	if body.KubernetesPayloadSHA256 != "" && body.KubernetesPayloadSHA256 != matchedPayload.SHA256 {
		return body, fmt.Errorf("active Kubernetes payload digest does not match request")
	}
	body.KubernetesPayloadVersion = matchedPayload.PayloadVersion
	body.KubernetesPayloadSHA256 = matchedPayload.SHA256
	return body, nil
}

// desiredEndpointVIP returns the VIP that the desired generation advertises
// for the control-plane endpoint, which bootstrap adds to the API server
// certificate.
func (e *Executor) desiredEndpointVIP(generationID string) (string, error) {
	configuration, err := configapply.ReadGenerationConfiguration(e.Root, generationID)
	if err != nil {
		return "", fmt.Errorf("read desired control-plane endpoint: %w", err)
	}
	_, vip, err := configuration.Manifest.Node.ClusterEndpoint()
	return vip, err
}

// readSelectedKubeadmConfig returns the kubeadm configuration owned by the
// generation the request targets. The running boot's /etc/katl/kubeadm is not
// authoritative: a live Kubernetes upgrade stages a newer generation whose
// input names the new version, and the booted copy keeps the old one until
// the next boot.
func readSelectedKubeadmConfig(root string, request *operation.KubeadmControlPlaneConfig) ([]byte, error) {
	configuration, err := configapply.ReadGenerationConfiguration(root, request.DesiredGenerationID)
	if err != nil {
		return nil, fmt.Errorf("read generation %s kubeadm input: %w", request.DesiredGenerationID, err)
	}
	ref := configuration.Manifest.Node.Kubernetes.Kubeadm.ConfigRef
	plan := configuration.Kubeadm.Plan()
	if ref == "" || configuration.Kubeadm.Name() != ref || ref != request.ConfigName || plan.Config.RenderPath != request.ConfigPath {
		return nil, fmt.Errorf("generation %s does not own kubeadm config %q", request.DesiredGenerationID, request.ConfigName)
	}
	return plan.Config.Content, nil
}

func (e *Executor) executeKubeadmControlPlaneConfig(ctx context.Context, record operation.OperationRecord) error {
	request := record.KubeadmControlPlaneConfig
	if request.Component == "kube-proxy" {
		return e.executeKubeProxyConfig(ctx, record)
	}
	if request.Component == "kubelet" {
		return e.executeKubeletConfig(ctx, record)
	}
	desired, _, err := e.selectedKubeadmConfig(record.OperationID, request)
	if err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	desiredDigest, err := kubeadmplan.CanonicalClusterConfigurationSHA256(desired)
	if err != nil || desiredDigest != request.DesiredConfigSHA256 {
		return e.failControlPlaneConfig(record, "preflight", fmt.Errorf("selected kubeadm config changed after operation acceptance"))
	}
	liveResult := e.toolRunner()(ctx, []string{"/usr/bin/kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "-n", "kube-system", "get", "configmap", "kubeadm-config", "-o", "jsonpath={.data.ClusterConfiguration}"}, nil)
	if liveResult.Err != nil || liveResult.ExitStatus != 0 {
		return e.failControlPlaneConfig(record, "preflight", fmt.Errorf("collect live kubeadm config: %s", toolFailure(liveResult)))
	}
	vip, err := e.desiredEndpointVIP(request.DesiredGenerationID)
	if err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	effective, delta, err := kubeadmplan.EffectiveControlPlaneConfiguration(desired, liveResult.Stdout, vip)
	if err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	requestedDelta := make([]string, 0, len(request.SupportedFieldDelta))
	for _, field := range request.SupportedFieldDelta {
		if field != kubeadmConfigComponentControlPlane {
			requestedDelta = append(requestedDelta, field)
		}
	}
	sort.Strings(requestedDelta)
	if len(requestedDelta) > 0 && !reflect.DeepEqual(delta, requestedDelta) {
		return e.failControlPlaneConfig(record, "preflight", fmt.Errorf("observed supported delta %v does not match request %v", delta, request.SupportedFieldDelta))
	}
	liveDigest, err := kubeadmplan.CanonicalClusterConfigurationSHA256(liveResult.Stdout)
	if err != nil {
		return e.failControlPlaneConfig(record, "preflight", fmt.Errorf("identify live kubeadm config: %w", err))
	}
	if request.ExpectedLiveConfigSHA256 != "" && liveDigest != request.ExpectedLiveConfigSHA256 {
		return e.failControlPlaneConfig(record, "preflight", fmt.Errorf("live kubeadm config digest is stale"))
	}
	effectivePath, err := e.writeEffectiveControlPlaneConfig(record.OperationID, effective)
	if err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	preview, err := os.MkdirTemp(filepath.Join(e.Store.Root, record.OperationID), "manifest-preview-")
	if err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	defer os.RemoveAll(preview)
	// Use the same config and generation-projected patches for preview and apply.
	dryRun := []string{"/usr/bin/env", "KUBEADM_INIT_DRYRUN_DIR=" + preview, "/usr/bin/kubeadm", "init", "phase", "control-plane", "all", "--config", effectivePath, "--dry-run"}
	if err := e.runControlPlaneConfigCommand(ctx, record, "preflight-dry-run", dryRun, false); err != nil {
		return err
	}
	liveDir := rootedRuntimePath(e.Root, "/etc/kubernetes/manifests")
	changed, err := differentControlPlaneManifests(liveDir, preview)
	if err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	upload := request.CoordinatorUpload && len(delta) > 0
	request.ExpectedLiveConfigSHA256 = liveDigest
	request.SupportedFieldDelta = delta
	if len(changed) == 0 {
		manifests, err := e.digestControlPlaneManifests()
		if err != nil {
			return e.failControlPlaneConfig(record, "preflight", err)
		}
		request.BeforeManifestSHA256 = manifests
		request.AfterManifestSHA256 = maps.Clone(manifests)
		if !upload {
			return e.completeUnchangedKubeadmConfig(ctx, record)
		}
	}
	if _, err := e.update(record.OperationID, "preflight-complete", "preflight-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.KubeadmControlPlaneConfig = request
		current.Phase = "preflight-complete"
		if len(changed) == 0 {
			current.CompletePhase("preflight-complete")
		}
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	var uncordon bool
	if len(changed) > 0 {
		uncordon, err = e.rolloutControlPlaneManifests(ctx, record, effectivePath, preview, changed)
		if err != nil {
			return err
		}
	}
	if result := e.runControlPlaneConfigHealth(ctx, request.NodeName); result.Err != nil || result.ExitStatus != 0 {
		return e.failControlPlaneConfig(record, "post-manifest-health", fmt.Errorf("post-manifest health failed: %s", toolFailure(result)))
	}
	if _, err := e.update(record.OperationID, "post-manifest-health-complete", "post-manifest-health-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "post-manifest-health-complete"
		current.CompletePhase("post-manifest-health-complete")
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	if upload {
		upload := []string{"/usr/bin/kubeadm", "init", "phase", "upload-config", "kubeadm", "--config", effectivePath}
		if err := e.runControlPlaneConfigCommand(ctx, record, "kubeadm-config-upload-running", upload, true); err != nil {
			return err
		}
		if _, err := e.update(record.OperationID, "kubeadm-config-upload-complete", "kubeadm-config-upload-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
			current.KubeadmControlPlaneConfig.ConfigUploadRan = true
			current.UpdatedAt = e.clock()
			return current, nil
		}); err != nil {
			return err
		}
		if result := e.runControlPlaneConfigHealth(ctx, request.NodeName); result.Err != nil || result.ExitStatus != 0 {
			return e.failControlPlaneConfig(record, "post-upload-health", fmt.Errorf("post-upload health failed: %s", toolFailure(result)))
		}
		if _, err := e.update(record.OperationID, "post-upload-health-complete", "post-upload-health-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
			current.Phase = "post-upload-health-complete"
			current.CompletePhase("post-upload-health-complete")
			current.UpdatedAt = e.clock()
			return current, nil
		}); err != nil {
			return err
		}
	}
	if uncordon {
		if err := e.runControlPlaneConfigCommand(ctx, record, "uncordon-running", []string{"/usr/bin/kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "uncordon", request.NodeName}, true); err != nil {
			return err
		}
	}
	if _, err := e.update(record.OperationID, "uncordon-complete", "uncordon-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "uncordon-complete"
		current.CompletePhase("uncordon-complete")
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	if _, err = e.update(record.OperationID, "record-operation-complete", "record-operation-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = operation.HostBookkeepingCompletionPhase
		current.CompletePhase(operation.HostBookkeepingCompletionPhase)
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	return e.finalizeSuccessfulOperation(ctx, record.OperationID)
}

func (e *Executor) writeEffectiveControlPlaneConfig(operationID string, data []byte) (string, error) {
	return e.writeOperationFile(operationID, "effective-kubeadm.yaml", data)
}

// selectedKubeadmConfig returns the kubeadm configuration of the generation
// the operation targets, with the path of a copy that kubeadm can read.
func (e *Executor) selectedKubeadmConfig(operationID string, request *operation.KubeadmControlPlaneConfig) ([]byte, string, error) {
	data, err := readSelectedKubeadmConfig(e.Root, request)
	if err != nil {
		return nil, "", err
	}
	path, err := e.writeOperationFile(operationID, "selected-kubeadm.yaml", data)
	return data, path, err
}

func (e *Executor) writeOperationFile(operationID, name string, data []byte) (string, error) {
	path := filepath.Join(e.Store.Root, operationID, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return filepath.ToSlash(filepath.Join("/var/lib/katl/operations", operationID, name)), nil
}

func (e *Executor) rolloutControlPlaneManifests(ctx context.Context, record operation.OperationRecord, effectivePath, preview string, changed []string) (bool, error) {
	request := record.KubeadmControlPlaneConfig
	rebind, err := e.kubeletNeedsRestart(ctx)
	if err != nil {
		return false, e.failControlPlaneConfig(record, "preflight", err)
	}
	mirrorsBefore, err := e.controlPlaneMirrors(ctx, request.NodeName)
	if err != nil {
		return false, e.failControlPlaneConfig(record, "preflight", err)
	}
	schedResult := e.toolRunner()(ctx, []string{"/usr/bin/kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "get", "node", request.NodeName, "-o", "jsonpath={.spec.unschedulable}"}, nil)
	if schedResult.Err != nil || schedResult.ExitStatus != 0 {
		return false, e.failControlPlaneConfig(record, "preflight", fmt.Errorf("read node schedulability: %s", toolFailure(schedResult)))
	}
	originalUnschedulable := strings.TrimSpace(string(schedResult.Stdout)) == "true"
	if _, err := e.update(record.OperationID, "node-schedulability", "node-schedulability", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.KubeadmControlPlaneConfig.OriginalNodeUnschedulable = originalUnschedulable
		return current, nil
	}); err != nil {
		return false, err
	}
	if err := e.runControlPlaneConfigCommand(ctx, record, "cordon-running", []string{"/usr/bin/kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "cordon", request.NodeName}, true); err != nil {
		return false, err
	}
	if _, err := e.update(record.OperationID, "cordon-complete", "cordon-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "cordon-complete"
		current.CompletePhase("cordon-complete")
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return false, err
	}
	before, err := e.backupControlPlaneManifests(record.OperationID)
	if err != nil {
		return false, e.failControlPlaneConfig(record, "manifest-backup", err)
	}
	if _, err := e.update(record.OperationID, "manifest-backup-complete", "manifest-backup-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.KubeadmControlPlaneConfig.BeforeManifestSHA256 = before
		current.Phase = "manifest-backup-complete"
		current.CompletePhase("manifest-backup-complete")
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return false, err
	}
	for _, name := range changed {
		component := strings.TrimSuffix(strings.TrimPrefix(name, "kube-"), ".yaml")
		argv := []string{"/usr/bin/kubeadm", "init", "phase", "control-plane", component, "--config", effectivePath}
		if err := e.runControlPlaneConfigCommand(ctx, record, "control-plane-"+component+"-manifest-running", argv, true); err != nil {
			return false, err
		}
	}
	liveDir := rootedRuntimePath(e.Root, "/etc/kubernetes/manifests")
	remaining, err := differentControlPlaneManifests(liveDir, preview)
	if err != nil {
		return false, e.failControlPlaneConfig(record, "post-manifest-convergence", err)
	}
	if len(remaining) != 0 {
		return false, e.failControlPlaneConfig(record, "post-manifest-convergence", fmt.Errorf("native manifests differ from the kubeadm preview: %s", strings.Join(remaining, ", ")))
	}
	after, err := e.digestControlPlaneManifests()
	if err != nil {
		return false, e.failControlPlaneConfig(record, "post-manifest-digest", err)
	}
	if _, err := e.update(record.OperationID, "control-plane-manifests-complete", "control-plane-manifests-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.KubeadmControlPlaneConfig.AfterManifestSHA256 = after
		current.Phase = "control-plane-manifests-complete"
		current.CompletePhase("control-plane-manifests-complete")
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return false, err
	}
	if rebind {
		// Rebind the refreshed /etc tree only after writing the final manifests.
		// Native startup notification precedes the initial static-pod sync, which
		// must not race replacement of the manifests it is starting to consume.
		if err := e.runControlPlaneConfigCommand(ctx, record, "kubelet-watcher-rebind-running", []string{"/usr/bin/systemctl", "restart", "kubelet.service"}, true); err != nil {
			return false, err
		}
	}
	if err := e.waitControlPlaneManifests(ctx, record, mirrorsBefore); err != nil {
		return false, e.failControlPlaneConfig(record, "post-manifest-convergence", err)
	}
	return !originalUnschedulable, nil
}

func (e *Executor) executeKubeProxyConfig(ctx context.Context, record operation.OperationRecord) error {
	request := record.KubeadmControlPlaneConfig
	desired, configPath, err := e.selectedKubeadmConfig(record.OperationID, request)
	if err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	desiredDigest, err := kubeadmplan.CanonicalKubeProxyConfigurationSHA256(desired)
	if err != nil || desiredDigest != request.DesiredConfigSHA256 {
		return e.failControlPlaneConfig(record, "preflight", fmt.Errorf("selected kube-proxy configuration changed after operation acceptance"))
	}
	collect := func() ToolResult {
		return e.toolRunner()(ctx, []string{"/usr/bin/kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "-n", "kube-system", "get", "configmap", "kube-proxy", "-o", "jsonpath={.data.config\\.conf}"}, nil)
	}
	liveBefore := collect()
	if liveBefore.Err != nil || liveBefore.ExitStatus != 0 {
		return e.failControlPlaneConfig(record, "preflight", fmt.Errorf("collect live kube-proxy config: %s", toolFailure(liveBefore)))
	}
	if kubeadmplan.KubeProxyConfigurationContains(liveBefore.Stdout, desired) == nil {
		return e.completeUnchangedKubeadmConfig(ctx, record)
	}
	argv := []string{"/usr/bin/kubeadm", "init", "phase", "addon", "kube-proxy", "--config", configPath}
	if err := e.runControlPlaneConfigCommand(ctx, record, "preflight-kube-proxy-config-validate", []string{"/usr/bin/kubeadm", "config", "validate", "--config", configPath}, false); err != nil {
		return err
	}
	if _, err := e.update(record.OperationID, "preflight-complete", "preflight-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "preflight-complete"
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	if err := e.runControlPlaneConfigCommand(ctx, record, "kube-proxy-config-running", argv, true); err != nil {
		return err
	}
	liveAfter := collect()
	if liveAfter.Err != nil || liveAfter.ExitStatus != 0 {
		return e.failControlPlaneConfig(record, "kube-proxy-config-verify", fmt.Errorf("collect updated kube-proxy config: %s", toolFailure(liveAfter)))
	}
	if err := kubeadmplan.KubeProxyConfigurationContains(liveAfter.Stdout, desired); err != nil {
		return e.failControlPlaneConfig(record, "kube-proxy-config-verify", err)
	}
	rollout := e.toolRunner()(ctx, []string{"/usr/bin/kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "-n", "kube-system", "rollout", "status", "daemonset/kube-proxy", "--timeout=5m"}, nil)
	if rollout.Err != nil || rollout.ExitStatus != 0 {
		return e.failControlPlaneConfig(record, "kube-proxy-rollout", fmt.Errorf("kube-proxy rollout failed: %s", toolFailure(rollout)))
	}
	if _, err := e.update(record.OperationID, "kube-proxy-rollout-complete", "kube-proxy-rollout-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "kube-proxy-rollout-complete"
		current.CompletePhase("kube-proxy-rollout-complete")
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	if _, err := e.update(record.OperationID, "record-operation-complete", operation.HostBookkeepingCompletionPhase, func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = operation.HostBookkeepingCompletionPhase
		current.CompletePhase(operation.HostBookkeepingCompletionPhase)
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	return e.finalizeSuccessfulOperation(ctx, record.OperationID)
}

func (e *Executor) executeKubeletConfig(ctx context.Context, record operation.OperationRecord) error {
	request := record.KubeadmControlPlaneConfig
	if err := validateSharedKubeletBase(e.Root, request); err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	desired, configPath, err := e.selectedKubeadmConfig(record.OperationID, request)
	if err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	desiredDigest, err := kubeadmplan.CanonicalKubeletConfigurationSHA256(desired)
	if err != nil || desiredDigest != request.DesiredConfigSHA256 {
		return e.failControlPlaneConfig(record, "preflight", fmt.Errorf("selected kubelet configuration changed after operation acceptance"))
	}
	localBefore, err := os.ReadFile(rootedRuntimePath(e.Root, "/var/lib/kubelet/config.yaml"))
	if err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	previous, err := e.lastKubeadmConfigMutation(record)
	if err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	incomplete := previous != nil && previous.Result != operation.ResultSucceeded
	// Service repair is independent of whether native rendering changes the file.
	restartNeeded, err := e.kubeletNeedsRestart(ctx)
	if err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	var patchesDir, previewDir string
	if !request.ExternalWorker {
		patchesDir, err = e.prepareKubeadmPatches(record.OperationID, request.DesiredGenerationID)
		if err != nil {
			return e.failControlPlaneConfig(record, "preflight", err)
		}
		previewDir, err = e.prepareKubeletPreview(record.OperationID)
		if err != nil {
			return e.failControlPlaneConfig(record, "preflight", err)
		}
	}
	uploadNeeded := request.CoordinatorUpload
	if request.CoordinatorUpload {
		uploadedDigest, err := e.lastSharedKubeletUpload(record.OperationID)
		if err != nil {
			return e.failControlPlaneConfig(record, "preflight", err)
		}
		liveResult := e.toolRunner()(ctx, []string{"/usr/bin/kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "-n", "kube-system", "get", "configmap", "kubelet-config", "-o", "jsonpath={.data.kubelet}"}, nil)
		if liveResult.Err != nil || liveResult.ExitStatus != 0 {
			return e.failControlPlaneConfig(record, "preflight", fmt.Errorf("collect live kubelet config: %s", toolFailure(liveResult)))
		}
		// A subset match cannot establish that removed source fields were applied.
		// Without a completed upload receipt, reconcile the shared base once.
		uploadNeeded = uploadedDigest != request.DesiredConfigSHA256 || kubeadmplan.KubeletConfigurationContains(liveResult.Stdout, desired) != nil
	}
	if err := e.captureKubeletHealth(ctx, record); err != nil {
		return e.failControlPlaneConfig(record, "preflight", err)
	}
	if uploadNeeded {
		// Only upload consumes the selected file; local refresh validates through
		// native upgrade preview without requiring bootstrap join credentials.
		if err := e.runControlPlaneConfigCommand(ctx, record, "preflight-kubelet-config-validate", []string{"/usr/bin/kubeadm", "config", "validate", "--config", configPath}, false); err != nil {
			return err
		}
	}
	if _, err := e.update(record.OperationID, "preflight-complete", "preflight-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "preflight-complete"
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	if uploadNeeded {
		argv := []string{"/usr/bin/kubeadm", "init", "phase", "upload-config", "kubelet", "--config", configPath}
		if err := e.runControlPlaneConfigCommand(ctx, record, "kubelet-config-upload-running", argv, true); err != nil {
			return err
		}
		if _, err := e.update(record.OperationID, "kubelet-config-upload-complete", "kubelet-config-upload-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
			current.KubeadmControlPlaneConfig.ConfigUploadRan = true
			current.Phase = "kubelet-config-upload-complete"
			current.UpdatedAt = e.clock()
			return current, nil
		}); err != nil {
			return err
		}
	}
	// Resolve against the authoritative shared base after a required upload.
	// A later patch failure retains that valid shared base for a corrected apply.
	var effective []byte
	if request.ExternalWorker {
		effective, err = externalKubeletConfig(desired)
	} else {
		effective, err = e.previewKubeletConfig(ctx, record, previewDir, patchesDir)
	}
	if err != nil {
		return e.failControlPlaneConfig(record, "kubelet-config-preview", err)
	}
	effectiveDigest, err := kubeadmplan.CanonicalKubeletConfigurationSHA256(effective)
	if err != nil {
		return e.failControlPlaneConfig(record, "kubelet-config-preview", err)
	}
	localDigest, err := kubeadmplan.CanonicalKubeletConfigurationSHA256(localBefore)
	if err != nil {
		return e.failControlPlaneConfig(record, "kubelet-config-preview", err)
	}
	localMatches := localDigest == effectiveDigest
	restartNeeded = restartNeeded || incomplete || !localMatches
	before := sha256Bytes(localBefore)
	if !uploadNeeded && !restartNeeded {
		request.BeforeKubeletConfigSHA256 = before
		request.AfterKubeletConfigSHA256 = before
		return e.completeUnchangedKubeadmConfig(ctx, record)
	}
	if !localMatches {
		before, err = e.backupKubeletConfig(record.OperationID)
		if err != nil {
			return e.failControlPlaneConfig(record, "kubelet-config-backup", err)
		}
	}
	if _, err := e.update(record.OperationID, "kubelet-config-backup-complete", "kubelet-config-backup-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.KubeadmControlPlaneConfig.BeforeKubeletConfigSHA256 = before
		current.Phase = "kubelet-config-backup-complete"
		current.CompletePhase("kubelet-config-backup-complete")
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	afterData := localBefore
	if !localMatches {
		argv := []string{"/usr/bin/kubeadm", "upgrade", "node", "phase", "kubelet-config"}
		if patchesDir != "" {
			argv = append(argv, "--patches", patchesDir)
		}
		if request.ExternalWorker {
			// Record the mutation before replacing writable kubelet configuration;
			// retries retain the existing backup and enrollment identity.
			if _, err := e.update(record.OperationID, "kubelet-config-running", "kubelet-config-running", func(current operation.OperationRecord) (operation.OperationRecord, error) {
				current.Phase = "kubelet-config-running"
				current.ExternalMutationStarted = true
				current.MutationScopes = appendMissing(current.MutationScopes, "kubelet-state")
				return current, nil
			}); err != nil {
				return err
			}
			if err := persistedrecord.WriteFileAtomic(rootedRuntimePath(e.Root, "/var/lib/kubelet/config.yaml"), effective, 0o600); err != nil {
				return e.failControlPlaneConfig(record, "kubelet-config-running", err)
			}
		} else if err := e.runControlPlaneConfigCommand(ctx, record, "kubelet-config-running", argv, true); err != nil {
			return err
		}
		afterData, err = os.ReadFile(rootedRuntimePath(e.Root, "/var/lib/kubelet/config.yaml"))
		if err != nil {
			return e.failControlPlaneConfig(record, "kubelet-config-verify", err)
		}
		afterDigest, err := kubeadmplan.CanonicalKubeletConfigurationSHA256(afterData)
		if err != nil {
			return e.failControlPlaneConfig(record, "kubelet-config-verify", fmt.Errorf("identify written kubelet configuration: %w", err))
		}
		if afterDigest != effectiveDigest {
			return e.failControlPlaneConfig(record, "kubelet-config-verify", fmt.Errorf("written kubelet configuration does not match native preview"))
		}
	}
	after := sha256Bytes(afterData)
	if _, err := e.update(record.OperationID, "kubelet-config-complete", "kubelet-config-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.KubeadmControlPlaneConfig.AfterKubeletConfigSHA256 = after
		current.Phase = "kubelet-config-complete"
		current.CompletePhase("kubelet-config-complete")
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	if restartNeeded {
		if err := e.runControlPlaneConfigCommand(ctx, record, "kubelet-restart-running", []string{"/usr/bin/systemctl", "restart", "kubelet.service"}, true); err != nil {
			return err
		}
	}
	if _, err := e.update(record.OperationID, "post-kubelet-health-running", "post-kubelet-health-running", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "post-kubelet-health-running"
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	if result := e.runKubeletConfigHealth(ctx, record); result.Err != nil || result.ExitStatus != 0 {
		return e.failControlPlaneConfig(record, "post-kubelet-health", fmt.Errorf("post-kubelet health failed: %s", toolFailure(result)))
	}
	if _, err := e.update(record.OperationID, "post-kubelet-health-complete", "post-kubelet-health-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "post-kubelet-health-complete"
		current.CompletePhase("post-kubelet-health-complete")
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	if _, err := e.update(record.OperationID, "record-operation-complete", "record-operation-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = operation.HostBookkeepingCompletionPhase
		current.CompletePhase(operation.HostBookkeepingCompletionPhase)
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		return err
	}
	return e.finalizeSuccessfulOperation(ctx, record.OperationID)
}

// Only a completed mutation supersedes an interrupted one. A later refusal or
// file-only no-op cannot prove that the earlier runtime transition completed.
func (e *Executor) lastKubeadmConfigMutation(record operation.OperationRecord) (*operation.OperationRecord, error) {
	records, err := e.Store.List()
	if err != nil {
		return nil, WithRepairStep(err)
	}
	for _, previous := range records {
		if previous.OperationID == record.OperationID || previous.KubeadmControlPlaneConfig == nil || previous.KubeadmControlPlaneConfig.Component != record.KubeadmControlPlaneConfig.Component || !previous.ExternalMutationStarted {
			continue
		}
		return &previous, nil
	}
	return nil, nil
}

func (e *Executor) lastSharedKubeletUpload(operationID string) (string, error) {
	records, err := e.Store.List()
	if err != nil {
		return "", WithRepairStep(err)
	}
	for _, previous := range records {
		body := previous.KubeadmControlPlaneConfig
		if previous.OperationID == operationID || body == nil || body.Component != "kubelet" {
			continue
		}
		// A failed coordinator may have changed the shared base before its upload
		// receipt was recorded. An older success cannot establish current intent.
		if body.CoordinatorUpload && previous.ExternalMutationStarted && previous.Result != operation.ResultSucceeded {
			return "", nil
		}
		if body.ConfigUploadRan && previous.Result == operation.ResultSucceeded {
			return body.DesiredConfigSHA256, nil
		}
	}
	return "", nil
}

func (e *Executor) completeUnchangedKubeadmConfig(ctx context.Context, record operation.OperationRecord) error {
	request := record.KubeadmControlPlaneConfig
	if request.Component == "control-plane" {
		previous, err := e.lastKubeadmConfigMutation(record)
		if err != nil {
			return e.failControlPlaneConfig(record, "preflight", err)
		}
		if previous != nil && previous.Result != operation.ResultSucceeded {
			return e.failControlPlaneConfig(record, "preflight", fmt.Errorf("control-plane operation %s requires repair: %s", previous.OperationID, previous.NextAction))
		}
	}
	var health ToolResult
	switch request.Component {
	case "kube-proxy":
		health = e.toolRunner()(ctx, []string{"/usr/bin/kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "-n", "kube-system", "rollout", "status", "daemonset/kube-proxy", "--timeout=5m"}, nil)
	case "kubelet":
		health = e.runKubeletConfigHealth(ctx, record)
	default:
		health = e.runControlPlaneConfigHealth(ctx, request.NodeName)
	}
	if health.Err != nil || health.ExitStatus != 0 {
		return e.failControlPlaneConfig(record, "configuration-health", fmt.Errorf("%s health failed: %s", request.Component, toolFailure(health)))
	}
	completedAt := e.clock()
	_, err := e.update(record.OperationID, "no-change", operation.HostBookkeepingCompletionPhase, func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.KubeadmControlPlaneConfig = request
		current.Phase = operation.HostBookkeepingCompletionPhase
		current.CompletePhase("preflight-complete")
		current.CompletePhase("configuration-health")
		current.CompletePhase(operation.HostBookkeepingCompletionPhase)
		current.CompletedAt = &completedAt
		current.Terminal = true
		current.Result = operation.ResultSucceeded
		current.NextAction = "desired " + request.Component + " configuration matches and health checks passed"
		current.UpdatedAt = completedAt
		return current, nil
	})
	return err
}

func (e *Executor) backupKubeletConfig(operationID string) (string, error) {
	data, err := os.ReadFile(rootedRuntimePath(e.Root, "/var/lib/kubelet/config.yaml"))
	if err != nil {
		return "", err
	}
	dir := filepath.Join(e.Store.Root, operationID, "kubelet-config-backup")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o600); err != nil {
		return "", err
	}
	return sha256Bytes(data), nil
}

func sha256Bytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

var controlPlaneManifestNames = []string{"kube-apiserver.yaml", "kube-controller-manager.yaml", "kube-scheduler.yaml"}

func (e *Executor) backupControlPlaneManifests(operationID string) (map[string]string, error) {
	digests := map[string]string{}
	dir := filepath.Join(e.Store.Root, operationID, "manifest-backup")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	for _, name := range controlPlaneManifestNames {
		data, err := os.ReadFile(rootedRuntimePath(e.Root, "/etc/kubernetes/manifests/"+name))
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		digests[name] = hex.EncodeToString(sum[:])
	}
	return digests, nil
}

func (e *Executor) digestControlPlaneManifests() (map[string]string, error) {
	digests := map[string]string{}
	for _, name := range controlPlaneManifestNames {
		data, err := os.ReadFile(rootedRuntimePath(e.Root, "/etc/kubernetes/manifests/"+name))
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		digests[name] = hex.EncodeToString(sum[:])
	}
	return digests, nil
}

func (e *Executor) runControlPlaneConfigCommand(ctx context.Context, record operation.OperationRecord, phase string, argv []string, mutating bool) error {
	return e.runKubeadmUpgradeCommand(ctx, record, phase, argv, mutating)
}

func (e *Executor) failControlPlaneConfig(record operation.OperationRecord, phase string, cause error) error {
	now := e.clock()
	latest, _ := e.Store.Read(record.OperationID)
	mutated := latest.ExternalMutationStarted
	_, updateErr := e.update(record.OperationID, "control-plane-config-failed", "control-plane-config-failed", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = phase
		current.Terminal = true
		current.CompletedAt = &now
		current.UpdatedAt = now
		current.FailureReason = inventory.Redact(cause.Error())
		current.Result = "failed"
		current.PostMutationRollbackAllowed = false
		current.HostRollback = ""
		if mutated {
			current.RecoveryRequired = true
			current.Result = operation.ResultFailedNeedsRepair
			current.NextAction = "stop rollout; inspect manifest backups and kubeadm diagnostics, then submit an explicit repair or reverse operation"
			if current.KubeadmControlPlaneConfig.Component == "kubelet" {
				current.NextAction = "inspect the reported kubelet configuration differences and operation diagnostics; correct the desired configuration or update Katl, then rerun katlctl cluster apply"
			}
		} else {
			current.NextAction = "fix the refusal and submit a new rollout"
		}
		return current, nil
	})
	return errors.Join(cause, updateErr)
}
