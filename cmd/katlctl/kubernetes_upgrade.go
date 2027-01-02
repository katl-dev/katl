package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/artifact"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/kubernetesbundle"
	"github.com/katl-dev/katl/internal/installer/kubernetescompat"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/installer/sysextcatalog"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
	"github.com/katl-dev/katl/internal/kubernetesrelease"
	"github.com/spf13/cobra"
)

type kubernetesUpgradeOptions struct {
	clusterConfig string
	configPath    string
	contextName   string
	bundle        string
	artifact      string
	cordon        bool
	kubeconfig    string
	plan          bool
	timeout       time.Duration
	output        string
}

type kubernetesUpgradeNodeReport struct {
	Name              string                        `json:"name"`
	Role              string                        `json:"role"`
	SourceVersion     string                        `json:"sourceVersion"`
	TargetVersion     string                        `json:"targetVersion"`
	Result            string                        `json:"result"`
	Phase             string                        `json:"phase,omitempty"`
	RecoveryRequired  bool                          `json:"recoveryRequired,omitempty"`
	NextAction        string                        `json:"nextAction,omitempty"`
	Etcd              *agentapi.EtcdUpgradeEvidence `json:"etcd,omitempty"`
	RecoveryOperation string                        `json:"recoveryOperation,omitempty"`
}

type kubernetesUpgradeReport struct {
	Cluster          string                        `json:"cluster"`
	SourceVersion    string                        `json:"sourceVersion"`
	TargetVersion    string                        `json:"targetVersion"`
	Bundle           string                        `json:"bundle,omitempty"`
	Artifact         string                        `json:"artifact,omitempty"`
	Plan             bool                          `json:"plan"`
	Nodes            []kubernetesUpgradeNodeReport `json:"nodes"`
	NextAction       string                        `json:"nextAction,omitempty"`
	Etcd             []kubernetesUpgradeEtcdReport `json:"etcd,omitempty"`
	RecoveryRequired bool                          `json:"recoveryRequired,omitempty"`
}

type kubernetesUpgradeEtcdReport struct {
	Node     string                        `json:"node"`
	Evidence *agentapi.EtcdUpgradeEvidence `json:"evidence"`
}

type kubernetesUpgradeArtifact struct {
	Path           string
	PayloadVersion string
	Architecture   string
	SHA256         string
	SizeBytes      uint64
}

type kubernetesUpgradeTarget struct {
	node                workstation.TopologyNode
	upgradeRole         string
	conn                katlcAgentConnection
	machineID           string
	generation          string
	source              string
	candidate           string
	architecture        string
	preparedOperationID string
	position            rolloutPosition
	activeOperationID   string
	// unresolved is the failed upgrade of a pending node that needs recovery.
	unresolved *agentapi.OperationStatus
}

var (
	kubernetesUpgradeNow           = func() time.Time { return time.Now().UTC() }
	kubernetesEndpointPollInterval = 2 * time.Second
	dialKubernetesEndpoint         = func(ctx context.Context, endpoint string) error {
		conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", endpoint)
		if err != nil {
			return err
		}
		return conn.Close()
	}
)

func newKubernetesUpgradeCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	opts := kubernetesUpgradeOptions{timeout: 25 * time.Minute, output: "text"}
	cmd := &cobra.Command{
		Use:   "upgrade --config CLUSTER_CONFIG",
		Short: "Upgrade Kubernetes control planes and workers online",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runKubernetesUpgrade(ctx, opts, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&opts.clusterConfig, "config", "", "ClusterConfig YAML or Katl config bundle containing the desired Kubernetes version")
	cmd.Flags().StringVar(&opts.configPath, "context-file", "", "workstation context file path")
	cmd.Flags().Lookup("context-file").Hidden = true
	cmd.Flags().StringVar(&opts.contextName, "context", "", "optional saved context created by 'katlctl context save'")
	cmd.Flags().StringVar(&opts.bundle, "bundle", "", "Kubernetes bundle image, for example ghcr.io/katl-dev/kubernetes:v1.37.0-1")
	cmd.Flags().Lookup("bundle").Hidden = true
	cmd.Flags().StringVar(&opts.artifact, "artifact", "", "locally built Kubernetes upgrade image (uses PATH.json metadata)")
	cmd.Flags().BoolVar(&opts.cordon, "cordon", false, "temporarily cordon each node during its online upgrade")
	cmd.Flags().StringVar(&opts.kubeconfig, "kubeconfig", "", "operator kubeconfig used with --cordon")
	cmd.Flags().BoolVar(&opts.plan, "plan", false, "validate the complete rollout without accepting operations")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", opts.timeout, "per-node operation timeout")
	addOutputFlag(cmd, &opts.output, opts.output, "text", "json")
	_ = stderr
	return cmd
}

func runKubernetesUpgrade(ctx context.Context, opts kubernetesUpgradeOptions, stdout, stderr io.Writer) error {
	if opts.output != "text" && opts.output != "json" {
		return fmt.Errorf("--output = %q, want text or json", opts.output)
	}
	if opts.timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	if opts.timeout > 25*time.Minute {
		return fmt.Errorf("--timeout must not exceed 25m")
	}
	if opts.cordon && strings.TrimSpace(opts.kubeconfig) == "" {
		return fmt.Errorf("--kubeconfig is required with --cordon")
	}
	if !opts.cordon && strings.TrimSpace(opts.kubeconfig) != "" {
		return fmt.Errorf("--kubeconfig is only used with --cordon")
	}
	topology, desiredVersion, err := resolveKubernetesUpgradeTopology(ctx, opts)
	if err != nil {
		return err
	}
	var image reference.Named
	var localArtifact *kubernetesUpgradeArtifact
	if strings.TrimSpace(opts.artifact) != "" {
		if strings.TrimSpace(opts.bundle) != "" {
			return fmt.Errorf("--artifact cannot be combined with --bundle")
		}
		artifact, err := readKubernetesUpgradeArtifact(opts.artifact)
		if err != nil {
			return fmt.Errorf("--artifact: %w", err)
		}
		if desiredVersion != artifact.PayloadVersion {
			return fmt.Errorf("local Kubernetes artifact payload %s does not match spec.kubernetes.version %s", artifact.PayloadVersion, desiredVersion)
		}
		localArtifact = &artifact
	} else {
		bundle, err := kubernetesUpgradeBundle(ctx, desiredVersion, opts.bundle)
		if err != nil {
			return err
		}
		image, err = kubernetesbundle.ParseImageReference(bundle)
		if err != nil {
			return fmt.Errorf("--bundle: %w", err)
		}
	}
	nodes, err := connectKubernetesUpgradeTargets(ctx, topology, desiredVersion, opts.clusterConfig, stderr)
	if err != nil {
		return err
	}
	defer func() {
		for _, node := range nodes {
			if node.conn.Close != nil {
				_ = node.conn.Close()
			}
		}
	}()
	var targets []kubernetesUpgradeTarget
	for _, node := range nodes {
		switch node.position {
		case rolloutSubmitted:
			return fmt.Errorf("node %s is still running Kubernetes upgrade operation %s; follow it with '%s', then rerun the upgrade", node.node.Name, node.activeOperationID, followUpgradeCommand(opts.clusterConfig, node.node.Name, node.activeOperationID))
		case rolloutPending:
			targets = append(targets, node)
		}
	}
	if localArtifact != nil {
		for _, target := range targets {
			if target.architecture == "" {
				return fmt.Errorf("node %s current generation does not report a supported artifact architecture", target.node.Name)
			}
			if target.architecture != localArtifact.Architecture {
				return fmt.Errorf("local Kubernetes image architecture %q does not match node %s architecture %q", localArtifact.Architecture, target.node.Name, target.architecture)
			}
		}
	}

	for _, target := range targets {
		if failed := target.unresolved; failed != nil {
			if _, err := fmt.Fprintf(stderr, "kubernetes upgrade node=%s unresolved operation %s: %s\nkubernetes upgrade node=%s next action of that operation: %s\n", target.node.Name, failed.GetOperationId(), failed.GetFailureReason(), target.node.Name, failed.GetNextAction()); err != nil {
				return err
			}
		}
	}

	report := kubernetesUpgradeReport{Cluster: topology.ClusterName, TargetVersion: desiredVersion, Plan: opts.plan}
	if localArtifact != nil {
		report.Artifact = localArtifact.Path
	} else {
		report.Bundle = image.String()
	}
	report.SourceVersion = desiredVersion
	if len(targets) > 0 {
		report.SourceVersion = targets[0].source
	}
	// Every upgraded control plane passes its checks before the rollout
	// chooses another node or reports success.
	for i := range nodes {
		node := &nodes[i]
		if node.position != rolloutUnchecked {
			continue
		}
		checkCtx, cancel := context.WithTimeout(ctx, opts.timeout)
		err := checkUpgradedControlPlane(checkCtx, node.conn.Client, topology.ControlPlaneEndpoint.String(), node.node.Name, !opts.plan, stderr)
		cancel()
		if err != nil {
			if commandInterrupted(ctx) {
				return report.writeInterrupted(stdout, opts, node.node, node.source, &upgradeInterrupt{node: node.node.Name})
			}
			report.RecoveryRequired = true
			report.NextAction = etcdRepairNextAction
			report.Nodes = []kubernetesUpgradeNodeReport{{Name: node.node.Name, Role: string(node.node.SystemRole), SourceVersion: node.source, TargetVersion: desiredVersion, Result: "cluster-health-failed", RecoveryRequired: true, NextAction: report.NextAction}}
			_ = writeKubernetesUpgradeReport(stdout, opts.output, report)
			if opts.plan {
				return fmt.Errorf("Kubernetes upgrade plan failed: %w", err)
			}
			return fmt.Errorf("Kubernetes upgrade stopped before changing another node: %w", err)
		}
		node.position = rolloutChecked
	}
	if opts.cordon && !opts.plan {
		if err := restoreInterruptedCordons(ctx, opts.kubeconfig, desiredVersion, nodes, stderr); err != nil {
			return err
		}
	}
	if len(targets) == 0 {
		report.NextAction = "every node already runs the selected Kubernetes version"
		return writeKubernetesUpgradeReport(stdout, opts.output, report)
	}
	for _, target := range targets {
		body := kubernetesUpgradeBody(target, image, desiredVersion, localArtifact)
		accepted, err := target.conn.Client.SubmitOperation(ctx, &agentapi.SubmitOperationRequest{
			ApiVersion: operation.APIVersion, Kind: "SubmitOperationRequest",
			ClientRequestId: "katlctl-plan-" + target.candidate, OperationKind: "kubeadm-upgrade",
			Actor: "katlctl kubernetes upgrade", ExpectedMachineId: target.machineID,
			ExpectedEnrollmentId: target.node.EnrollmentID, ExpectedInventoryNodeName: target.node.Name,
			ExpectedCurrentGenerationId: target.generation, DryRun: true, KubernetesSysextUpdate: body,
		})
		if err != nil {
			// A dry run leaves nothing running.
			if commandInterrupted(ctx) {
				return report.writeInterrupted(stdout, opts, target.node, target.source, &upgradeInterrupt{node: target.node.Name})
			}
			return fmt.Errorf("plan node %s: %w", target.node.Name, err)
		}
		if accepted.InitialStatus == nil || accepted.InitialStatus.Phase != "accepted" && accepted.InitialStatus.Phase != "dry-run" {
			return fmt.Errorf("node %s did not accept the Kubernetes upgrade plan", target.node.Name)
		}
		report.Nodes = append(report.Nodes, kubernetesUpgradeNodeReport{Name: target.node.Name, Role: string(target.node.SystemRole), SourceVersion: target.source, TargetVersion: desiredVersion, Result: "planned"})
	}
	// Capture every pre-upgrade snapshot before issuing the first mutating
	// request. Independent snapshots describe revisions of the same keyspace.
	for i := range targets {
		target := &targets[i]
		if target.node.SystemRole != inventory.RoleControlPlane {
			continue
		}
		evidence, preparedID, err := prepareKubernetesUpgradeTarget(ctx, opts, *target, image, desiredVersion, localArtifact, stderr)
		if evidence != nil {
			report.Etcd = append(report.Etcd, kubernetesUpgradeEtcdReport{Node: target.node.Name, Evidence: evidence})
		}
		if err != nil {
			var interrupt *upgradeInterrupt
			if errors.As(err, &interrupt) {
				return report.writeInterrupted(stdout, opts, target.node, target.source, interrupt)
			}
			_ = writeKubernetesUpgradeReport(stdout, opts.output, report)
			return err
		}
		if len(report.Etcd) > 1 {
			first := report.Etcd[0].Evidence
			if evidence.Before.ClusterId != first.Before.ClusterId || evidence.TargetImage != first.TargetImage {
				return fmt.Errorf("etcd preparations disagree on cluster identity or target image; stop and inspect every control plane")
			}
		}
		target.preparedOperationID = preparedID
	}
	if opts.plan {
		return writeKubernetesUpgradeReport(stdout, opts.output, report)
	}

	report.Nodes = nil
	for i := range targets {
		target := &targets[i]
		nodeReport, err := runKubernetesUpgradeTarget(ctx, topology, opts, *target, image, desiredVersion, localArtifact, stderr)
		report.Nodes = append(report.Nodes, nodeReport)
		if err != nil {
			report.RecoveryRequired = nodeReport.RecoveryRequired
			report.NextAction = nodeReport.NextAction
			_ = writeKubernetesUpgradeReport(stdout, opts.output, report)
			return err
		}
	}
	report.NextAction = "rollout complete; every upgraded node is healthy on the target Kubernetes version without reboot"
	return writeKubernetesUpgradeReport(stdout, opts.output, report)
}

func runKubernetesUpgradeTarget(ctx context.Context, topology workstation.ResolvedTopology, opts kubernetesUpgradeOptions, target kubernetesUpgradeTarget, image reference.Named, desiredVersion string, localArtifact *kubernetesUpgradeArtifact, stderr io.Writer) (nodeReport kubernetesUpgradeNodeReport, resultErr error) {
	nodeReport = kubernetesUpgradeNodeReport{Name: target.node.Name, Role: string(target.node.SystemRole), SourceVersion: target.source, TargetVersion: desiredVersion}
	if opts.cordon {
		cordon, err := kubernetesRolloutCordon(ctx, opts.kubeconfig, target.node.Name, desiredVersion, stderr)
		if err != nil {
			if commandInterrupted(ctx) {
				return nodeReport, nodeReport.interrupt(opts.clusterConfig, &upgradeInterrupt{node: target.node.Name})
			}
			nodeReport.Result = "cordon-failed"
			return nodeReport, fmt.Errorf("read scheduling state for node %s: %w", target.node.Name, err)
		}
		if !cordon.heldByOperator() {
			// Registered before the cordon request, which can take effect even
			// when the command is interrupted or reports a failure.
			defer func() {
				if err := restoreKubernetesNodeCordon(ctx, opts.kubeconfig, target.node.Name); err != nil {
					if resultErr == nil {
						nodeReport.Result = "uncordon-failed"
					}
					next := fmt.Sprintf("rerun the upgrade with --cordon to restore scheduling, or run 'kubectl uncordon %s' and 'kubectl annotate node %s %s-'", target.node.Name, target.node.Name, upgradeCordonAnnotation)
					if nodeReport.NextAction != "" {
						next = nodeReport.NextAction + "; then " + next
					}
					nodeReport.NextAction = next
					resultErr = errors.Join(resultErr, fmt.Errorf("uncordon node %s: %w", target.node.Name, err))
					return
				}
				var interrupt *upgradeInterrupt
				if errors.As(resultErr, &interrupt) {
					nodeReport.NextAction = fmt.Sprintf("restored scheduling on node %s; %s", target.node.Name, nodeReport.NextAction)
				}
			}()
			if !cordon.unschedulable {
				if err := cordonKubernetesNode(ctx, opts.kubeconfig, target.node.Name, desiredVersion); err != nil {
					if commandInterrupted(ctx) {
						return nodeReport, nodeReport.interrupt(opts.clusterConfig, &upgradeInterrupt{node: target.node.Name})
					}
					nodeReport.Result = "cordon-failed"
					return nodeReport, fmt.Errorf("Kubernetes upgrade stopped while cordoning node %s: %w", target.node.Name, err)
				}
			}
		}
	}
	body := kubernetesUpgradeBody(target, image, desiredVersion, localArtifact)
	if localArtifact != nil && target.preparedOperationID == "" {
		localRef, err := stageKubernetesUpgradeArtifact(ctx, target.conn.Client, target, *localArtifact, target.node.Name, stderr)
		if err != nil {
			if commandInterrupted(ctx) {
				return nodeReport, nodeReport.interrupt(opts.clusterConfig, &upgradeInterrupt{node: target.node.Name})
			}
			nodeReport.Result = "upload-failed"
			return nodeReport, err
		}
		body.TargetSysextPath = kubernetesUpgradeArtifactLogicalPath(localRef)
	}
	accepted, err := target.conn.Client.SubmitOperation(ctx, &agentapi.SubmitOperationRequest{
		ApiVersion: operation.APIVersion, Kind: "SubmitOperationRequest",
		ClientRequestId: "katlctl-" + target.candidate, OperationKind: "kubeadm-upgrade",
		Actor: "katlctl kubernetes upgrade", ExpectedMachineId: target.machineID,
		ExpectedEnrollmentId: target.node.EnrollmentID, ExpectedInventoryNodeName: target.node.Name,
		ExpectedCurrentGenerationId: target.generation, OperationTimeout: opts.timeout.String(),
		KubernetesSysextUpdate: body,
	})
	if err != nil {
		if commandInterrupted(ctx) {
			return nodeReport, nodeReport.interrupt(opts.clusterConfig, &upgradeInterrupt{node: target.node.Name, unconfirmed: true})
		}
		nodeReport.Result = "submit-failed"
		nodeReport.RecoveryRequired = true
		nodeReport.NextAction = "stop the rollout and inspect the node operation before retrying; request delivery is uncertain"
		return nodeReport, fmt.Errorf("submit node %s: %w", target.node.Name, err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, opts.timeout)
	terminal, err := waitKubernetesUpgrade(waitCtx, target.conn.Client, accepted.OperationId, target.node.Name, stderr)
	cancel()
	if err != nil {
		if commandInterrupted(ctx) {
			return nodeReport, nodeReport.interrupt(opts.clusterConfig, &upgradeInterrupt{node: target.node.Name, operationID: accepted.OperationId})
		}
		nodeReport.Result = "wait-failed"
		nodeReport.RecoveryOperation = accepted.OperationId
		nodeReport.RecoveryRequired = true
		nodeReport.NextAction = "stop the rollout and inspect the node operation and direct etcd state; completion is uncertain"
		var unrecovered *agentapi.UnrecoveredError
		if errors.As(err, &unrecovered) {
			nodeReport.NextAction = unrecovered.NextAction
		}
		return nodeReport, fmt.Errorf("wait for node %s: %w", target.node.Name, err)
	}
	nodeReport.Result = terminal.Result
	nodeReport.Phase = terminal.Phase
	nodeReport.RecoveryRequired = terminal.RecoveryRequired
	nodeReport.NextAction = terminal.NextAction
	nodeReport.Etcd = terminal.EtcdUpgrade
	if terminal.Result != operation.ResultSucceeded || terminal.RecoveryRequired {
		nodeReport.RecoveryOperation = accepted.OperationId
		return nodeReport, fmt.Errorf("Kubernetes upgrade stopped at node %s: %s", target.node.Name, terminal.FailureReason)
	}
	if target.node.SystemRole == inventory.RoleControlPlane {
		if terminal.EtcdUpgrade.GetAfter() == nil || terminal.EtcdUpgrade.GetAfter().GetLocalMemberId() == "" {
			nodeReport.Result = "etcd-evidence-missing"
			nodeReport.RecoveryRequired = true
			nodeReport.RecoveryOperation = accepted.OperationId
			nodeReport.NextAction = "inspect the returning etcd member before continuing; the agent did not provide rejoin evidence"
			return nodeReport, fmt.Errorf("Kubernetes upgrade stopped after node %s: missing direct etcd rejoin evidence", target.node.Name)
		}
		readyCtx, cancel := context.WithTimeout(ctx, opts.timeout)
		err := checkUpgradedControlPlane(readyCtx, target.conn.Client, topology.ControlPlaneEndpoint.String(), target.node.Name, true, stderr)
		cancel()
		if err != nil {
			if commandInterrupted(ctx) {
				return nodeReport, nodeReport.interrupt(opts.clusterConfig, &upgradeInterrupt{node: target.node.Name})
			}
			nodeReport.Result = "cluster-health-failed"
			nodeReport.RecoveryRequired = true
			nodeReport.RecoveryOperation = accepted.OperationId
			nodeReport.NextAction = etcdRepairNextAction
			return nodeReport, fmt.Errorf("Kubernetes upgrade stopped after node %s: %w", target.node.Name, err)
		}
	}
	nodeReport.Phase = "healthy"
	nodeReport.NextAction = ""
	return nodeReport, nil
}

func prepareKubernetesUpgradeTarget(ctx context.Context, opts kubernetesUpgradeOptions, target kubernetesUpgradeTarget, image reference.Named, desiredVersion string, localArtifact *kubernetesUpgradeArtifact, progress io.Writer) (*agentapi.EtcdUpgradeEvidence, string, error) {
	body := kubernetesUpgradeBody(target, image, desiredVersion, localArtifact)
	body.PreviewOnly = opts.plan
	if localArtifact != nil {
		localRef, err := stageKubernetesUpgradeArtifact(ctx, target.conn.Client, target, *localArtifact, target.node.Name, progress)
		if err != nil {
			if commandInterrupted(ctx) {
				return nil, "", &upgradeInterrupt{node: target.node.Name}
			}
			return nil, "", err
		}
		body.TargetSysextPath = kubernetesUpgradeArtifactLogicalPath(localRef)
	}
	requestID := "katlctl-prepare-" + target.candidate
	if opts.plan {
		requestID = "katlctl-preview-" + target.candidate
	}
	accepted, err := target.conn.Client.SubmitOperation(ctx, &agentapi.SubmitOperationRequest{
		ApiVersion: operation.APIVersion, Kind: "SubmitOperationRequest", ClientRequestId: requestID, OperationKind: "kubeadm-upgrade-prepare",
		Actor: "katlctl kubernetes upgrade", ExpectedMachineId: target.machineID, ExpectedEnrollmentId: target.node.EnrollmentID, ExpectedInventoryNodeName: target.node.Name,
		ExpectedCurrentGenerationId: target.generation, OperationTimeout: opts.timeout.String(), KubernetesSysextUpdate: body,
	})
	if err != nil {
		if commandInterrupted(ctx) {
			return nil, "", &upgradeInterrupt{node: target.node.Name, unconfirmed: true}
		}
		return nil, "", fmt.Errorf("prepare etcd on %s: %w", target.node.Name, err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	terminal, err := waitKubernetesUpgrade(waitCtx, target.conn.Client, accepted.OperationId, target.node.Name, progress)
	if err != nil {
		if commandInterrupted(ctx) {
			return nil, "", &upgradeInterrupt{node: target.node.Name, operationID: accepted.OperationId}
		}
		return nil, "", fmt.Errorf("wait for etcd preparation on %s: %w", target.node.Name, err)
	}
	evidence := terminal.EtcdUpgrade
	if terminal.Result != operation.ResultSucceeded || terminal.RecoveryRequired {
		return evidence, "", fmt.Errorf("etcd preparation stopped on %s: %s", target.node.Name, terminal.FailureReason)
	}
	if evidence == nil || evidence.SourceImage == "" || evidence.TargetImage == "" || evidence.Before == nil || !opts.plan && evidence.Snapshot == nil {
		return evidence, "", fmt.Errorf("node %s returned incomplete etcd preparation evidence; update the node agent before upgrading", target.node.Name)
	}
	if _, err := fmt.Fprintf(progress, "etcd node=%s image=%s -> %s change=%t\n", target.node.Name, evidence.SourceImage, evidence.TargetImage, evidence.ImageChanges); err != nil {
		return evidence, "", err
	}
	return evidence, accepted.OperationId, nil
}

// restoreInterruptedCordons uncordons upgraded nodes that an earlier run
// cordoned and did not restore. Pending nodes are restored by their upgrade.
func restoreInterruptedCordons(ctx context.Context, kubeconfig, targetVersion string, nodes []kubernetesUpgradeTarget, progress io.Writer) error {
	for _, node := range nodes {
		if node.position != rolloutChecked {
			continue
		}
		cordon, err := kubernetesRolloutCordon(ctx, kubeconfig, node.node.Name, targetVersion, progress)
		if err != nil {
			return fmt.Errorf("read scheduling state for node %s: %w", node.node.Name, err)
		}
		if cordon.rollout == "" {
			continue
		}
		if err := restoreKubernetesNodeCordon(ctx, kubeconfig, node.node.Name); err != nil {
			return fmt.Errorf("uncordon node %s: %w", node.node.Name, err)
		}
		if _, err := fmt.Fprintf(progress, "kubernetes upgrade node=%s restored the cordon left by an earlier run\n", node.node.Name); err != nil {
			return err
		}
	}
	return nil
}

func kubernetesUpgradeBundle(ctx context.Context, version, explicit string) (string, error) {
	version = strings.TrimSpace(version)
	explicit = strings.TrimSpace(explicit)
	if explicit != "" {
		image, err := payloadbundle.ParseReference(explicit)
		if err != nil {
			return "", err
		}
		selection, err := kubernetescompat.ResolveImage(ctx, image, kubernetescompat.Request{KubernetesVersion: version})
		if err != nil {
			return "", err
		}
		return selection.Bundle, nil
	}
	if version == "" {
		return "", fmt.Errorf("spec.kubernetes.version is required")
	}
	selection, err := kubernetescompat.ResolveAvailable(ctx, kubernetescompat.Request{KubernetesVersion: version})
	if err != nil {
		return "", fmt.Errorf("resolve Kubernetes upgrade version: %w", err)
	}
	return selection.Bundle, nil
}

func waitKubernetesUpgrade(ctx context.Context, client agentapi.KatlcAgentClient, operationID, nodeName string, stderr io.Writer) (*agentapi.OperationStatus, error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastPhase := ""
	for {
		status, err := client.GetOperation(ctx, &agentapi.GetOperationRequest{OperationId: operationID, IncludeDiagnostics: "normal"})
		if err != nil {
			return nil, err
		}
		if status.Phase != lastPhase {
			lastPhase = status.Phase
			if _, err := fmt.Fprintf(stderr, "kubernetes upgrade node=%s phase=%s\n", nodeName, status.Phase); err != nil {
				return nil, err
			}
		}
		if status.Terminal {
			return status, nil
		}
		if err := agentapi.Unrecovered(status); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func resolveKubernetesUpgradeTopology(ctx context.Context, opts kubernetesUpgradeOptions) (workstation.ResolvedTopology, string, error) {
	path := strings.TrimSpace(opts.clusterConfig)
	if path == "" {
		return workstation.ResolvedTopology{}, "", fmt.Errorf("--config is required; use --config cluster.yaml after setting spec.kubernetes.version in the Git-managed ClusterConfig")
	}
	resolved, err := resolveClusterConfigTopology(ctx, path)
	if err != nil {
		return workstation.ResolvedTopology{}, "", err
	}
	mergeEnrolledTopology(ctx, &resolved, strings.TrimSpace(opts.configPath), strings.TrimSpace(opts.contextName))
	version, err := kubernetesUpgradeConfigVersion(path)
	if err != nil {
		return workstation.ResolvedTopology{}, "", err
	}
	return resolved, version, nil
}

func kubernetesUpgradeConfigVersion(path string) (string, error) {
	data, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return "", fmt.Errorf("read --config %s: %w", path, err)
	}
	if source, sourceErr := configbundle.DecodeSource(bytes.NewReader(data)); sourceErr == nil {
		version := strings.TrimSpace(source.Spec.Kubernetes.Version)
		if version == "" {
			return "", fmt.Errorf("read --config %s: spec.kubernetes.version is required", path)
		}
		return version, nil
	}
	bundle, err := configbundle.ReadBundle(bytes.NewReader(data), "")
	if err != nil {
		return "", fmt.Errorf("read --config %s as ClusterConfig YAML or Katl config bundle: %w", path, err)
	}
	version := ""
	for _, payload := range bundle.Manifest.Cluster.KubernetesPayloads {
		candidate := strings.TrimSpace(payload.RequestedVersion)
		if candidate == "" {
			candidate = strings.TrimSpace(payload.ResolvedPayloadVersion)
		}
		if candidate == "" {
			continue
		}
		if version != "" && candidate != version {
			return "", fmt.Errorf("read --config %s: compiled bundle contains multiple desired Kubernetes versions", path)
		}
		version = candidate
	}
	if version == "" {
		return "", fmt.Errorf("read --config %s: compiled bundle has no spec.kubernetes.version", path)
	}
	return version, nil
}

func connectKubernetesUpgradeTargets(ctx context.Context, topology workstation.ResolvedTopology, targetVersion, config string, stderr io.Writer) ([]kubernetesUpgradeTarget, error) {
	nodes := append([]workstation.TopologyNode(nil), topology.Nodes...)
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].SystemRole != nodes[j].SystemRole {
			return nodes[i].SystemRole == inventory.RoleControlPlane
		}
		return nodes[i].Name < nodes[j].Name
	})
	controlPlanes := 0
	for _, node := range nodes {
		if node.SystemRole == inventory.RoleControlPlane {
			controlPlanes++
		}
	}
	if controlPlanes == 0 && !topology.ExternalControlPlane {
		return nil, fmt.Errorf("cluster has no control-plane node")
	}
	runID := fmt.Sprintf("%d", kubernetesUpgradeNow().Unix())
	inspected := make([]kubernetesUpgradeTarget, 0, len(nodes))
	var unjoined []workstation.TopologyNode
	closeTargets := func() {
		for _, target := range inspected {
			_ = target.conn.Close()
		}
	}
	for _, node := range nodes {
		nodeCtx := withManagementDial(ctx, node.Name, topology.Management)
		conn, err := dialKatlcAgent(nodeCtx, node.ManagementEndpoint.String())
		if err != nil {
			closeTargets()
			return nil, fmt.Errorf("connect node %s: %w", node.Name, err)
		}
		status, err := conn.Client.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
		if err != nil {
			_ = conn.Close()
			closeTargets()
			return nil, fmt.Errorf("status node %s: %w", node.Name, err)
		}
		target := managementTarget{nodeName: node.Name, endpoint: node.ManagementEndpoint, enrollmentID: node.EnrollmentID, machineID: node.MachineID, credentials: topology.Management}
		if err := bindManagementStatus(&target, status); err != nil {
			_ = conn.Close()
			closeTargets()
			return nil, err
		}
		// kubeadm upgrade would renew most certificates, but its API calls and
		// Katl's health gates fail first once control-plane credentials expire.
		if expiry := newCertificateExpiryReport(status.GetKubernetes().GetCertificateExpiry()); expiry != nil && expiry.State == "expired" {
			_ = conn.Close()
			closeTargets()
			return nil, fmt.Errorf("node %s cannot be upgraded: %s", node.Name, expiry.summary())
		}
		node.EnrollmentID = status.GetEnrollmentId()
		node.MachineID = status.GetMachineId()
		generationID := strings.TrimSpace(status.CurrentGenerationId)
		if generationID == "" {
			_ = conn.Close()
			closeTargets()
			return nil, fmt.Errorf("node %s did not report its current generation", node.Name)
		}
		gen, err := conn.Client.GetGeneration(ctx, &agentapi.GetGenerationRequest{GenerationId: generationID})
		if err != nil {
			_ = conn.Close()
			closeTargets()
			return nil, fmt.Errorf("current generation on node %s: %w", node.Name, err)
		}
		if gen.CommitState != "committed" || gen.HealthState != "healthy" {
			_ = conn.Close()
			closeTargets()
			return nil, fmt.Errorf("node %s current generation %s is not committed and healthy", node.Name, generationID)
		}
		sourceVersion := ""
		for _, ref := range gen.Sysexts {
			if ref.Name == "kubernetes" {
				sourceVersion = strings.TrimSpace(ref.PayloadVersion)
				break
			}
		}
		// A node that has not joined runs no kubelet, so it is neither upgraded
		// nor evidence of the rollout. Its generation gains the Kubernetes
		// sysext only with the join.
		if status.GetKubernetes().GetState() == "not-configured" && (sourceVersion == "" || sourceVersion == targetVersion) {
			_ = conn.Close()
			unjoined = append(unjoined, node)
			continue
		}
		if sourceVersion == "" {
			_ = conn.Close()
			closeTargets()
			return nil, fmt.Errorf("node %s current generation has no Kubernetes payload", node.Name)
		}
		activeOperation, err := activeKubernetesUpgrade(ctx, conn.Client, status)
		if err != nil {
			_ = conn.Close()
			closeTargets()
			return nil, fmt.Errorf("node %s: %w", node.Name, err)
		}
		position := rolloutPositionOf(node.SystemRole, sourceVersion, targetVersion, activeOperation)
		var unresolved *agentapi.OperationStatus
		if position == rolloutPending {
			unresolved, err = unresolvedKubernetesUpgrade(ctx, conn.Client)
			if err != nil {
				_ = conn.Close()
				closeTargets()
				return nil, fmt.Errorf("node %s: %w", node.Name, err)
			}
		}
		architecture, _ := nodeArtifactArchitecture(gen)
		candidate := kubernetesUpgradeCandidate(targetVersion, node.Name, runID)
		inspected = append(inspected, kubernetesUpgradeTarget{node: node, conn: conn, machineID: status.MachineId, generation: generationID, source: sourceVersion, candidate: candidate, architecture: architecture, activeOperationID: activeOperation, position: position, unresolved: unresolved})
	}
	if !topology.ExternalControlPlane && !slices.ContainsFunc(inspected, func(target kubernetesUpgradeTarget) bool { return target.node.SystemRole == inventory.RoleControlPlane }) {
		closeTargets()
		return nil, fmt.Errorf("no control plane in this cluster has joined, so there is nothing to upgrade; run 'katlctl cluster bootstrap --config %s' first", config)
	}
	for _, node := range unjoined {
		if _, err := fmt.Fprintf(stderr, "kubernetes upgrade node=%s is not joined; join it with 'katlctl node join %s --config %s' after the upgrade\n", node.Name, node.Name, config); err != nil {
			closeTargets()
			return nil, err
		}
	}
	baseVersion := ""
	controlPlaneAtTarget := false
	pendingControlPlanes := false
	var workersAtTarget []string
	for _, target := range inspected {
		if target.source == targetVersion {
			if target.node.SystemRole == inventory.RoleControlPlane {
				controlPlaneAtTarget = true
			} else {
				workersAtTarget = append(workersAtTarget, target.node.Name)
			}
			continue
		}
		if baseVersion == "" {
			baseVersion = target.source
		} else if target.source != baseVersion {
			closeTargets()
			return nil, fmt.Errorf("node %s runs Kubernetes %s while the pending rollout source is %s", target.node.Name, target.source, baseVersion)
		}
		if target.node.SystemRole == inventory.RoleControlPlane {
			pendingControlPlanes = true
		}
	}
	if len(workersAtTarget) > 0 && pendingControlPlanes {
		if err := kubernetesrelease.CheckKubeletSkew(targetVersion, baseVersion); err != nil {
			closeTargets()
			worker := "NODE"
			if len(workersAtTarget) == 1 {
				worker = workersAtTarget[0]
			}
			return nil, fmt.Errorf("a worker already runs %s while a control plane is still pending at %s; remove each such worker (%s) with 'katlctl node wipe %s --config %s --kubeconfig KUBECONFIG', set spec.kubernetes.version to %s, install and join it again, then set %s and rerun 'katlctl kubernetes upgrade'", targetVersion, baseVersion, strings.Join(workersAtTarget, ", "), worker, config, baseVersion, targetVersion)
		}
	}
	applySelected := controlPlaneAtTarget
	for i := range inspected {
		target := &inspected[i]
		if target.source == targetVersion {
			continue
		}
		target.upgradeRole = "worker"
		if target.node.SystemRole == inventory.RoleControlPlane {
			target.upgradeRole = "control-plane"
			if !applySelected {
				target.upgradeRole = "apply"
				applySelected = true
			}
		}
	}
	return inspected, nil
}

func kubernetesUpgradeBody(target kubernetesUpgradeTarget, image reference.Named, desiredVersion string, localArtifact *kubernetesUpgradeArtifact) *agentapi.KubernetesSysextUpdateOperationRequest {
	body := &agentapi.KubernetesSysextUpdateOperationRequest{
		TargetPayloadVersion: desiredVersion, CandidateGenerationId: target.candidate,
		UpgradeRole: target.upgradeRole, SourcePayloadVersion: target.source,
		PreparedOperationId: target.preparedOperationID,
	}
	if image != nil {
		body.KubernetesBundleSource = payloadbundle.Source(image)
		body.KubernetesBundleRef = image.String()
	}
	if localArtifact != nil {
		body.KubernetesBundleSource = ""
		body.KubernetesBundleRef = ""
		body.TargetSysextPath = kubernetesUpgradeArtifactLogicalPath(kubernetesUpgradeArtifactLocalRef(localArtifact.SHA256))
		body.TargetSysextSha256 = localArtifact.SHA256
		body.TargetSysextSizeBytes = localArtifact.SizeBytes
	}
	return body
}

func readKubernetesUpgradeArtifact(path string) (kubernetesUpgradeArtifact, error) {
	absolute, err := filepath.Abs(strings.TrimSpace(path))
	if err != nil {
		return kubernetesUpgradeArtifact{}, fmt.Errorf("resolve path: %w", err)
	}
	meta, err := artifact.ReadLocal(absolute + ".json")
	if err != nil {
		return kubernetesUpgradeArtifact{}, err
	}
	if meta.Name != sysextcatalog.KubernetesName || meta.Kind != artifact.ArtifactSysext || meta.Format != "sysext" {
		return kubernetesUpgradeArtifact{}, fmt.Errorf("metadata does not describe a Kubernetes sysext")
	}
	if err := meta.VerifyFile(absolute); err != nil {
		return kubernetesUpgradeArtifact{}, err
	}
	entry, err := sysextcatalog.EntryFromLocalMeta(meta)
	if err != nil {
		return kubernetesUpgradeArtifact{}, err
	}
	if err := sysextcatalog.ValidateForRuntime(entry, sysextcatalog.Runtime{Interface: "katl-runtime-1", Architecture: meta.Architecture}); err != nil {
		return kubernetesUpgradeArtifact{}, err
	}
	return kubernetesUpgradeArtifact{
		Path: absolute, PayloadVersion: meta.PayloadVersion, Architecture: meta.Architecture,
		SHA256: meta.SHA256, SizeBytes: uint64(meta.SizeBytes),
	}, nil
}

func kubernetesUpgradeArtifactLocalRef(digest string) string {
	return "kubernetes-upgrade/uploads/" + digest + ".raw"
}

func kubernetesUpgradeArtifactLogicalPath(localRef string) string {
	return filepath.ToSlash(filepath.Join("/var/lib/katl/artifacts", localRef))
}

func stageKubernetesUpgradeArtifact(ctx context.Context, client agentapi.KatlcAgentClient, target kubernetesUpgradeTarget, local kubernetesUpgradeArtifact, node string, stderr io.Writer) (string, error) {
	return stageLocalUpgradeArtifact(ctx, client, localArtifactUpload{
		Path: local.Path, Label: "Kubernetes", Version: local.PayloadVersion,
		Kind: "StageKubernetesUpgradeArtifactRequest", Actor: "katlctl kubernetes upgrade",
		MachineID: target.machineID, EnrollmentID: target.node.EnrollmentID, InventoryNodeName: target.node.Name, CurrentGenerationID: target.generation,
		SHA256: local.SHA256, SizeBytes: local.SizeBytes,
		LocalRef: kubernetesUpgradeArtifactLocalRef(local.SHA256), Node: node,
	}, stderr)
}

func kubernetesUpgradeCandidate(version, node, runID string) string {
	version = strings.NewReplacer("v", "", ".", "-").Replace(strings.TrimSpace(version))
	return "kubernetes-" + version + "-" + node + "-" + runID
}

func writeKubernetesUpgradeReport(stdout io.Writer, output string, report kubernetesUpgradeReport) error {
	if output == "text" {
		for _, entry := range report.Etcd {
			fmt.Fprintf(stdout, "etcd %s: %s -> %s (image changes: %t)\n", entry.Node, entry.Evidence.SourceImage, entry.Evidence.TargetImage, entry.Evidence.ImageChanges)
		}
		action := "Kubernetes upgrade"
		if report.Plan {
			action = "Kubernetes upgrade plan"
		}
		fmt.Fprintf(stdout, "%s: %s -> %s\n", action, report.SourceVersion, report.TargetVersion)
		w := newTable(stdout)
		w.row("NODE", "ROLE", "RESULT", "PHASE")
		for _, node := range report.Nodes {
			phase := node.Phase
			if phase == "" {
				phase = "-"
			}
			w.row(node.Name, node.Role, node.Result, phase)
		}
		if err := w.flush(); err != nil {
			return err
		}
		for _, node := range report.Nodes {
			if !node.RecoveryRequired {
				continue
			}
			if node.RecoveryOperation == "" {
				fmt.Fprintf(stdout, "%s: recoveryRequired=true\n", node.Name)
			} else {
				fmt.Fprintf(stdout, "%s: recoveryRequired=true operation=%s\n", node.Name, node.RecoveryOperation)
			}
			if observed := node.Etcd.GetAfter(); observed != nil {
				fmt.Fprintf(stdout, "etcd cluster=%s local-member=%s leader=%s committed-index=%d\n", observed.ClusterId, observed.LocalMemberId, observed.LeaderId, observed.BarrierIndex)
				for _, member := range observed.Members {
					fmt.Fprintf(stdout, "  %s member=%s healthy=%t server=%s cluster=%s storage=%s applied=%d %s\n", member.Name, member.Id, member.Healthy, member.Version, member.ClusterVersion, member.StorageVersion, member.AppliedIndex, member.Error)
				}
			}
		}
		for _, node := range report.Nodes {
			if retained := node.Etcd.GetRetainedSnapshots(); len(retained) > 0 {
				fmt.Fprintf(stdout, "Retained etcd snapshots on %s: %s\n", node.Name, strings.Join(retained, ", "))
			}
		}
		if report.RecoveryRequired {
			for _, entry := range report.Etcd {
				if snapshot := entry.Evidence.GetSnapshot(); snapshot != nil {
					fmt.Fprintf(stdout, "Snapshot on %s: %s revision=%d sha256=%s\n", entry.Node, snapshot.Path, snapshot.Revision, snapshot.Sha256)
				}
			}
		}
		if report.NextAction != "" {
			_, err := fmt.Fprintf(stdout, "Next action: %s\n", report.NextAction)
			return err
		}
		return nil
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	_, err = stdout.Write(append(data, '\n'))
	return err
}
