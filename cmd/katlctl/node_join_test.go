package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/bootstrap/cluster"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlc/transport"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func TestNodeJoin(t *testing.T) {
	for _, test := range []struct {
		name                           string
		role                           inventory.SystemRole
		resume, source, bundle         bool
		promotion, receipt, superseded bool
		recovering, timeout            bool
		noControlPlane, badCoordinator bool
		// outage is how the coordinator fails until it answers: "check-eof" and
		// "check-timeout" at its readiness check, "material-eof" at the join
		// material request after the check passed, "credential" and "target-eof"
		// (the target drops the join readiness check) for good.
		outage string
		forged bool
	}{
		{name: "control plane", role: inventory.RoleControlPlane},
		{name: "worker", role: inventory.RoleWorker},
		{name: "recovering coordinator", role: inventory.RoleWorker, recovering: true},
		{name: "coordinator times out", role: inventory.RoleWorker, timeout: true},
		{name: "coordinator drops the readiness check", role: inventory.RoleWorker, outage: "check-eof"},
		{name: "coordinator readiness check times out", role: inventory.RoleWorker, outage: "check-timeout"},
		{name: "coordinator drops the join material request", role: inventory.RoleWorker, outage: "material-eof"},
		{name: "coordinator credential failure", role: inventory.RoleWorker, outage: "credential"},
		{name: "target drops the readiness check", role: inventory.RoleWorker, outage: "target-eof"},
		{name: "no control plane", role: inventory.RoleWorker, noControlPlane: true},
		{name: "explicit worker coordinator", role: inventory.RoleWorker, badCoordinator: true},
		{name: "promoted worker with interrupted receipt", role: inventory.RoleWorker, receipt: true},
		{name: "ready worker with pending promotion", role: inventory.RoleWorker, promotion: true},
		{name: "superseded source with pending promotion", role: inventory.RoleWorker, promotion: true, superseded: true},
		{name: "resume trial boot", role: inventory.RoleControlPlane, resume: true},
		{name: "source credentials", role: inventory.RoleWorker, source: true},
		{name: "compiled bundle", role: inventory.RoleWorker, bundle: true},
		{name: "forged extension attestation", role: inventory.RoleWorker, forged: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeClusterConfig(t)
			coordinatorAddress, targetAddress := "10.0.0.11", "10.0.0.12"
			if !test.source {
				coordinatorAddress, targetAddress = "10.0.0.21", "10.0.0.22"
			}
			offlineRole := inventory.RoleControlPlane
			if test.recovering || test.noControlPlane || test.badCoordinator || test.outage != "" {
				offlineRole = inventory.RoleWorker
			}
			enrollments := []workstation.Node{
				{Name: "cp-1", ManagementEndpoint: coordinatorAddress + ":9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine-cp-1"},
				{Name: "node-2", ManagementEndpoint: targetAddress + ":9443", SystemRole: test.role, EnrollmentID: "enrollment-node-2", MachineID: "machine-node-2"},
			}
			if !test.source {
				enrollments = append(enrollments, workstation.Node{Name: "offline", ManagementEndpoint: "192.0.2.99:9443", SystemRole: offlineRole, EnrollmentID: "enrollment-offline", MachineID: "machine-offline"})
			}
			writeTestEnrollmentContext(t, "lab", enrollments...)
			if _, _, err := ensureManagementIdentity("lab", &bytes.Buffer{}); err != nil {
				t.Fatal(err)
			}
			source := configBundleSource() + fmt.Sprintf(`    - name: node-2
      controlPlane: %t
      kubernetes:
        kubelet:
          configFile: kubelet.yaml
        labels:
          test.example/join: preserved
      management:
        address: 10.0.0.12
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-node-2-root
    - name: offline
      controlPlane: %t
      management:
        address: 192.0.2.99
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-offline-root
`, test.role == inventory.RoleControlPlane, offlineRole == inventory.RoleControlPlane)
			if test.noControlPlane {
				source = strings.Replace(source, "controlPlane: true", "controlPlane: false", 1)
			}
			if test.forged {
				fixtureLookups(t)
				serveExtensionRegistry(t, &extensionRegistry{bundle: admissionFixture(t, "bad-signature")})
				source = withExtensionSelection(t, source)
			}
			if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(filepath.Dir(path), "kubelet.yaml"), []byte("apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nmaxPods: 121\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if test.bundle {
				archive, _, err := configbundle.BuildArchive(configbundle.BuildRequest{SourcePath: path})
				if err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(filepath.Dir(path), "cluster.katlcfg")
				if err := os.WriteFile(path, archive, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var sourceCA string
			if test.source {
				createTestManagementSecrets(t, path)
				identity, err := readManagementIdentity(filepath.Join(filepath.Dir(path), defaultManagementSecrets))
				if err != nil {
					t.Fatal(err)
				}
				sourceCA = identity.CertificateAuthority.Certificate
				t.Setenv("KATLCTL_CONFIG", filepath.Join(t.TempDir(), "missing-context.yaml"))
			}
			coordinator := &fakeKatlcAgentClient{
				nodeStatus: &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "current", Kubernetes: &agentapi.KubernetesStatus{State: "ready", Role: "control-plane", NodeName: "cp-1", KubeletActive: true, ControlPlaneComponentsReady: true}},
				generation: &agentapi.Generation{GenerationId: "current", CommitState: "committed", HealthState: "healthy", BootState: "good"},
			}
			coordinatorReads := 0
			coordinator.onGetNodeStatus = func() {
				coordinatorReads++
				if test.recovering || test.timeout {
					kubernetes := coordinator.nodeStatus.Kubernetes
					kubernetes.KubeletActive = !test.recovering || coordinatorReads > 1
					kubernetes.NodeReady = kubernetes.KubeletActive
					kubernetes.ControlPlaneComponentsReady = test.recovering && coordinatorReads > 2
					switch {
					case !kubernetes.KubeletActive:
						kubernetes.State = "waiting-for-kubelet"
						kubernetes.FailureReason = "kubelet is not active"
					case !kubernetes.ControlPlaneComponentsReady:
						kubernetes.State = "waiting-for-control-plane"
						kubernetes.FailureReason = "local Kubernetes API or control-plane pods are not ready"
					default:
						kubernetes.State, kubernetes.FailureReason = "ready", ""
					}
					coordinator.generation.CommitState = "trial"
					coordinator.generation.HealthState = "unknown"
					if coordinatorReads > 3 {
						coordinator.generation.CommitState = "committed"
						coordinator.generation.HealthState = "healthy"
					}
				}
				coordinator.nodeStatusErr = nil
				switch {
				case test.outage == "check-eof" && coordinatorReads <= 3:
					coordinator.nodeStatusErr = grpcstatus.Error(codes.Unavailable, "error reading from server: EOF")
				case test.outage == "check-timeout" && coordinatorReads <= 3:
					coordinator.nodeStatusErr = grpcstatus.Error(codes.Unavailable, "dial tcp 10.0.0.21:9443: i/o timeout")
				case test.outage == "credential":
					coordinator.nodeStatusErr = grpcstatus.Error(codes.Unavailable, "authentication handshake failed: x509: certificate signed by unknown authority")
				}
			}
			target := &fakeKatlcAgentClient{
				nodeStatus: &agentapi.NodeStatus{MachineId: "machine-node-2", CurrentGenerationId: "0", AgentStartId: "before", BootHealthState: "healthy", Kubernetes: &agentapi.KubernetesStatus{State: "not-configured"}},
				generation: &agentapi.Generation{GenerationId: "0", CommitState: "committed", HealthState: "healthy", BootState: "good"},
			}
			if test.source {
				coordinator.nodeStatus.EnrollmentId, coordinator.nodeStatus.MachineId, coordinator.nodeStatus.InventoryNodeName = "current-cp-1", "current-machine-cp-1", "cp-1"
				target.nodeStatus.EnrollmentId, target.nodeStatus.MachineId, target.nodeStatus.InventoryNodeName = "current-node-2", "current-machine-node-2", "node-2"
			}
			joined := func() {
				target.nodeStatus.CurrentGenerationId = "bootstrap-join-example-candidate"
				target.nodeStatus.Kubernetes = &agentapi.KubernetesStatus{State: "ready", Role: string(test.role), NodeName: "node-2", KubeletActive: true, ControlPlaneComponentsReady: true, NodeReady: true}
				target.generation = &agentapi.Generation{GenerationId: target.nodeStatus.CurrentGenerationId, CommitState: "committed", HealthState: "healthy", BootState: "good"}
				if target.operations != nil {
					for _, op := range target.operations.Operations {
						op.Result, op.RecoveryRequired = "succeeded", false
					}
				}
			}
			if test.promotion {
				target.nodeStatus.Kubernetes = &agentapi.KubernetesStatus{State: "ready", Role: "worker", NodeName: "node-2", KubeletActive: true, NodeReady: true}
				target.operations = &agentapi.ListOperationsResponse{Operations: []*agentapi.OperationStatus{{OperationId: "failed-promotion", OperationKind: "bootstrap-join-worker", PreviousGenerationId: "0", CandidateGenerationId: "bootstrap-join-example-candidate", Terminal: true, Result: "failed-needs-repair", RecoveryRequired: true, ResumeSupported: true}}}
			}
			if test.superseded {
				target.generation.CommitState = "superseded"
			}
			if test.receipt {
				joined()
				target.operations = &agentapi.ListOperationsResponse{Operations: []*agentapi.OperationStatus{{OperationId: "interrupted-receipt", OperationKind: "bootstrap-join-worker", PreviousGenerationId: "0", CandidateGenerationId: "bootstrap-join-example-candidate", Terminal: true, Result: "failed-needs-repair", RecoveryRequired: true, ResumeSupported: true}}}
			}
			if test.resume {
				joined()
				target.generation.CommitState = "trial"
				target.generation.HealthState = "unknown"
				target.nodeStatus.Kubernetes.KubeletActive = false
				target.onReboot = func(*agentapi.RebootRequest) { joined(); target.nodeStatus.AgentStartId = "after" }
			}
			previousDial, previousJoin := dialKatlcAgent, runAgentNodeJoin
			t.Cleanup(func() { dialKatlcAgent = previousDial; runAgentNodeJoin = previousJoin })
			repeating := false
			dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
				client := target
				switch endpoint {
				case targetAddress + ":9443":
				case coordinatorAddress + ":9443":
					if repeating || test.resume {
						t.Fatal("completed/resuming join contacted a coordinator")
					}
					client = coordinator
				case "192.0.2.99:9443":
					if !test.timeout {
						t.Fatalf("contacted unrelated endpoint %s", endpoint)
					}
					client = &fakeKatlcAgentClient{
						nodeStatus: &agentapi.NodeStatus{MachineId: "machine-offline", CurrentGenerationId: "0", Kubernetes: &agentapi.KubernetesStatus{State: "not-configured"}},
						generation: &agentapi.Generation{GenerationId: "0", CommitState: "committed", HealthState: "healthy"},
					}
				default:
					t.Fatalf("contacted unrelated endpoint %s", endpoint)
				}
				return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
			}
			joins := 0
			runAgentNodeJoin = func(ctx context.Context, request cluster.Request, node string, deps cluster.AgentBootstrapDependencies) (cluster.Result, error) {
				joins++
				if (test.outage == "material-eof" || test.outage == "target-eof") && joins == 1 {
					// The coordinator answered the readiness check, then dropped the
					// join material request, as an agent shutting down does.
					return cluster.RunAgentNodeJoin(ctx, request, node, cluster.AgentBootstrapDependencies{
						Connector: droppingJoinMaterialConnector{dropStatus: map[bool]string{true: "node-2"}[test.outage == "target-eof"]},
						Actor:     deps.Actor,
					})
				}
				if test.resume || repeating {
					t.Fatal("repeated membership transition")
				}
				if test.recovering && coordinatorReads <= 3 {
					t.Fatal("join started before the coordinator's generation was committed and healthy")
				}
				if node != "node-2" || request.InitNode != "cp-1" || deps.Actor != "katlctl node join" {
					t.Fatalf("join node=%s request=%+v actor=%s", node, request, deps.Actor)
				}
				plan, err := inventory.PlanInventory(inventory.PlanRequest{Inventory: request.Inventory, InitNode: request.InitNode})
				if err != nil {
					return cluster.Result{}, fmt.Errorf("plan node join: %w", err)
				}
				if request.ClusterName != "lab" || plan.ControlPlaneEndpoint.String() != "api.katl.test:6443" || plan.KubernetesVersion != "v1.36.1" || plan.KubernetesBundleRef == "" || plan.KubernetesBundleSource == "" {
					t.Fatalf("join lost complete cluster configuration: %+v", request)
				}
				if len(plan.Nodes) != 2 {
					t.Fatalf("join participants = %+v", plan.Nodes)
				}
				for _, planned := range plan.Nodes {
					observed := coordinator.nodeStatus
					address := coordinatorAddress
					ref, intent := "control-plane", inventory.IntentControlPlane
					if planned.Name == "node-2" {
						observed, ref = target.nodeStatus, "node-node-2"
						address = targetAddress
						if test.role == inventory.RoleWorker {
							intent = inventory.IntentWorker
						}
						if !planned.KubeadmConfig.NodeLocalKubelet {
							t.Fatalf("join lost per-node native configuration: %+v", planned)
						}
					}
					if planned.ManagementEndpoint().String() != address+":9443" || planned.EnrollmentID != observed.EnrollmentId || planned.MachineID != observed.MachineId || planned.KubernetesVersion != "v1.36.1" || planned.KubeadmConfig.Ref != ref || planned.KubeadmConfig.Path != "/etc/katl/kubeadm/"+ref+"/config.yaml" || planned.KubeadmConfig.Intent != intent || planned.Access.Method != "agent" {
						t.Fatalf("join input differs from desired configuration or current enrollment: %+v", planned)
					}
				}
				if sourceCA != "" {
					credentials := transport.ClientCredentialsFromContext(ctx)
					if credentials == nil || credentials.CACertificate != sourceCA {
						t.Fatal("join connector did not receive the source management credentials")
					}
				}
				for _, node := range request.Inventory.Nodes {
					if node.Name != "cp-1" && node.Name != "node-2" {
						t.Fatalf("unrelated join participant %s", node.Name)
					}
				}
				joined()
				return cluster.Result{}, nil
			}

			var stdout, stderr bytes.Buffer
			args := []string{"node", "join", "node-2", "--config", path, "--output", "json"}
			if test.timeout || test.noControlPlane || test.badCoordinator {
				args = append(args, "--timeout", "1s")
			}
			if test.badCoordinator {
				args = append(args, "--coordinator", "offline")
			}
			if test.timeout || test.noControlPlane || test.badCoordinator {
				err := run(t.Context(), args, &stdout, &stderr)
				want := []string{"must contain at least one control-plane node", "check the node roles in the cluster configuration"}
				switch {
				case test.timeout:
					want = []string{
						"cp-1: local Kubernetes API or control-plane pods are not ready",
						"offline: Kubernetes is not configured on this control plane",
						"katlctl node status cp-1 --config " + path,
						"katlctl node status offline --config " + path,
						"retry node join", "--coordinator",
					}
					if !errors.Is(err, context.DeadlineExceeded) || coordinatorReads < 2 || !strings.Contains(stderr.String(), "coordinator=cp-1 status=waiting") {
						t.Errorf("expected a bounded wait with progress, got reads=%d error=%v stderr=%s", coordinatorReads, err, &stderr)
					}
				case test.badCoordinator:
					want = []string{`--coordinator "offline" is not a control plane in --config`}
				}
				for _, part := range want {
					if err == nil || !strings.Contains(err.Error(), part) {
						t.Errorf("error = %v, want %q", err, part)
					}
				}
				if !test.timeout && (errors.Is(err, context.DeadlineExceeded) || coordinatorReads != 0 || strings.Contains(stderr.String(), "status=waiting")) {
					t.Errorf("invalid coordinator selection waited, reads=%d stderr=%s", coordinatorReads, &stderr)
				}
				if err != nil && strings.Contains(err.Error(), "katlctl cluster bootstrap") {
					t.Errorf("join failure offers bootstrap instead of recovery: %v", err)
				}
				if joins != 0 {
					t.Fatal("refused request attempted membership change")
				}
				return
			}
			if test.forged {
				err := run(t.Context(), args, &stdout, &stderr)
				if err == nil || !strings.Contains(err.Error(), "failed provenance verification") || !strings.Contains(err.Error(), "no node was changed") || joins != 0 {
					t.Fatalf("a forged attestation reached the join: joins=%d error=%v", joins, err)
				}
				return
			}
			if test.outage == "target-eof" {
				err := run(t.Context(), args, &stdout, &stderr)
				// The coordinator is ready, so waiting for it would never help.
				if err == nil || !strings.Contains(err.Error(), "get node status from node-2") || strings.Contains(stderr.String(), "status=waiting") || strings.Count(stderr.String(), "status=started") != 1 || joins != 1 {
					t.Errorf("a target that drops the readiness check must stop the join at once naming it: joins=%d error=%v stderr=%s", joins, err, &stderr)
				}
				return
			}
			if test.outage == "credential" {
				err := run(t.Context(), args, &stdout, &stderr)
				if err == nil || !strings.Contains(err.Error(), "no ready control plane can coordinate the join") || strings.Contains(stderr.String(), "status=waiting") || coordinatorReads > 3 || joins != 0 {
					t.Errorf("credential failure must stop at once without waiting: reads=%d joins=%d error=%v stderr=%s", coordinatorReads, joins, err, &stderr)
				}
				return
			}
			if err := run(context.Background(), args, &stdout, &stderr); err != nil {
				t.Fatalf("join: %v\n%s", err, stderr.String())
			}
			if test.recovering {
				for _, reason := range []string{
					"kubelet is not active",
					"local Kubernetes API or control-plane pods are not ready",
					"generation current commit state=trial health state=unknown",
				} {
					if !strings.Contains(stderr.String(), "node join node=node-2 coordinator=cp-1 status=waiting reason="+reason) {
						t.Errorf("missing waiting progress for %q in %s", reason, &stderr)
					}
				}
			}
			if test.outage != "" {
				waiting := "node join node=node-2 coordinator=cp-1 status=waiting reason=" + coordinatorNotAnswering
				if !strings.Contains(stderr.String(), waiting) {
					t.Errorf("missing %q in %s", waiting, &stderr)
				}
				wantStarted := 1
				if test.outage == "material-eof" {
					wantStarted = 2
				}
				if got := strings.Count(stderr.String(), "status=started"); got != wantStarted {
					t.Errorf("join started %d times, want %d: %s", got, wantStarted, &stderr)
				}
			}
			if !strings.Contains(stdout.String(), `"result":"joined"`) {
				t.Fatalf("report = %s", stdout.String())
			}
			if test.resume {
				if joins != 0 || len(target.rebootRequests) != 1 {
					t.Fatalf("resume joins=%d reboots=%d", joins, len(target.rebootRequests))
				}
			} else if joins != 1+btoi(test.outage == "material-eof") || len(target.rebootRequests) != 0 {
				t.Fatalf("join joins=%d reboots=%d", joins, len(target.rebootRequests))
			}
			if coordinator.validateRequest != nil || target.validateRequest != nil || len(coordinator.submitRequests) != 0 || len(target.submitRequests) != 0 {
				t.Fatal("join applied node configuration")
			}

			repeating = true
			stdout.Reset()
			if err := run(context.Background(), args, &stdout, &stderr); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stdout.String(), `"result":"unchanged"`) {
				t.Fatalf("repeat report = %s", stdout.String())
			}
		})
	}
}

func TestNodeJoinRefusals(t *testing.T) {
	for _, test := range []struct{ name, state, health, next, want string }{
		{name: "no existing cluster", state: "not-configured", health: "healthy", want: "no other control plane is configured"},
		{name: "staged config", state: "not-configured", health: "healthy", next: "next", want: "reboot it before joining"},
		{name: "unhealthy generation", state: "not-configured", health: "unhealthy", want: "healthy committed generation"},
		{name: "configured but unhealthy", state: "waiting-for-kubelet", health: "healthy", want: "already configured but is not healthy"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeClusterConfig(t)
			client := &fakeKatlcAgentClient{
				nodeStatus: &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "current", BootTargetGenerationId: test.next, Kubernetes: &agentapi.KubernetesStatus{State: test.state, NodeName: "cp-1"}},
				generation: &agentapi.Generation{GenerationId: "current", CommitState: "committed", HealthState: test.health},
			}
			oldDial, oldJoin := dialKatlcAgent, runAgentNodeJoin
			t.Cleanup(func() { dialKatlcAgent = oldDial; runAgentNodeJoin = oldJoin })
			dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
				return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
			}
			runAgentNodeJoin = func(context.Context, cluster.Request, string, cluster.AgentBootstrapDependencies) (cluster.Result, error) {
				t.Fatal("refused request attempted membership change")
				return cluster.Result{}, nil
			}
			var stdout, stderr bytes.Buffer
			err := run(context.Background(), []string{"node", "join", "cp-1", "--config", path}, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error=%v, want %q", err, test.want)
			}
			if len(client.submitRequests) != 0 || len(client.rebootRequests) != 0 {
				t.Fatal("refused request mutated node")
			}
		})
	}
}

func btoi(value bool) int {
	if value {
		return 1
	}
	return 0
}

// droppingJoinMaterialConnector serves a coordinator that passes the readiness
// check and then drops the join material request, and a target that is ready.
type droppingJoinMaterialConnector struct{ dropStatus string }

func (c droppingJoinMaterialConnector) Connect(_ context.Context, node inventory.PlannedNode) (cluster.AgentConnection, error) {
	return cluster.AgentConnection{Client: droppingJoinMaterialAgent{node: node, dropStatus: node.Name == c.dropStatus}, Close: func() error { return nil }}, nil
}

type droppingJoinMaterialAgent struct {
	cluster.AgentClient
	node       inventory.PlannedNode
	dropStatus bool
}

func (a droppingJoinMaterialAgent) GetNodeStatus(context.Context, *agentapi.GetNodeStatusRequest, ...grpc.CallOption) (*agentapi.NodeStatus, error) {
	if a.dropStatus {
		return nil, grpcstatus.Error(codes.Unavailable, "error reading from server: EOF")
	}
	return &agentapi.NodeStatus{
		ApiVersion:              operation.APIVersion,
		InventoryNodeName:       a.node.Name,
		EnrollmentId:            a.node.EnrollmentID,
		MachineId:               a.node.MachineID,
		CurrentGenerationId:     "0",
		SupportedOperationKinds: []string{"bootstrap-init", "bootstrap-join-worker"},
	}, nil
}

func (droppingJoinMaterialAgent) CreateWorkerJoinMaterial(context.Context, *agentapi.CreateWorkerJoinMaterialRequest, ...grpc.CallOption) (*agentapi.CreateWorkerJoinMaterialResponse, error) {
	return nil, grpcstatus.Error(codes.Unavailable, "error reading from server: EOF")
}
