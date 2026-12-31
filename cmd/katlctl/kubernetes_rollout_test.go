package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/bootstrap/readiness"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
	"google.golang.org/protobuf/proto"
)

// rolloutCluster is a cluster whose nodes keep what a rollout changes, so that
// a second run observes what the first one left behind.
type rolloutCluster struct {
	t             *testing.T
	config        string
	context       string
	agents        map[string]*fakeKatlcAgentClient
	unschedulable map[string]bool
	annotations   map[string]map[string]string
	endpointErr   error
	kubectlErr    error
}

func newRolloutCluster(t *testing.T, names ...string) *rolloutCluster {
	t.Helper()
	cluster := &rolloutCluster{t: t, agents: map[string]*fakeKatlcAgentClient{}, unschedulable: map[string]bool{}, annotations: map[string]map[string]string{}}
	var nodes []workstation.Node
	byEndpoint := map[string]*fakeKatlcAgentClient{}
	for i, name := range names {
		role := inventory.RoleControlPlane
		if strings.HasPrefix(name, "worker") {
			role = inventory.RoleWorker
		}
		endpoint := fmt.Sprintf("192.0.2.%d:9443", i+1)
		node := workstation.Node{Name: name, ManagementEndpoint: endpoint, SystemRole: role, EnrollmentID: "enrollment-" + name, MachineID: "machine-" + name}
		nodes = append(nodes, node)
		agent := &fakeKatlcAgentClient{
			nodeStatus:      &agentapi.NodeStatus{MachineId: node.MachineID, EnrollmentId: node.EnrollmentID, InventoryNodeName: name, CurrentGenerationId: "gen-1"},
			generation:      &agentapi.Generation{GenerationId: "gen-1", CommitState: "committed", HealthState: "healthy", Sysexts: []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: "v1.36.0"}}},
			submitAccepted:  &agentapi.OperationAccepted{OperationId: "upgrade-" + name},
			operationStatus: &agentapi.OperationStatus{Terminal: true, Result: operation.ResultSucceeded, Phase: "healthy", EtcdUpgrade: testKubernetesUpgradeEtcd()},
			etcdStatus:      healthyRolloutEtcd(),
		}
		agent.onSubmit = func(req *agentapi.SubmitOperationRequest) {
			// A successful upgrade promotes the target generation.
			if !req.DryRun && req.OperationKind == "kubeadm-upgrade" && agent.operationStatus.Result == operation.ResultSucceeded {
				agent.generation.Sysexts[0].PayloadVersion = req.KubernetesSysextUpdate.TargetPayloadVersion
			}
		}
		cluster.agents[name] = agent
		byEndpoint[endpoint] = agent
	}
	cluster.config, cluster.context = writeKubernetesUpgradeConfig(t, "v1.36.1", nodes...)

	previousDial, previousEndpoint, previousRunner := dialKatlcAgent, dialKubernetesEndpoint, operatorKubectlRunner
	t.Cleanup(func() {
		dialKatlcAgent, dialKubernetesEndpoint, operatorKubectlRunner = previousDial, previousEndpoint, previousRunner
	})
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: byEndpoint[endpoint], Close: func() error { return nil }}, nil
	}
	dialKubernetesEndpoint = func(context.Context, string) error { return cluster.endpointErr }
	operatorKubectlRunner = cluster
	return cluster
}

func healthyRolloutEtcd() *agentapi.EtcdStatus {
	return &agentapi.EtcdStatus{ClusterId: "c1", LocalMemberId: "m1", Members: []*agentapi.EtcdMember{{Id: "m1", Name: "cp-1", Healthy: true}}, Observation: testKubernetesUpgradeEtcd().After}
}

func (c *rolloutCluster) Run(ctx context.Context, argv []string) (readiness.CommandResult, error) {
	if err := ctx.Err(); err != nil {
		return readiness.CommandResult{}, err
	}
	if c.kubectlErr != nil {
		return readiness.CommandResult{}, c.kubectlErr
	}
	args := argv[3:]
	switch args[0] {
	case "get":
		node := args[2]
		data, err := json.Marshal(map[string]any{
			"metadata": map[string]any{"annotations": c.annotations[node]},
			"spec":     map[string]any{"unschedulable": c.unschedulable[node]},
		})
		return readiness.CommandResult{Stdout: string(data)}, err
	case "patch":
		var patch struct {
			Metadata struct {
				Annotations map[string]*string `json:"annotations"`
			} `json:"metadata"`
			Spec map[string]*bool `json:"spec"`
		}
		if err := json.Unmarshal([]byte(args[len(args)-1]), &patch); err != nil {
			c.t.Fatalf("patch %v: %v", args, err)
		}
		node := args[2]
		// A merge patch leaves what it does not name.
		if value, ok := patch.Spec["unschedulable"]; ok {
			c.unschedulable[node] = value != nil && *value
		}
		if c.annotations[node] == nil {
			c.annotations[node] = map[string]string{}
		}
		for key, value := range patch.Metadata.Annotations {
			if value == nil {
				delete(c.annotations[node], key)
			} else {
				c.annotations[node][key] = *value
			}
		}
	default:
		c.t.Fatalf("unexpected kubectl %v", args)
	}
	return readiness.CommandResult{}, nil
}

func (c *rolloutCluster) upgrade(ctx context.Context, opts kubernetesUpgradeOptions) (string, error) {
	opts.clusterConfig, opts.configPath, opts.output = c.config, c.context, "json"
	if opts.timeout == 0 {
		opts.timeout = 50 * time.Millisecond
	}
	var stdout bytes.Buffer
	err := runKubernetesUpgrade(ctx, opts, &stdout, &bytes.Buffer{})
	return stdout.String(), err
}

// upgraded lists the nodes that were asked to change.
func (c *rolloutCluster) upgraded() []string {
	var names []string
	for name, agent := range c.agents {
		for _, req := range agent.submitRequests {
			if !req.DryRun && req.OperationKind == "kubeadm-upgrade" {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return names
}

func TestKubernetesUpgradeRerunRepeatsFailedControlPlaneChecks(t *testing.T) {
	failures := map[string]func(*rolloutCluster, bool){
		"endpoint": func(c *rolloutCluster, broken bool) {
			c.endpointErr = nil
			if broken {
				c.endpointErr = fmt.Errorf("connection refused")
			}
		},
		"etcd": func(c *rolloutCluster, broken bool) {
			status := healthyRolloutEtcd()
			if broken {
				status.ObservationError = "member cp-1: not caught up"
			}
			c.agents["cp-1"].etcdStatus = status
		},
	}
	for check, set := range failures {
		for name, nodes := range map[string][]string{"nodes left": {"cp-1", "cp-2", "worker-1"}, "no nodes left": {"cp-1"}} {
			t.Run(check+"/"+name, func(t *testing.T) {
				cluster := newRolloutCluster(t, nodes...)
				set(cluster, true)
				if _, err := cluster.upgrade(context.Background(), kubernetesUpgradeOptions{}); err == nil {
					t.Fatal("first run passed a failing check")
				}

				output, err := cluster.upgrade(context.Background(), kubernetesUpgradeOptions{})
				if err == nil || strings.Contains(output, "every node already runs") || strings.Contains(output, "rollout complete") {
					t.Fatalf("rerun passed the failing check: error = %v, output = %s", err, output)
				}
				if got := cluster.upgraded(); !slices.Equal(got, []string{"cp-1"}) {
					t.Fatalf("upgraded = %v after a failing check", got)
				}

				set(cluster, false)
				if _, err := cluster.upgrade(context.Background(), kubernetesUpgradeOptions{}); err != nil {
					t.Fatalf("rerun after repair: %v", err)
				}
				want := slices.Clone(nodes)
				slices.Sort(want)
				if got := cluster.upgraded(); !slices.Equal(got, want) {
					t.Fatalf("upgraded = %v, want %v", got, want)
				}
			})
		}
	}
}

func TestKubernetesUpgradePlanChecksControlPlaneOnce(t *testing.T) {
	cluster := newRolloutCluster(t, "cp-1", "cp-2")
	cluster.agents["cp-1"].generation.Sysexts[0].PayloadVersion = "v1.36.1"
	dials := 0
	dialKubernetesEndpoint = func(context.Context, string) error {
		dials++
		return fmt.Errorf("connection refused")
	}

	// A plan that waited would observe again within the timeout.
	previousPoll := kubernetesEndpointPollInterval
	t.Cleanup(func() { kubernetesEndpointPollInterval = previousPoll })
	kubernetesEndpointPollInterval = time.Millisecond
	output, err := cluster.upgrade(context.Background(), kubernetesUpgradeOptions{plan: true, timeout: 100 * time.Millisecond})

	if err == nil || !strings.Contains(err.Error(), "connection refused") || !strings.Contains(output, "cluster-health-failed") {
		t.Fatalf("error = %v, output = %s", err, output)
	}
	if dials != 1 {
		t.Fatalf("plan checked the endpoint %d times", dials)
	}
}

func TestKubernetesUpgradeInterruptUncordons(t *testing.T) {
	cluster := newRolloutCluster(t, "cp-1")
	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	agent := cluster.agents["cp-1"]
	promote := agent.onSubmit
	agent.onSubmit = func(req *agentapi.SubmitOperationRequest) {
		if !req.DryRun && req.OperationKind == "kubeadm-upgrade" {
			interrupt()
			return
		}
		promote(req)
	}

	_, err := cluster.upgrade(ctx, kubernetesUpgradeOptions{cordon: true, kubeconfig: "admin.conf"})
	if err == nil {
		t.Fatal("interrupted upgrade succeeded")
	}
	if cluster.unschedulable["cp-1"] {
		t.Fatalf("interrupted upgrade left the node cordoned: %v", err)
	}
}

func TestKubernetesUpgradeInterruptSaysWhatKeepsRunning(t *testing.T) {
	follow := func(c *rolloutCluster) string {
		return "katlctl operations status upgrade-cp-1 --config " + c.config + " --node cp-1 --watch"
	}
	for name, test := range map[string]struct {
		// interruptAt is the operation kind whose wait is interrupted, or
		// empty to interrupt the control-plane check after the upgrade.
		interruptAt string
		cordon      bool
		want        func(*rolloutCluster) []string
		absent      string
	}{
		"etcd preparation": {interruptAt: "kubeadm-upgrade-prepare", want: func(c *rolloutCluster) []string {
			return []string{"upgrade-cp-1 keeps running", follow(c), "rerun the upgrade"}
		}},
		"node upgrade": {interruptAt: "kubeadm-upgrade", cordon: true, want: func(c *rolloutCluster) []string {
			return []string{"restored scheduling on node cp-1", "upgrade-cp-1 keeps running", follow(c), "rerun the upgrade"}
		}},
		"control-plane check": {want: func(*rolloutCluster) []string { return []string{"rerun the upgrade"} }, absent: "keeps running"},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newRolloutCluster(t, "cp-1")
			ctx, interrupt := context.WithCancel(context.Background())
			defer interrupt()
			agent := cluster.agents["cp-1"]
			promote := agent.onSubmit
			agent.onSubmit = func(req *agentapi.SubmitOperationRequest) {
				if !req.DryRun && req.OperationKind == test.interruptAt {
					agent.operationStatus = &agentapi.OperationStatus{Phase: "running"}
					interrupt()
					return
				}
				promote(req)
			}
			if test.interruptAt == "" {
				dialKubernetesEndpoint = func(context.Context, string) error {
					interrupt()
					return context.Canceled
				}
			}

			output, err := cluster.upgrade(ctx, kubernetesUpgradeOptions{cordon: test.cordon, kubeconfig: map[bool]string{true: "admin.conf"}[test.cordon]})

			if err == nil || err.Error() != "Kubernetes upgrade interrupted at node cp-1" {
				t.Fatalf("error = %v", err)
			}
			var report kubernetesUpgradeReport
			if err := json.Unmarshal([]byte(output), &report); err != nil {
				t.Fatal(err)
			}
			if report.RecoveryRequired || len(report.Nodes) != 1 || report.Nodes[0].Result != "interrupted" || report.Nodes[0].RecoveryRequired {
				t.Fatalf("report = %s", output)
			}
			for _, want := range test.want(cluster) {
				if !strings.Contains(report.NextAction, want) {
					t.Errorf("next action %q does not say %q", report.NextAction, want)
				}
			}
			if test.absent != "" && strings.Contains(report.NextAction, test.absent) {
				t.Errorf("next action %q says %q", report.NextAction, test.absent)
			}
			if cluster.unschedulable["cp-1"] {
				t.Error("node left cordoned")
			}
		})
	}
}

func TestKubernetesUpgradeRerunNamesUnresolvedOperation(t *testing.T) {
	failed := &agentapi.OperationStatus{OperationId: "failed-1", OperationKind: "kubeadm-upgrade", Terminal: true, Result: operation.ResultFailedNeedsRepair, RecoveryRequired: true, FailureReason: "etcd did not return", NextAction: "repair the etcd member"}
	preparation := &agentapi.OperationStatus{OperationId: "prepare-2", OperationKind: "kubeadm-upgrade-prepare", Terminal: true, Result: operation.ResultSucceeded}
	succeeded := &agentapi.OperationStatus{OperationId: "upgrade-2", OperationKind: "kubeadm-upgrade", Terminal: true, Result: operation.ResultSucceeded}
	beforeMutation := &agentapi.OperationStatus{OperationId: "upgrade-3", OperationKind: "kubeadm-upgrade", Terminal: true, Result: "failed", FailureReason: "download failed"}
	for name, test := range map[string]struct {
		// operations is newest first, as the agent lists them.
		operations []*agentapi.OperationStatus
		named      bool
	}{
		"failed upgrade":                     {operations: []*agentapi.OperationStatus{preparation, failed}, named: true},
		"retried and failed before mutation": {operations: []*agentapi.OperationStatus{beforeMutation, failed}, named: true},
		"superseded by a later upgrade":      {operations: []*agentapi.OperationStatus{succeeded, failed}},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newRolloutCluster(t, "cp-1")
			agent := cluster.agents["cp-1"]
			agent.operations = &agentapi.ListOperationsResponse{Operations: test.operations}
			var stderr bytes.Buffer
			var beforeRetry string
			promote := agent.onSubmit
			agent.onSubmit = func(req *agentapi.SubmitOperationRequest) {
				if beforeRetry == "" {
					beforeRetry = stderr.String() + "\n"
				}
				promote(req)
			}

			err := runKubernetesUpgrade(context.Background(), kubernetesUpgradeOptions{clusterConfig: cluster.config, configPath: cluster.context, timeout: time.Second, output: "text"}, &bytes.Buffer{}, &stderr)

			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"failed-1", "etcd did not return", "repair the etcd member"} {
				if strings.Contains(beforeRetry, want) != test.named {
					t.Errorf("output before the retry names %q = %v, want %v: %s", want, !test.named, test.named, beforeRetry)
				}
			}
		})
	}
}

// killedRollout leaves a node as a run that died without cleaning up would.
func killedRollout(t *testing.T, cluster *rolloutCluster, node string) {
	t.Helper()
	if err := cordonKubernetesNode(context.Background(), "admin.conf", node, "v1.36.1"); err != nil {
		t.Fatal(err)
	}
}

func TestKubernetesUpgradeRerunRestoresOnlyItsOwnCordon(t *testing.T) {
	cluster := newRolloutCluster(t, "cp-1", "cp-2", "worker-1", "worker-2")
	opts := kubernetesUpgradeOptions{cordon: true, kubeconfig: "admin.conf"}
	// cp-1 was upgraded and worker-1 was not when the earlier run died.
	cluster.agents["cp-1"].generation.Sysexts[0].PayloadVersion = "v1.36.1"
	killedRollout(t, cluster, "cp-1")
	killedRollout(t, cluster, "worker-1")
	cluster.unschedulable["cp-2"], cluster.unschedulable["worker-2"] = true, true

	planned := opts
	planned.plan = true
	if output, err := cluster.upgrade(context.Background(), planned); err != nil {
		t.Fatalf("plan: %v\n%s", err, output)
	}
	if !cluster.unschedulable["cp-1"] || !cluster.unschedulable["worker-1"] {
		t.Fatal("plan changed scheduling")
	}

	if _, err := cluster.upgrade(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"cp-1": false, "cp-2": true, "worker-1": false, "worker-2": true}
	for node, unschedulable := range want {
		if cluster.unschedulable[node] != unschedulable {
			t.Errorf("%s unschedulable = %v, want %v", node, cluster.unschedulable[node], unschedulable)
		}
	}
}

func TestKubernetesUpgradeRerunRestoresCordonWithNoNodesLeft(t *testing.T) {
	cluster := newRolloutCluster(t, "cp-1", "worker-1")
	for _, name := range []string{"cp-1", "worker-1"} {
		cluster.agents[name].generation.Sysexts[0].PayloadVersion = "v1.36.1"
		killedRollout(t, cluster, name)
	}
	if _, err := cluster.upgrade(context.Background(), kubernetesUpgradeOptions{cordon: true, kubeconfig: "admin.conf"}); err != nil {
		t.Fatal(err)
	}
	if cluster.unschedulable["cp-1"] || cluster.unschedulable["worker-1"] {
		t.Fatalf("unschedulable = %v", cluster.unschedulable)
	}
}

func TestKubernetesUpgradeRerunWaitsForRunningOperation(t *testing.T) {
	for _, version := range []string{"v1.36.0", "v1.36.1"} {
		t.Run(version, func(t *testing.T) {
			cluster := newRolloutCluster(t, "cp-1", "cp-2")
			agent := cluster.agents["cp-1"]
			agent.generation.Sysexts[0].PayloadVersion = version
			agent.nodeStatus.ActiveOperationIds = []string{"running-1"}
			agent.operationStatus = &agentapi.OperationStatus{OperationId: "running-1", OperationKind: "kubeadm-upgrade", Phase: "health-check-running"}

			_, err := cluster.upgrade(context.Background(), kubernetesUpgradeOptions{})
			if err == nil || !strings.Contains(err.Error(), "running-1") {
				t.Fatalf("error = %v", err)
			}
			if got := len(agent.submitRequests) + len(cluster.agents["cp-2"].submitRequests); got != 0 {
				t.Fatalf("submitted %d requests beside a running upgrade", got)
			}
		})
	}
}

func TestKubernetesUpgradeChecksRejectIncompleteEtcdEvidence(t *testing.T) {
	for name, edit := range map[string]func(*agentapi.EtcdStatus){
		"no direct observation": func(status *agentapi.EtcdStatus) { status.Observation = nil },
		"unhealthy member":      func(status *agentapi.EtcdStatus) { status.Observation.Members[0].Healthy = false },
		"learner":               func(status *agentapi.EtcdStatus) { status.Observation.Members[0].Learner = true },
		"local member absent":   func(status *agentapi.EtcdStatus) { status.Observation.LocalMemberId = "m9" },
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newRolloutCluster(t, "cp-1")
			cluster.agents["cp-1"].generation.Sysexts[0].PayloadVersion = "v1.36.1"
			status := healthyRolloutEtcd()
			status.Observation = proto.Clone(status.Observation).(*agentapi.EtcdObservation)
			edit(status)
			cluster.agents["cp-1"].etcdStatus = status
			if output, err := cluster.upgrade(context.Background(), kubernetesUpgradeOptions{}); err == nil {
				t.Fatalf("accepted: %s", output)
			}
		})
	}
}

func TestKubernetesUpgradeKeepsCordonSetAfterAnEarlierRolloutsMark(t *testing.T) {
	for name, version := range map[string]string{"pending node": "v1.36.0", "upgraded node": "v1.36.1"} {
		t.Run(name, func(t *testing.T) {
			cluster := newRolloutCluster(t, "cp-1", "worker-1")
			cluster.agents["cp-1"].generation.Sysexts[0].PayloadVersion = version
			cluster.agents["worker-1"].generation.Sysexts[0].PayloadVersion = version
			// An earlier rollout died, the node was uncordoned by hand, which
			// leaves the mark, and it was later cordoned by hand.
			if err := cordonKubernetesNode(context.Background(), "admin.conf", "worker-1", "v1.36.0"); err != nil {
				t.Fatal(err)
			}
			cluster.unschedulable["worker-1"] = true

			if output, err := cluster.upgrade(context.Background(), kubernetesUpgradeOptions{cordon: true, kubeconfig: "admin.conf"}); err != nil {
				t.Fatalf("upgrade: %v\n%s", err, output)
			}
			if !cluster.unschedulable["worker-1"] {
				t.Fatal("uncordoned a node cordoned by hand")
			}
			if mark, ok := cluster.annotations["worker-1"][upgradeCordonAnnotation]; ok {
				t.Fatalf("stale mark left: %q", mark)
			}
		})
	}
}
