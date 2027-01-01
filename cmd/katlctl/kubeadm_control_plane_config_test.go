package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
)

func TestOrderControlPlanesChangesCoordinatorLast(t *testing.T) {
	nodes := []inventory.Node{{Name: "cp-3"}, {Name: "cp-1"}, {Name: "cp-2"}}
	ordered, err := orderControlPlanes(nodes, "cp-2")
	if err != nil {
		t.Fatal(err)
	}
	got := []string{ordered[0].Name, ordered[1].Name, ordered[2].Name}
	if want := []string{"cp-1", "cp-3", "cp-2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestKubeletUploadOwnership(t *testing.T) {
	for _, name := range []string{"cp-1", "worker-1"} {
		t.Run(name, func(t *testing.T) {
			node := inventory.Node{Name: name, KubeadmConfig: inventory.KubeadmConfig{Ref: "node-" + name, NodeLocalKubelet: true}}
			body := kubeadmControlPlaneConfigBody(kubeadmControlPlaneConfigOptions{rolloutID: "rollout", coordinator: "cp-1", component: "kubelet"}, node, "generation-1", 1, 2)
			if !body.NodeLocalKubelet || body.CoordinatorUpload != (name == "cp-1") {
				t.Fatalf("body = %#v", body)
			}
		})
	}
}

func TestRunKubeadmControlPlaneConfigSubmitsSerialCoordinatorLast(t *testing.T) {
	root := t.TempDir()
	inventoryPath := filepath.Join(root, "inventory.yaml")
	content := "nodes:\n  - name: cp-3\n    address: 192.0.2.3\n    systemRole: control-plane\n    enrollmentID: enrollment-cp-3\n    machineID: machine-cp-3\n  - name: cp-1\n    address: 192.0.2.1\n    systemRole: control-plane\n    enrollmentID: enrollment-cp-1\n    machineID: machine-cp-1\n  - name: cp-2\n    address: 192.0.2.2\n    systemRole: control-plane\n    enrollmentID: enrollment-cp-2\n    machineID: machine-cp-2\n"
	if err := os.WriteFile(inventoryPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	clients := map[string]*fakeKatlcAgentClient{}
	for index, name := range []string{"cp-1", "cp-2", "cp-3"} {
		payloadDigest := strings.Repeat(string(rune('a'+index)), 64)
		clients[name] = &fakeKatlcAgentClient{nodeStatus: &agentapi.NodeStatus{MachineId: "machine-" + name, CurrentGenerationId: "gen-2"}, generation: &agentapi.Generation{GenerationId: "gen-2", CommitState: "committed", HealthState: "healthy", ConfigApply: &agentapi.ConfigApplyStatus{KubeadmActionRequired: true, SelectedKubeadmConfigName: "control-plane"}, Sysexts: []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: "v1.36.1", Sha256: payloadDigest}}}, submitAccepted: &agentapi.OperationAccepted{OperationId: "op-" + name, RequestDigest: strings.Repeat("f", 64)}, operationStatus: &agentapi.OperationStatus{Terminal: true, Result: operation.ResultSucceeded}}
	}
	byEndpoint := map[string]*fakeKatlcAgentClient{"192.0.2.1:9443": clients["cp-1"], "192.0.2.2:9443": clients["cp-2"], "192.0.2.3:9443": clients["cp-3"]}
	previous := dialKatlcAgent
	defer func() { dialKatlcAgent = previous }()
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		client := byEndpoint[endpoint]
		if client == nil {
			return katlcAgentConnection{}, os.ErrNotExist
		}
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	opts := kubeadmControlPlaneConfigOptions{inventoryPath: inventoryPath, coordinator: "cp-3", generationID: "gen-2", configName: "control-plane", rolloutID: "rollout-1"}
	var stdout bytes.Buffer
	if err := runKubeadmControlPlaneConfig(context.Background(), opts, &stdout); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout.String(), "requestDigest") || strings.Contains(stdout.String(), "operationID") || strings.Contains(stdout.String(), "rolloutID") {
		t.Fatalf("stdout exposed internal operation metadata: %s", stdout.String())
	}
	for index, name := range []string{"cp-1", "cp-2", "cp-3"} {
		requests := clients[name].submitRequests
		if len(requests) != 2 || !requests[0].DryRun || requests[1].DryRun {
			t.Fatalf("%s requests=%#v", name, requests)
		}
		req := requests[1]
		if req == nil || req.KubeadmControlPlaneConfig.NodePosition != uint32(index+1) || req.KubeadmControlPlaneConfig.CoordinatorUpload != (name == "cp-3") {
			t.Fatalf("%s request=%#v", name, req)
		}
		body := req.KubeadmControlPlaneConfig
		if body.DesiredConfigSha256 != "" || body.ExpectedLiveConfigSha256 != "" || body.KubernetesPayloadSha256 != "" || body.SnapshotDigest != "" || !reflect.DeepEqual(body.SupportedFieldDelta, []string{kubeadmConfigComponentControlPlane}) {
			t.Fatalf("%s request exposed operator-derived state: %#v", name, body)
		}
	}
}

func TestRunClusterApplyReconcilesWholeConfigAndAllKubernetesComponents(t *testing.T) {
	const warning = "Live network changes may interrupt management access."
	configPath := writeClusterConfig(t)
	var stdout, stderr bytes.Buffer
	client := &fakeKatlcAgentClient{
		nodeStatus: &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "generation-1"},
		validateResult: &agentapi.ConfigValidationResult{
			Accepted:          true,
			AcceptedApplyMode: "live",
			ChangedDomains:    []string{configapply.DomainKubeadmConfig},
			Diagnostics:       []string{warning},
		},
		submitAccepted:  &agentapi.OperationAccepted{OperationId: "operation-1", RequestDigest: strings.Repeat("e", 64)},
		operationStatus: &agentapi.OperationStatus{OperationId: "operation-1", Terminal: true, Result: operation.ResultSucceeded},
		generation: &agentapi.Generation{
			GenerationId: "cluster-config-42",
			CommitState:  "committed",
			HealthState:  "healthy",
			ConfigApply:  &agentapi.ConfigApplyStatus{SelectedKubeadmConfigName: "control-plane"},
			Sysexts:      []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: "v1.36.1", Sha256: strings.Repeat("c", 64)}},
		},
	}
	client.onSubmit = func(request *agentapi.SubmitOperationRequest) {
		if !strings.Contains(stderr.String(), warning) {
			t.Fatalf("operation accepted before warning: %s", stderr.String())
		}
		if request.DryRun {
			return
		}
		var required string
		switch request.OperationKind {
		case "generation-apply":
			required = "phase=node-config node=cp-1 status=started"
		case "kubeadm-control-plane-config":
			component := strings.TrimPrefix(request.KubeadmControlPlaneConfig.SupportedFieldDelta[0], "component/")
			required = "component=" + component + " node=cp-1 phase=apply status=started"
		}
		if required != "" && !strings.Contains(stderr.String(), required) {
			t.Fatalf("progress before %s submission = %q, missing %q", request.OperationKind, stderr.String(), required)
		}
	}
	previousDial := dialKatlcAgent
	previousNow := kubeadmConfigNow
	defer func() {
		dialKatlcAgent = previousDial
		kubeadmConfigNow = previousNow
	}()
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		if endpoint != "10.0.0.11:9443" {
			t.Fatalf("endpoint = %q", endpoint)
		}
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	kubeadmConfigNow = func() time.Time { return time.Unix(0, 42).UTC() }

	if err := runClusterApply(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{`"result":"succeeded"`, `"control-plane"`, `"kubelet"`, warning} {
		if !strings.Contains(stdout.String(), required) {
			t.Fatalf("stdout = %s, missing %s", stdout.String(), required)
		}
	}
	for _, required := range []string{
		"phase=configuration status=started nodes=1",
		"phase=config-validation node=cp-1 status=succeeded",
		"phase=node-config node=cp-1 step=pending status=running",
		"phase=node-config node=cp-1 status=succeeded",
		"component=control-plane phase=preflight status=succeeded nodes=1",
		"component=control-plane node=cp-1 phase=pending status=running",
		"component=kubelet node=cp-1 phase=complete status=succeeded",
	} {
		if !strings.Contains(stderr.String(), required) {
			t.Fatalf("stderr = %s, missing %s", stderr.String(), required)
		}
	}
	if strings.Contains(stdout.String(), "cluster apply ") {
		t.Fatalf("structured stdout contains progress output: %s", stdout.String())
	}
	if strings.Contains(stderr.String(), "operation kind=") || strings.Contains(stderr.String(), "operation-id") {
		t.Fatalf("progress exposed internal operation bookkeeping: %s", stderr.String())
	}
	if client.validateRequest == nil || !strings.Contains(client.validateRequest.ConfigYaml, "identity:") || !strings.Contains(client.validateRequest.ConfigYaml, "kubeadmConfigs:") {
		t.Fatalf("cluster validation did not receive the whole node config: %#v", client.validateRequest)
	}
	if len(client.submitRequests) != 5 {
		t.Fatalf("submit requests = %d, want generation apply plus dry-run and execution for both Kubernetes components: %#v", len(client.submitRequests), client.submitRequests)
	}
	components := []string{
		client.submitRequests[1].KubeadmControlPlaneConfig.SupportedFieldDelta[0],
		client.submitRequests[3].KubeadmControlPlaneConfig.SupportedFieldDelta[0],
	}
	if want := []string{kubeadmConfigComponentControlPlane, kubeadmConfigComponentKubelet}; !reflect.DeepEqual(components, want) {
		t.Fatalf("components = %#v, want %#v", components, want)
	}
}

func TestRunClusterApplySkipsKubernetesComponentsBeforeBootstrap(t *testing.T) {
	configPath := writeClusterConfig(t)
	var stdout, stderr bytes.Buffer
	client := &fakeKatlcAgentClient{
		nodeStatus: &agentapi.NodeStatus{
			MachineId:           "machine-cp-1",
			CurrentGenerationId: "generation-0",
			Kubernetes:          &agentapi.KubernetesStatus{State: "not-configured"},
		},
		validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", NoChanges: true},
	}
	previousDial := dialKatlcAgent
	defer func() { dialKatlcAgent = previousDial }()
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		if endpoint != "10.0.0.11:9443" {
			t.Fatalf("endpoint = %q", endpoint)
		}
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}

	if err := runClusterApply(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		`"result":"succeeded"`,
		`"control-plane":{"component":"control-plane","reason":"kubernetes-not-configured","result":"skipped"}`,
		`"kubelet":{"component":"kubelet","reason":"kubernetes-not-configured","result":"skipped"}`,
	} {
		if !strings.Contains(stdout.String(), required) {
			t.Fatalf("stdout = %s, missing %s", stdout.String(), required)
		}
	}
	for _, component := range []string{"control-plane", "kubelet"} {
		required := "component=" + component + " status=skipped reason=kubernetes-not-configured"
		if !strings.Contains(stderr.String(), required) {
			t.Fatalf("stderr = %s, missing %s", stderr.String(), required)
		}
	}
	if strings.Contains(stderr.String(), "component=control-plane status=started") ||
		strings.Contains(stderr.String(), "component=kubelet status=started") {
		t.Fatalf("pre-bootstrap apply started Kubernetes reconciliation: %s", stderr.String())
	}
	if len(client.submitRequests) != 0 {
		t.Fatalf("pre-bootstrap no-op submitted mutations: %#v", client.submitRequests)
	}
}

// A control plane's management address change keeps the enrolled target and
// every node setting except the API proxy listener that katlctl dials.
func TestRunClusterApplyManagementAddressMovesOnlyProxyListener(t *testing.T) {
	beforePath := writeClusterConfig(t)
	baseSource := strings.Replace(configBundleSource(), "      install:\n", "      kubernetes:\n        address: 10.0.0.11\n      install:\n", 1)
	if err := os.WriteFile(beforePath, []byte(baseSource), 0o600); err != nil {
		t.Fatal(err)
	}
	afterPath := filepath.Join(t.TempDir(), "cluster.yaml")
	afterSource := strings.Replace(baseSource, "address: 10.0.0.11", "address: 10.0.0.12", 1)
	if err := os.WriteFile(afterPath, []byte(afterSource), 0o600); err != nil {
		t.Fatal(err)
	}
	render := func(path string) []byte {
		t.Helper()
		loaded, err := loadKatlConfig(context.Background(), path, configBundleCreator, configbundle.PlanningInputs{}, nil, nil)
		if err != nil {
			t.Fatalf("load %s: %v", path, err)
		}
		selected, err := configbundle.ReadSelectedNode(bytes.NewReader(loaded.Archive), configbundle.ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
		if err != nil {
			t.Fatalf("select cp-1 from %s: %v", path, err)
		}
		data, err := configapply.RenderNodeConfigurationChange(configapply.RenderNodeRequest{
			NodeName:       "cp-1",
			Manifest:       selected.InstallManifest,
			Kubeadm:        kubeadmInput(t, selected),
			SourceID:       selected.BundleManifest.ClusterName,
			DesiredVersion: "1",
			ApplyMode:      generation.ApplyModeAuto,
		})
		if err != nil {
			t.Fatalf("render %s: %v", path, err)
		}
		return data
	}
	beforeRendered := render(beforePath)
	afterRendered := render(afterPath)
	if !bytes.Equal(beforeRendered, afterRendered) {
		t.Fatalf("management address changed rendered node state:\nbefore:\n%s\nafter:\n%s", beforeRendered, afterRendered)
	}

	client := &fakeKatlcAgentClient{
		nodeStatus: &agentapi.NodeStatus{
			MachineId:           "machine-cp-1",
			CurrentGenerationId: "generation-current",
			Kubernetes:          &agentapi.KubernetesStatus{State: "ready", NodeName: "cp-1"},
		},
		validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: generation.ApplyModeLive, NoChanges: true},
		submitAccepted: &agentapi.OperationAccepted{OperationId: "reconcile", RequestDigest: strings.Repeat("e", 64)},
		generation:     &agentapi.Generation{GenerationId: "generation-current", CommitState: "committed", HealthState: "healthy", ConfigApply: &agentapi.ConfigApplyStatus{SelectedKubeadmConfigName: "control-plane"}, Sysexts: []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: "v1.36.1", Sha256: strings.Repeat("c", 64)}}},
	}
	previousDial := dialKatlcAgent
	defer func() { dialKatlcAgent = previousDial }()
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		if endpoint != "10.0.0.11:9443" {
			t.Fatalf("management target = %q, want enrolled address until an identity-verified rebind", endpoint)
		}
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}

	var stdout, stderr bytes.Buffer
	if err := runClusterApply(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: afterPath}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	for _, request := range client.submitRequests {
		if request.OperationKind != "kubeadm-control-plane-config" {
			t.Fatalf("management-only apply changed host configuration: %#v", request)
		}
	}
	// The node never dials its management address; only the API proxy's
	// workstation listener follows it, so katlctl reaches the proxy there.
	if client.validateRequest == nil {
		t.Fatal("cluster apply did not validate node config")
	}
	config := client.validateRequest.ConfigYaml
	if strings.Count(config, "10.0.0.12") != 1 || !regexp.MustCompile(`address: 10\.0\.0\.12:7445\s+exposure: workstation`).MatchString(config) {
		t.Fatalf("validated node config uses the management address beyond the API proxy workstation listener:\n%s", config)
	}
}

func TestRunClusterApplyStagesHostChangeThenReconciles(t *testing.T) {
	configPath := writeClusterConfig(t)
	client := &fakeKatlcAgentClient{
		nodeStatus: &agentapi.NodeStatus{
			MachineId:           "machine-cp-1",
			CurrentGenerationId: "generation-1",
			Kubernetes:          &agentapi.KubernetesStatus{State: "ready", NodeName: "cp-1"},
		},
		validateResult: &agentapi.ConfigValidationResult{
			Accepted:          true,
			AcceptedApplyMode: generation.ApplyModeNextBoot,
			ChangedDomains:    []string{configapply.DomainHostConfiguration},
		},
		submitAccepted: &agentapi.OperationAccepted{OperationId: "stage-cp-1", RequestDigest: strings.Repeat("e", 64)},
		operationStatus: &agentapi.OperationStatus{
			OperationId:           "stage-cp-1",
			CandidateGenerationId: "cluster-config-42",
			Terminal:              true,
			Result:                operation.ResultSucceeded,
		},
	}
	previousDial := dialKatlcAgent
	previousNow := kubeadmConfigNow
	defer func() {
		dialKatlcAgent = previousDial
		kubeadmConfigNow = previousNow
	}()
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	kubeadmConfigNow = func() time.Time { return time.Unix(0, 42).UTC() }

	var stdout, stderr bytes.Buffer
	if err := runClusterApply(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{`"rebootRequired":true`, `"stagedNodes":["cp-1"]`} {
		if !strings.Contains(stdout.String(), required) {
			t.Fatalf("staged stdout = %s, missing %s", stdout.String(), required)
		}
	}
	if len(client.submitRequests) != 1 || client.submitRequests[0].OperationKind != "generation-stage" {
		t.Fatalf("staged submit requests = %#v, want one generation-stage", client.submitRequests)
	}
	if client.generationRequest != nil || strings.Contains(stderr.String(), "component=control-plane status=started") || strings.Contains(stderr.String(), "component=kubelet status=started") {
		t.Fatalf("host-only stage reconciled Kubernetes: generation=%#v progress=%s", client.generationRequest, stderr.String())
	}

	client.nodeStatus.CurrentGenerationId = "cluster-config-42"
	client.validateResult = &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: generation.ApplyModeLive, NoChanges: true}
	client.generation = &agentapi.Generation{GenerationId: "cluster-config-42", CommitState: "committed", HealthState: "healthy", ConfigApply: &agentapi.ConfigApplyStatus{SelectedKubeadmConfigName: "control-plane"}, Sysexts: []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: "v1.36.1", Sha256: strings.Repeat("c", 64)}}}
	stdout.Reset()
	stderr.Reset()
	if err := runClusterApply(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	var report clusterApplyReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.RebootRequired || report.Kubernetes["kubelet"] == nil {
		t.Fatalf("repeat stdout = %s", stdout.String())
	}
	for _, request := range client.submitRequests[1:] {
		if request.OperationKind != "kubeadm-control-plane-config" {
			t.Fatalf("repeat apply changed host configuration: %#v", request)
		}
	}
}

func TestActivateClusterConfigRequiresExplicitJoin(t *testing.T) {
	writeControlPlaneEnrollmentContext(t, "cp-1", "cp-2", "cp-3")
	root := t.TempDir()
	configPath := filepath.Join(root, "cluster.yaml")
	source := configBundleSource() + `    - name: cp-2
      controlPlane: true
      management:
        address: 10.0.0.12
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-cp-2-root
    - name: cp-3
      controlPlane: true
      management:
        address: 10.0.0.13
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-cp-3-root
`
	if err := os.WriteFile(configPath, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	first := &fakeKatlcAgentClient{
		nodeStatus: &agentapi.NodeStatus{
			MachineId:           "machine-cp-1",
			CurrentGenerationId: "generation-0",
			Kubernetes:          &agentapi.KubernetesStatus{State: "not-configured"},
		},
		validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", NoChanges: true},
	}
	second := &fakeKatlcAgentClient{
		nodeStatus: &agentapi.NodeStatus{
			MachineId:           "machine-cp-2",
			CurrentGenerationId: "generation-1",
			Kubernetes:          &agentapi.KubernetesStatus{State: "ready", NodeName: "cp-2"},
		},
		validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", NoChanges: true},
	}
	third := &fakeKatlcAgentClient{
		nodeStatus: &agentapi.NodeStatus{
			MachineId:           "machine-cp-3",
			CurrentGenerationId: "generation-1",
			Kubernetes:          &agentapi.KubernetesStatus{State: "ready", NodeName: "cp-3"},
		},
		validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", NoChanges: true},
	}
	previousDial := dialKatlcAgent
	defer func() { dialKatlcAgent = previousDial }()
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		clients := map[string]*fakeKatlcAgentClient{"10.0.0.11:9443": first, "10.0.0.12:9443": second, "10.0.0.13:9443": third}
		return katlcAgentConnection{Client: clients[endpoint], Close: func() error { return nil }}, nil
	}

	_, err := activateClusterConfig(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath, rolloutID: "rollout-1", coordinator: "cp-3"}, []inventory.Node{
		{Name: "cp-1", Address: mustManagement(t, "10.0.0.11"), SystemRole: inventory.RoleControlPlane, KubeadmConfig: inventory.KubeadmConfig{Ref: "control-plane"}},
		{Name: "cp-2", Address: mustManagement(t, "10.0.0.12"), SystemRole: inventory.RoleControlPlane, KubeadmConfig: inventory.KubeadmConfig{Ref: "control-plane"}},
		{Name: "cp-3", Address: mustManagement(t, "10.0.0.13"), SystemRole: inventory.RoleControlPlane, KubeadmConfig: inventory.KubeadmConfig{Ref: "control-plane"}},
	})
	if err == nil || !strings.Contains(err.Error(), "katlctl node join cp-1") {
		t.Fatalf("error = %v, want explicit join guidance", err)
	}
	if len(first.submitRequests) != 0 || len(second.submitRequests) != 0 || len(third.submitRequests) != 0 {
		t.Fatalf("no-op config unexpectedly mutated nodes: first=%#v second=%#v third=%#v", first.submitRequests, second.submitRequests, third.submitRequests)
	}
}

func TestActivateClusterConfigRefusesEnrolledNameAndRoleChangesBeforeValidation(t *testing.T) {
	for _, test := range []struct {
		name       string
		kubernetes *agentapi.KubernetesStatus
		want       []string
	}{
		{
			name:       "rename",
			kubernetes: &agentapi.KubernetesStatus{State: "ready", NodeName: "cp-old", Role: "control-plane"},
			want:       []string{`enrolled in Kubernetes as "cp-old"`, "enrolled node rename is unsupported", "katlctl node wipe cp-old", "no node was wiped"},
		},
		{
			name:       "role change",
			kubernetes: &agentapi.KubernetesStatus{State: "ready", NodeName: "cp-1", Role: "worker"},
			want:       []string{`desired role is "control-plane"`, `enrolled Kubernetes role is "worker"`, "role changes require", "no node was wiped"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			configPath := writeClusterConfig(t)
			client := &fakeKatlcAgentClient{
				nodeStatus: &agentapi.NodeStatus{
					MachineId:           "machine-cp-1",
					CurrentGenerationId: "generation-1",
					Kubernetes:          test.kubernetes,
				},
				validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", NoChanges: true},
			}
			previousDial := dialKatlcAgent
			defer func() { dialKatlcAgent = previousDial }()
			dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
				if endpoint != "10.0.0.11:9443" {
					t.Fatalf("endpoint = %q", endpoint)
				}
				return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
			}

			_, err := activateClusterConfig(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath, rolloutID: "rollout-1"}, []inventory.Node{{
				Name: "cp-1", Address: mustManagement(t, "10.0.0.11"), SystemRole: inventory.RoleControlPlane, KubeadmConfig: inventory.KubeadmConfig{Ref: "control-plane"},
			}})
			if err == nil {
				t.Fatal("activateClusterConfig() accepted an enrolled lifecycle change")
			}
			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("activateClusterConfig() error = %q, want %q", err, want)
				}
			}
			if client.validateRequest != nil || len(client.submitRequests) != 0 {
				t.Fatalf("lifecycle refusal reached validation or mutation: validate=%#v submit=%#v", client.validateRequest, client.submitRequests)
			}
		})
	}
}

func TestActivateClusterConfigRefusesEnrolledNodeWithoutNodeNameBeforeValidation(t *testing.T) {
	const cause = "Generation activation failed (katl-generation-activate.service), so the selected generation's extensions and configuration are not active"
	const guidance = cause + ". To recover, run 'katlctl node generations select GENERATION <node>'"
	for _, test := range []struct {
		name       string
		diagnostic string
		want       string
	}{
		{name: "boot health explains", diagnostic: guidance, want: guidance},
		{name: "only the Kubernetes reason", want: cause},
	} {
		t.Run(test.name, func(t *testing.T) {
			configPath := writeClusterConfig(t)
			client := &fakeKatlcAgentClient{
				nodeStatus: &agentapi.NodeStatus{
					MachineId:            "machine-cp-1",
					CurrentGenerationId:  "generation-1",
					BootHealthDiagnostic: test.diagnostic,
					Kubernetes:           &agentapi.KubernetesStatus{State: "waiting-for-kubelet", Role: "worker", FailureReason: cause},
				},
				validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", NoChanges: true},
			}
			previousDial := dialKatlcAgent
			defer func() { dialKatlcAgent = previousDial }()
			dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
				return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
			}

			_, err := activateClusterConfig(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath, rolloutID: "rollout-1"}, []inventory.Node{{
				Name: "cp-1", Address: mustManagement(t, "10.0.0.11"), SystemRole: inventory.RoleControlPlane, KubeadmConfig: inventory.KubeadmConfig{Ref: "control-plane"},
			}})
			if err == nil {
				t.Fatal("activateClusterConfig() accepted an enrolled node that reports no node name")
			}
			if !strings.Contains(err.Error(), `node "cp-1"`) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("activateClusterConfig() error = %q, want cp-1 and %q", err, test.want)
			}
			// The role cannot be trusted either, and neither recovery applies.
			for _, unwanted := range []string{"rename", "role change", "wipe"} {
				if strings.Contains(err.Error(), unwanted) {
					t.Fatalf("activateClusterConfig() error = %q, want no %q", err, unwanted)
				}
			}
			if client.validateRequest != nil || len(client.submitRequests) != 0 {
				t.Fatalf("refusal reached validation or mutation: validate=%#v submit=%#v", client.validateRequest, client.submitRequests)
			}
		})
	}
}

func TestValidateClusterNodeLifecycleAllowsFreshReplacement(t *testing.T) {
	err := validateClusterNodeLifecycle(inventory.Node{Name: "cp-1", Address: mustManagement(t, "10.0.0.11"), SystemRole: inventory.RoleControlPlane}, &agentapi.NodeStatus{
		Kubernetes: &agentapi.KubernetesStatus{State: "not-configured"},
	})
	if err != nil {
		t.Fatalf("validateClusterNodeLifecycle() error = %v", err)
	}
}

func TestClusterConfigRejectionExplainsRoleChangeRecovery(t *testing.T) {
	message := clusterConfigRejection("katldev", &agentapi.ConfigValidationResult{
		FailureReason: "config apply auto request rejected for 1 domain(s)",
		Diagnostics:   []string{"system-role: rejected: domain requires wipe-reinstall"},
	})
	for _, want := range []string{"system-role: rejected", "katlctl node wipe katldev", "reinstall it with the desired role", "no node was wiped"} {
		if !strings.Contains(message, want) {
			t.Fatalf("clusterConfigRejection() = %q, want %q", message, want)
		}
	}
	if strings.Contains(message, "request rejected for 1 domain") {
		t.Fatalf("clusterConfigRejection() retained generic failure: %q", message)
	}
}

func TestClusterConfigRejectionStatesReasonOnce(t *testing.T) {
	// The agent reports a volume planning refusal as both its failure reason
	// and its only diagnostic.
	reason := `volumes "b" and "c" both select disk /dev/vde, which volume "b" repartitions as a whole; select a different disk for one of them`

	message := clusterConfigRejection("cp-1", &agentapi.ConfigValidationResult{FailureReason: reason, Diagnostics: []string{reason}})

	if strings.Count(message, `both select disk`) != 1 || !strings.Contains(message, "select a different disk") {
		t.Fatalf("clusterConfigRejection() = %q, want the reason exactly once", message)
	}
}

func TestActivateClusterConfigRequiresJoinRecovery(t *testing.T) {
	writeControlPlaneEnrollmentContext(t, "cp-1", "cp-2")
	root := t.TempDir()
	configPath := filepath.Join(root, "cluster.yaml")
	source := configBundleSource() + `    - name: cp-2
      controlPlane: true
      management:
        address: 10.0.0.12
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-cp-2-root
`
	if err := os.WriteFile(configPath, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	cp1 := &fakeKatlcAgentClient{
		nodeStatus:     &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "generation-cp-1", Kubernetes: &agentapi.KubernetesStatus{State: "ready", NodeName: "cp-1"}},
		validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", NoChanges: true},
	}
	cp2 := &fakeKatlcAgentClient{
		nodeStatus: &agentapi.NodeStatus{
			MachineId: "machine-cp-2", CurrentGenerationId: "bootstrap-join-control-plane-example-candidate",
			Kubernetes: &agentapi.KubernetesStatus{State: "ready", NodeName: "cp-2"},
		},
		validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", NoChanges: true},
		generation:     &agentapi.Generation{GenerationId: "bootstrap-join-control-plane-example-candidate", CommitState: "trial", HealthState: "unknown"},
	}
	previousDial := dialKatlcAgent
	defer func() { dialKatlcAgent = previousDial }()
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		clients := map[string]*fakeKatlcAgentClient{"10.0.0.11:9443": cp1, "10.0.0.12:9443": cp2}
		client := clients[endpoint]
		if client == nil {
			return katlcAgentConnection{}, os.ErrNotExist
		}
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}

	_, err := activateClusterConfig(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath, rolloutID: "rollout-resume"}, []inventory.Node{
		{Name: "cp-1", Address: mustManagement(t, "10.0.0.11"), SystemRole: inventory.RoleControlPlane, KubeadmConfig: inventory.KubeadmConfig{Ref: "control-plane"}},
		{Name: "cp-2", Address: mustManagement(t, "10.0.0.12"), SystemRole: inventory.RoleControlPlane, KubeadmConfig: inventory.KubeadmConfig{Ref: "control-plane"}},
	})
	if err == nil || !strings.Contains(err.Error(), "katlctl node join cp-2") {
		t.Fatalf("error = %v, want join recovery guidance", err)
	}
	if len(cp1.submitRequests) != 0 || len(cp2.submitRequests) != 0 || len(cp2.rebootRequests) != 0 {
		t.Fatal("apply mutated an unfinished join")
	}
}

func TestActivateClusterConfigValidatesEveryNodeBeforeMutation(t *testing.T) {
	writeControlPlaneEnrollmentContext(t, "cp-1", "cp-2")
	root := t.TempDir()
	configPath := filepath.Join(root, "cluster.yaml")
	source := configBundleSource() + `    - name: cp-2
      controlPlane: true
      management:
        address: 10.0.0.12
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-cp-2-root
`
	if err := os.WriteFile(configPath, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	first := &fakeKatlcAgentClient{
		nodeStatus:     &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "generation-1"},
		validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live"},
	}
	second := &fakeKatlcAgentClient{
		nodeStatus:     &agentapi.NodeStatus{MachineId: "machine-cp-2", CurrentGenerationId: "generation-1"},
		validateResult: &agentapi.ConfigValidationResult{Accepted: false, FailureReason: "unsupported online Kubernetes field"},
	}
	previousDial := dialKatlcAgent
	defer func() { dialKatlcAgent = previousDial }()
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		clients := map[string]*fakeKatlcAgentClient{"10.0.0.11:9443": first, "10.0.0.12:9443": second}
		return katlcAgentConnection{Client: clients[endpoint], Close: func() error { return nil }}, nil
	}

	_, err := activateClusterConfig(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath, rolloutID: "rollout-1"}, []inventory.Node{
		{Name: "cp-1", Address: mustManagement(t, "10.0.0.11"), SystemRole: inventory.RoleControlPlane, KubeadmConfig: inventory.KubeadmConfig{Ref: "control-plane"}},
		{Name: "cp-2", Address: mustManagement(t, "10.0.0.12"), SystemRole: inventory.RoleControlPlane, KubeadmConfig: inventory.KubeadmConfig{Ref: "control-plane"}},
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported online Kubernetes field") {
		t.Fatalf("activateClusterConfig() error = %v", err)
	}
	if len(first.submitRequests) != 0 || len(second.submitRequests) != 0 {
		t.Fatalf("mutation started before cluster-wide validation completed: first=%#v second=%#v", first.submitRequests, second.submitRequests)
	}
}

func TestActivateClusterConfigDiscoversKubeProxyPhase(t *testing.T) {
	writeControlPlaneEnrollmentContext(t, "cp-1")
	root := t.TempDir()
	configPath := filepath.Join(root, "cluster.yaml")
	source := strings.Replace(configBundleSource(), "    version: v1.36.1\n", "    version: v1.36.1\n    kubeadm:\n      configFile: ./kubeadm.yaml\n", 1)
	if err := os.WriteFile(configPath, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	kubeadm := "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n---\napiVersion: kubeproxy.config.k8s.io/v1alpha1\nkind: KubeProxyConfiguration\nmode: nftables\n"
	if err := os.WriteFile(filepath.Join(root, "kubeadm.yaml"), []byte(kubeadm), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &fakeKatlcAgentClient{
		nodeStatus: &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "generation-1"},
		validateResult: &agentapi.ConfigValidationResult{
			Accepted:          true,
			AcceptedApplyMode: "live",
			ChangedDomains:    []string{configapply.DomainKubeadmConfig},
		},
		submitAccepted:  &agentapi.OperationAccepted{OperationId: "stage-cp-1", RequestDigest: strings.Repeat("e", 64)},
		operationStatus: &agentapi.OperationStatus{OperationId: "stage-cp-1", Terminal: true, Result: operation.ResultSucceeded},
	}
	previousDial := dialKatlcAgent
	defer func() { dialKatlcAgent = previousDial }()
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	inv, err := kubeadmConfigInventory(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath})
	if err != nil {
		t.Fatal(err)
	}
	activated, err := activateClusterConfig(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath, rolloutID: "rollout-1"}, inv.Nodes)
	if err != nil {
		t.Fatal(err)
	}
	if !activated.components["kube-proxy"] {
		t.Fatalf("components = %#v, missing kube-proxy", activated.components)
	}
}

func TestOrderKubeletNodesChangesCoordinatorFirst(t *testing.T) {
	nodes := []inventory.Node{{Name: "worker-1", SystemRole: inventory.RoleWorker}, {Name: "cp-2", SystemRole: inventory.RoleControlPlane}, {Name: "cp-1", SystemRole: inventory.RoleControlPlane}}
	ordered, err := orderKubeletNodes(nodes, nodes[1:], "cp-2")
	if err != nil {
		t.Fatal(err)
	}
	got := []string{ordered[0].Name, ordered[1].Name, ordered[2].Name}
	if want := []string{"cp-2", "cp-1", "worker-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestActivateClusterConfigUsesOneLiveWholeNodeGeneration(t *testing.T) {
	configPath := writeClusterConfig(t)
	client := &fakeKatlcAgentClient{
		nodeStatus:      &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "generation-1"},
		validateResult:  &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live"},
		submitAccepted:  &agentapi.OperationAccepted{OperationId: "stage-cp-1", RequestDigest: strings.Repeat("e", 64)},
		operationStatus: &agentapi.OperationStatus{OperationId: "stage-cp-1", Terminal: true, Result: operation.ResultSucceeded},
	}
	previousDial := dialKatlcAgent
	previousNow := kubeadmConfigNow
	defer func() {
		dialKatlcAgent = previousDial
		kubeadmConfigNow = previousNow
	}()
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		if endpoint != "10.0.0.11:9443" {
			t.Fatalf("endpoint = %q", endpoint)
		}
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	kubeadmConfigNow = func() time.Time { return time.Unix(0, 42).UTC() }
	inv, err := kubeadmConfigInventory(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath})
	if err != nil {
		t.Fatal(err)
	}
	activated, err := activateClusterConfig(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath, rolloutID: "rollout-1", destructiveStorageAcknowledgements: []string{"cp-1/data"}, volumeRebinds: []string{"cp-1/data"}}, inv.Nodes)
	if err != nil {
		t.Fatal(err)
	}
	if activated.generations["cp-1"] != "cluster-config-42" {
		t.Fatalf("generations = %#v", activated.generations)
	}
	if client.validateRequest == nil || client.validateRequest.ApplyMode != "auto" || client.validateRequest.CandidateGenerationId != "cluster-config-42" || !slices.Equal(client.validateRequest.DestructiveStorageAcknowledgements, []string{"cp-1/data"}) || !slices.Equal(client.validateRequest.VolumeRebinds, []string{"cp-1/data"}) {
		t.Fatalf("validate request = %#v", client.validateRequest)
	}
	for _, required := range []string{"identity:", "controlPlaneEndpoint:", "kubeadmConfigs:"} {
		if !strings.Contains(client.validateRequest.ConfigYaml, required) {
			t.Fatalf("whole cluster config is missing %q:\n%s", required, client.validateRequest.ConfigYaml)
		}
	}
	if strings.Contains(client.validateRequest.ConfigYaml, "networkd:") {
		t.Fatalf("whole cluster config contains removed networkd API:\n%s", client.validateRequest.ConfigYaml)
	}
	if client.submitRequest == nil || client.submitRequest.OperationKind != "generation-apply" || client.submitRequest.ConfigApply == nil {
		t.Fatalf("submit request = %#v", client.submitRequest)
	}
	if !slices.Equal(client.submitRequest.ConfigApply.DestructiveStorageAcknowledgements, []string{"cp-1/data"}) {
		t.Fatalf("submit acknowledgements = %v", client.submitRequest.ConfigApply.DestructiveStorageAcknowledgements)
	}
	if !slices.Equal(client.submitRequest.ConfigApply.VolumeRebinds, []string{"cp-1/data"}) {
		t.Fatalf("submit rebinds = %v", client.submitRequest.ConfigApply.VolumeRebinds)
	}
}

func TestActivateClusterConfigStagesNextBootHostConfiguration(t *testing.T) {
	configPath := writeClusterConfig(t)
	client := &fakeKatlcAgentClient{
		nodeStatus: &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "generation-1"},
		validateResult: &agentapi.ConfigValidationResult{
			Accepted:          true,
			AcceptedApplyMode: generation.ApplyModeNextBoot,
			ChangedDomains:    []string{configapply.DomainHostConfiguration},
		},
		submitAccepted:  &agentapi.OperationAccepted{OperationId: "stage-cp-1", RequestDigest: strings.Repeat("e", 64)},
		operationStatus: &agentapi.OperationStatus{OperationId: "stage-cp-1", CandidateGenerationId: "cluster-config-42", Terminal: true, Result: operation.ResultSucceeded},
	}
	previousDial := dialKatlcAgent
	previousNow := kubeadmConfigNow
	defer func() {
		dialKatlcAgent = previousDial
		kubeadmConfigNow = previousNow
	}()
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	kubeadmConfigNow = func() time.Time { return time.Unix(0, 42).UTC() }
	inv, err := kubeadmConfigInventory(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath})
	if err != nil {
		t.Fatal(err)
	}
	activated, err := activateClusterConfig(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath, rolloutID: "rollout-1"}, inv.Nodes)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(activated.stagedNodes, []string{"cp-1"}) {
		t.Fatalf("staged nodes = %#v", activated.stagedNodes)
	}
	if client.submitRequest == nil || client.submitRequest.OperationKind != "generation-stage" {
		t.Fatalf("submit request = %#v", client.submitRequest)
	}
}

func TestActivateClusterConfigKeepsCurrentGenerationAfterLateNoop(t *testing.T) {
	configPath := writeClusterConfig(t)
	client := &fakeKatlcAgentClient{
		nodeStatus:      &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "generation-current"},
		validateResult:  &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live"},
		submitAccepted:  &agentapi.OperationAccepted{OperationId: "stage-cp-1", RequestDigest: strings.Repeat("e", 64)},
		operationStatus: &agentapi.OperationStatus{OperationId: "stage-cp-1", Phase: "desired-state-current", Terminal: true, Result: operation.ResultSucceeded, GenerationCommitState: operation.GenerationCommitAbandoned},
	}
	previousDial := dialKatlcAgent
	previousNow := kubeadmConfigNow
	defer func() {
		dialKatlcAgent = previousDial
		kubeadmConfigNow = previousNow
	}()
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	kubeadmConfigNow = func() time.Time { return time.Unix(0, 42).UTC() }
	inv, err := kubeadmConfigInventory(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath})
	if err != nil {
		t.Fatal(err)
	}
	activated, err := activateClusterConfig(context.Background(), kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath, rolloutID: "rollout-1"}, inv.Nodes)
	if err != nil {
		t.Fatal(err)
	}
	if got := activated.generations["cp-1"]; got != "generation-current" {
		t.Fatalf("activated generation = %q, want current generation", got)
	}
}

func TestOrderControlPlanesRejectsUnknownCoordinator(t *testing.T) {
	_, err := orderControlPlanes([]inventory.Node{{Name: "cp-1"}, {Name: "cp-2"}, {Name: "cp-3"}}, "cp-4")
	if err == nil {
		t.Fatal("orderControlPlanes() error = nil")
	}
}

func writeControlPlaneEnrollmentContext(t *testing.T, names ...string) {
	t.Helper()
	nodes := make([]workstation.Node, 0, len(names))
	for index, name := range names {
		nodes = append(nodes, workstation.Node{
			Name:               name,
			ManagementEndpoint: fmt.Sprintf("10.0.0.%d:9443", index+11),
			SystemRole:         inventory.RoleControlPlane,
			EnrollmentID:       "enrollment-" + name,
			MachineID:          "machine-" + name,
		})
	}
	writeTestEnrollmentContext(t, "lab", nodes...)
}

func TestClusterApplyRetriesWithoutAnotherGeneration(t *testing.T) {
	configPath := writeClusterConfig(t)
	client := &fakeKatlcAgentClient{
		nodeStatus:     &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "generation-1"},
		validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", ChangedDomains: []string{configapply.DomainKubeadmConfig}},
		submitAccepted: &agentapi.OperationAccepted{OperationId: "apply", RequestDigest: strings.Repeat("e", 64)},
		generation:     &agentapi.Generation{GenerationId: "generation-applied", CommitState: "committed", HealthState: "healthy", ConfigApply: &agentapi.ConfigApplyStatus{SelectedKubeadmConfigName: "control-plane"}, Sysexts: []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: "v1.36.1", Sha256: strings.Repeat("c", 64)}}},
	}
	failed := false
	generations, kubelets := 0, 0
	client.onSubmit = func(request *agentapi.SubmitOperationRequest) {
		if request.DryRun {
			return
		}
		client.operationStatus = &agentapi.OperationStatus{OperationId: "apply", Terminal: true, Result: operation.ResultSucceeded}
		if request.OperationKind == "generation-apply" {
			generations++
			client.nodeStatus.CurrentGenerationId = "generation-applied"
			client.validateResult = &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", NoChanges: true}
		}
		if request.KubeadmControlPlaneConfig != nil && slices.Contains(request.KubeadmControlPlaneConfig.SupportedFieldDelta, kubeadmConfigComponentKubelet) {
			kubelets++
			if !failed {
				failed = true
				client.operationStatus.Result = operation.ResultFailedNeedsRepair
				client.operationStatus.Phase = "kubelet-config-verify"
				client.operationStatus.FailureReason = "systemReserved.memory differs"
				client.operationStatus.NextAction = "inspect configuration differences"
			}
		}
	}
	previousDial := dialKatlcAgent
	defer func() { dialKatlcAgent = previousDial }()
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	var stdout, stderr bytes.Buffer
	opts := kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath}
	err := runClusterApply(context.Background(), opts, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "inspect configuration differences") {
		t.Fatalf("failed apply: %v", err)
	}
	var report clusterApplyReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Result != "partial" || !strings.Contains(report.NextAction, "reuses its generation") || report.Kubernetes["control-plane"] == nil || report.Kubernetes["kubelet"] == nil {
		t.Fatalf("partial report: %s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "component=kubelet status=failed") {
		t.Fatalf("failure progress: %s", stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if err := runClusterApply(context.Background(), opts, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if generations != 1 || kubelets != 2 {
		t.Fatalf("generations=%d kubelet attempts=%d, want one generation and retry", generations, kubelets)
	}
	if !strings.Contains(stdout.String(), `"result":"succeeded"`) || !strings.Contains(stdout.String(), `"noChanges":true`) {
		t.Fatalf("retry report: %s", stdout.String())
	}
}
