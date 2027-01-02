package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type etcdDefragClient interface {
	DefragmentEtcd(context.Context, *agentapi.DefragmentEtcdRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[agentapi.EtcdDefragEvent], error)
}

type etcdDefragCommands struct {
	members string
	retry   string
	all     string
}

func newEtcdDefragCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	var opts etcdOptions
	timeout := 45 * time.Minute
	cmd := &cobra.Command{
		Use:   "defrag [NODE]",
		Short: "Defragment stacked etcd one member at a time",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if timeout <= 0 {
				return errors.New("--timeout must be positive")
			}
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			var target string
			if len(args) != 0 {
				target = args[0]
				if strings.TrimSpace(target) == "" {
					return fmt.Errorf("node %q is not a control-plane node in the cluster config", target)
				}
			}
			return runEtcdDefrag(ctx, opts, target, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&opts.configPath, "config", "", "ClusterConfig YAML or Katl config bundle")
	cmd.Flags().StringVar(&opts.coordinator, "coordinator", "", "control-plane node used to coordinate defragmentation")
	cmd.Flags().DurationVar(&timeout, "timeout", timeout, "defragmentation wait timeout")
	return cmd
}

func runEtcdDefrag(ctx context.Context, opts etcdOptions, targetName string, stdout, stderr io.Writer) error {
	if strings.TrimSpace(opts.configPath) == "" {
		return errors.New("--config is required; use --config ./cluster.yaml")
	}
	ctx, err := managementContextForCluster(ctx, opts.configPath, "", "")
	if err != nil {
		return err
	}
	ctx, inv, coordinatorName, err := refreshEtcdCoordinator(ctx, opts, "", stderr)
	if err != nil {
		return err
	}
	coordinator, err := selectEtcdCoordinator(inv, coordinatorName, "")
	if err != nil {
		return err
	}
	var target inventory.PlannedNode
	if targetName != "" {
		plan, err := planWipeInventory(inv)
		if err != nil {
			return err
		}
		for _, node := range plan.Nodes {
			if node.Name == strings.TrimSpace(targetName) && node.SystemRole == inventory.RoleControlPlane {
				target = node
				break
			}
		}
		if target.Name == "" {
			return fmt.Errorf("node %q is not a control-plane node in the cluster config", targetName)
		}
	}

	conn, _, err := connectEtcdCoordinator(ctx, coordinator)
	if err != nil {
		return err
	}
	defer closeAgentConnection(conn)
	client, ok := conn.Client.(etcdDefragClient)
	if !ok {
		return etcdDefragUnsupported(coordinator.Name)
	}
	report, err := readEtcdStatus(ctx, coordinator.Name, conn.Client)
	if err != nil {
		return err
	}
	req := &agentapi.DefragmentEtcdRequest{ExpectedClusterId: report.GetClusterId(), RecoverNospace: true}
	if target.Name != "" {
		target = withReportedKubernetesAddress(ctx, target, stderr)
		peerURL := target.EtcdPeerURL()
		member, err := findNodeEtcdMember(report, target.Name, peerURL)
		if err != nil {
			return err
		}
		if member == nil {
			return fmt.Errorf("etcd member for %s with peer URL %s is not present", target.Name, peerURL)
		}
		req.MemberId, req.MemberName = member.GetId(), member.GetName()
	}

	flags := " --config " + shellQuote(opts.configPath)
	if opts.coordinator != "" {
		flags += " --coordinator " + shellQuote(opts.coordinator)
	}
	commands := etcdDefragCommands{members: "katlctl cluster etcd members" + flags, retry: "katlctl cluster etcd defrag" + flags, all: "katlctl cluster etcd defrag" + flags}
	if target.Name != "" {
		commands.retry += " " + shellQuote(target.Name)
	}
	stream, err := client.DefragmentEtcd(ctx, req)
	if err != nil {
		return etcdDefragStartError(coordinator.Name, commands, err)
	}
	return receiveEtcdDefrag(stream, report, coordinator.Name, commands, stdout, stderr)
}

func receiveEtcdDefrag(stream grpc.ServerStreamingClient[agentapi.EtcdDefragEvent], report *agentapi.EtcdStatus, coordinator string, commands etcdDefragCommands, stdout, stderr io.Writer) error {
	first, err := stream.Recv()
	if err != nil {
		return etcdDefragStartError(coordinator, commands, err)
	}
	plan := first.GetPlan()
	if len(plan.GetMembers()) == 0 {
		return fmt.Errorf("node %s did not send a defragmentation plan", coordinator)
	}
	leader := plan.GetLeaderId()
	for _, member := range report.GetMembers() {
		if member.GetId() == plan.GetLeaderId() {
			leader = defragMemberName(member.GetName(), member.GetId())
			break
		}
	}
	names := make(map[string]string, len(plan.GetMembers()))
	order := make([]string, 0, len(plan.GetMembers()))
	for _, member := range plan.GetMembers() {
		name := defragMemberName(member.GetName(), member.GetId())
		names[member.GetId()] = name
		order = append(order, name)
	}
	fmt.Fprintf(stderr, "etcd defrag coordinator=%s order=%s leader=%s\n", coordinator, strings.Join(order, ","), leader)
	recovering := len(plan.GetAlarms()) != 0
	if recovering {
		fmt.Fprintf(stderr, "etcd defrag alarm=NOSPACE compacting history, defragmenting every member, then clearing the alarm\n")
	}
	var compacted int64
	var cleared bool

	var completed []string
	var reclaimed uint64
	var currentID string
	for {
		event, err := stream.Recv()
		if errors.Is(err, io.EOF) && len(completed) == len(plan.GetMembers()) && cleared == recovering {
			recovery := ""
			if recovering {
				recovery = fmt.Sprintf(" compacted-revision=%d cleared-alarm=NOSPACE", compacted)
			}
			_, err := fmt.Fprintf(stdout, "etcd defrag complete members=%d reclaimed=%d%s\n", len(completed), reclaimed, recovery)
			return err
		}
		if errors.Is(err, io.EOF) && len(completed) == len(plan.GetMembers()) {
			err = errors.New("agent closed the stream before clearing the NOSPACE alarm")
		}
		if err != nil {
			return etcdDefragStopped(plan, names, currentID, completed, commands, err)
		}
		if alarm := event.GetAlarm(); alarm != nil {
			if alarm.GetDisarmed() {
				cleared = true
				fmt.Fprintln(stderr, "etcd defrag alarm=NOSPACE cleared")
				continue
			}
			compacted = alarm.GetCompactedRevision()
			fmt.Fprintf(stderr, "etcd defrag alarm=NOSPACE compacted revision=%d; older history is discarded\n", compacted)
			continue
		}
		member := event.GetMember()
		name, pending := names[member.GetId()]
		if member == nil || !pending || (member.GetFinished() && currentID != member.GetId()) || (!member.GetFinished() && currentID != "") {
			err := fmt.Errorf("node %s sent unexpected defragmentation progress", coordinator)
			return etcdDefragStopped(plan, names, currentID, completed, commands, err)
		}
		if !member.GetFinished() {
			currentID = member.GetId()
			fmt.Fprintf(stderr, "etcd defrag node=%s status=defragmenting size=%d in-use=%d\n", name, member.GetDbSizeBefore(), member.GetDbSizeInUseBefore())
			continue
		}
		var freed uint64
		if member.GetDbSizeBefore() > member.GetDbSizeAfter() {
			freed = member.GetDbSizeBefore() - member.GetDbSizeAfter()
		}
		reclaimed += freed
		fmt.Fprintf(stderr, "etcd defrag node=%s status=done before=%d after=%d reclaimed=%d\n", name, member.GetDbSizeBefore(), member.GetDbSizeAfter(), freed)
		completed = append(completed, name)
		delete(names, currentID)
		currentID = ""
	}
}

func etcdDefragUnsupported(coordinator string) error {
	return fmt.Errorf("node %s agent does not support etcd defragment; upgrade KatlOS on that node or pass --coordinator", coordinator)
}

func etcdDefragStartError(coordinator string, commands etcdDefragCommands, err error) error {
	switch {
	case errors.Is(err, io.EOF):
		return fmt.Errorf("node %s closed the defragmentation stream before sending a plan", coordinator)
	case status.Code(err) == codes.Unimplemented:
		return etcdDefragUnsupported(coordinator)
	case status.Code(err) == codes.InvalidArgument:
		return fmt.Errorf("%s. No member was defragmented. Run %s", status.Convert(err).Message(), commands.all)
	case status.Code(err) == codes.FailedPrecondition:
		return fmt.Errorf("%s. No member was defragmented. Check %s, then rerun %s", status.Convert(err).Message(), commands.members, commands.retry)
	default:
		return fmt.Errorf("start etcd defrag on %s: %w", coordinator, err)
	}
}

func etcdDefragStopped(plan *agentapi.EtcdDefragPlan, pending map[string]string, currentID string, completed []string, commands etcdDefragCommands, err error) error {
	var untouched []string
	for _, member := range plan.GetMembers() {
		if name, ok := pending[member.GetId()]; ok && member.GetId() != currentID {
			untouched = append(untouched, name)
		}
	}
	location := ""
	if currentID != "" {
		location = " at " + pending[currentID]
	}
	cause := status.Convert(err).Message()
	if errors.Is(err, io.EOF) {
		cause = "agent closed the stream before all planned members finished"
	}
	return fmt.Errorf("etcd defrag stopped%s: %s; defragmented: %s; not touched: %s. Check %s, then rerun %s (defragmenting completed members again is safe)",
		location, cause, defragMemberList(completed), defragMemberList(untouched), commands.members, commands.retry)
}

func defragMemberList(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ",")
}

func defragMemberName(name, id string) string {
	if name != "" {
		return name
	}
	return id
}
