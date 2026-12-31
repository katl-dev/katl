package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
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

// checkUpgradedControlPlane waits for the node's etcd member and the cluster
// endpoint to be healthy. No control plane counts as upgraded until it passes.
func checkUpgradedControlPlane(ctx context.Context, client agentapi.KatlcAgentClient, endpoint, node string, progress io.Writer) error {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return fmt.Errorf("cluster control-plane endpoint is not configured")
	}
	var last error
	backoff := retry.NewBackoff(kubernetesEndpointPollInterval, kubernetesEndpointPollInterval)
	_, err := retry.Await(ctx, &backoff, func(ctx context.Context) (struct{}, bool, error) {
		err := upgradedEtcdHealth(ctx, client, node)
		if err == nil {
			if dialErr := dialKubernetesEndpoint(ctx, endpoint); dialErr != nil {
				err = fmt.Errorf("control-plane endpoint %s: %w", endpoint, dialErr)
			}
		}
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
		return fmt.Errorf("control plane %s did not pass its checks: %w", node, errors.Join(last, err))
	}
	_, _ = fmt.Fprintf(progress, "kubernetes upgrade node=%s control-plane-ready endpoint=%s\n", node, endpoint)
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
// run can restore it without touching a cordon that was already there.
const upgradeCordonAnnotation = "katl.dev/upgrade-cordon"

type nodeCordon struct {
	unschedulable bool
	marked        bool
}

// heldByOperator reports a cordon that the rollout must leave in place.
func (c nodeCordon) heldByOperator() bool { return c.unschedulable && !c.marked }

func kubernetesNodeCordon(ctx context.Context, kubeconfig, node string) (nodeCordon, error) {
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
	_, marked := object.Metadata.Annotations[upgradeCordonAnnotation]
	return nodeCordon{unschedulable: object.Spec.Unschedulable, marked: marked}, nil
}

// setKubernetesNodeCordon changes the cordon and its mark in one API write, so
// that no interruption can leave one without the other.
func setKubernetesNodeCordon(ctx context.Context, kubeconfig, node string, cordon bool) error {
	patch := `{"metadata":{"annotations":{"` + upgradeCordonAnnotation + `":null}},"spec":{"unschedulable":null}}`
	verb := "uncordon"
	if cordon {
		patch = `{"metadata":{"annotations":{"` + upgradeCordonAnnotation + `":"true"}},"spec":{"unschedulable":true}}`
		verb = "cordon"
	}
	result, err := operatorKubectlRunner.Run(ctx, []string{"kubectl", "--kubeconfig", filepath.Clean(kubeconfig), "patch", "node", node, "--type=merge", "-p", patch})
	if err != nil {
		return err
	}
	if result.ExitStatus != 0 {
		return fmt.Errorf("kubectl %s failed: %s", verb, inventory.Redact(strings.TrimSpace(result.Stderr)))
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
		return setKubernetesNodeCordon(ctx, kubeconfig, node, false)
	}, func(error) bool { return true })
}
