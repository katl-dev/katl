package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/retry"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	etcdMaintenanceBusy      = "another etcd snapshot or defragment is in progress on this node; retry after it finishes"
	etcdDefragCommandTimeout = 10 * time.Minute
	etcdDefragSettleTimeout  = 2 * time.Minute
	etcdMemberProbeTimeout   = 15 * time.Second
)

func (s *Server) DefragmentEtcd(req *agentapi.DefragmentEtcdRequest, stream grpc.ServerStreamingServer[agentapi.EtcdDefragEvent]) error {
	return s.defragmentEtcd(req, stream, etcdDefragSettleTimeout)
}

func (s *Server) defragmentEtcd(req *agentapi.DefragmentEtcdRequest, stream grpc.ServerStreamingServer[agentapi.EtcdDefragEvent], settleTimeout time.Duration) error {
	// A snapshot and a defragment can both put sustained load on the local
	// backend. Keep the lock until the stream finishes, including settling.
	if !s.etcdMaintenanceMu.TryLock() {
		return status.Error(codes.Aborted, etcdMaintenanceBusy)
	}
	defer s.etcdMaintenanceMu.Unlock()

	ctx := stream.Context()
	run := s.etcdRunner()
	containerID, err := runningEtcdContainer(ctx, run)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "inspect local stacked etcd: %s", inventory.Redact(err.Error()))
	}
	observe := func(ctx context.Context) (*agentapi.EtcdStatus, error) {
		report, err := collectEtcdContainerStatus(ctx, run, containerID, false)
		if err != nil {
			return nil, status.Errorf(codes.Unavailable, "inspect local stacked etcd: %s", inventory.Redact(err.Error()))
		}
		return report, s.etcdDefragGate(ctx, req.GetExpectedClusterId(), report, run, containerID)
	}

	report, err := observe(ctx)
	if status.Code(err) == codes.Unavailable {
		return status.Error(codes.FailedPrecondition, status.Convert(err).Message())
	}
	if err != nil {
		return err
	}
	remaining := make(map[string]*agentapi.EtcdMember)
	if req.GetMemberId() != "" || req.GetMemberName() != "" {
		member := findEtcdMember(report, req.GetMemberId())
		if member == nil || req.GetMemberName() == "" || member.GetName() != req.GetMemberName() {
			return status.Errorf(codes.FailedPrecondition, "etcd member ID %q and node %q do not identify the same current member", req.GetMemberId(), req.GetMemberName())
		}
		remaining[member.GetId()] = member
	} else {
		for _, member := range report.GetMembers() {
			remaining[member.GetId()] = member
		}
	}

	plan := &agentapi.EtcdDefragPlan{LeaderId: report.GetLeaderId()}
	for planned := maps.Clone(remaining); len(planned) != 0; {
		member := nextEtcdDefragMember(report, planned)
		plan.Members = append(plan.Members, member)
		delete(planned, member.GetId())
	}
	if err := stream.Send(&agentapi.EtcdDefragEvent{Event: &agentapi.EtcdDefragEvent_Plan{Plan: plan}}); err != nil {
		return err
	}

	initial := report
	for len(remaining) != 0 {
		member := nextEtcdDefragMember(report, remaining)
		before, err := readEtcdMemberStatus(ctx, run, containerID, initial.GetClusterId(), member)
		if err != nil || before.DBSize == nil {
			return etcdDefragSizeError(ctx, run, containerID, member, "before", err)
		}
		progress := agentapi.EtcdDefragMember{
			Id: member.GetId(), Name: member.GetName(), Leader: member.GetId() == report.GetLeaderId(),
			DbSizeBefore: uint64(*before.DBSize), DbSizeInUseBefore: before.DBSizeInUse,
		}
		if err := stream.Send(&agentapi.EtcdDefragEvent{Event: &agentapi.EtcdDefragEvent_Member{Member: &progress}}); err != nil {
			return err
		}

		commandCtx, cancel := context.WithTimeout(ctx, etcdDefragCommandTimeout+15*time.Second)
		_, err = RunEtcdctl(commandCtx, run, containerID, member.GetClientUrls()[0], "defrag", "--command-timeout="+etcdDefragCommandTimeout.String())
		cancel()
		if err != nil {
			return etcdMemberFailure(ctx, run, containerID, member, "defragmenting", err.Error())
		}
		settleCtx, cancel := context.WithTimeout(ctx, settleTimeout)
		report, err = awaitEtcdDefragHealth(settleCtx, observe)
		cancel()
		if err != nil {
			return err
		}
		after, err := readEtcdMemberStatus(ctx, run, containerID, initial.GetClusterId(), member)
		if err != nil || after.DBSize == nil {
			return etcdDefragSizeError(ctx, run, containerID, member, "after", err)
		}
		finished := &agentapi.EtcdDefragMember{
			Id: progress.Id, Name: progress.Name, Leader: progress.Leader, Finished: true,
			DbSizeBefore: progress.DbSizeBefore, DbSizeInUseBefore: progress.DbSizeInUseBefore,
			DbSizeAfter: uint64(*after.DBSize), DbSizeInUseAfter: after.DBSizeInUse,
		}
		if err := stream.Send(&agentapi.EtcdDefragEvent{Event: &agentapi.EtcdDefragEvent_Member{Member: finished}}); err != nil {
			return err
		}
		delete(remaining, member.GetId())
		// The plan binds the target endpoints. Stop rather than expanding
		// maintenance to a new member or sending a request to a moved endpoint.
		if len(remaining) != 0 && !sameEtcdDefragMembership(initial, report) {
			return status.Error(codes.FailedPrecondition, "etcd membership changed during defragmentation")
		}
	}
	return nil
}

func nextEtcdDefragMember(report *agentapi.EtcdStatus, remaining map[string]*agentapi.EtcdMember) *agentapi.EtcdMember {
	var next *agentapi.EtcdMember
	for id, member := range remaining {
		if id == report.GetLeaderId() {
			continue
		}
		if next == nil || member.GetName() < next.GetName() || (member.GetName() == next.GetName() && id < next.GetId()) {
			next = member
		}
	}
	if next == nil {
		return remaining[report.GetLeaderId()]
	}
	return next
}

func (s *Server) etcdDefragGate(ctx context.Context, expectedClusterID string, report *agentapi.EtcdStatus, run ToolRunner, containerID string) error {
	if report.GetClusterId() == "0" || report.GetClusterId() != expectedClusterID {
		return status.Errorf(codes.FailedPrecondition, "etcd cluster ID %s does not match expected %s; check the cluster config and coordinator", report.GetClusterId(), expectedClusterID)
	}
	for _, member := range report.GetMembers() {
		if member.GetLearner() {
			return status.Errorf(codes.FailedPrecondition, "etcd member %s is a learner; finish the control-plane join or resolve the incomplete membership before retrying", etcdMemberLabel(member))
		}
	}

	alarms, err := readEtcdAlarms(ctx, run, containerID)
	if err != nil {
		return status.Errorf(codes.Unavailable, "inspect etcd alarms: %s", inventory.Redact(err.Error()))
	}
	if len(alarms) > 0 {
		return status.Errorf(codes.FailedPrecondition, "etcd reports active alarms: %s; resolve the alarms before retrying defragmentation", strings.Join(alarms, ", "))
	}

	for _, member := range report.GetMembers() {
		if !member.GetHealthy() {
			reason := member.GetHealthError()
			if reason == "" {
				reason = "endpoint health check failed"
			}
			if classifyEtcdFailure(reason).unanswered {
				return etcdMemberFailure(ctx, run, containerID, member, "checking its health", reason)
			}
			return status.Errorf(codes.Unavailable, "etcd member %s is not healthy: %s; restore %s before retrying", etcdMemberLabel(member), reason, etcdMemberLabel(member))
		}
	}
	if report.GetLeaderId() == "0" || findEtcdMember(report, report.GetLeaderId()) == nil {
		return status.Error(codes.Unavailable, "etcd has no current leader; restore quorum before retrying")
	}
	if err := s.requireNoObstruction(); err != nil {
		return err
	}
	active, err := s.activeOperationIDs()
	if err != nil {
		return status.Errorf(codes.Internal, "read operation locks: %v", err)
	}
	if len(active) != 0 {
		return status.Errorf(codes.FailedPrecondition, "cannot defragment etcd while another agent operation is active (%s); retry after it finishes", strings.Join(active, ", "))
	}
	return nil
}

func readEtcdAlarms(ctx context.Context, run ToolRunner, containerID string) ([]string, error) {
	result, err := RunEtcdctl(ctx, run, containerID, LocalEtcdEndpoint, "alarm", "list", "--write-out=json")
	if err != nil {
		return nil, err
	}
	var response struct {
		Alarms []struct {
			MemberID uint64 `json:"memberID"`
			Alarm    int    `json:"alarm"`
		} `json:"alarms"`
	}
	if err := json.Unmarshal(result.Stdout, &response); err != nil {
		return nil, fmt.Errorf("decode alarm list: %w", err)
	}
	var alarms []string
	for _, alarm := range response.Alarms {
		name := fmt.Sprintf("unknown alarm %d", alarm.Alarm)
		switch alarm.Alarm {
		case 1:
			name = "NOSPACE"
		case 2:
			name = "CORRUPT"
		}
		alarms = append(alarms, fmt.Sprintf("%s (member %x)", name, alarm.MemberID))
	}
	return alarms, nil
}

func awaitEtcdDefragHealth(ctx context.Context, observe func(context.Context) (*agentapi.EtcdStatus, error)) (*agentapi.EtcdStatus, error) {
	backoff := retry.NewBackoff(time.Second, 5*time.Second)
	var lastErr error
	report, err := retry.Await(ctx, &backoff, func(ctx context.Context) (*agentapi.EtcdStatus, bool, error) {
		report, err := observe(ctx)
		lastErr = err
		return report, err == nil, err
	}, func(err error) bool { return status.Code(err) == codes.Unavailable })
	if cause := retry.ContextError(ctx); cause != nil {
		if lastErr != nil {
			return nil, status.Errorf(status.FromContextError(cause).Code(), "wait for etcd to settle: %s", status.Convert(lastErr).Message())
		}
		return nil, status.Errorf(status.FromContextError(cause).Code(), "wait for etcd to settle: %v", cause)
	}
	return report, err
}

func sameEtcdDefragMembership(initial, current *agentapi.EtcdStatus) bool {
	if len(initial.GetMembers()) != len(current.GetMembers()) {
		return false
	}
	for _, member := range initial.GetMembers() {
		now := findEtcdMember(current, member.GetId())
		if now == nil || now.GetName() != member.GetName() || !slices.Equal(now.GetClientUrls(), member.GetClientUrls()) {
			return false
		}
	}
	return true
}

func etcdDefragSizeError(ctx context.Context, run ToolRunner, containerID string, member *agentapi.EtcdMember, phase string, err error) error {
	reason := "endpoint did not report database size"
	if err != nil {
		reason = err.Error()
	}
	return etcdMemberFailure(ctx, run, containerID, member, "reading its size "+phase+" defragmentation", reason)
}

// etcdMemberFailure is the one place that turns an etcdctl failure against a
// member into operator text, so the pre-run health check and every mid-run
// step explain a member the same way. The raw failure carries etcd's JSON log
// lines and the container-exec error and is never shown. A failure with no
// recognisable cause is classified by asking the member again: one that no
// longer answers did not answer, whatever wording etcdctl used.
func etcdMemberFailure(ctx context.Context, run ToolRunner, containerID string, member *agentapi.EtcdMember, doing, raw string) error {
	label := etcdMemberLabel(member)
	failure := classifyEtcdFailure(raw)
	if !failure.unanswered && len(member.GetClientUrls()) != 0 {
		probeCtx, cancel := context.WithTimeout(ctx, etcdMemberProbeTimeout)
		_, err := readEtcdEndpointStatus(probeCtx, run, containerID, member.GetClientUrls()[0])
		cancel()
		if err != nil {
			failure = classifyEtcdFailure(err.Error())
			failure.unanswered = true
		}
	}
	if failure.unanswered {
		return status.Errorf(codes.Unavailable, "etcd member %s did not answer (%s) while %s; it may be down or restarting, restore %s before retrying", label, failure.cause(), doing, label)
	}
	detail := "etcdctl reported no error code"
	if failure.code != "" {
		detail = "etcd returned " + failure.code
	}
	return status.Errorf(codes.Unavailable, "etcd member %s failed while %s (%s); the member still answers, check its etcd logs before retrying", label, doing, detail)
}

// etcdFailure is what an etcdctl failure says about the member. etcdctl logs
// the gRPC status of the failed call, which is the structured signal; the
// message text only refines the cause.
type etcdFailure struct {
	// code is the gRPC code etcdctl logged, empty when it logged none.
	code       string
	unanswered bool
	text       string
}

var etcdGRPCCode = regexp.MustCompile(`rpc error: code = (\w+)`)

// etcdCauseMarkers name why a member could not be reached, most specific
// first. Each cause also marks itself, so a cause that was already summarised
// classifies the same way.
var etcdCauseMarkers = []struct{ marker, cause string }{
	{"connection refused", "connection refused"},
	{"no route to host", "no route to host"},
	{"connection reset", "connection reset"},
	{"closing transport", "connection lost"},
	{"keepalive ping failed", "connection lost"},
	{"goaway", "connection lost"},
	{"connection lost", "connection lost"},
	{"context deadline exceeded", "timed out"},
	{"i/o timeout", "timed out"},
	{"timed out", "timed out"},
	{"Error while dialing", "no response"},
	{"Failed to get the status of endpoint", "no response"},
	{"no response", "no response"},
}

func classifyEtcdFailure(raw string) etcdFailure {
	failure := etcdFailure{text: raw}
	if match := etcdGRPCCode.FindStringSubmatch(raw); match != nil {
		failure.code = match[1]
	}
	switch failure.code {
	case "Unavailable", "DeadlineExceeded", "Canceled":
		failure.unanswered = true
	}
	for _, known := range etcdCauseMarkers {
		if strings.Contains(raw, known.marker) {
			failure.unanswered = true
			break
		}
	}
	return failure
}

// cause is the most specific reason a member could not be reached.
func (f etcdFailure) cause() string {
	for _, known := range etcdCauseMarkers {
		if strings.Contains(f.text, known.marker) {
			return known.cause
		}
	}
	switch f.code {
	case "DeadlineExceeded":
		return "timed out"
	case "Canceled":
		return "request canceled"
	case "Unavailable":
		return "connection lost"
	}
	return "no response"
}

func etcdMemberLabel(member *agentapi.EtcdMember) string {
	if member.GetName() != "" {
		return member.GetName()
	}
	return member.GetId()
}

// etcdctlFailureSummary is the member-report text for an etcdctl failure whose
// output is not a health report: the cause when the member did not answer,
// otherwise the gRPC code, never the raw output.
func etcdctlFailureSummary(err error) string {
	failure := classifyEtcdFailure(err.Error())
	switch {
	case failure.unanswered:
		return failure.cause()
	case failure.code != "":
		return "etcd returned " + failure.code
	}
	return "etcdctl failed"
}
