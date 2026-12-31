package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
	"github.com/katl-dev/katl/internal/retry"
)

// A rollout keeps no record of its own. Every run derives each node's position
// from what the node's agent and the cluster report, so a rerun after a failure
// or an interrupt continues from what actually happened.
type rolloutPosition int

const (
	// rolloutPending runs the source version. Preparing it again is safe.
	rolloutPending rolloutPosition = iota
	// rolloutSubmitted still has an upgrade running on its agent.
	rolloutSubmitted
	// rolloutUnchecked is a control plane on the target version whose etcd and
	// endpoint checks this run has not passed.
	rolloutUnchecked
	// rolloutChecked needs nothing more from the rollout.
	rolloutChecked
)

func rolloutPositionOf(role inventory.SystemRole, version, targetVersion, activeUpgrade string) rolloutPosition {
	switch {
	// An agent promotes the target version before its operation is terminal,
	// so an active upgrade outranks the version.
	case activeUpgrade != "":
		return rolloutSubmitted
	case version != targetVersion:
		return rolloutPending
	case role == inventory.RoleControlPlane:
		return rolloutUnchecked
	default:
		return rolloutChecked
	}
}

// activeKubernetesUpgrade returns the ID of the upgrade the agent is running.
func activeKubernetesUpgrade(ctx context.Context, client agentapi.KatlcAgentClient, status *agentapi.NodeStatus) (string, error) {
	for _, id := range status.GetActiveOperationIds() {
		operationStatus, err := client.GetOperation(ctx, &agentapi.GetOperationRequest{OperationId: id})
		if err != nil {
			return "", fmt.Errorf("read active operation %s: %w", id, err)
		}
		if operationStatus.GetOperationKind() == "kubeadm-upgrade" && !operationStatus.GetTerminal() {
			return id, nil
		}
	}
	return "", nil
}

// unresolvedKubernetesUpgrade returns the node's latest upgrade operation when
// it ended needing recovery. Only a later upgrade that succeeded supersedes it:
// one that failed without needing recovery changed nothing.
func unresolvedKubernetesUpgrade(ctx context.Context, client agentapi.KatlcAgentClient) (*agentapi.OperationStatus, error) {
	// The agent lists the most recently updated operations first.
	response, err := client.ListOperations(ctx, &agentapi.ListOperationsRequest{Limit: 100, IncludeDiagnostics: "normal"})
	if err != nil {
		return nil, fmt.Errorf("list operations: %w", err)
	}
	for _, status := range response.GetOperations() {
		if status.GetOperationKind() != "kubeadm-upgrade" {
			continue
		}
		if status.GetTerminal() && status.GetRecoveryRequired() {
			return status, nil
		}
		if status.GetResult() == operation.ResultSucceeded {
			break
		}
	}
	return nil, nil
}

// followUpgradeCommand follows an operation that a node is still running.
func followUpgradeCommand(clusterConfig, node, operationID string) string {
	return fmt.Sprintf("katlctl operations status %s --config %s --node %s --watch", operationID, clusterConfig, node)
}

// upgradeInterrupt is an interrupt of the command. It ends katlctl's wait and
// never an operation that a node has accepted, so it is not a recovery condition.
type upgradeInterrupt struct {
	node string
	// operationID is the accepted operation that keeps running.
	operationID string
	// unconfirmed is a request that the node may or may not have accepted.
	unconfirmed bool
}

func (i *upgradeInterrupt) Error() string {
	return "Kubernetes upgrade interrupted at node " + i.node
}

func (i *upgradeInterrupt) nextAction(clusterConfig string) string {
	switch {
	case i.operationID != "":
		return fmt.Sprintf("operation %s keeps running on node %s; follow it with '%s', then rerun the upgrade", i.operationID, i.node, followUpgradeCommand(clusterConfig, i.node, i.operationID))
	case i.unconfirmed:
		return fmt.Sprintf("node %s may have accepted an operation; check with 'katlctl operations list --active --config %s --node %s', then rerun the upgrade", i.node, clusterConfig, i.node)
	default:
		return "rerun the upgrade"
	}
}

// commandInterrupted reports whether the command's own context was canceled,
// which a per-node timeout does not do.
func commandInterrupted(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.Canceled)
}

// interrupt records an interrupt in place of the failure that it caused.
func (r *kubernetesUpgradeNodeReport) interrupt(clusterConfig string, interrupt *upgradeInterrupt) error {
	r.Result = "interrupted"
	r.NextAction = interrupt.nextAction(clusterConfig)
	return interrupt
}

// writeInterrupted writes the report of a rollout interrupted before it changed
// the interrupted node's version.
func (r *kubernetesUpgradeReport) writeInterrupted(stdout io.Writer, opts kubernetesUpgradeOptions, node workstation.TopologyNode, sourceVersion string, interrupt *upgradeInterrupt) error {
	entry := kubernetesUpgradeNodeReport{Name: node.Name, Role: string(node.SystemRole), SourceVersion: sourceVersion, TargetVersion: r.TargetVersion}
	err := entry.interrupt(opts.clusterConfig, interrupt)
	i := slices.IndexFunc(r.Nodes, func(existing kubernetesUpgradeNodeReport) bool { return existing.Name == node.Name })
	if i < 0 {
		r.Nodes = append(r.Nodes, entry)
	} else {
		r.Nodes[i] = entry
	}
	r.NextAction = entry.NextAction
	return errors.Join(err, writeKubernetesUpgradeReport(stdout, opts.output, *r))
}

// etcdRepairNextAction tells how to get past a failed control-plane check.
const etcdRepairNextAction = "repair the control plane's etcd member or API endpoint, then rerun the upgrade; to drop a member that cannot be repaired, find it with 'katlctl cluster etcd members', remove it with 'katlctl cluster etcd remove', and take its node out of the ClusterConfig"

// checkUpgradedControlPlane checks the node's etcd member and the cluster
// endpoint. No control plane counts as upgraded until it passes. With wait it
// observes until the checks pass or ctx ends, and otherwise once, for a caller
// that changes nothing.
func checkUpgradedControlPlane(ctx context.Context, client agentapi.KatlcAgentClient, endpoint, node string, wait bool, progress io.Writer) error {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return fmt.Errorf("cluster control-plane endpoint is not configured")
	}
	observe := func(ctx context.Context) error {
		if err := upgradedEtcdHealth(ctx, client, node); err != nil {
			return err
		}
		if err := dialKubernetesEndpoint(ctx, endpoint); err != nil {
			return fmt.Errorf("control-plane endpoint %s: %w", endpoint, err)
		}
		return nil
	}
	var err error
	if wait {
		err = awaitControlPlaneChecks(ctx, node, observe, progress)
	} else {
		err = observe(ctx)
	}
	if err != nil {
		return fmt.Errorf("control plane %s did not pass its checks: %w", node, err)
	}
	_, _ = fmt.Fprintf(progress, "kubernetes upgrade node=%s control-plane-ready endpoint=%s\n", node, endpoint)
	return nil
}

func awaitControlPlaneChecks(ctx context.Context, node string, observe func(context.Context) error, progress io.Writer) error {
	var last error
	backoff := retry.NewBackoff(kubernetesEndpointPollInterval, kubernetesEndpointPollInterval)
	_, err := retry.Await(ctx, &backoff, func(ctx context.Context) (struct{}, bool, error) {
		err := observe(ctx)
		if err != nil && (last == nil || last.Error() != err.Error()) {
			_, _ = fmt.Fprintf(progress, "kubernetes upgrade node=%s waiting: %v\n", node, err)
		}
		// A wait that ends mid-observation reports the last completed one.
		if ctx.Err() == nil {
			last = err
		}
		return struct{}{}, err == nil, nil
	}, nil)
	if err != nil {
		return errors.Join(last, err)
	}
	return nil
}

func upgradedEtcdHealth(ctx context.Context, client agentapi.KatlcAgentClient, node string) error {
	status, err := readEtcdStatus(ctx, node, client)
	if err != nil {
		return err
	}
	// The agent reports unreachable, lagging and alarmed members here.
	if status.GetObservationError() != "" {
		return fmt.Errorf("etcd: %s", status.GetObservationError())
	}
	observed := status.GetObservation()
	local := false
	for _, member := range observed.GetMembers() {
		if member.GetLearner() || !member.GetHealthy() {
			return fmt.Errorf("etcd member %s is not a healthy voter", member.GetName())
		}
		local = local || member.GetId() == observed.GetLocalMemberId()
	}
	if !local {
		return fmt.Errorf("node %s did not report direct evidence of its own etcd member; update the node agent if this persists", node)
	}
	return nil
}

// upgradeCordonAnnotation marks a cordon that a rollout set, so that a later
// run can restore it without touching a cordon that was already there. Its value
// is the rollout's target version: the mark can outlive the cordon, when the
// node is uncordoned by hand, and must not claim a cordon set afterwards.
const upgradeCordonAnnotation = "katl.dev/upgrade-cordon"

type nodeCordon struct {
	unschedulable bool
	// rollout is the target version of the rollout that marked the node.
	rollout string
}

// heldByOperator reports a cordon that the rollout must leave in place.
func (c nodeCordon) heldByOperator() bool { return c.unschedulable && c.rollout == "" }

// kubernetesRolloutCordon reads the node's scheduling state for the rollout to
// targetVersion. It removes another rollout's mark, leaving scheduling alone.
func kubernetesRolloutCordon(ctx context.Context, kubeconfig, node, targetVersion string, progress io.Writer) (nodeCordon, error) {
	result, err := operatorKubectlRunner.Run(ctx, []string{"kubectl", "--kubeconfig", filepath.Clean(kubeconfig), "get", "node", node, "-o", "json"})
	if err != nil {
		return nodeCordon{}, err
	}
	if result.ExitStatus != 0 {
		return nodeCordon{}, fmt.Errorf("kubectl get node failed: %s", inventory.Redact(strings.TrimSpace(result.Stderr)))
	}
	var object struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec *struct {
			Unschedulable bool `json:"unschedulable"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &object); err != nil || object.Spec == nil {
		return nodeCordon{}, fmt.Errorf("kubectl returned an invalid node scheduling state")
	}
	cordon := nodeCordon{unschedulable: object.Spec.Unschedulable}
	mark, marked := object.Metadata.Annotations[upgradeCordonAnnotation]
	switch {
	case !marked:
	case mark == targetVersion:
		cordon.rollout = mark
	default:
		if err := patchKubernetesNode(ctx, kubeconfig, node, "annotate", `{"metadata":{"annotations":{"`+upgradeCordonAnnotation+`":null}}}`); err != nil {
			return nodeCordon{}, err
		}
		if cordon.unschedulable {
			if _, err := fmt.Fprintf(progress, "kubernetes upgrade node=%s stays cordoned: removed the Katl mark from another upgrade\n", node); err != nil {
				return nodeCordon{}, err
			}
		}
	}
	return cordon, nil
}

// cordonKubernetesNode and uncordonKubernetesNode change the cordon and its
// mark in one API write, so that no interruption can leave one without the other.
func cordonKubernetesNode(ctx context.Context, kubeconfig, node, targetVersion string) error {
	value, err := json.Marshal(targetVersion)
	if err != nil {
		return err
	}
	return patchKubernetesNode(ctx, kubeconfig, node, "cordon", `{"metadata":{"annotations":{"`+upgradeCordonAnnotation+`":`+string(value)+`}},"spec":{"unschedulable":true}}`)
}

func uncordonKubernetesNode(ctx context.Context, kubeconfig, node string) error {
	return patchKubernetesNode(ctx, kubeconfig, node, "uncordon", `{"metadata":{"annotations":{"`+upgradeCordonAnnotation+`":null}},"spec":{"unschedulable":null}}`)
}

func patchKubernetesNode(ctx context.Context, kubeconfig, node, action, patch string) error {
	result, err := operatorKubectlRunner.Run(ctx, []string{"kubectl", "--kubeconfig", filepath.Clean(kubeconfig), "patch", "node", node, "--type=merge", "-p", patch})
	if err != nil {
		return err
	}
	if result.ExitStatus != 0 {
		return fmt.Errorf("kubectl %s failed: %s", action, inventory.Redact(strings.TrimSpace(result.Stderr)))
	}
	return nil
}

const cordonRestoreTimeout = 30 * time.Second

var cordonRestoreRetryDelay = time.Second

// restoreKubernetesNodeCordon runs even when the command has been interrupted,
// which is when a node would otherwise stay cordoned.
func restoreKubernetesNodeCordon(ctx context.Context, kubeconfig, node string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cordonRestoreTimeout)
	defer cancel()
	backoff := retry.NewBackoff(cordonRestoreRetryDelay, 5*cordonRestoreRetryDelay)
	// kubectl reports only an exit status, and repeating the patch is safe.
	return backoff.DoAttempts(ctx, 4, func(ctx context.Context) error {
		return uncordonKubernetesNode(ctx, kubeconfig, node)
	}, func(error) bool { return true })
}
