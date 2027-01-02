package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const nospaceRevision = 900

// noSpaceEtcd is a three-member etcd over its space quota. The alarm stays until
// disarmed and fails every health check, and defragmentation frees only what has
// already been compacted.
type noSpaceEtcd struct {
	*defragEtcdRunner
	alarm     bool
	corrupt   bool
	compacted bool
	// removing is how many more status reads a member answers while it is still
	// removing compacted revisions.
	removing   map[string]int
	sizeAfter  map[string]int
	compactErr string
	// defaultQuota models a member started without a quota, which etcd before
	// 3.6.6 reports by omitting it.
	defaultQuota    bool
	listAfterDisarm string
	disarmed        bool
	events          []string
}

func newNoSpaceServer(t *testing.T) (*Server, *noSpaceEtcd) {
	t.Helper()
	server, runner := newDefragServer(t, "1")
	etcd := &noSpaceEtcd{defragEtcdRunner: runner, alarm: true, removing: map[string]int{"2": 2, "3": 2}, sizeAfter: map[string]int{}}
	server.RunEtcd = etcd.run
	return server, etcd
}

func (f *noSpaceEtcd) run(ctx context.Context, argv []string, started func(int)) ToolResult {
	joined := strings.Join(argv, " ")
	switch {
	case strings.HasSuffix(joined, "alarm list --write-out=json"):
		if f.disarmed && f.listAfterDisarm != "" {
			return ToolResult{ExitStatus: 1, Stderr: []byte(f.listAfterDisarm)}
		}
		var alarms []string
		if f.alarm {
			alarms = append(alarms, `{"memberID":2,"alarm":1}`)
		}
		if f.corrupt {
			alarms = append(alarms, `{"memberID":3,"alarm":2}`)
		}
		return ToolResult{Stdout: []byte(`{"alarms":[` + strings.Join(alarms, ",") + `]}`)}
	case strings.Contains(joined, " alarm disarm"):
		f.events = append(f.events, "disarm")
		f.alarm, f.corrupt, f.disarmed = false, false, true
		return ToolResult{}
	case strings.Contains(joined, "endpoint health") && f.alarm && (f.unhealthy == nil || !f.unhealthy() || defragTestMemberID(argv[4]) != "2"):
		return ToolResult{ExitStatus: 1, Stdout: []byte(`[{"health":false,"error":"Active Alarm(s): NOSPACE "}]`), Stderr: []byte("Error: unhealthy cluster")}
	case strings.Contains(joined, " compact "):
		f.events = append(f.events, "compact "+argv[slices.Index(argv, "compact")+1])
		if f.compactErr != "" {
			return ToolResult{ExitStatus: 1, Stderr: []byte(f.compactErr)}
		}
		f.compacted = true
		return ToolResult{}
	case strings.Contains(joined, "endpoint status") && argv[4] == "--endpoints="+LocalEtcdEndpoint:
		return ToolResult{Stdout: []byte(fmt.Sprintf(`[{"Status":{"header":{"cluster_id":100,"member_id":1,"revision":%d},"leader":1,"dbSize":8192}}]`, nospaceRevision))}
	case strings.Contains(joined, "endpoint status"):
		id := defragTestMemberID(argv[4])
		size, inUse := 8192, 8000
		if f.compacted {
			inUse = 1000
			if f.removing[id] > 0 {
				f.removing[id]--
				inUse += 1000 * (f.removing[id] + 1)
			}
		}
		if f.defragged[id] {
			size = f.sizeAfter[id]
			if size == 0 {
				size = 4096
			}
		}
		quota := `,"dbSizeQuota":8192`
		if f.defaultQuota {
			quota = ""
		}
		return ToolResult{Stdout: []byte(fmt.Sprintf(`[{"Status":{"header":{"cluster_id":100,"member_id":%s},"leader":1,"dbSize":%d,"dbSizeInUse":%d%s}}]`, id, size, inUse, quota))}
	case strings.Contains(joined, " defrag "):
		id := defragTestMemberID(argv[4])
		event := "defrag " + id
		if !f.compacted || f.removing[id] > 0 {
			event += " before compaction finished"
		}
		f.events = append(f.events, event)
	}
	return f.defragEtcdRunner.run(ctx, argv, started)
}

func recoverRequest() *agentapi.DefragmentEtcdRequest {
	return &agentapi.DefragmentEtcdRequest{ExpectedClusterId: "64", RecoverNospace: true}
}

func alarmEvents(stream *defragStream) []string {
	var events []string
	for _, event := range stream.events {
		switch alarm := event.GetAlarm(); {
		case alarm == nil:
		case alarm.GetDisarmed():
			events = append(events, "disarmed")
		default:
			events = append(events, fmt.Sprintf("compacted %d", alarm.GetCompactedRevision()))
		}
	}
	return events
}

func TestDefragmentEtcdRecoversFromNoSpace(t *testing.T) {
	tests := []struct {
		name       string
		compactErr string
	}{
		{name: "first run"},
		{name: "rerun at a compacted revision", compactErr: "Error: etcdserver: mvcc: required revision has been compacted"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, etcd := newNoSpaceServer(t)
				if tc.compactErr != "" {
					etcd.compactErr, etcd.compacted = tc.compactErr, true
				}
				stream := &defragStream{}
				if err := server.DefragmentEtcd(recoverRequest(), stream); err != nil {
					t.Fatal(err)
				}
				want := []string{"compact 900", "defrag 2", "defrag 3", "defrag 1", "disarm"}
				if !slices.Equal(etcd.events, want) {
					t.Fatalf("etcd changes = %v, want %v", etcd.events, want)
				}
				if got := alarmEvents(stream); !slices.Equal(got, []string{"compacted 900", "disarmed"}) {
					t.Fatalf("alarm events = %v", got)
				}
				if got := stream.events[0].GetPlan().GetAlarms(); len(got) != 1 || got[0] != "NOSPACE (member 2)" {
					t.Fatalf("plan alarms = %v", got)
				}
			})
		})
	}
}

func TestDefragmentEtcdNoSpaceRefusals(t *testing.T) {
	tests := []struct {
		name    string
		request func(*agentapi.DefragmentEtcdRequest)
		setup   func(*noSpaceEtcd)
		code    codes.Code
		want    string
	}{
		{name: "client that cannot report recovery", request: func(r *agentapi.DefragmentEtcdRequest) { r.RecoverNospace = false }, code: codes.FailedPrecondition, want: "NOSPACE"},
		{name: "one member", request: func(r *agentapi.DefragmentEtcdRequest) { r.MemberId, r.MemberName = "2", "cp-2" }, code: codes.InvalidArgument, want: "cannot be limited to one member"},
		{name: "corrupt alarm", setup: func(f *noSpaceEtcd) { f.corrupt = true }, code: codes.FailedPrecondition, want: "CORRUPT"},
		{name: "member unhealthy for another reason", setup: func(f *noSpaceEtcd) { f.unhealthy = func() bool { return true } }, code: codes.FailedPrecondition, want: "cp-2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server, etcd := newNoSpaceServer(t)
			request := recoverRequest()
			if tc.request != nil {
				tc.request(request)
			}
			if tc.setup != nil {
				tc.setup(etcd)
			}
			stream := &defragStream{}
			err := server.DefragmentEtcd(request, stream)
			if status.Code(err) != tc.code || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("defrag = %v, want %s containing %q", err, tc.code, tc.want)
			}
			if len(etcd.events) != 0 || len(stream.events) != 0 {
				t.Fatalf("etcd changes = %v, events = %v", etcd.events, stream.events)
			}
		})
	}
}

func TestDefragmentEtcdKeepsNoSpaceAlarm(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*noSpaceEtcd)
		want  string
	}{
		{name: "compaction fails", setup: func(f *noSpaceEtcd) { f.compactErr = "Error: context deadline exceeded" }, want: "compact etcd history"},
		{name: "a member fails", setup: func(f *noSpaceEtcd) {
			f.onDefrag = func(id string) error {
				if id == "3" {
					return errors.New("rpc error: code = Unknown desc = disk failed")
				}
				return nil
			}
		}, want: "cp-3"},
		{name: "a member stays at quota", setup: func(f *noSpaceEtcd) { f.sizeAfter["3"] = 8192 }, want: "cp-3 (8192 of 8192 bytes); the data it holds does not fit the quota; delete Kubernetes objects you no longer need with kubectl"},
		{name: "a member stays at the unreported default quota", setup: func(f *noSpaceEtcd) { f.defaultQuota, f.sizeAfter["3"] = true, 3<<30 }, want: "cp-3 (3221225472 of 2147483648 bytes)"},
		{name: "corruption found during the run", setup: func(f *noSpaceEtcd) {
			f.onDefrag = func(id string) error {
				f.corrupt = id == "1"
				return nil
			}
		}, want: "CORRUPT"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, etcd := newNoSpaceServer(t)
				tc.setup(etcd)
				stream := &defragStream{}
				err := server.DefragmentEtcd(recoverRequest(), stream)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("defrag = %v, want %q", err, tc.want)
				}
				if !etcd.alarm || slices.Contains(etcd.events, "disarm") || slices.Contains(alarmEvents(stream), "disarmed") {
					t.Fatalf("alarm set = %v, etcd changes = %v", etcd.alarm, etcd.events)
				}
			})
		})
	}
}

func TestDefragmentEtcdStopsWhenNoSpaceIsRaisedMidRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, etcd := newNoSpaceServer(t)
		etcd.alarm = false
		etcd.onDefrag = func(string) error {
			etcd.alarm = true
			return nil
		}
		err := server.DefragmentEtcd(recoverRequest(), &defragStream{})
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "NOSPACE") {
			t.Fatalf("defrag = %v", err)
		}
		if want := []string{"defrag 2 before compaction finished"}; !slices.Equal(etcd.events, want) {
			t.Fatalf("etcd changes = %v, want %v", etcd.events, want)
		}
	})
}

func TestDefragmentEtcdDoesNotClaimTheAlarmAfterDisarm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, etcd := newNoSpaceServer(t)
		etcd.listAfterDisarm = "Error: context deadline exceeded"
		err := server.DefragmentEtcd(recoverRequest(), &defragStream{})
		if err == nil || !strings.Contains(err.Error(), "may be cleared") || strings.Contains(err.Error(), "was not cleared") {
			t.Fatalf("defrag = %v", err)
		}
	})
}
