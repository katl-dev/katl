package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/cluster"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlc/transport"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
)

type etcdStatusClient interface {
	GetEtcdStatus(context.Context, *agentapi.GetEtcdStatusRequest, ...grpc.CallOption) (*agentapi.EtcdStatus, error)
}

type etcdOptions struct {
	configPath  string
	coordinator string
	output      string
}

type etcdRemoveOptions struct {
	etcdOptions
	targetNode string
	memberID   string
	timeout    time.Duration
}

type etcdRemovalPlan struct {
	Plan        inventory.Plan
	Coordinator inventory.PlannedNode
	Target      inventory.PlannedNode
	Status      *agentapi.EtcdStatus
	Member      *agentapi.EtcdMember
	AlreadyGone bool
}

func newEtcdCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{Use: "etcd", Short: "Inspect, back up, and maintain stacked etcd"}
	statusOpts := etcdOptions{output: "text"}
	members := &cobra.Command{
		Use:   "members",
		Short: "Show stacked etcd members, endpoint health, and database sizes",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return runEtcdMembers(ctx, statusOpts, stdout, stderr)
		},
	}
	members.Flags().StringVar(&statusOpts.configPath, "config", "", "ClusterConfig YAML or Katl config bundle")
	members.Flags().StringVar(&statusOpts.coordinator, "coordinator", "", "healthy control-plane node used for inspection")
	addOutputFlag(members, &statusOpts.output, "text", "text", "json")
	cmd.AddCommand(members)

	removeOpts := etcdRemoveOptions{etcdOptions: etcdOptions{output: "text"}, timeout: 5 * time.Minute}
	remove := &cobra.Command{
		Use:   "remove NODE",
		Short: "Remove one explicitly identified stale etcd member",
		Long:  "Remove one stale stacked-etcd member after validating cluster identity, node name, peer URL, current membership, and quorum safety on a surviving control plane.",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			removeOpts.targetNode = args[0]
			return runEtcdRemove(ctx, removeOpts, stdout, stderr)
		},
	}
	remove.Flags().StringVar(&removeOpts.configPath, "config", "", "ClusterConfig YAML or Katl config bundle")
	remove.Flags().StringVar(&removeOpts.coordinator, "coordinator", "", "healthy surviving control-plane node")
	remove.Flags().StringVar(&removeOpts.memberID, "member-id", "", "observed hexadecimal member ID to remove")
	remove.Flags().DurationVar(&removeOpts.timeout, "timeout", removeOpts.timeout, "operation wait timeout")
	addOutputFlag(remove, &removeOpts.output, "text", "text", "json")
	cmd.AddCommand(remove)
	cmd.AddCommand(newEtcdSnapshotCommand(ctx, stdout, stderr))
	cmd.AddCommand(newEtcdDefragCommand(ctx, stdout, stderr))
	return cmd
}

func runEtcdMembers(ctx context.Context, opts etcdOptions, stdout, stderr io.Writer) error {
	var err error
	ctx, err = managementContextForCluster(ctx, opts.configPath, "", "")
	if err != nil {
		return err
	}
	if opts.output != "text" && opts.output != "json" {
		return fmt.Errorf("--output = %q, want text or json", opts.output)
	}
	ctx, inv, coordinatorName, err := refreshEtcdCoordinator(ctx, opts, "", stderr)
	if err != nil {
		return err
	}
	coordinator, err := selectEtcdCoordinator(inv, coordinatorName, "")
	if err != nil {
		return err
	}
	status, err := getEtcdStatus(ctx, coordinator)
	if err != nil {
		return err
	}
	return printEtcdStatus(stdout, coordinator.Name, status, opts.output)
}

func runEtcdRemove(ctx context.Context, opts etcdRemoveOptions, stdout, stderr io.Writer) error {
	var err error
	ctx, err = managementContextForCluster(ctx, opts.configPath, "", "")
	if err != nil {
		return err
	}
	if strings.TrimSpace(opts.memberID) == "" {
		return fmt.Errorf("--member-id is required; run 'katlctl cluster etcd members' and confirm the stale member identity")
	}
	if opts.timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	ctx, inv, coordinatorName, err := refreshEtcdCoordinator(ctx, opts.etcdOptions, opts.targetNode, stderr)
	if err != nil {
		return err
	}
	plan, err := planEtcdRemoval(ctx, inv, opts.targetNode, coordinatorName, opts.memberID, stderr)
	if err != nil {
		return err
	}
	if err := submitEtcdRemoval(ctx, plan, opts.timeout, stderr, "katlctl cluster etcd remove"); err != nil {
		return err
	}
	post, err := getEtcdStatus(ctx, plan.Coordinator)
	if err != nil {
		return err
	}
	return printEtcdStatus(stdout, plan.Coordinator.Name, post, opts.output)
}

func refreshEtcdCoordinator(ctx context.Context, opts etcdOptions, excluded string, stderr io.Writer) (context.Context, inventory.Inventory, string, error) {
	inv, err := loadWipeInventory(ctx, opts.configPath, "", stderr)
	if err != nil {
		return nil, inventory.Inventory{}, "", err
	}
	coordinator, err := selectEtcdCoordinator(inv, opts.coordinator, excluded)
	if err != nil {
		return nil, inventory.Inventory{}, "", err
	}
	ctx, err = refreshConfiguredManagement(ctx, opts.configPath, "", "", stderr, coordinator.Name)
	if err != nil {
		return nil, inventory.Inventory{}, "", err
	}
	inv, err = loadWipeInventory(ctx, opts.configPath, "", stderr)
	return ctx, inv, coordinator.Name, err
}

func planEtcdRemoval(ctx context.Context, inv inventory.Inventory, targetName, coordinatorName, confirmedMemberID string, stderr io.Writer) (etcdRemovalPlan, error) {
	return planEtcdRemovalState(ctx, inv, targetName, coordinatorName, confirmedMemberID, false, stderr)
}

func planWipeEtcdRemoval(ctx context.Context, inv inventory.Inventory, targetName, coordinatorName string, stderr io.Writer) (etcdRemovalPlan, error) {
	return planEtcdRemovalState(ctx, inv, targetName, coordinatorName, "", true, stderr)
}

func planEtcdRemovalState(ctx context.Context, inv inventory.Inventory, targetName, coordinatorName, confirmedMemberID string, allowAbsent bool, stderr io.Writer) (etcdRemovalPlan, error) {
	plan, err := planWipeInventory(inv)
	if err != nil {
		return etcdRemovalPlan{}, err
	}
	var target inventory.PlannedNode
	for _, node := range plan.Nodes {
		if node.Name == strings.TrimSpace(targetName) {
			target = node
			break
		}
	}
	if target.Name == "" {
		return etcdRemovalPlan{}, fmt.Errorf("node %q is not in the cluster config", targetName)
	}
	if target.SystemRole != inventory.RoleControlPlane {
		return etcdRemovalPlan{}, fmt.Errorf("node %q is not a control-plane node", target.Name)
	}
	coordinator, err := selectEtcdCoordinator(inv, coordinatorName, target.Name)
	if err != nil {
		return etcdRemovalPlan{}, err
	}
	status, err := getEtcdStatus(ctx, coordinator)
	if err != nil {
		return etcdRemovalPlan{}, err
	}
	target = withReportedKubernetesAddress(ctx, target, stderr)
	expectedPeer := target.EtcdPeerURL()
	member, err := findNodeEtcdMember(status, target.Name, expectedPeer)
	if err != nil {
		return etcdRemovalPlan{}, err
	}
	if member == nil {
		if allowAbsent {
			if err := etcdBelowQuorum(status); err != nil {
				return etcdRemovalPlan{}, err
			}
			return etcdRemovalPlan{Plan: plan, Coordinator: coordinator, Target: target, Status: status, AlreadyGone: true}, nil
		}
		return etcdRemovalPlan{}, fmt.Errorf("etcd member for %s with peer URL %s is not present", target.Name, expectedPeer)
	}
	if strings.TrimSpace(confirmedMemberID) != "" && !strings.EqualFold(strings.TrimSpace(confirmedMemberID), member.GetId()) {
		return etcdRemovalPlan{}, fmt.Errorf("--member-id %s does not match current member %s for %s", confirmedMemberID, member.GetId(), target.Name)
	}
	if member.GetId() == status.GetLocalMemberId() {
		return etcdRemovalPlan{}, fmt.Errorf("coordinator %s cannot remove its own member; choose another healthy control plane", coordinator.Name)
	}
	if err := etcdBelowQuorum(status); err != nil {
		return etcdRemovalPlan{}, err
	}
	healthySurvivors := status.GetHealthyMembers()
	if member.GetHealthy() {
		healthySurvivors--
	}
	postQuorum := uint32((len(status.GetMembers())-1)/2 + 1)
	if healthySurvivors < postQuorum {
		return etcdRemovalPlan{}, fmt.Errorf("removal would leave %d healthy members, below resulting quorum %d", healthySurvivors, postQuorum)
	}
	return etcdRemovalPlan{Plan: plan, Coordinator: coordinator, Target: target, Status: status, Member: member}, nil
}

// etcdTargetProbeTimeout bounds asking an etcd member's node for its address.
// The node is often the failed one, so the command does not wait for it.
const etcdTargetProbeTimeout = 5 * time.Second

// withReportedKubernetesAddress asks a node whose configuration declares no
// Kubernetes address for the one it registered. A node that cannot answer, as a
// stale member's often cannot, keeps the configured derivation.
func withReportedKubernetesAddress(ctx context.Context, node inventory.PlannedNode, stderr io.Writer) inventory.PlannedNode {
	if node.KubernetesAddress.IsValid() {
		return node
	}
	ctx, cancel := context.WithTimeout(transport.WithoutManagementWait(ctx), etcdTargetProbeTimeout)
	defer cancel()
	conn, status, err := connectEtcdNode(ctx, node)
	if err != nil {
		fmt.Fprintf(stderr, "node %s did not report its etcd peer address; assuming it is the management address %s: %s\n", node.Name, node.KubernetesHost(), inventory.Redact(err.Error()))
		return node
	}
	defer closeAgentConnection(conn)
	if addr, ok := reportedKubernetesAddress(status); ok {
		node.KubernetesAddress = addr
	}
	return node
}

func findNodeEtcdMember(status *agentapi.EtcdStatus, nodeName, peerURL string) (*agentapi.EtcdMember, error) {
	for _, member := range status.GetMembers() {
		nameMatches := member.GetName() == nodeName
		peerMatches := containsString(member.GetPeerUrls(), peerURL)
		if nameMatches && peerMatches {
			return member, nil
		}
		if nameMatches || peerMatches {
			return nil, fmt.Errorf("etcd member identity for %s does not match expected name and peer URL %s; if etcd advertises the node at another address, pass --config with nodes[].kubernetes.address set to it", nodeName, peerURL)
		}
	}
	return nil, nil
}

func selectEtcdCoordinator(inv inventory.Inventory, requested, excluded string) (inventory.PlannedNode, error) {
	plan, err := planWipeInventory(inv)
	if err != nil {
		return inventory.PlannedNode{}, err
	}
	var candidates []inventory.PlannedNode
	for _, node := range plan.Nodes {
		if node.SystemRole == inventory.RoleControlPlane && node.Name != excluded {
			candidates = append(candidates, node)
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name < candidates[j].Name })
	if strings.TrimSpace(requested) != "" {
		for _, node := range candidates {
			if node.Name == strings.TrimSpace(requested) {
				return node, nil
			}
		}
		return inventory.PlannedNode{}, fmt.Errorf("coordinator %q is not a surviving control-plane node", requested)
	}
	if len(candidates) == 0 {
		return inventory.PlannedNode{}, errNoSurvivingControlPlane
	}
	return candidates[0], nil
}

func getEtcdStatus(ctx context.Context, coordinator inventory.PlannedNode) (*agentapi.EtcdStatus, error) {
	conn, _, err := connectEtcdCoordinator(ctx, coordinator)
	if err != nil {
		return nil, err
	}
	defer closeAgentConnection(conn)
	return readEtcdStatus(ctx, coordinator.Name, conn.Client)
}

func connectEtcdCoordinator(ctx context.Context, coordinator inventory.PlannedNode) (cluster.AgentConnection, *agentapi.NodeStatus, error) {
	conn, status, err := connectEtcdNode(ctx, coordinator)
	if err != nil {
		return cluster.AgentConnection{}, nil, fmt.Errorf("etcd coordinator %s: %w", coordinator.Name, err)
	}
	return conn, status, nil
}

// connectEtcdNode connects to node and verifies that it is the enrolled
// installation the inventory names.
func connectEtcdNode(ctx context.Context, node inventory.PlannedNode) (cluster.AgentConnection, *agentapi.NodeStatus, error) {
	conn, err := newWipeClusterConnector().Connect(ctx, node)
	if err != nil {
		return cluster.AgentConnection{}, nil, fmt.Errorf("connect: %w", err)
	}
	nodeStatus, err := conn.Client.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
	if err != nil {
		closeAgentConnection(conn)
		return cluster.AgentConnection{}, nil, fmt.Errorf("inspect node identity: %w", err)
	}
	if err := verifyPlannedStatus(managementTarget{nodeName: node.Name, enrollmentID: node.EnrollmentID, machineID: node.MachineID}, nodeStatus); err != nil {
		closeAgentConnection(conn)
		return cluster.AgentConnection{}, nil, err
	}
	return conn, nodeStatus, nil
}

func readEtcdStatus(ctx context.Context, coordinator string, agent cluster.AgentClient) (*agentapi.EtcdStatus, error) {
	client, ok := agent.(etcdStatusClient)
	if !ok {
		return nil, fmt.Errorf("node %s agent does not support etcd maintenance", coordinator)
	}
	status, err := client.GetEtcdStatus(ctx, &agentapi.GetEtcdStatusRequest{})
	if err != nil {
		return nil, fmt.Errorf("inspect etcd through %s: %w", coordinator, err)
	}
	if status.GetClusterId() == "" || len(status.GetMembers()) == 0 {
		return nil, fmt.Errorf("node %s returned incomplete etcd status", coordinator)
	}
	return status, nil
}

func submitEtcdRemoval(ctx context.Context, plan etcdRemovalPlan, timeout time.Duration, progress io.Writer, actor string) error {
	conn, nodeStatus, err := connectEtcdCoordinator(ctx, plan.Coordinator)
	if err != nil {
		return err
	}
	defer closeAgentConnection(conn)
	requestID, err := clientRequestID("")
	if err != nil {
		return err
	}
	accepted, err := conn.Client.SubmitOperation(ctx, &agentapi.SubmitOperationRequest{
		ApiVersion:                  operation.APIVersion,
		Kind:                        "SubmitOperationRequest",
		ClientRequestId:             requestID,
		OperationKind:               "etcd-member-remove",
		Actor:                       actor,
		ExpectedEnrollmentId:        nodeStatus.GetEnrollmentId(),
		ExpectedInventoryNodeName:   nodeStatus.GetInventoryNodeName(),
		ExpectedMachineId:           nodeStatus.GetMachineId(),
		ExpectedCurrentGenerationId: nodeStatus.GetCurrentGenerationId(),
		OperationTimeout:            timeout.String(),
		EtcdMemberRemove: &agentapi.EtcdMemberRemoveOperationRequest{
			TargetNodeName:      plan.Target.Name,
			TargetMemberId:      plan.Member.GetId(),
			TargetPeerUrl:       plan.Target.EtcdPeerURL(),
			ExpectedClusterId:   plan.Status.GetClusterId(),
			ExpectedMemberCount: uint32(len(plan.Status.GetMembers())),
		},
	})
	if err != nil {
		return fmt.Errorf("submit etcd member removal on %s: %w", plan.Coordinator.Name, err)
	}
	if progress != nil {
		fmt.Fprintf(progress, "etcd member removal node=%s member=%s coordinator=%s status=accepted\n", plan.Target.Name, plan.Member.GetId(), plan.Coordinator.Name)
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	current := accepted.GetInitialStatus()
	for {
		if current == nil || !current.GetTerminal() {
			current, err = conn.Client.GetOperation(waitCtx, &agentapi.GetOperationRequest{OperationId: accepted.GetOperationId(), ExpectedRequestDigest: accepted.GetRequestDigest()})
			if err != nil {
				return fmt.Errorf("wait for etcd member removal: %w", err)
			}
		}
		if current.GetTerminal() {
			if current.GetResult() != operation.ResultSucceeded {
				return fmt.Errorf("etcd member removal stopped at %s: %s", current.GetPhase(), current.GetFailureReason())
			}
			return nil
		}
		if err := agentapi.Unrecovered(current); err != nil {
			return fmt.Errorf("wait for etcd member removal: %w", err)
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("wait for etcd member removal: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func printEtcdStatus(w io.Writer, coordinator string, status *agentapi.EtcdStatus, output string) error {
	if output == "json" {
		return json.NewEncoder(w).Encode(map[string]any{"coordinator": coordinator, "etcd": status})
	}
	fmt.Fprintf(w, "etcd cluster=%s coordinator=%s healthy=%d/%d quorum=%d\n", status.GetClusterId(), coordinator, status.GetHealthyMembers(), len(status.GetMembers()), status.GetQuorum())
	table := newTable(w)
	table.row("NODE", "MEMBER", "PEER", "HEALTH", "LEADER", "DB SIZE", "IN USE", "SERVER", "CLUSTER", "STORAGE", "APPLIED")
	for _, member := range status.GetMembers() {
		health := "unhealthy"
		if member.GetHealthy() {
			health = "healthy"
		}
		peer := ""
		if len(member.GetPeerUrls()) > 0 {
			peer = member.GetPeerUrls()[0]
		}
		serverVersion, clusterVersion, storageVersion, applied := "-", "-", "-", "-"
		for _, observed := range status.GetObservation().GetMembers() {
			if observed.GetId() == member.GetId() {
				serverVersion = observed.GetVersion()
				clusterVersion = observed.GetClusterVersion()
				storageVersion = observed.GetStorageVersion()
				applied = fmt.Sprint(observed.GetAppliedIndex())
			}
		}
		dbSize, inUse := "-", "-"
		if size := member.GetDbSizeBytes(); size != 0 {
			dbSize = discovery.FormatSize(size)
		}
		if size := member.GetDbSizeInUseBytes(); size != 0 {
			inUse = discovery.FormatSize(size)
		}
		table.row(member.GetName(), member.GetId(), peer, health, fmt.Sprintf("%t", member.GetLeader()), dbSize, inUse, serverVersion, clusterVersion, storageVersion, applied)
	}
	if err := table.flush(); err != nil {
		return err
	}
	if status.ObservationError != "" {
		_, err := fmt.Fprintf(w, "Direct etcd observation incomplete: %s\n", status.ObservationError)
		return err
	}
	return nil
}

// etcdBelowQuorum refuses a change that needs etcd while fewer members are
// healthy than its quorum.
func etcdBelowQuorum(status *agentapi.EtcdStatus) error {
	if status.GetHealthyMembers() < status.GetQuorum() {
		return fmt.Errorf("etcd has %d healthy members, below quorum %d", status.GetHealthyMembers(), status.GetQuorum())
	}
	return nil
}
