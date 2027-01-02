package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/bootstrap/cluster"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type testDefragAgent struct {
	*fakeKatlcAgentClient
	request *agentapi.DefragmentEtcdRequest
	stream  defragClientStream
}

func (c *testDefragAgent) DefragmentEtcd(_ context.Context, req *agentapi.DefragmentEtcdRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[agentapi.EtcdDefragEvent], error) {
	c.request = req
	return &c.stream, nil
}

type defragClientStream struct {
	grpc.ClientStream
	events []*agentapi.EtcdDefragEvent
	err    error
}

func (s *defragClientStream) Recv() (*agentapi.EtcdDefragEvent, error) {
	if len(s.events) != 0 {
		event := s.events[0]
		s.events = s.events[1:]
		return event, nil
	}
	if s.err != nil {
		return nil, s.err
	}
	return nil, io.EOF
}

type defragTestConnector struct {
	*fakeWipeClusterConnector
	defrag *testDefragAgent
}

func (c defragTestConnector) Connect(ctx context.Context, node inventory.PlannedNode) (cluster.AgentConnection, error) {
	conn, err := c.fakeWipeClusterConnector.Connect(ctx, node)
	if err == nil {
		conn.Client = c.defrag
	}
	return conn, err
}

func useDefragAgent(t *testing.T, agent *testDefragAgent) {
	t.Helper()
	agent.nodeStatus.EnrollmentId = "enrollment-cp-1"
	agent.nodeStatus.InventoryNodeName = "cp-1"
	connector := defragTestConnector{
		fakeWipeClusterConnector: newFakeWipeClusterConnector(map[string]*fakeKatlcAgentClient{"cp-1": agent.fakeKatlcAgentClient}),
		defrag:                   agent,
	}
	old := newWipeClusterConnector
	oldDial := dialKatlcAgent
	newWipeClusterConnector = func() cluster.AgentConnector { return connector }
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		if endpoint != "10.0.0.11:9443" {
			return katlcAgentConnection{}, fmt.Errorf("unexpected coordinator endpoint %s", endpoint)
		}
		return katlcAgentConnection{Client: agent, Close: func() error { return nil }}, nil
	}
	t.Cleanup(func() { newWipeClusterConnector = old; dialKatlcAgent = oldDial })
}

func writeDefragConfig(t *testing.T) string {
	t.Helper()
	var nodes []workstation.Node
	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("cp-%d", i)
		nodes = append(nodes, workstation.Node{
			Name: name, SystemRole: inventory.RoleControlPlane, ManagementEndpoint: fmt.Sprintf("10.0.0.%d:9443", 10+i),
			EnrollmentID: "enrollment-" + name, MachineID: "machine-" + name,
		})
	}
	config, _ := writeKubernetesUpgradeConfig(t, "v1.36.1", nodes...)
	return config
}

func defragTestPlan(members ...*agentapi.EtcdMember) *agentapi.EtcdDefragEvent {
	return &agentapi.EtcdDefragEvent{Event: &agentapi.EtcdDefragEvent_Plan{Plan: &agentapi.EtcdDefragPlan{Members: members, LeaderId: "1"}}}
}

func defragTestProgress(id string, finished bool, before, after uint64) *agentapi.EtcdDefragEvent {
	return &agentapi.EtcdDefragEvent{Event: &agentapi.EtcdDefragEvent_Member{Member: &agentapi.EtcdDefragMember{
		Id: id, Finished: finished, DbSizeBefore: before, DbSizeInUseBefore: 120, DbSizeAfter: after,
	}}}
}

func TestEtcdDefragBindsNode(t *testing.T) {
	client := readyWipeClusterClient("machine-cp-1")
	client.etcdStatus = healthyThreeMemberEtcdStatus()
	member := client.etcdStatus.GetMembers()[2]
	member.Id = "a3"
	agent := &testDefragAgent{fakeKatlcAgentClient: client, stream: defragClientStream{events: []*agentapi.EtcdDefragEvent{
		defragTestPlan(member), defragTestProgress("a3", false, 512, 0), defragTestProgress("a3", true, 512, 128),
	}}}
	useDefragAgent(t, agent)

	var stdout, stderr bytes.Buffer
	config := writeDefragConfig(t)
	if err := run(context.Background(), []string{"cluster", "etcd", "defrag", "cp-3", "--config", config}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if req := agent.request; req.GetExpectedClusterId() != "64" || req.GetMemberId() != "a3" || req.GetMemberName() != "cp-3" {
		t.Fatalf("request = %v", req)
	}
	for _, want := range []string{
		"etcd defrag coordinator=cp-1 order=cp-3 leader=cp-1",
		"etcd defrag node=cp-3 status=defragmenting size=512 in-use=120",
		"etcd defrag node=cp-3 status=done before=512 after=128 reclaimed=384",
	} {
		if !strings.Contains(stderr.String(), want+"\n") {
			t.Fatalf("stderr = %q, want %q", stderr.String(), want)
		}
	}
	if got := stdout.String(); got != "etcd defrag complete members=1 reclaimed=384\n" {
		t.Fatalf("stdout = %q", got)
	}

	agent.request = nil
	err := run(context.Background(), []string{"cluster", "etcd", "defrag", "unknown", "--config", config}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), `node "unknown" is not a control-plane node in the cluster config`) || agent.request != nil {
		t.Fatalf("unknown node = %v, request = %v", err, agent.request)
	}
}

func TestEtcdDefragNoSpaceRecovery(t *testing.T) {
	client := readyWipeClusterClient("machine-cp-1")
	client.etcdStatus = healthyThreeMemberEtcdStatus()
	member := client.etcdStatus.GetMembers()[0]
	plan := defragTestPlan(member)
	plan.GetPlan().Alarms = []string{"NOSPACE (member 2)"}
	alarm := func(alarm *agentapi.EtcdDefragAlarm) *agentapi.EtcdDefragEvent {
		return &agentapi.EtcdDefragEvent{Event: &agentapi.EtcdDefragEvent_Alarm{Alarm: alarm}}
	}
	recovery := []*agentapi.EtcdDefragEvent{
		plan, alarm(&agentapi.EtcdDefragAlarm{CompactedRevision: 900}),
		defragTestProgress("1", false, 512, 0), defragTestProgress("1", true, 512, 128),
	}

	for _, tc := range []struct {
		name    string
		events  []*agentapi.EtcdDefragEvent
		stdout  string
		wantErr string
	}{
		{name: "cleared", events: append(slices.Clone(recovery), alarm(&agentapi.EtcdDefragAlarm{Disarmed: true})), stdout: "etcd defrag complete members=1 reclaimed=384 compacted-revision=900 cleared-alarm=NOSPACE\n"},
		{name: "not cleared", events: recovery, wantErr: "before clearing the NOSPACE alarm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := &testDefragAgent{fakeKatlcAgentClient: client, stream: defragClientStream{events: slices.Clone(tc.events)}}
			useDefragAgent(t, agent)

			var stdout, stderr bytes.Buffer
			err := run(context.Background(), []string{"cluster", "etcd", "defrag", "--config", writeDefragConfig(t)}, &stdout, &stderr)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("defrag = %v, want %q", err, tc.wantErr)
			}
			if got := stdout.String(); got != tc.stdout {
				t.Fatalf("stdout = %q, want %q", got, tc.stdout)
			}
			if !agent.request.GetRecoverNospace() || !strings.Contains(stderr.String(), "compacted revision=900") {
				t.Fatalf("request = %v, stderr = %q", agent.request, stderr.String())
			}
		})
	}
}

func TestEtcdDefragFollowsAgentProgress(t *testing.T) {
	client := readyWipeClusterClient("machine-cp-1")
	client.etcdStatus = healthyThreeMemberEtcdStatus()
	members := client.etcdStatus.GetMembers()
	agent := &testDefragAgent{fakeKatlcAgentClient: client, stream: defragClientStream{events: []*agentapi.EtcdDefragEvent{
		defragTestPlan(members[1], members[2], members[0]),
		defragTestProgress("2", false, 512, 0), defragTestProgress("2", true, 512, 128),
		defragTestProgress("1", false, 512, 0),
	}, err: status.Error(codes.Unavailable, "endpoint failed")}}
	useDefragAgent(t, agent)

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"cluster", "etcd", "defrag", "--config", writeDefragConfig(t)}, &stdout, &stderr)
	want := "etcd defrag stopped at cp-1: endpoint failed; defragmented: cp-2; not touched: cp-3"
	if err == nil || !strings.Contains(err.Error(), want) || stdout.Len() != 0 {
		t.Fatalf("defrag = %v, stdout = %q, want error %q", err, stdout.String(), want)
	}
	if !strings.Contains(stderr.String(), "order=cp-2,cp-3,cp-1") {
		t.Fatalf("did not show agent plan: %q", stderr.String())
	}
}

func TestEtcdDefragPreflightError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "agent version", err: status.Error(codes.Unimplemented, "unknown method"), want: "node cp-1 agent does not support etcd defragment; upgrade KatlOS on that node or pass --coordinator"},
		{name: "alarm", err: status.Error(codes.FailedPrecondition, "etcd reports active alarms: NOSPACE (member 2)"), want: "etcd reports active alarms: NOSPACE (member 2). No member was defragmented."},
		{name: "one member under alarm", err: status.Error(codes.InvalidArgument, "cannot be limited to one member"), want: "cannot be limited to one member. No member was defragmented. Run katlctl cluster etcd defrag --config "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := readyWipeClusterClient("machine-cp-1")
			client.etcdStatus = healthyThreeMemberEtcdStatus()
			useDefragAgent(t, &testDefragAgent{fakeKatlcAgentClient: client, stream: defragClientStream{err: tc.err}})

			var stdout, stderr bytes.Buffer
			err := run(context.Background(), []string{"cluster", "etcd", "defrag", "--config", writeDefragConfig(t)}, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.want) || stdout.Len() != 0 || strings.Contains(stderr.String(), "etcd defrag coordinator=") {
				t.Fatalf("defrag = %v, stdout = %q, stderr = %q, want error %q", err, stdout.String(), stderr.String(), tc.want)
			}
		})
	}
}
