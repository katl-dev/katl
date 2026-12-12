package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func planFixture(t *testing.T, validate *agentapi.ConfigValidationResult) (*fakeKatlcAgentClient, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(path, []byte(strings.Replace(configBundleSource(), "managementAuthentication: mtls", "managementAuthentication: trusted-network", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := &fakeKatlcAgentClient{
		nodeStatus:     &agentapi.NodeStatus{InventoryNodeName: "cp-1", EnrollmentId: "e", MachineId: "m", CurrentGenerationId: "generation-0"},
		validateResult: validate,
	}
	old := dialKatlcAgent
	t.Cleanup(func() { dialKatlcAgent = old })
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: fake, Close: func() error { return nil }}, nil
	}
	t.Setenv("KATLCTL_CONFIG", filepath.Join(t.TempDir(), "context.yaml"))
	return fake, path
}

func mixedNextBootPlan() *agentapi.ConfigValidationResult {
	return &agentapi.ConfigValidationResult{
		Accepted: true, AcceptedApplyMode: "next-boot",
		ChangedDomains: []string{"host-configuration", "kubeadm-config"},
		DomainActions: []*agentapi.ConfigApplyDomainAction{
			{Domain: "host-configuration", Action: "native-host-configuration-boot-apply", Paths: []string{"/etc/sysctl.d/50-x.conf", "/etc/chrony/old.conf"},
				PathKinds:  map[string]string{"/etc/sysctl.d/50-x.conf": "added", "/etc/chrony/old.conf": "removed"},
				Diagnostic: "SECRET-VALUE-1234",
				Effects:    []*agentapi.ConfigApplyEffect{{Action: "restart", Target: "chronyd.service", Diagnostic: "SECRET-VALUE-1234"}}},
			{Domain: "kubeadm-config", Action: "kubeadm-operation-required"},
		},
	}
}

// A plan that mixes staged host changes with Kubernetes configuration must
// succeed and show both steps with the changes that belong to each. It rejects
// an implementation that still refuses the plan, one that leaves the steps
// unassigned, and one that prints diagnostic text, which can carry values.
func TestClusterApplyPlanSplitsMixedChangeIntoSteps(t *testing.T) {
	fake, path := planFixture(t, mixedNextBootPlan())
	for _, format := range []string{"text", "json"} {
		var out bytes.Buffer
		if err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "cp-1", "--plan", "-o", format}, &out, io.Discard); err != nil {
			t.Fatalf("%s: mixed plan failed: %v", format, err)
		}
		if strings.Contains(out.String(), "SECRET-VALUE") {
			t.Fatalf("%s: plan leaked diagnostic text", format)
		}
		if strings.Contains(strings.ToLower(out.String()), "staged") {
			t.Fatalf("%s: plan claims staging:\n%s", format, out.String())
		}
		if format == "text" {
			for _, want := range []string{"/etc/sysctl.d/50-x.conf", "/etc/chrony/old.conf", "added", "removed", "restart chronyd.service",
				"host-configuration (next-boot)  [step 1: stage for next boot]", "kubeadm-config (kubeadm component operation)  [step 2: after the reboot, on the next apply]", "katlctl node reboot NODE"} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("text plan lacks %q:\n%s", want, out.String())
				}
			}
			continue
		}
		var report clusterApplyReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatalf("json plan: %v\n%s", err, out.String())
		}
		steps := map[string]int{}
		for _, change := range report.NodePlans[0].Changes {
			steps[change.Domain] = change.Step
		}
		if !reflect.DeepEqual(report.NextBootNodes, []string{"cp-1"}) {
			t.Fatalf("nextBootNodes = %#v", report.NextBootNodes)
		}
		if report.Result != "planned" || steps["host-configuration"] != 1 || steps["kubeadm-config"] != 2 {
			t.Fatalf("report %#v", report)
		}
	}
	if fake.submitRequest != nil || fake.stageRequest != nil || fake.applyRequest != nil {
		t.Fatal("plan mutated node")
	}
}

// An agent that reports only changed domains, as v2026.11.9 agents do, still
// gets both steps and complete reboot guidance; --plan never claims anything
// was staged. It rejects deriving the steps from per-domain actions alone,
// which leaves such a node with empty change lists and guidance that omits the
// pending Kubernetes changes.
func TestClusterApplyMixedChangeWithoutDomainActions(t *testing.T) {
	result := mixedNextBootPlan()
	result.DomainActions = nil
	fake, path := planFixture(t, result)
	fake.submitAccepted = &agentapi.OperationAccepted{OperationId: "stage-cp-1", RequestDigest: strings.Repeat("e", 64)}
	fake.operationStatus = &agentapi.OperationStatus{OperationId: "stage-cp-1", CandidateGenerationId: "generation-1", Terminal: true, Result: operation.ResultSucceeded}

	var plan bytes.Buffer
	if err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "cp-1", "--plan"}, &plan, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"host-configuration (next-boot)  [step 1", "kubeadm-config (kubeadm component operation)  [step 2"} {
		if !strings.Contains(plan.String(), want) {
			t.Fatalf("plan lacks %q:\n%s", want, plan.String())
		}
	}
	if strings.Contains(strings.ToLower(plan.String()), "staged") || len(fake.submitRequests) != 0 {
		t.Fatalf("plan claims or performs staging:\n%s", plan.String())
	}

	var out bytes.Buffer
	if err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "cp-1"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Kubernetes configuration changes are pending") || strings.Contains(out.String(), "for ,") || strings.Contains(out.String(), "()") {
		t.Fatalf("guidance:\n%s", out.String())
	}
}

// A single-step plan carries no step numbers: a staged change without
// Kubernetes configuration, and a live change with it. It rejects numbering
// every plan.
func TestClusterApplyPlanNumbersStepsOnlyWhenKubernetesWaits(t *testing.T) {
	for name, tt := range map[string]struct {
		mode    string
		domains []string
	}{
		"host only":       {"next-boot", []string{"host-configuration"}},
		"live kubernetes": {"live", []string{"kubeadm-config"}},
	} {
		var actions []*agentapi.ConfigApplyDomainAction
		for _, domain := range tt.domains {
			actions = append(actions, &agentapi.ConfigApplyDomainAction{Domain: domain})
		}
		for _, change := range configPlanChanges(&agentapi.ConfigValidationResult{AcceptedApplyMode: tt.mode, DomainActions: actions}) {
			if change.Step != 0 {
				t.Fatalf("%s: %s step = %d, want none", name, change.Domain, change.Step)
			}
		}
	}
}

// Applying a mixed change stages the host part only: the kubeadm component
// operations run from the committed generation, so none runs before the
// reboot. The output names the commands that finish the change. It rejects an
// implementation that refuses, one that runs the Kubernetes operations against
// the uncommitted generation, and one that omits the reboot guidance.
func TestClusterApplyStagesMixedChangeAndDefersKubernetes(t *testing.T) {
	fake, path := planFixture(t, mixedNextBootPlan())
	fake.submitAccepted = &agentapi.OperationAccepted{OperationId: "stage-cp-1", RequestDigest: strings.Repeat("e", 64)}
	fake.operationStatus = &agentapi.OperationStatus{OperationId: "stage-cp-1", CandidateGenerationId: "generation-1", Terminal: true, Result: operation.ResultSucceeded}
	var out, progress bytes.Buffer
	if err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "cp-1"}, &out, &progress); err != nil {
		t.Fatalf("mixed apply failed: %v", err)
	}
	if len(fake.submitRequests) != 1 || fake.submitRequests[0].OperationKind != "generation-stage" {
		t.Fatalf("submitted %#v, want one generation-stage", fake.submitRequests)
	}
	for _, want := range []string{"Kubernetes configuration changes are pending and run after the reboot",
		"katlctl node reboot cp-1 --config " + path, "katlctl cluster apply --config " + path} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
	if !strings.Contains(progress.String(), "component=control-plane status=skipped reason=node-config-reboot-required") {
		t.Fatalf("progress lacks skipped component:\n%s", progress.String())
	}
}

// A mixed apply limited with --node tells the operator to rerun with the same
// --node. It rejects guidance that widens step 2 to every node.
func TestClusterApplyGuidanceKeepsNodeSelection(t *testing.T) {
	fake, path := planFixture(t, mixedNextBootPlan())
	fake.submitAccepted = &agentapi.OperationAccepted{OperationId: "stage-cp-1", RequestDigest: strings.Repeat("e", 64)}
	fake.operationStatus = &agentapi.OperationStatus{OperationId: "stage-cp-1", CandidateGenerationId: "generation-1", Terminal: true, Result: operation.ResultSucceeded}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "cp-1"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if want := "katlctl cluster apply --config " + path + " --node cp-1\n"; !strings.Contains(out.String(), want) {
		t.Fatalf("guidance lacks %q:\n%s", want, out.String())
	}
}

// After the reboot commits the staged generation the rerun reports no host
// changes and runs the Kubernetes component operations. It rejects a rerun that
// stops after the host comparison.
func TestClusterApplyRerunAfterRebootRunsComponents(t *testing.T) {
	fake, path := planFixture(t, &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", NoChanges: true})
	fake.submitAccepted = &agentapi.OperationAccepted{OperationId: "op-cp-1", RequestDigest: strings.Repeat("e", 64)}
	fake.operationStatus = &agentapi.OperationStatus{OperationId: "op-cp-1", CandidateGenerationId: "generation-1", Terminal: true, Result: operation.ResultSucceeded}
	fake.nodeStatus.CurrentGenerationId = "generation-1"
	fake.nodeStatus.Kubernetes = &agentapi.KubernetesStatus{State: "ready", NodeName: "cp-1"}
	fake.generation = &agentapi.Generation{GenerationId: "generation-1", CommitState: "committed", HealthState: "healthy", ConfigApply: &agentapi.ConfigApplyStatus{SelectedKubeadmConfigName: "control-plane"}, Sysexts: []*agentapi.ExtensionRef{{Name: "kubernetes", PayloadVersion: "v1.36.1", Sha256: strings.Repeat("c", 64)}}}
	var out, progress bytes.Buffer
	if err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "cp-1"}, &out, &progress); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(progress.String(), "component=control-plane status=started") || strings.Contains(progress.String(), "reboot-required") {
		t.Fatalf("components did not run:\n%s", progress.String())
	}
	for _, request := range fake.submitRequests {
		if request.OperationKind == "generation-stage" {
			t.Fatalf("rerun staged host configuration again: %#v", request)
		}
	}
}

// A repeat before the reboot is refused by the node while its boot trial is
// pending. The operator sees that refusal and nothing is submitted. It rejects
// a client that swallows the error or submits a second stage.
func TestClusterApplyRepeatBeforeRebootReportsPendingTrial(t *testing.T) {
	fake, path := planFixture(t, mixedNextBootPlan())
	fake.validateErr = status.Error(codes.FailedPrecondition, "a boot trial of generation generation-1 is pending; run 'katlctl node reboot <node>' to try it, then retry apply once boot health has decided it")
	for _, args := range [][]string{
		{"cluster", "apply", "--config", path, "--node", "cp-1"},
		{"cluster", "apply", "--config", path, "--node", "cp-1", "--plan"},
	} {
		err := run(context.Background(), args, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "boot trial of generation generation-1 is pending") || !strings.Contains(err.Error(), "katlctl node reboot") {
			t.Fatalf("%v: error = %v", args, err)
		}
	}
	if len(fake.submitRequests) != 0 {
		t.Fatalf("submitted %#v", fake.submitRequests)
	}
}

// node apply --plan names the command that runs step 2, because node apply
// never runs the kubeadm component operations.
func TestNodeApplyPlanNamesStepTwoCommand(t *testing.T) {
	contextPath := writeEnrollmentContext(t)
	changePath := filepath.Join(t.TempDir(), "change.yaml")
	if err := os.WriteFile(changePath, []byte("apiVersion: katl.dev/v1alpha1\nkind: NodeConfigurationChange\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := &fakeKatlcAgentClient{nodeStatus: enrolledStatus("cp-1", "enrollment-cp-1", "machine-cp-1"), validateResult: mixedNextBootPlan()}
	installKatlcDial(t, nil, fake)
	var out bytes.Buffer
	if err := run(context.Background(), []string{"node", "apply", "--plan", "--context-file", contextPath, "--node", "cp-1", "--config", changePath}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if want := "katlctl cluster apply --config CLUSTER_CONFIG --node cp-1"; !strings.Contains(out.String(), want) {
		t.Fatalf("plan lacks %q:\n%s", want, out.String())
	}
}

// A node without changes says so; it rejects a renderer that prints an empty
// section.
func TestClusterApplyPlanNoChangesSaysSo(t *testing.T) {
	_, path := planFixture(t, &agentapi.ConfigValidationResult{Accepted: true, NoChanges: true})
	var out bytes.Buffer
	if err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "cp-1", "--plan"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cp-1: no changes") {
		t.Fatalf("output:\n%s", out.String())
	}
}

// node apply --plan renders through the same renderer.
func TestNodeApplyPlanListsChanges(t *testing.T) {
	changes := configPlanChanges(&agentapi.ConfigValidationResult{AcceptedApplyMode: "next-boot", DomainActions: []*agentapi.ConfigApplyDomainAction{
		{Domain: "system-extensions", Action: "stage-next-boot"},
		{Domain: "host-configuration", Paths: []string{"/etc/a"}, PathKinds: map[string]string{"/etc/a": "changed"}},
	}})
	var out bytes.Buffer
	if err := writeConfigPlanChanges(&out, changes); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"extensions:", "host configuration:", "changed  /etc/a", "system-extensions (next-boot)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("lacks %q:\n%s", want, got)
		}
	}
}

// node upgrade --plan lists the combined configuration's paths through the
// shared renderer and never prints diagnostic text. It rejects a preview that
// shows domain names only.
func TestHostUpgradePlanListsConfigurationChanges(t *testing.T) {
	var out bytes.Buffer
	err := writeHostUpgradeReport(&out, "text", hostUpgradeReport{
		Result: "planned", Node: "cp-1", Version: "1", Flavour: "standard",
		Plan: &agentapi.HostUpgradePreview{
			Version: "1", ChangedDomains: []string{"host-configuration"},
			DomainActions: []*agentapi.ConfigApplyDomainAction{{
				Domain: "host-configuration", Paths: []string{"/etc/new.conf"},
				PathKinds: map[string]string{"/etc/new.conf": "added"}, Diagnostic: "SECRET-VALUE",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/etc/new.conf", "added", "host configuration:"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "SECRET-VALUE") {
		t.Fatal("plan leaked diagnostic text")
	}
}

// The wipe plan says what it destroys and keeps, not only which nodes.
func TestWipePlanTextListsWipedAndPreservedState(t *testing.T) {
	var out bytes.Buffer
	if err := printWipeText(&out, wipeClusterReport{Plan: true, WipedState: []string{"boot artifacts"}, PreservedState: []string{"data volumes"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Wipes: boot artifacts") || !strings.Contains(out.String(), "Preserves: data volumes") {
		t.Fatalf("output:\n%s", out.String())
	}
}
