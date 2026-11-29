package agent

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type defragStream struct {
	grpc.ServerStream
	events []*agentapi.EtcdDefragEvent
}

func (s *defragStream) Context() context.Context { return context.Background() }

func (s *defragStream) Send(event *agentapi.EtcdDefragEvent) error {
	s.events = append(s.events, event)
	return nil
}

type defragEtcdRunner struct {
	t           *testing.T
	leader      string
	learner     bool
	alarms      string
	unhealthy   func() bool
	healthError string
	// statusFail returns etcdctl stderr for an endpoint status read that fails.
	statusFail func(id string) string
	onDefrag   func(string) error
	defragged  map[string]bool
	calls      []string
}

func (f *defragEtcdRunner) run(ctx context.Context, argv []string, started func(int)) ToolResult {
	joined := strings.Join(argv, " ")
	switch {
	case strings.HasSuffix(joined, "alarm list --write-out=json"):
		if f.alarms == "" {
			return ToolResult{Stdout: []byte(`{"header":{"cluster_id":100}}`)}
		}
		return ToolResult{Stdout: []byte(f.alarms)}
	case strings.Contains(joined, "endpoint health"):
		id := defragTestMemberID(argv[4])
		f.calls = append(f.calls, "health "+id)
		if id == "2" && f.unhealthy != nil && f.unhealthy() {
			return ToolResult{ExitStatus: 1, Stdout: []byte(fmt.Sprintf(`[{"health":false,"error":%q}]`, cmp.Or(f.healthError, "failed to commit proposal"))), Stderr: []byte("unhealthy cluster")}
		}
	case strings.Contains(joined, "endpoint status") && argv[4] != "--endpoints="+LocalEtcdEndpoint:
		id := defragTestMemberID(argv[4])
		if f.statusFail != nil {
			if stderr := f.statusFail(id); stderr != "" {
				return ToolResult{ExitStatus: 1, Stderr: []byte(stderr)}
			}
		}
		size := 8192
		if f.defragged[id] {
			size = 4096
		}
		return ToolResult{Stdout: []byte(fmt.Sprintf(`[{"Status":{"header":{"cluster_id":100,"member_id":%s},"leader":%s,"dbSize":%d,"dbSizeInUse":4096}}]`, id, f.leader, size))}
	case strings.Contains(joined, " defrag "):
		id := defragTestMemberID(argv[4])
		f.calls = append(f.calls, "defrag "+id)
		timeout, err := time.ParseDuration(strings.TrimPrefix(argv[len(argv)-1], "--command-timeout="))
		if err != nil || timeout != 10*time.Minute {
			f.t.Fatalf("defrag timeout flag = %v", argv)
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) <= timeout || time.Until(deadline) > timeout+30*time.Second {
			f.t.Fatalf("defrag runner deadline = %v, exists = %v", deadline, ok)
		}
		if f.onDefrag != nil {
			if err := f.onDefrag(id); err != nil {
				return ToolResult{Err: err, ExitStatus: 1}
			}
		}
		f.defragged[id] = true
		return ToolResult{}
	case strings.Contains(joined, "member list") && f.learner:
		result := fakeEtcdRunnerWithLeader(false, f.leader)(ctx, argv, started)
		result.Stdout = []byte(strings.Replace(string(result.Stdout), `"name":"cp-3"`, `"name":"cp-3","isLearner":true`, 1))
		return result
	}
	return fakeEtcdRunnerWithLeader(false, f.leader)(ctx, argv, started)
}

func defragTestMemberID(endpoint string) string {
	host, _, _ := strings.Cut(strings.TrimPrefix(endpoint, "--endpoints=https://10.0.0."), ":")
	return host
}

func newDefragServer(t *testing.T, leader string) (*Server, *defragEtcdRunner) {
	t.Helper()
	runner := &defragEtcdRunner{t: t, leader: leader, defragged: make(map[string]bool)}
	store, err := operation.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &Server{RunEtcd: runner.run, Store: store}, runner
}

func TestDefragmentEtcdOrder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		leader    string
		switchTo  string
		planOrder []string
		runOrder  []string
	}{
		{name: "first member leads", leader: "1", planOrder: []string{"2", "3", "1"}, runOrder: []string{"2", "3", "1"}},
		{name: "second member leads", leader: "2", planOrder: []string{"1", "3", "2"}, runOrder: []string{"1", "3", "2"}},
		{name: "leadership changes after first member", leader: "1", switchTo: "3", planOrder: []string{"2", "3", "1"}, runOrder: []string{"2", "1", "3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, runner := newDefragServer(t, tc.leader)
			runner.onDefrag = func(string) error {
				if tc.switchTo != "" {
					runner.leader = tc.switchTo
				}
				return nil
			}
			stream := &defragStream{}
			if err := server.DefragmentEtcd(&agentapi.DefragmentEtcdRequest{ExpectedClusterId: "64"}, stream); err != nil {
				t.Fatal(err)
			}

			var planIDs []string
			for _, member := range stream.events[0].GetPlan().GetMembers() {
				planIDs = append(planIDs, member.GetId())
			}
			if !slices.Equal(planIDs, tc.planOrder) {
				t.Fatalf("plan order = %v, want %v", planIDs, tc.planOrder)
			}
			var want []string
			for _, id := range tc.runOrder {
				want = append(want, "health 1", "health 2", "health 3", "defrag "+id)
			}
			want = append(want, "health 1", "health 2", "health 3")
			if !slices.Equal(runner.calls, want) {
				t.Fatalf("health and defrag sequence = %v, want %v", runner.calls, want)
			}
		})
	}
}

func TestDefragmentEtcdRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, clusterID, memberName, alarms, healthError, want string
		learner, unhealthy, active                             bool
	}{
		{name: "wrong cluster before learner", clusterID: "ab", learner: true, want: "etcd cluster ID 64 does not match expected ab"},
		{name: "learner before alarm", learner: true, alarms: `{"alarms":[{"memberID":2,"alarm":1}]}`, want: "etcd member cp-3 is a learner"},
		{name: "NOSPACE before endpoint health", alarms: `{"alarms":[{"memberID":2,"alarm":1}]}`, unhealthy: true, want: "etcd reports active alarms: NOSPACE (member 2)"},
		{name: "CORRUPT", alarms: `{"alarms":[{"memberID":2,"alarm":2}]}`, want: "etcd reports active alarms: CORRUPT (member 2)"},
		{name: "unknown alarm", alarms: `{"alarms":[{"memberID":2,"alarm":57}]}`, want: "etcd reports active alarms: unknown alarm 57 (member 2)"},
		{name: "unhealthy member outside single target", memberName: "cp-1", unhealthy: true, active: true, want: "etcd member cp-2 is not healthy: failed to commit proposal"},
		{name: "unhealthy member did not answer", unhealthy: true, healthError: "context deadline exceeded", want: "etcd member cp-2 did not answer (timed out) while checking its health; it may be down or restarting, restore cp-2 before retrying"},
		{name: "member name mismatch", memberName: "cp-3", want: "etcd member ID \"1\" and node \"cp-3\" do not identify the same current member"},
		{name: "active operation", active: true, want: "another agent operation is active (other-operation)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, runner := newDefragServer(t, "1")
			runner.learner, runner.alarms = tc.learner, tc.alarms
			runner.unhealthy = func() bool { return tc.unhealthy }
			runner.healthError = tc.healthError
			if tc.active {
				startDefragTestOperation(t, server.Store)
			}
			req := &agentapi.DefragmentEtcdRequest{ExpectedClusterId: "64"}
			if tc.clusterID != "" {
				req.ExpectedClusterId = tc.clusterID
			}
			if tc.memberName != "" {
				req.MemberId, req.MemberName = "1", tc.memberName
			}
			stream := &defragStream{}
			err := server.DefragmentEtcd(req, stream)

			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), tc.want) {
				t.Fatalf("defrag = %v, want FailedPrecondition with %q", err, tc.want)
			}
			if len(stream.events) != 0 || len(runner.defragged) != 0 {
				t.Fatalf("refusal sent %d events or defragmented %v", len(stream.events), runner.defragged)
			}
			for _, call := range runner.calls {
				if strings.HasPrefix(call, "defrag ") {
					t.Fatalf("refusal invoked %s", call)
				}
			}
		})
	}
}

func TestDefragmentEtcdStops(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  codes.Code
		want  string
		calls int
	}{
		{name: "second endpoint fails", code: codes.Unavailable, want: "etcd member cp-3 failed while defragmenting: exit-1: backend error", calls: 2},
		{name: "health fails to settle", code: codes.DeadlineExceeded, want: "wait for etcd to settle: etcd member cp-2 is not healthy", calls: 1},
		{name: "operation starts", code: codes.FailedPrecondition, want: "another agent operation is active", calls: 1},
		{name: "alarm appears", code: codes.FailedPrecondition, want: "etcd reports active alarms: CORRUPT", calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, runner := newDefragServer(t, "1")
			calls := 0
			runner.onDefrag = func(string) error {
				calls++
				switch tc.name {
				case "second endpoint fails":
					if calls == 2 {
						return fmt.Errorf("backend error")
					}
				case "operation starts":
					startDefragTestOperation(t, server.Store)
				case "alarm appears":
					runner.alarms = `{"alarms":[{"memberID":3,"alarm":2}]}`
				}
				return nil
			}
			runner.unhealthy = func() bool { return tc.code == codes.DeadlineExceeded && calls != 0 }
			stream := &defragStream{}
			req := &agentapi.DefragmentEtcdRequest{ExpectedClusterId: "64"}
			settle := etcdDefragSettleTimeout
			if tc.code == codes.DeadlineExceeded {
				settle = 100 * time.Millisecond
			}
			err := server.defragmentEtcd(req, stream, settle)

			if status.Code(err) != tc.code || !strings.Contains(status.Convert(err).Message(), tc.want) {
				t.Fatalf("defrag = %v, want %s with %q", err, tc.code, tc.want)
			}
			if calls != tc.calls || len(stream.events) != 2*tc.calls {
				t.Fatalf("defrag invoked %d times and sent %d events, want %d calls and %d events", calls, len(stream.events), tc.calls, 2*tc.calls)
			}
		})
	}
}

func TestDefragmentEtcdSingleMemberSizes(t *testing.T) {
	server, runner := newDefragServer(t, "1")
	req := &agentapi.DefragmentEtcdRequest{ExpectedClusterId: "64", MemberId: "1", MemberName: "cp-1"}
	for _, wantBefore := range []uint64{8192, 4096} {
		stream := &defragStream{}
		if err := server.DefragmentEtcd(req, stream); err != nil {
			t.Fatal(err)
		}
		if len(stream.events) != 3 {
			t.Fatalf("single member sent %d events, want plan, started, and finished", len(stream.events))
		}
		plan := stream.events[0].GetPlan()
		started, finished := stream.events[1].GetMember(), stream.events[2].GetMember()
		if len(plan.GetMembers()) != 1 || plan.GetMembers()[0].GetId() != "1" ||
			started.GetId() != "1" || !started.GetLeader() || started.GetFinished() ||
			finished.GetId() != "1" || !finished.GetFinished() {
			t.Fatalf("single-member events = %v", stream.events)
		}
		if started.GetDbSizeBefore() != wantBefore || started.GetDbSizeInUseBefore() != 4096 ||
			finished.GetDbSizeBefore() != wantBefore || finished.GetDbSizeInUseBefore() != 4096 ||
			finished.GetDbSizeAfter() != 4096 || finished.GetDbSizeInUseAfter() != 4096 {
			t.Fatalf("size events = %v", stream.events)
		}
	}
	if len(runner.defragged) != 1 || !runner.defragged["1"] {
		t.Fatalf("defragmented %v, want only 1", runner.defragged)
	}
}

func TestDefragmentEtcdWhileSnapshotActive(t *testing.T) {
	server, _ := newDefragServer(t, "1")
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	server.RunEtcd = func(context.Context, []string, func(int)) ToolResult {
		close(entered)
		<-release
		return ToolResult{Err: context.Canceled}
	}
	go func() {
		done <- server.SaveEtcdSnapshot(&agentapi.SaveEtcdSnapshotRequest{}, &snapshotStream{})
	}()
	<-entered
	stream := &defragStream{}
	err := server.DefragmentEtcd(&agentapi.DefragmentEtcdRequest{ExpectedClusterId: "64"}, stream)
	close(release)
	<-done

	if status.Code(err) != codes.Aborted || !strings.Contains(status.Convert(err).Message(), "another etcd snapshot or defragment is in progress") || len(stream.events) != 0 {
		t.Fatalf("defrag while snapshot active = %v, events = %v", err, stream.events)
	}
}

func startDefragTestOperation(t *testing.T, store operation.Store) {
	t.Helper()
	if _, err := store.Create(operation.OperationRecord{
		OperationID: "other-operation", OperationKind: "config-apply", Scope: "configuration",
		RequestDigest: strings.Repeat("1", 64),
		Phase:         "accepted", PhasePlan: []string{"accepted"}, CompletedPhases: []string{"accepted"}, PhaseIndex: 1,
		ResourceLocks: []string{"generation-state.lock"},
	}, "accepted", time.Now()); err != nil {
		t.Fatal(err)
	}
}

// etcdctlRefusedOutput is the output of a defragmentation that lost a member
// to a node reboot, as katlctl first printed it.
const etcdctlRefusedOutput = `{"level":"warn","ts":"2026-11-29T01:02:03.456Z","logger":"etcd-client","caller":"v3@v3.6.8/retry_interceptor.go:65","msg":"retrying of unary invoker failed","target":"etcd-endpoints://0xc0000b63c0/10.206.56.4:2379","attempt":0,"error":"rpc error: code = DeadlineExceeded desc = latest balancer error: connection error: desc = \"transport: Error while dialing: dial tcp 10.206.56.4:2379: connect: connection refused\""}
Failed to get the status of endpoint https://10.206.56.4:2379 (context deadline exceeded)
time="2026-11-29T01:02:03Z" level=fatal msg="execing command in container eb1a77: command terminated with exit code 1"`

func TestDefragmentEtcdMemberStopsAnswering(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		statusFail func(id string, defragged bool) string
		defragFail func(id string) error
		events     int
	}{
		{
			name: "size read after defragmentation", want: "etcd member cp-2 did not answer (connection refused) while reading its size after defragmentation",
			statusFail: func(id string, defragged bool) string {
				if id == "2" && defragged {
					return etcdctlRefusedOutput
				}
				return ""
			},
			events: 2,
		},
		{
			name: "size read before defragmentation", want: "etcd member cp-3 did not answer (connection refused) while reading its size before defragmentation",
			statusFail: func(id string, defragged bool) string {
				if id == "3" {
					return etcdctlRefusedOutput
				}
				return ""
			},
			events: 3,
		},
		{
			name: "defragment command", want: "etcd member cp-2 did not answer (connection refused) while defragmenting",
			defragFail: func(id string) error {
				if id == "2" {
					return fmt.Errorf("%s", etcdctlRefusedOutput)
				}
				return nil
			},
			events: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, runner := newDefragServer(t, "1")
			runner.statusFail = func(id string) string {
				if tc.statusFail == nil {
					return ""
				}
				return tc.statusFail(id, runner.defragged[id])
			}
			runner.onDefrag = tc.defragFail
			stream := &defragStream{}

			err := server.DefragmentEtcd(&agentapi.DefragmentEtcdRequest{ExpectedClusterId: "64"}, stream)

			message := status.Convert(err).Message()
			if status.Code(err) != codes.Unavailable || !strings.Contains(message, tc.want) {
				t.Fatalf("defrag = %v, want Unavailable with %q", err, tc.want)
			}
			for _, raw := range []string{"{", "level", "exit-1", "execing", "crictl", "Failed to get", "rpc error"} {
				if strings.Contains(message, raw) {
					t.Fatalf("defrag message %q embeds raw etcdctl output %q", message, raw)
				}
			}
			if len(stream.events) != tc.events {
				t.Fatalf("defrag sent %d events, want %d", len(stream.events), tc.events)
			}
		})
	}
}
