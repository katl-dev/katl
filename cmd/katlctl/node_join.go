package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/cluster"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlc/transport"
	"github.com/katl-dev/katl/internal/retry"
	"github.com/spf13/cobra"
)

const joinCoordinatorTimeout = 5 * time.Minute

type nodeJoinOptions struct {
	bootstrapKubeconfig                   string
	configPath, node, coordinator, output string
	timeout                               time.Duration
}

func newNodeJoinCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	opts := nodeJoinOptions{timeout: 15 * time.Minute, output: "text"}
	cmd := &cobra.Command{
		Use: "join NODE", Short: "Join an installed node to an existing Kubernetes cluster",
		Long: `Join one installed KatlOS node using the complete ClusterConfig. The node's
configured role determines whether it joins as a worker or control plane.
Install the node with this config before joining it. A new join waits for an
existing control plane to recover, within the command timeout.

Repeating a completed join is a no-op. An interrupted join resumes its generation
health checks, rebooting only if the joined generation still needs a trial boot.
Use 'katlctl cluster bootstrap' to create the first control plane, and
'katlctl cluster apply' for configuration changes.

External workers use spec.kubernetes.external and
--bootstrap-kubeconfig FILE instead of a Katl coordinator. The file must contain
one CA-pinned cluster and a restricted bootstrap token, with a server matching
the configured external endpoint. The external cluster owns CSR approval and
networking. Never supply an administrator kubeconfig.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			if err := selectHostNode(command, &opts.node, args); err != nil {
				return err
			}
			return runNodeJoin(ctx, opts, stdout, stderr)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.configPath, "config", "", "complete ClusterConfig YAML or Katl config bundle")
	f.StringVar(&opts.node, "node", "", "node name (alternative to NODE)")
	f.StringVar(&opts.coordinator, "coordinator", "", "existing control plane to coordinate the join (default: automatic)")
	f.StringVar(&opts.bootstrapKubeconfig, "bootstrap-kubeconfig", "", "external worker: CA-pinned kubeconfig containing a restricted bootstrap token")
	f.DurationVar(&opts.timeout, "timeout", opts.timeout, "time to wait for the join and node health")
	addOutputFlag(cmd, &opts.output, opts.output, "text", "json")
	return cmd
}

func runNodeJoin(ctx context.Context, opts nodeJoinOptions, stdout, stderr io.Writer) error {
	if strings.TrimSpace(opts.node) == "" {
		return fmt.Errorf("NODE is required; use 'katlctl node join NODE --config cluster.yaml'")
	}
	if strings.TrimSpace(opts.configPath) == "" {
		return fmt.Errorf("--config is required")
	}
	if err := validateHostOutput(opts.output); err != nil {
		return err
	}
	if opts.timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	refreshed, err := refreshConfiguredManagement(ctx, opts.configPath, "", "", stderr, opts.node)
	if err != nil {
		return err
	}
	ctx = refreshed
	inv, err := kubeadmConfigInventory(ctx, kubeadmControlPlaneConfigOptions{configPath: opts.configPath})
	if err != nil {
		return err
	}
	selected, err := selectConfigNodes(inv.Nodes, []string{opts.node})
	if err != nil {
		return err
	}
	target := selected[0]
	if opts.bootstrapKubeconfig != "" && !inv.ExternalControlPlane {
		return fmt.Errorf("--bootstrap-kubeconfig requires spec.kubernetes.external in --config")
	}
	if inv.ExternalControlPlane {
		return runExternalNodeJoin(ctx, opts, inv, target, stdout, stderr)
	}
	if opts.coordinator == target.Name {
		return fmt.Errorf("node %s cannot coordinate its own join; choose an existing control plane", target.Name)
	}
	plan, err := planNodeJoin(ctx, opts, target, inventory.HostPort{}, stderr)
	if err != nil {
		return err
	}
	result := "unchanged"
	switch plan.action {
	case joinFinish:
		if err := finishNodeJoin(ctx, opts.configPath, target, plan.enrollment != nil, plan.enrollment.GetOperationId(), stderr); err != nil {
			return err
		}
		result = "joined"
	case joinSubmit:
		var joined cluster.Result
		ctx, joined, err = submitNodeJoin(ctx, opts, inv, target, stderr)
		if err != nil {
			return err
		}
		if err := finishNodeJoin(ctx, opts.configPath, target, plan.enrollment != nil, joinOperationID(joined, target.Name), stderr); err != nil {
			return err
		}
		result = "joined"
	}
	return writeNodeJoinResult(stdout, opts.output, target.Name, result, plan.enrollment.GetState() == "none" && result == "unchanged")
}

// submitNodeJoin joins target through a ready coordinator. A
// coordinator that stops answering before it has handed out join material is
// waited for again, because the target has not been asked to join yet. It
// returns the context carrying the cluster's management credentials.
func submitNodeJoin(ctx context.Context, opts nodeJoinOptions, inv inventory.Inventory, target inventory.Node, stderr io.Writer) (context.Context, cluster.Result, error) {
	backoff := retry.NewBackoff(250*time.Millisecond, 5*time.Second)
	reported := false
	for {
		coordinator, err := joinCoordinator(ctx, opts, inv, stderr)
		if err != nil {
			return ctx, cluster.Result{}, err
		}
		participants := []string{coordinator.Name, target.Name}
		configuration, err := loadNodeConfiguration(ctx, opts.configPath, configbundle.PlanningInputs{Nodes: participants}, newExtensionAdmitter(ctx, stderr, nil))
		if err != nil {
			return ctx, cluster.Result{}, err
		}
		planned := configuration.Inventory
		planned.Nodes, err = selectConfigNodes(planned.Nodes, participants)
		if err != nil {
			return ctx, cluster.Result{}, err
		}
		// Desired configuration owns planning inputs; observed installations own
		// the addresses and instance identities used for this operation.
		for index := range planned.Nodes {
			observed := target
			if planned.Nodes[index].Name == coordinator.Name {
				observed = coordinator
			}
			planned.Nodes[index].Address = observed.Address
			planned.Nodes[index].EnrollmentID = observed.EnrollmentID
			planned.Nodes[index].MachineID = observed.MachineID
		}
		clusterCtx, err := managementContextForCluster(ctx, opts.configPath, "", "")
		if err != nil {
			return ctx, cluster.Result{}, err
		}
		deps := agentBootstrapDependencies(configuration.ClusterName)
		deps.Actor = "katlctl node join"
		deps.Progress = func(progress cluster.AgentBootstrapProgress) {
			if progress.Node == target.Name && progress.Phase != "" {
				_, _ = fmt.Fprintf(stderr, "node join node=%s step=%s status=running\n", target.Name, progress.Phase)
			}
		}
		_, _ = fmt.Fprintf(stderr, "node join node=%s coordinator=%s status=started\n", target.Name, coordinator.Name)
		joined, err := runAgentNodeJoin(clusterCtx, cluster.Request{Inventory: planned, ClusterName: configuration.ClusterName, InitNode: coordinator.Name}, target.Name, deps)
		if err == nil {
			return clusterCtx, joined, nil
		}
		// Only a coordinator that stopped answering is waited for; a target that
		// fails the same way stops the join, naming the target.
		failed, notSubmitted := cluster.JoinNotSubmittedAt(err)
		if !notSubmitted || failed != coordinator.Name || !transport.ManagementNotAnswering(err) || retry.ContextError(ctx) != nil {
			return clusterCtx, joined, fmt.Errorf("join %s: %w; inspect 'katlctl node status %s --config %s' and retry node join", target.Name, err, target.Name, opts.configPath)
		}
		if !reported {
			_, _ = fmt.Fprintf(stderr, "node join node=%s coordinator=%s status=waiting reason=%s\n", target.Name, coordinator.Name, coordinatorNotAnswering)
			reported = true
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff.Next()):
		}
	}
}

func joinOperationID(result cluster.Result, node string) string {
	for _, phase := range result.Phases {
		if phase.Node == node && phase.OperationID != "" {
			return phase.OperationID
		}
	}
	return ""
}

func writeNodeJoinResult(stdout io.Writer, output, node, result string, healthOnly bool) error {
	if output == "json" {
		report := struct {
			Node     string `json:"node"`
			Result   string `json:"result"`
			Verified string `json:"verified,omitempty"`
		}{Node: node, Result: result}
		if healthOnly {
			report.Verified = "health-only"
		}
		return json.NewEncoder(stdout).Encode(report)
	}
	if result == "joined" {
		_, err := fmt.Fprintf(stdout, "%s joined Kubernetes\n", node)
		return err
	}
	_, err := fmt.Fprintf(stdout, "%s is already joined\n", node)
	if err == nil && healthOnly {
		_, err = fmt.Fprintln(stdout, "no join record was found on this installation; confirmed from Kubernetes health only")
	}
	return err
}

type nodeJoinAction int

const (
	joinUnchanged nodeJoinAction = iota
	joinFinish
	joinSubmit
)

type nodeJoinPlan struct {
	action     nodeJoinAction
	enrollment *agentapi.Enrollment
}

func planNodeJoin(ctx context.Context, opts nodeJoinOptions, node inventory.Node, externalEndpoint inventory.HostPort, progress io.Writer) (nodeJoinPlan, error) {
	external := !externalEndpoint.IsZero()
	var observed joinNodeState
	waited := false
	for {
		var err error
		observed, err = readJoinNode(ctx, opts.configPath, node)
		if err != nil {
			return nodeJoinPlan{}, err
		}
		if waited && observed.enrollment == nil {
			return nodeJoinPlan{}, fmt.Errorf("node %s stopped reporting join enrollment; inspect 'katlctl node status %s --config %s' before retrying", node.Name, node.Name, opts.configPath)
		}
		if observed.enrollment.GetState() != "in-progress" {
			break
		}
		if err := waitForNodeJoin(ctx, opts.configPath, node, observed.enrollment.GetOperationId(), progress); err != nil {
			return nodeJoinPlan{}, err
		}
		waited = true
	}

	status, current, enrollment := observed.status, observed.current, observed.enrollment
	// An active join can still be writing the files that Kubernetes status
	// uses to infer node role. Validate the observed role once it settles.
	if err := validateClusterNodeLifecycle(node, status); err != nil {
		return nodeJoinPlan{}, err
	}
	if external {
		if reported, err := inventory.DecodeHostPort(status.GetKubernetes().GetExternalEndpoint()); err != nil || !reported.Equal(externalEndpoint) {
			return nodeJoinPlan{}, fmt.Errorf("node %s is not provisioned for external endpoint %s; inspect its installed configuration before joining", node.Name, externalEndpoint)
		}
	}

	plan := nodeJoinPlan{enrollment: enrollment}
	configured := status.GetKubernetes().GetState() != "not-configured"
	healthy := current.GetCommitState() == generation.CommitStateCommitted && current.GetHealthState() == generation.HealthStateHealthy
	legacyCandidate := enrollment == nil && isClusterJoinCandidate(current.GetGenerationId())
	var pendingCandidate string
	pending := false
	if enrollment == nil {
		legacyPending, err := legacyPendingNodeJoin(ctx, opts.configPath, node, current)
		if err != nil {
			return nodeJoinPlan{}, err
		}
		if legacyCandidate && !healthy && (!external || status.GetKubernetes().GetState() == "ready") {
			plan.action = joinFinish
			return plan, nil
		}
		pending = legacyPending != nil
		pendingCandidate = legacyPending.GetCandidateGenerationId()
		if !configured || pending {
			plan.action = joinSubmit
		}
	} else {
		switch enrollment.GetState() {
		case "enrolled":
			if enrollment.GetOperationId() == "" {
				return nodeJoinPlan{}, fmt.Errorf("node %s reported enrollment without a join receipt ID", node.Name)
			}
			if !healthy && current.GetGenerationId() == enrollment.GetCandidateGenerationId() && isClusterJoinCandidate(current.GetGenerationId()) {
				plan.action = joinFinish
				return plan, nil
			}
		case "resumable":
			plan.action, pending = joinSubmit, true
			pendingCandidate = enrollment.GetCandidateGenerationId()
		case "interrupted":
			plan.action = joinSubmit
		case "none":
			if !configured {
				plan.action = joinSubmit
			}
		default:
			return nodeJoinPlan{}, fmt.Errorf("node %s reported unknown join enrollment state %q", node.Name, enrollment.GetState())
		}
	}

	if plan.action == joinUnchanged {
		return plan, validateJoinedNode(opts.configPath, node, status, current)
	}
	if !pending && !healthy && !(external && legacyCandidate) {
		return nodeJoinPlan{}, fmt.Errorf("node %s must have a healthy committed generation before joining; inspect 'katlctl node status %s --config %s'", node.Name, node.Name, opts.configPath)
	}
	if external && opts.bootstrapKubeconfig == "" && !pending && enrollment.GetState() != "interrupted" {
		return nodeJoinPlan{}, fmt.Errorf("external worker join requires --bootstrap-kubeconfig FILE containing a CA-pinned, restricted bootstrap token; do not use an administrator kubeconfig")
	}
	if next := status.GetBootTargetGenerationId(); next != "" && next != status.GetCurrentGenerationId() && next != pendingCandidate {
		return nodeJoinPlan{}, fmt.Errorf("node %s has configuration staged for next boot; reboot it before joining", node.Name)
	}
	return plan, nil
}

func waitForNodeJoin(ctx context.Context, configPath string, node inventory.Node, operationID string, progress io.Writer) error {
	if operationID == "" {
		return fmt.Errorf("node %s reported a join in progress without an operation ID", node.Name)
	}
	ctx, err := managementContextForNode(ctx, configPath, node.Name)
	if err != nil {
		return err
	}
	conn, err := dialKatlcAgent(ctx, node.ManagementEndpoint().String())
	if err != nil {
		return err
	}
	defer conn.Close()

	request := &agentapi.GetOperationRequest{OperationId: operationID}
	current, err := conn.Client.GetOperation(ctx, request)
	if err != nil {
		return fmt.Errorf("read %s join operation %s: %w", node.Name, operationID, err)
	}
	_, _ = fmt.Fprintf(progress, "node join node=%s operation=%s status=waiting\n", node.Name, operationID)
	_, err = followOperation(ctx, conn.Client, request, current, progress)
	return err
}

// Older agents only expose their join receipts through ListOperations.
func legacyPendingNodeJoin(ctx context.Context, configPath string, node inventory.Node, current *agentapi.Generation) (*agentapi.OperationStatus, error) {
	ctx, err := managementContextForNode(ctx, configPath, node.Name)
	if err != nil {
		return nil, err
	}
	conn, err := dialKatlcAgent(ctx, node.ManagementEndpoint().String())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	operations, err := conn.Client.ListOperations(ctx, &agentapi.ListOperationsRequest{Limit: 100})
	if err != nil {
		return nil, fmt.Errorf("inspect %s join completion: %w", node.Name, err)
	}
	kind := "bootstrap-join-worker"
	if node.SystemRole == inventory.RoleControlPlane {
		kind = "bootstrap-join-control-plane"
	}
	// A Ready kubelet does not prove its generation was promoted. Follow the
	// latest receipt for this source or candidate before declaring a join complete.
	for _, op := range operations.GetOperations() {
		if op.GetOperationKind() != kind || (op.GetPreviousGenerationId() != current.GetGenerationId() && op.GetCandidateGenerationId() != current.GetGenerationId()) {
			continue
		}
		if op.GetTerminal() && op.GetResult() == operation.ResultSucceeded {
			return nil, nil
		}
		if !op.GetTerminal() || op.GetRecoveryRequired() {
			return op, nil
		}
	}
	return nil, nil
}

func validateJoinedNode(configPath string, node inventory.Node, status *agentapi.NodeStatus, current *agentapi.Generation) error {
	// Managed bootstrap permits a pre-CNI baseline; external enrollment requires
	// the full Node Ready contract before it is reported healthy.
	recovery := nodeUpgradeRecovery(status, nodeRecoveryRequirement{KubernetesConfigured: true, NodeReady: status.GetKubernetes().GetExternalEndpoint() != ""})
	if current.GetCommitState() != generation.CommitStateCommitted || current.GetHealthState() != generation.HealthStateHealthy || !recovery.Ready {
		return fmt.Errorf("node %s is already configured but is not healthy (%s); inspect 'katlctl node status %s --config %s' before retrying", node.Name, firstNonEmpty(recovery.Reason, recovery.State), node.Name, configPath)
	}
	return nil
}

type joinNodeState struct {
	status     *agentapi.NodeStatus
	current    *agentapi.Generation
	enrollment *agentapi.Enrollment
}

func readJoinNode(ctx context.Context, configPath string, node inventory.Node) (joinNodeState, error) {
	ctx, err := managementContextForNode(ctx, configPath, node.Name)
	if err != nil {
		return joinNodeState{}, err
	}
	conn, err := dialKatlcAgent(ctx, node.ManagementEndpoint().String())
	if err != nil {
		return joinNodeState{}, fmt.Errorf("connect %s: %w", node.Name, err)
	}
	defer conn.Close()
	status, current, _, err := readHostState(ctx, conn.Client, node.Name)
	if err != nil {
		return joinNodeState{}, err
	}
	if err := verifyPlannedStatus(managementTarget{nodeName: node.Name, endpoint: node.ManagementEndpoint(), enrollmentID: node.EnrollmentID, machineID: node.MachineID}, status); err != nil {
		return joinNodeState{}, err
	}
	return joinNodeState{status: status, current: current, enrollment: status.GetKubernetes().GetEnrollment()}, nil
}

func joinCoordinator(ctx context.Context, opts nodeJoinOptions, inv inventory.Inventory, stderr io.Writer) (inventory.Node, error) {
	var candidates []string
	for _, node := range inv.Nodes {
		if node.Name != opts.node && node.SystemRole == inventory.RoleControlPlane && (opts.coordinator == "" || node.Name == opts.coordinator) {
			candidates = append(candidates, node.Name)
		}
	}
	if len(candidates) == 0 {
		if opts.coordinator != "" {
			return inventory.Node{}, fmt.Errorf("--coordinator %q is not a control plane in --config; choose an existing control plane from the configuration", opts.coordinator)
		}
		return inventory.Node{}, fmt.Errorf("no other control plane is configured to coordinate the join; use the complete ClusterConfig for the existing cluster")
	}

	ctx, cancel := context.WithTimeout(ctx, joinCoordinatorTimeout)
	defer cancel()
	backoff := retry.NewBackoff(250*time.Millisecond, 5*time.Second)
	reasons := make(map[string]string, len(candidates))
	coordinator, err := retry.Await(ctx, &backoff, func(ctx context.Context) (inventory.Node, bool, error) {
		waiting := false
		for _, name := range candidates {
			node, reason, recovering := observeJoinCoordinator(ctx, opts.configPath, name, stderr)
			if err := retry.ContextError(ctx); err != nil {
				return inventory.Node{}, false, err
			}
			if reason == "" {
				return node, true, nil
			}
			if recovering && reason != reasons[name] {
				_, _ = fmt.Fprintf(stderr, "node join node=%s coordinator=%s status=waiting reason=%s\n", opts.node, name, reason)
			}
			reasons[name] = reason
			waiting = waiting || recovering
		}
		return inventory.Node{}, !waiting, nil
	}, nil)
	if coordinator.Name != "" {
		return coordinator, nil
	}

	var failures, checks []string
	for _, name := range candidates {
		reason := firstNonEmpty(reasons[name], "readiness was not checked")
		failures = append(failures, name+": "+reason)
		checks = append(checks, fmt.Sprintf("'katlctl node status %s --config %s'", name, opts.configPath))
	}
	message := fmt.Sprintf("no ready control plane can coordinate the join: %s; check %s and retry node join, or pass --coordinator to select another existing control plane", strings.Join(failures, "; "), strings.Join(checks, ", "))
	if errors.Is(err, context.DeadlineExceeded) {
		return inventory.Node{}, fmt.Errorf("timed out waiting for a join coordinator: %w; %s", err, message)
	}
	if err != nil {
		return inventory.Node{}, fmt.Errorf("waiting for a join coordinator: %w; %s", err, message)
	}
	return inventory.Node{}, errors.New(message)
}

// coordinatorNotAnswering is why a join waits for a coordinator that is shutting
// down, powered off or restarting its agent.
const coordinatorNotAnswering = "its management endpoint is not responding"

// coordinatorFailure explains a failed observation of a coordinator. Only a
// node that did not answer is waited for; a credential or authority failure
// stays terminal with its remedy.
func coordinatorFailure(err error) (string, bool) {
	if transport.ManagementNotAnswering(err) {
		return coordinatorNotAnswering, true
	}
	return err.Error(), false
}

func observeJoinCoordinator(ctx context.Context, configPath, name string, stderr io.Writer) (inventory.Node, string, bool) {
	observed, err := refreshConfiguredManagement(ctx, configPath, "", "", stderr, name)
	if err != nil {
		reason, recovering := coordinatorFailure(err)
		return inventory.Node{}, reason, recovering
	}
	refreshed, err := kubeadmConfigInventory(observed, kubeadmControlPlaneConfigOptions{configPath: configPath})
	if err != nil {
		return inventory.Node{}, err.Error(), false
	}
	index := slices.IndexFunc(refreshed.Nodes, func(candidate inventory.Node) bool { return candidate.Name == name })
	if index < 0 || refreshed.Nodes[index].SystemRole != inventory.RoleControlPlane {
		return inventory.Node{}, "no longer configured as a control plane; check the complete ClusterConfig", false
	}
	node := refreshed.Nodes[index]
	nodeState, err := readJoinNode(observed, configPath, node)
	if err != nil {
		reason, recovering := coordinatorFailure(err)
		return inventory.Node{}, reason, recovering
	}
	status, current := nodeState.status, nodeState.current
	if err := validateClusterNodeLifecycle(node, status); err != nil {
		return inventory.Node{}, err.Error(), false
	}
	recovery := nodeUpgradeRecovery(status, nodeRecoveryRequirement{KubernetesConfigured: true})
	if !recovery.Ready {
		if recovery.State == "not-configured" {
			return inventory.Node{}, "Kubernetes is not configured on this control plane", false
		}
		return inventory.Node{}, recovery.Reason, true
	}
	if current.GetCommitState() != generation.CommitStateCommitted || current.GetHealthState() != generation.HealthStateHealthy {
		return inventory.Node{}, fmt.Sprintf("generation %s commit state=%s health state=%s; need a committed, healthy generation",
			firstNonEmpty(current.GetGenerationId(), "unknown"), firstNonEmpty(current.GetCommitState(), "unknown"), firstNonEmpty(current.GetHealthState(), "unknown")), true
	}
	return node, "", false
}

func finishNodeJoin(ctx context.Context, configPath string, node inventory.Node, requireReceipt bool, operationID string, progress io.Writer) error {
	observed, err := readJoinNode(ctx, configPath, node)
	if err != nil {
		return err
	}
	status, current, enrollment := observed.status, observed.current, observed.enrollment
	if requireReceipt || enrollment != nil {
		if operationID == "" || enrollment.GetState() != "enrolled" || enrollment.GetOperationId() != operationID {
			return fmt.Errorf("node %s did not report a succeeded join receipt for operation %q; inspect 'katlctl node status %s --config %s' before retrying", node.Name, operationID, node.Name, configPath)
		}
	}
	ctx, err = managementContextForNode(ctx, configPath, node.Name)
	if err != nil {
		return err
	}
	endpoint := node.ManagementEndpoint().String()
	requirement := nodeRecoveryRequirement{KubernetesConfigured: true}
	if enrollment != nil {
		requirement.NodeReady = status.GetKubernetes().GetExternalEndpoint() != ""
	}
	if current.GetCommitState() == generation.CommitStateCommitted && current.GetHealthState() == generation.HealthStateHealthy {
		conn, _, err := waitNodeKubernetesRecovery(ctx, node.Name, endpoint, requirement, "node join node="+node.Name, progress)
		if err != nil {
			return err
		}
		return conn.Close()
	}
	if !isClusterJoinCandidate(current.GetGenerationId()) || current.GetHealthState() == generation.HealthStateUnhealthy ||
		(enrollment != nil && current.GetGenerationId() != enrollment.GetCandidateGenerationId()) {
		return fmt.Errorf("node %s did not reach a healthy joined generation; inspect 'katlctl node status %s --config %s' before retrying", node.Name, node.Name, configPath)
	}
	previousStart := status.GetAgentStartId()
	if previousStart == "" {
		return fmt.Errorf("node %s did not report its current start identity", node.Name)
	}
	conn, err := dialKatlcAgent(ctx, endpoint)
	if err != nil {
		return err
	}
	// An uncommitted joined generation must finish its trial boot for promotion.
	_, err = requestNodeReboot(ctx, conn.Client, "katlctl node join", status, current.GetGenerationId())
	_ = conn.Close()
	if err != nil {
		return fmt.Errorf("reboot joined node %s: %w", node.Name, err)
	}
	_, _ = fmt.Fprintf(progress, "node join node=%s step=reboot status=scheduled\n", node.Name)
	verified, _, err := waitNodeBootHealth(ctx, bootWaitTarget{nodeName: node.Name, endpoints: []string{endpoint}, flags: " --config " + configPath}, previousStart, current.GetGenerationId(), requirement, "node join node="+node.Name, progress)
	if err != nil {
		return err
	}
	_ = verified.Close()
	return nil
}

func isClusterJoinCandidate(id string) bool {
	return strings.HasPrefix(id, "bootstrap-join-") && strings.HasSuffix(id, "-candidate")
}
