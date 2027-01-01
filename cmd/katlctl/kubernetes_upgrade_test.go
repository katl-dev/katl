package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/payloadbundle"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/bootstrap/readiness"
	"github.com/katl-dev/katl/internal/installer/artifact"
	"github.com/katl-dev/katl/internal/installer/kubernetesbundle"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestKubernetesUpgradePlansAndRunsControlPlanesBeforeWorkers(t *testing.T) {
	nodes := []workstation.Node{
		{Name: "worker-1", ManagementEndpoint: "192.0.2.4:9443", SystemRole: inventory.RoleWorker, EnrollmentID: "enrollment-worker-1", MachineID: "machine-worker-1"},
		{Name: "cp-2", ManagementEndpoint: "192.0.2.2:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-2", MachineID: "machine-cp-2"},
		{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine-cp-1"},
	}
	clusterConfig, configPath := writeKubernetesUpgradeConfig(t, "v1.36.1", nodes...)
	clients := map[string]*fakeKatlcAgentClient{}
	var executionOrder []string
	for _, name := range []string{"cp-1", "cp-2", "worker-1"} {
		name := name
		client := &fakeKatlcAgentClient{
			nodeStatus:      &agentapi.NodeStatus{MachineId: "machine-" + name, EnrollmentId: "enrollment-" + name, InventoryNodeName: name, AgentStartId: "before-" + name, CurrentGenerationId: "gen-1"},
			generation:      &agentapi.Generation{GenerationId: "gen-1", CommitState: "committed", BootState: "good", HealthState: "healthy", Sysexts: []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: "v1.36.0", Sha256: strings.Repeat("a", 64)}}},
			submitAccepted:  &agentapi.OperationAccepted{OperationId: "internal-" + name},
			operationStatus: &agentapi.OperationStatus{Terminal: true, Result: operation.ResultSucceeded, Phase: "healthy"},
			etcdStatus:      healthyRolloutEtcd(),
		}
		client.onSubmit = func(req *agentapi.SubmitOperationRequest) {
			if !req.DryRun && req.OperationKind == "kubeadm-upgrade" {
				if len(executionOrder) == 0 {
					for _, controlPlane := range []string{"cp-1", "cp-2"} {
						prepared := false
						for _, request := range clients[controlPlane].submitRequests {
							if request.OperationKind == "kubeadm-upgrade-prepare" {
								prepared = true
							}
						}
						if !prepared {
							t.Fatalf("mutating rollout started before %s snapshot preparation", controlPlane)
						}
					}
				}
				executionOrder = append(executionOrder, name)
			}
		}
		clients[name] = client
	}
	byEndpoint := map[string]*fakeKatlcAgentClient{"192.0.2.1:9443": clients["cp-1"], "192.0.2.2:9443": clients["cp-2"], "192.0.2.4:9443": clients["worker-1"]}
	previousDial := dialKatlcAgent
	previousNow := kubernetesUpgradeNow
	previousEndpointDial := dialKubernetesEndpoint
	defer func() {
		dialKatlcAgent = previousDial
		kubernetesUpgradeNow = previousNow
		dialKubernetesEndpoint = previousEndpointDial
	}()
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: byEndpoint[endpoint], Close: func() error { return nil }}, nil
	}
	kubernetesUpgradeNow = func() time.Time { return time.Unix(42, 0).UTC() }
	dialKubernetesEndpoint = func(context.Context, string) error { return nil }
	var stdout bytes.Buffer
	if err := runKubernetesUpgrade(context.Background(), kubernetesUpgradeOptions{clusterConfig: clusterConfig, configPath: configPath, timeout: time.Minute, output: "json"}, &stdout, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout.String(), "internal-") || strings.Contains(strings.ToLower(stdout.String()), "digest") {
		t.Fatalf("output exposed internal operation data: %s", stdout.String())
	}
	var report kubernetesUpgradeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.SourceVersion != "v1.36.0" || report.TargetVersion != "v1.36.1" || len(report.Nodes) != 3 || !strings.Contains(report.NextAction, "complete") {
		t.Fatalf("report = %#v", report)
	}
	upgradeRoles := []string{"apply", "control-plane", "worker"}
	reportRoles := []string{"control-plane", "control-plane", "worker"}
	for i, name := range []string{"cp-1", "cp-2", "worker-1"} {
		if report.Nodes[i].Name != name || report.Nodes[i].Role != reportRoles[i] || report.Nodes[i].Result != operation.ResultSucceeded || report.Nodes[i].Phase != "healthy" {
			t.Fatalf("node report %d = %#v", i, report.Nodes[i])
		}
		requests := clients[name].submitRequests
		if len(requests) == 0 || requests[len(requests)-1].DryRun {
			t.Fatalf("%s requests = %#v", name, requests)
		}
		body := requests[len(requests)-1].KubernetesSysextUpdate
		if body.UpgradeRole != upgradeRoles[i] || body.SourcePayloadVersion != "v1.36.0" || body.TargetPayloadVersion != "v1.36.1" {
			t.Fatalf("%s body = %#v", name, body)
		}
		if body.TargetSysextPath != "" || body.TargetSysextSha256 != "" || body.SnapshotDigest != "" || body.CandidateGenerationId == "" {
			t.Fatalf("%s request exposed internal artifact or snapshot inputs: %#v", name, body)
		}
		if len(clients[name].rebootRequests) != 0 {
			t.Fatalf("%s unexpectedly rebooted: %#v", name, clients[name].rebootRequests)
		}
	}
	if want := []string{"cp-1", "cp-2", "worker-1"}; !reflect.DeepEqual(executionOrder, want) {
		t.Fatalf("execution order = %v, want %v", executionOrder, want)
	}
}

func TestKubernetesUpgradeBundleUsesReleaseCompatibility(t *testing.T) {
	bundle, err := kubernetesUpgradeBundle(context.Background(), "v1.36.1", "")
	if err != nil {
		t.Fatalf("kubernetesUpgradeBundle() error = %v", err)
	}
	image, err := kubernetesbundle.ParseImageReference(bundle)
	if err != nil {
		t.Fatalf("ParseImageReference() error = %v", err)
	}
	if payloadbundle.Tag(image) != "" || payloadbundle.ManifestDigest(image) == "" {
		t.Fatalf("image = %#v", image)
	}
	if _, err := kubernetesUpgradeBundle(context.Background(), "v9.99.9", ""); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("unavailable version error = %v", err)
	}
}

func TestKubernetesUpgradePlanDoesNotExecute(t *testing.T) {
	clusterConfig, contextPath := writeKubernetesUpgradeConfig(t, "v1.36.1", workstation.Node{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine"})
	client := &fakeKatlcAgentClient{nodeStatus: &agentapi.NodeStatus{MachineId: "machine", EnrollmentId: "enrollment-cp-1", InventoryNodeName: "cp-1", CurrentGenerationId: "gen-1"}, generation: &agentapi.Generation{GenerationId: "gen-1", CommitState: "committed", HealthState: "healthy", Sysexts: []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: "v1.36.0"}}}}
	previous := dialKatlcAgent
	defer func() { dialKatlcAgent = previous }()
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	var stdout bytes.Buffer
	if err := run(context.Background(), []string{"kubernetes", "upgrade", "--config", clusterConfig, "--context-file", contextPath, "--plan", "--timeout", "1m", "--output", "json"}, &stdout, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if len(client.submitRequests) != 2 || !client.submitRequests[0].DryRun || client.submitRequests[1].OperationKind != "kubeadm-upgrade-prepare" || !strings.Contains(stdout.String(), `"role": "control-plane"`) || strings.Contains(stdout.String(), `"role": "apply"`) || !strings.Contains(stdout.String(), `"result": "planned"`) {
		t.Fatalf("requests=%#v output=%s", client.submitRequests, stdout.String())
	}
}

func TestKubernetesUpgradeConfigVersionChangeProducesPlan(t *testing.T) {
	clusterConfig, contextPath := writeKubernetesUpgradeConfig(t, "v1.36.1", workstation.Node{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine"})
	data, err := os.ReadFile(clusterConfig)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte("version: v1.36.1"), []byte("version: v1.36.2"), 1)
	if err := os.WriteFile(clusterConfig, data, 0o600); err != nil {
		t.Fatal(err)
	}
	client := healthyKubernetesUpgradeClient()
	previous := dialKatlcAgent
	t.Cleanup(func() { dialKatlcAgent = previous })
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	var stdout bytes.Buffer
	if err := run(context.Background(), []string{"kubernetes", "upgrade", "--config", clusterConfig, "--context-file", contextPath, "--plan", "--timeout", "1m", "--output", "json"}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(client.submitRequests) != 2 || !client.submitRequests[0].DryRun || client.submitRequests[1].OperationKind != "kubeadm-upgrade-prepare" {
		t.Fatalf("requests = %#v", client.submitRequests)
	}
	body := client.submitRequests[0].KubernetesSysextUpdate
	if body.SourcePayloadVersion != "v1.36.1" || body.TargetPayloadVersion != "v1.36.2" {
		t.Fatalf("upgrade body = %#v", body)
	}
}

func TestKubernetesUpgradeRejectsPositionalVersionBeforeConnecting(t *testing.T) {
	clusterConfig, _ := writeKubernetesUpgradeConfig(t, "v1.36.2", workstation.Node{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane})
	dialed := false
	previous := dialKatlcAgent
	t.Cleanup(func() { dialKatlcAgent = previous })
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		dialed = true
		return katlcAgentConnection{}, fmt.Errorf("unexpected dial")
	}
	err := run(context.Background(), []string{"kubernetes", "upgrade", "v1.36.1", "--config", clusterConfig, "--plan"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), `unknown command "v1.36.1"`) {
		t.Fatalf("run() error = %v", err)
	}
	if dialed {
		t.Fatal("positional version connected to a node")
	}
}

func TestKubernetesUpgradeResumeKeepsConfiguredSourceAndTarget(t *testing.T) {
	nodes := []workstation.Node{
		{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine-cp-1"},
		{Name: "cp-2", ManagementEndpoint: "192.0.2.2:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-2", MachineID: "machine-cp-2"},
		{Name: "worker-1", ManagementEndpoint: "192.0.2.3:9443", SystemRole: inventory.RoleWorker, EnrollmentID: "enrollment-worker-1", MachineID: "machine-worker-1"},
	}
	clusterConfig, contextPath := writeKubernetesUpgradeConfig(t, "v1.36.2", nodes...)
	clients := map[string]*fakeKatlcAgentClient{}
	for _, node := range nodes {
		version := "v1.36.1"
		if node.Name == "cp-1" {
			version = "v1.36.2"
		}
		clients[node.ManagementEndpoint] = &fakeKatlcAgentClient{
			nodeStatus: &agentapi.NodeStatus{MachineId: node.MachineID, EnrollmentId: node.EnrollmentID, InventoryNodeName: node.Name, CurrentGenerationId: "gen-1"},
			generation: &agentapi.Generation{GenerationId: "gen-1", CommitState: "committed", HealthState: "healthy", Sysexts: []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: version}}},
			etcdStatus: healthyRolloutEtcd(),
		}
	}
	previous := dialKatlcAgent
	t.Cleanup(func() { dialKatlcAgent = previous })
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: clients[endpoint], Close: func() error { return nil }}, nil
	}
	previousEndpoint := dialKubernetesEndpoint
	t.Cleanup(func() { dialKubernetesEndpoint = previousEndpoint })
	dialKubernetesEndpoint = func(context.Context, string) error { return nil }
	var stdout bytes.Buffer
	if err := run(context.Background(), []string{"kubernetes", "upgrade", "--config", clusterConfig, "--context-file", contextPath, "--plan", "--timeout", "1m", "--output", "json"}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(clients["192.0.2.1:9443"].submitRequests) != 0 {
		t.Fatalf("completed node requests = %#v", clients["192.0.2.1:9443"].submitRequests)
	}
	for _, endpoint := range []string{"192.0.2.2:9443", "192.0.2.3:9443"} {
		requests := clients[endpoint].submitRequests
		if len(requests) == 0 || !requests[0].DryRun {
			t.Fatalf("%s requests = %#v", endpoint, requests)
		}
		body := requests[0].KubernetesSysextUpdate
		if body.SourcePayloadVersion != "v1.36.1" || body.TargetPayloadVersion != "v1.36.2" {
			t.Fatalf("%s upgrade body = %#v", endpoint, body)
		}
	}
}

func TestKubernetesUpgradeLocalArtifactPreview(t *testing.T) {
	clusterConfig, contextPath := writeKubernetesUpgradeConfig(t, "v1.36.2", workstation.Node{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine"})
	local := writeKubernetesUpgradeArtifact(t, "v1.36.2")
	client := healthyKubernetesUpgradeClient()
	previous := dialKatlcAgent
	t.Cleanup(func() { dialKatlcAgent = previous })
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	var stdout bytes.Buffer
	err := run(context.Background(), []string{"kubernetes", "upgrade", "--config", clusterConfig, "--context-file", contextPath, "--artifact", local.Path, "--plan", "--timeout", "1m", "--output", "json"}, &stdout, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(client.stageArtifact) != 1 {
		t.Fatalf("preview staged %d artifact chunks, want 1", len(client.stageArtifact))
	}
	if len(client.submitRequests) != 2 || !client.submitRequests[0].DryRun || client.submitRequests[1].OperationKind != "kubeadm-upgrade-prepare" {
		t.Fatalf("requests = %#v", client.submitRequests)
	}
	body := client.submitRequests[0].KubernetesSysextUpdate
	if body.TargetSysextPath != kubernetesUpgradeArtifactLogicalPath(kubernetesUpgradeArtifactLocalRef(local.SHA256)) || body.TargetSysextSha256 != local.SHA256 || body.TargetSysextSizeBytes != local.SizeBytes || body.KubernetesBundleRef != "" {
		t.Fatalf("local plan body = %#v", body)
	}
	var report kubernetesUpgradeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Artifact != local.Path || report.Bundle != "" || !report.Plan {
		t.Fatalf("report = %#v", report)
	}
}

func TestKubernetesUpgradeUploadsLocalArtifactBeforeOnlineOperation(t *testing.T) {
	clusterConfig, configPath := writeKubernetesUpgradeConfig(t, "v1.36.2", workstation.Node{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine"})
	local := writeKubernetesUpgradeArtifact(t, "v1.36.2")
	client := healthyKubernetesUpgradeClient()
	previousDial := dialKatlcAgent
	previousEndpoint := dialKubernetesEndpoint
	t.Cleanup(func() {
		dialKatlcAgent = previousDial
		dialKubernetesEndpoint = previousEndpoint
	})
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	dialKubernetesEndpoint = func(context.Context, string) error { return nil }
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"kubernetes", "upgrade", "--config", clusterConfig, "--context-file", configPath, "--artifact", local.Path, "--timeout", "1m", "--output", "json"}, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if len(client.stageArtifact) != 1 {
		t.Fatalf("staged chunks = %d, want 1", len(client.stageArtifact))
	}
	first := client.stageArtifact[0]
	if first.Kind != "StageKubernetesUpgradeArtifactRequest" || first.Actor != "katlctl kubernetes upgrade" || first.ExpectedMachineId != "machine" || first.Sha256 != local.SHA256 || first.SizeBytes != local.SizeBytes || string(first.Chunk) != "local kubernetes upgrade" {
		t.Fatalf("first staged chunk = %#v", first)
	}
	if len(client.submitRequests) != 3 || !client.submitRequests[0].DryRun || client.submitRequests[2].DryRun {
		t.Fatalf("requests = %#v", client.submitRequests)
	}
	body := client.submitRequests[len(client.submitRequests)-1].KubernetesSysextUpdate
	if body.TargetSysextPath != kubernetesUpgradeArtifactLogicalPath(kubernetesUpgradeArtifactLocalRef(local.SHA256)) || body.KubernetesBundleRef != "" {
		t.Fatalf("operation body = %#v", body)
	}
	if len(client.rebootRequests) != 0 {
		t.Fatalf("online upgrade rebooted: %#v", client.rebootRequests)
	}
	if !strings.Contains(stderr.String(), "uploading local Kubernetes v1.36.2 image") {
		t.Fatalf("progress = %q", stderr.String())
	}
}

func TestKubernetesUpgradeRejectsMismatchedLocalArtifactVersion(t *testing.T) {
	clusterConfig, contextPath := writeKubernetesUpgradeConfig(t, "v1.36.1", workstation.Node{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine"})
	local := writeKubernetesUpgradeArtifact(t, "v1.36.2")
	dialed := false
	previous := dialKatlcAgent
	t.Cleanup(func() { dialKatlcAgent = previous })
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		dialed = true
		return katlcAgentConnection{}, fmt.Errorf("unexpected dial")
	}
	err := runKubernetesUpgrade(context.Background(), kubernetesUpgradeOptions{clusterConfig: clusterConfig, configPath: contextPath, artifact: local.Path, timeout: time.Minute, output: "text"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "does not match spec.kubernetes.version") {
		t.Fatalf("runKubernetesUpgrade() error = %v", err)
	}
	if dialed {
		t.Fatal("mismatched artifact connected to a node")
	}
}

func TestKubernetesUpgradeLocalArtifactExplainsAgentUpgradeRequirement(t *testing.T) {
	local := writeKubernetesUpgradeArtifact(t, "v1.36.2")
	client := &fakeKatlcAgentClient{stageArtifactErr: status.Error(codes.Unimplemented, "old agent")}
	target := kubernetesUpgradeTarget{machineID: "machine", generation: "generation-1", node: workstation.TopologyNode{Name: "cp-1", EnrollmentID: "enrollment"}}
	_, err := stageKubernetesUpgradeArtifact(context.Background(), client, target, local, "cp-1", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "upgrade KatlOS to a build with local Kubernetes artifact support") {
		t.Fatalf("stageKubernetesUpgradeArtifact() error = %v", err)
	}
}

func TestKubernetesUpgradeResolvesClusterConfigWithoutContext(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "cluster.yaml")
	config := strings.Replace(configBundleSource(), "  controlPlaneEndpoint:\n    host: api.katl.test\n    port: 6443\n", "", 1)
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	topology, version, err := resolveKubernetesUpgradeTopology(context.Background(), kubernetesUpgradeOptions{clusterConfig: configPath})
	if err != nil {
		t.Fatal(err)
	}
	if len(topology.Nodes) != 1 || topology.Nodes[0].Name != "cp-1" || topology.Nodes[0].ManagementEndpoint.String() != "10.0.0.11:9443" || topology.ControlPlaneEndpoint.String() != "10.0.0.11:6443" {
		t.Fatalf("topology = %#v", topology)
	}
	if version != "v1.36.1" {
		t.Fatalf("version = %q", version)
	}
}

func TestKubernetesUpgradeCordonRequiresKubeconfig(t *testing.T) {
	err := runKubernetesUpgrade(context.Background(), kubernetesUpgradeOptions{cordon: true, timeout: time.Minute, output: "json"}, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--kubeconfig is required with --cordon") {
		t.Fatalf("runKubernetesUpgrade() error = %v", err)
	}
}

func TestKubernetesUpgradeCordon(t *testing.T) {
	for _, tc := range []struct {
		name          string
		initial       string
		readStatus    int32
		readErr       error
		cordonStatus  int32
		cleanupFailed bool
		upgradeFailed bool
		wantErr       bool
		wantSubmit    bool
		mutations     []string
	}{
		{name: "schedulable", initial: `{"spec":{"unschedulable":false}}`, wantSubmit: true, mutations: []string{"cordon", "uncordon"}},
		{name: "omitted field", initial: `{"spec":{}}`, wantSubmit: true, mutations: []string{"cordon", "uncordon"}},
		{name: "operator cordon", initial: `{"spec":{"unschedulable":true}}`, wantSubmit: true},
		{name: "operator cordon with failed upgrade", initial: `{"spec":{"unschedulable":true}}`, upgradeFailed: true, wantErr: true, wantSubmit: true},
		{name: "cordon from an earlier run", initial: `{"metadata":{"annotations":{"katl.dev/upgrade-cordon":"v1.36.1"}},"spec":{"unschedulable":true}}`, wantSubmit: true, mutations: []string{"uncordon"}},
		{name: "mark left on a schedulable node", initial: `{"metadata":{"annotations":{"katl.dev/upgrade-cordon":"v1.36.1"}},"spec":{}}`, wantSubmit: true, mutations: []string{"cordon", "uncordon"}},
		{name: "another rollout's mark on a cordoned node", initial: `{"metadata":{"annotations":{"katl.dev/upgrade-cordon":"v1.36.0"}},"spec":{"unschedulable":true}}`, wantSubmit: true, mutations: []string{"unmark"}},
		{name: "another rollout's mark on a schedulable node", initial: `{"metadata":{"annotations":{"katl.dev/upgrade-cordon":"v1.36.0"}},"spec":{}}`, wantSubmit: true, mutations: []string{"unmark", "cordon", "uncordon"}},
		{name: "temporary cordon with failed upgrade", initial: `{"spec":{}}`, upgradeFailed: true, wantErr: true, wantSubmit: true, mutations: []string{"cordon", "uncordon"}},
		{name: "read failure", readStatus: 1, wantErr: true},
		{name: "runner failure", readErr: fmt.Errorf("runner unavailable"), wantErr: true},
		{name: "invalid state", initial: "unexpected", wantErr: true},
		// A cordon that reports failure may still have applied.
		{name: "cordon failure", cordonStatus: 1, wantErr: true, mutations: []string{"cordon", "uncordon"}},
		{name: "cleanup failure", cleanupFailed: true, wantErr: true, wantSubmit: true, mutations: []string{"cordon", "uncordon", "uncordon", "uncordon", "uncordon"}},
		{name: "cleanup and upgrade failure", cleanupFailed: true, upgradeFailed: true, wantErr: true, wantSubmit: true, mutations: []string{"cordon", "uncordon", "uncordon", "uncordon", "uncordon"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.initial == "" {
				tc.initial = `{"spec":{}}`
			}
			runner := &fakeKubectlRunner{results: []readiness.CommandResult{{Stdout: tc.initial, ExitStatus: tc.readStatus}}}
			runner.errs = []error{tc.readErr}
			if len(tc.mutations) != 0 && tc.mutations[0] == "cordon" {
				runner.results = append(runner.results, readiness.CommandResult{ExitStatus: tc.cordonStatus})
			}
			if tc.cleanupFailed {
				rejected := readiness.CommandResult{ExitStatus: 1, Stderr: "cleanup rejected"}
				runner.results = append(runner.results, rejected, rejected, rejected, rejected)
			}
			previousDelay := cordonRestoreRetryDelay
			cordonRestoreRetryDelay = time.Millisecond
			t.Cleanup(func() { cordonRestoreRetryDelay = previousDelay })
			previous := operatorKubectlRunner
			operatorKubectlRunner = runner
			t.Cleanup(func() { operatorKubectlRunner = previous })
			terminal := &agentapi.OperationStatus{Terminal: true, Result: operation.ResultSucceeded, Phase: "healthy"}
			if tc.upgradeFailed {
				terminal.Result = operation.ResultFailedNeedsRepair
				terminal.FailureReason = "upgrade failed"
			}
			client := &fakeKatlcAgentClient{submitAccepted: &agentapi.OperationAccepted{OperationId: "upgrade-worker-1"}, operationStatus: terminal}
			image, err := kubernetesbundle.ParseImageReference("ghcr.io/katl-dev/kubernetes:v1.36.1-katl.1")
			if err != nil {
				t.Fatal(err)
			}

			report, err := runKubernetesUpgradeTarget(context.Background(), workstation.ResolvedTopology{}, kubernetesUpgradeOptions{cordon: true, kubeconfig: "/tmp/admin.conf", timeout: time.Minute}, kubernetesUpgradeTarget{
				node: workstation.TopologyNode{Name: "worker-1", SystemRole: "worker"}, upgradeRole: "worker", conn: katlcAgentConnection{Client: client}, machineID: "machine-worker-1", generation: "gen0", source: "v1.36.0", candidate: "gen1",
			}, image, "v1.36.1", nil, &bytes.Buffer{})
			if (err != nil) != tc.wantErr {
				t.Fatalf("upgrade error = %v", err)
			}
			if got := len(client.submitRequests) != 0; got != tc.wantSubmit {
				t.Fatalf("submitted upgrade = %v, want %v", got, tc.wantSubmit)
			}
			if tc.cleanupFailed {
				wantResult := "uncordon-failed"
				if tc.upgradeFailed {
					wantResult = operation.ResultFailedNeedsRepair
				}
				if report.Result != wantResult || !strings.Contains(report.NextAction, "kubectl annotate node worker-1 katl.dev/upgrade-cordon-") || !strings.Contains(err.Error(), "cleanup rejected") {
					t.Fatalf("cleanup report = %#v, error = %v", report, err)
				}
			} else if tc.wantSubmit && !tc.upgradeFailed && (report.Result != operation.ResultSucceeded || report.Phase != "healthy") {
				t.Fatalf("report = %#v", report)
			}
			if tc.upgradeFailed && !strings.Contains(err.Error(), "upgrade failed") {
				t.Fatalf("upgrade failure lost: %v", err)
			}

			var mutations []string
			for _, call := range runner.calls[1:] {
				switch patch := call[len(call)-1]; {
				case strings.Contains(patch, `"unschedulable":true`) && strings.Contains(patch, `"katl.dev/upgrade-cordon":"v1.36.1"`):
					mutations = append(mutations, "cordon")
				case strings.Contains(patch, `"unschedulable":null`) && strings.Contains(patch, `"katl.dev/upgrade-cordon":null`):
					mutations = append(mutations, "uncordon")
				case patch == `{"metadata":{"annotations":{"katl.dev/upgrade-cordon":null}}}`:
					mutations = append(mutations, "unmark")
				default:
					t.Fatalf("kubectl call = %#v", call)
				}
			}
			if !reflect.DeepEqual(mutations, tc.mutations) {
				t.Fatalf("cordon changes = %v, want %v", mutations, tc.mutations)
			}
		})
	}
}

func TestKubernetesUpgradeReportsRetainedSnapshots(t *testing.T) {
	clusterConfig, contextPath := writeKubernetesUpgradeConfig(t, "v1.36.1", workstation.Node{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine"})
	client := healthyKubernetesUpgradeClient()
	client.generation.Sysexts[0].PayloadVersion = "v1.36.0"
	evidence := testKubernetesUpgradeEtcd()
	evidence.RetainedSnapshots = []string{"/var/lib/etcd/katl-snapshots/new.db", "/var/lib/etcd/katl-snapshots/old.db"}
	client.operationStatus.EtcdUpgrade = evidence
	previousDial := dialKatlcAgent
	previousEndpointDial := dialKubernetesEndpoint
	t.Cleanup(func() { dialKatlcAgent = previousDial; dialKubernetesEndpoint = previousEndpointDial })
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	dialKubernetesEndpoint = func(context.Context, string) error { return nil }

	var stdout bytes.Buffer
	if err := run(context.Background(), []string{"kubernetes", "upgrade", "--config", clusterConfig, "--context-file", contextPath, "--timeout", "1m"}, &stdout, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	want := "Retained etcd snapshots on cp-1: /var/lib/etcd/katl-snapshots/new.db, /var/lib/etcd/katl-snapshots/old.db\n"
	if !strings.Contains(stdout.String(), want) {
		t.Fatalf("output missing %q:\n%s", want, stdout.String())
	}
}

func TestKubernetesUpgradeStopsAfterNodeFailure(t *testing.T) {
	nodes := []workstation.Node{
		{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine-cp-1"},
		{Name: "cp-2", ManagementEndpoint: "192.0.2.2:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-2", MachineID: "machine-cp-2"},
		{Name: "worker-1", ManagementEndpoint: "192.0.2.3:9443", SystemRole: inventory.RoleWorker, EnrollmentID: "enrollment-worker-1", MachineID: "machine-worker-1"},
	}
	clusterConfig, configPath := writeKubernetesUpgradeConfig(t, "v1.36.1", nodes...)
	clients := map[string]*fakeKatlcAgentClient{}
	for _, node := range nodes {
		client := &fakeKatlcAgentClient{
			nodeStatus:     &agentapi.NodeStatus{MachineId: node.MachineID, EnrollmentId: node.EnrollmentID, InventoryNodeName: node.Name, AgentStartId: "before-" + node.Name, CurrentGenerationId: "gen-1"},
			generation:     &agentapi.Generation{GenerationId: "gen-1", CommitState: "committed", BootState: "good", HealthState: "healthy", Sysexts: []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: "v1.36.0"}}},
			submitAccepted: &agentapi.OperationAccepted{OperationId: "upgrade-" + node.Name},
			operationStatus: &agentapi.OperationStatus{
				Terminal: true, Result: operation.ResultSucceeded,
				Phase: "healthy",
			},
			etcdStatus: healthyRolloutEtcd(),
		}
		clients[node.ManagementEndpoint] = client
	}
	clients["192.0.2.2:9443"].operationStatus = &agentapi.OperationStatus{Terminal: true, Result: operation.ResultFailedNeedsRepair, Phase: "failed", FailureReason: "kubeadm failed", RecoveryRequired: true}
	oldDial := dialKatlcAgent
	oldEndpointDial := dialKubernetesEndpoint
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: clients[endpoint], Close: func() error { return nil }}, nil
	}
	dialKubernetesEndpoint = func(context.Context, string) error { return nil }
	t.Cleanup(func() { dialKatlcAgent = oldDial; dialKubernetesEndpoint = oldEndpointDial })

	var stdout bytes.Buffer
	err := runKubernetesUpgrade(context.Background(), kubernetesUpgradeOptions{clusterConfig: clusterConfig, configPath: configPath, timeout: time.Minute, output: "json"}, &stdout, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "stopped at node cp-2") {
		t.Fatalf("runKubernetesUpgrade() error = %v", err)
	}
	for _, request := range clients["192.0.2.3:9443"].submitRequests {
		if !request.DryRun {
			t.Fatalf("worker executed after failure: %#v", request)
		}
	}
}

func writeKubernetesUpgradeConfig(t *testing.T, version string, nodes ...workstation.Node) (string, string) {
	t.Helper()
	contextPath := writeTestEnrollmentContext(t, "home", nodes...)
	var source strings.Builder
	_, _ = fmt.Fprintf(&source, "apiVersion: config.katl.dev/v1alpha1\nkind: ClusterConfig\nmetadata:\n  name: home\nspec:\n  managementAuthentication: trusted-network\n  controlPlaneEndpoint:\n    host: 192.0.2.10\n    port: 6443\n  kubernetes:\n    version: %s\n  defaults:\n    install:\n      systemDisk:\n        minSizeMiB: 32768\n    access:\n      ssh:\n        authorizedKeys:\n          - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl@example\n  nodes:\n", version)
	for _, node := range nodes {
		address := strings.TrimSuffix(node.ManagementEndpoint, ":9443")
		_, _ = fmt.Fprintf(&source, "    - name: %s\n      controlPlane: %t\n      management:\n        address: %s\n      install:\n        systemDisk:\n          byID: /dev/disk/by-id/ata-%s-root\n", node.Name, node.SystemRole == inventory.RoleControlPlane, address, node.Name)
	}
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(path, []byte(source.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, contextPath
}

func healthyKubernetesUpgradeClient() *fakeKatlcAgentClient {
	return &fakeKatlcAgentClient{
		nodeStatus: &agentapi.NodeStatus{MachineId: "machine", EnrollmentId: "enrollment-cp-1", InventoryNodeName: "cp-1", CurrentGenerationId: "gen-1"},
		generation: &agentapi.Generation{
			GenerationId: "gen-1", CommitState: "committed", BootState: "good", HealthState: "healthy",
			RuntimeArchitecture: "x86_64",
			Sysexts:             []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: "v1.36.1"}},
		},
		submitAccepted:  &agentapi.OperationAccepted{OperationId: "upgrade-cp-1"},
		operationStatus: &agentapi.OperationStatus{Terminal: true, Result: operation.ResultSucceeded, Phase: "healthy"},
		etcdStatus:      healthyRolloutEtcd(),
	}
}

func writeKubernetesUpgradeArtifact(t *testing.T, payloadVersion string) kubernetesUpgradeArtifact {
	t.Helper()
	path := filepath.Join(t.TempDir(), "katl-kubernetes-"+payloadVersion+".raw")
	contents := []byte("local kubernetes upgrade")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(contents))
	meta := artifact.LocalMeta{
		Name: "kubernetes", Kind: artifact.ArtifactSysext, Format: "sysext",
		Path: filepath.Base(path), SizeBytes: int64(len(contents)), SHA256: digest,
		Version: payloadVersion + "-katl.1", PayloadVersion: payloadVersion, Architecture: "x86_64",
		SourceRepo:       &artifact.SourceRepo{ID: "kubernetes", BaseURL: "https://pkgs.k8s.io/core:/stable:/v1.36/rpm/", Minor: "v1.36"},
		PackageVersions:  map[string]string{"kubeadm": "0:1.36.2-150500.2.1", "kubelet": "0:1.36.2-150500.2.1", "kubectl": "0:1.36.2-150500.2.1", "cri-tools": "0:1.36.0-150500.1.1"},
		RuntimeInterface: "katl-runtime-1", Created: "2026-07-24T00:00:00Z",
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".json", append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return kubernetesUpgradeArtifact{Path: path, PayloadVersion: payloadVersion, Architecture: "x86_64", SHA256: digest, SizeBytes: uint64(len(contents))}
}

func testKubernetesUpgradeEtcd() *agentapi.EtcdUpgradeEvidence {
	observed := &agentapi.EtcdObservation{ClusterId: "c1", LocalMemberId: "m1", LeaderId: "m2", BarrierIndex: 100, LocalImage: "registry.k8s.io/etcd:3.6.5-0", LocalContainerId: "etcd-container", Members: []*agentapi.EtcdMemberObservation{{Id: "m1", Name: "cp-1", Healthy: true, Version: "3.6.5", ClusterVersion: "3.6.0", StorageVersion: "3.6.0", AppliedIndex: 100}}}
	return &agentapi.EtcdUpgradeEvidence{SourceImage: "registry.k8s.io/etcd:3.6.5-0", TargetImage: "registry.k8s.io/etcd:3.6.5-0", Before: observed, After: observed, Snapshot: &agentapi.EtcdSnapshot{Path: "/var/lib/etcd/katl-snapshots/before.db", Sha256: strings.Repeat("e", 64), Revision: 42, Hash: 123, TotalKeys: 7}}
}

func TestKubernetesUpgradeWithWorkerAlreadyAtTarget(t *testing.T) {
	nodes := []workstation.Node{
		{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine-cp-1"},
		{Name: "worker-1", ManagementEndpoint: "192.0.2.3:9443", SystemRole: inventory.RoleWorker, EnrollmentID: "enrollment-worker-1", MachineID: "machine-worker-1"},
	}
	for _, test := range []struct {
		name, source, target, state, refusal string
	}{
		{name: "not joined", source: "v1.35.0", target: "v1.36.1", state: "not-configured"},
		{name: "newer patch", source: "v1.36.1", target: "v1.36.2", state: "ready"},
		{name: "newer minor", source: "v1.35.0", target: "v1.36.1", state: "ready", refusal: "katlctl node wipe worker-1 --config "},
	} {
		t.Run(test.name, func(t *testing.T) {
			clusterConfig, contextPath := writeKubernetesUpgradeConfig(t, test.target, nodes...)
			clients := map[string]*fakeKatlcAgentClient{}
			for _, node := range nodes {
				version, state := test.source, "ready"
				if node.Name == "worker-1" {
					version, state = test.target, test.state
				}
				clients[node.ManagementEndpoint] = &fakeKatlcAgentClient{
					nodeStatus: &agentapi.NodeStatus{MachineId: node.MachineID, EnrollmentId: node.EnrollmentID, InventoryNodeName: node.Name, CurrentGenerationId: "gen-1", Kubernetes: &agentapi.KubernetesStatus{State: state}},
					generation: &agentapi.Generation{GenerationId: "gen-1", CommitState: "committed", HealthState: "healthy", Sysexts: []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: version}}},
					etcdStatus: healthyRolloutEtcd(),
				}
				// An installed node gets its Kubernetes sysext with the join.
				if state == "not-configured" {
					clients[node.ManagementEndpoint].generation.Sysexts = nil
				}
			}
			previous, previousEndpoint := dialKatlcAgent, dialKubernetesEndpoint
			t.Cleanup(func() { dialKatlcAgent, dialKubernetesEndpoint = previous, previousEndpoint })
			dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
				return katlcAgentConnection{Client: clients[endpoint], Close: func() error { return nil }}, nil
			}
			dialKubernetesEndpoint = func(context.Context, string) error { return nil }

			err := run(context.Background(), []string{"kubernetes", "upgrade", "--config", clusterConfig, "--context-file", contextPath, "--plan", "--timeout", "1m"}, io.Discard, io.Discard)

			planned := len(clients["192.0.2.1:9443"].submitRequests) > 0
			if test.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), test.refusal) || !strings.Contains(err.Error(), "spec.kubernetes.version to "+test.source) || planned {
					t.Fatalf("error = %v, planned = %t", err, planned)
				}
				return
			}
			if err != nil || !planned || len(clients["192.0.2.3:9443"].submitRequests) != 0 {
				t.Fatalf("error = %v, control plane planned = %t, worker requests = %v", err, planned, clients["192.0.2.3:9443"].submitRequests)
			}
		})
	}
}

func TestKubernetesUpgradeRefusesClusterWithNoJoinedControlPlane(t *testing.T) {
	clusterConfig, contextPath := writeKubernetesUpgradeConfig(t, "v1.36.2", workstation.Node{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine"})
	client := healthyKubernetesUpgradeClient()
	client.nodeStatus.Kubernetes = &agentapi.KubernetesStatus{State: "not-configured"}
	client.generation.Sysexts = nil
	previous := dialKatlcAgent
	t.Cleanup(func() { dialKatlcAgent = previous })
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}

	err := run(context.Background(), []string{"kubernetes", "upgrade", "--config", clusterConfig, "--context-file", contextPath, "--plan", "--timeout", "1m"}, io.Discard, io.Discard)

	if err == nil || !strings.Contains(err.Error(), "katlctl cluster bootstrap") || len(client.submitRequests) != 0 {
		t.Fatalf("error = %v, requests = %v", err, client.submitRequests)
	}
}
