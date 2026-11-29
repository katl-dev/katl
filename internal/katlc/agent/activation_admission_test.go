package agent

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// failActivation leaves the running boot with failed generation activation.
func failActivation(server *testServer) {
	unit := &healthUnit{}
	unit.set(healthDependencyFailed + activationFailed)
	server.RunBootHealthStatus = unit.run
}

// failedActivationNode booted a generation that was healthy before and whose
// activation failed in this boot.
func failedActivationNode(t *testing.T) *testServer {
	t.Helper()
	server := newTestServer(t)
	writeAppliedNode(t, server)
	failActivation(server)
	return server
}

func writeAppliedNode(t *testing.T, server *testServer) {
	t.Helper()
	writeConfigApplyBaseState(t, server.Root)
	writeProcCmdline(t, server.Root, bootCommandLine(defaultRootPartUUID, "generation-0"))
}

func generationRequest(id, candidate, config string) *agentapi.GenerationApplyRequest {
	return &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: id, Actor: "test",
		ExpectedMachineId: testMachineID, CandidateGenerationId: candidate, ConfigYaml: config,
	}
}

func TestFailedActivationRefusesGenerationChanges(t *testing.T) {
	submit := func(req *agentapi.SubmitOperationRequest) func(*testServer) error {
		return func(server *testServer) error {
			_, err := server.SubmitOperation(t.Context(), proto.Clone(req).(*agentapi.SubmitOperationRequest))
			return err
		}
	}
	// katlctl submits auto mode with the kind of the mode that validation chose.
	auto := func(kind, config string) func(*testServer) error {
		return submit(generationSubmitRequest(generationRequest("auto", "candidate", config), kind, generation.ApplyModeAuto))
	}
	upgradeable := func(t *testing.T, server *testServer) {
		writeAppliedNode(t, server)
		writeKubeadmMutationEvidence(t, server.Server, "bootstrap-evidence", "bootstrap-init", "etc-kubernetes")
	}
	upgrade := func(kind string) func(*testServer) error {
		req := kubernetesSysextUpdateRequest(kind, "v1.36.0", strings.Repeat("a", 64))
		req.OperationKind = kind
		return submit(req)
	}
	bootstrapping := func(role string) func(*testing.T, *testServer) {
		return func(t *testing.T, server *testServer) {
			server.seedBootstrapRuntime(t, role)
			writeProcCmdline(t, server.Root, bootCommandLine("11111111-2222-3333-4444-555555555555", "0"))
		}
	}
	join := submitRequest("join-worker")
	join.OperationKind = "bootstrap-join-worker"
	join.Bootstrap.SystemRole = "worker"
	join.Bootstrap.WorkerJoinMaterial = validWorkerJoinMaterial()
	dryRunHostUpgrade := hostUpgradeSubmitRequest("host-upgrade-plan")
	dryRunHostUpgrade.DryRun = true
	controlPlaneConfig := validControlPlaneConfigRequest()
	controlPlaneConfig.DesiredGenerationId = "generation-0"

	for _, tc := range []struct {
		name   string
		seed   func(*testing.T, *testServer)
		submit func(*testServer) error
	}{
		{name: "live apply", seed: writeAppliedNode, submit: func(server *testServer) error {
			_, err := server.ApplyGeneration(t.Context(), generationRequest("live", "candidate", configApplyLiveYAML()))
			return err
		}},
		{name: "auto apply resolved to live", seed: writeAppliedNode, submit: auto(OperationKindGenerationApply, configApplyLiveYAML())},
		{name: "auto apply resolved to next boot", seed: writeAppliedNode, submit: auto(OperationKindGenerationStage, configApplyYAML(generation.ApplyModeNextBoot))},
		{name: "control-plane configuration", seed: func(t *testing.T, server *testServer) {
			writeAppliedNode(t, server)
			writeControlPlaneConfigState(t, server.Root, false)
		}, submit: submit(&agentapi.SubmitOperationRequest{
			ApiVersion: APIVersion, Kind: RequestKind, OperationKind: OperationKindKubeadmControlPlaneConfig,
			ClientRequestId: "control-plane-config", Actor: "test", ExpectedMachineId: testMachineID,
			ExpectedCurrentGenerationId: "generation-0", KubeadmControlPlaneConfig: controlPlaneConfig,
		})},
		{name: "Kubernetes upgrade preparation", seed: upgradeable, submit: upgrade(OperationKindKubeadmUpgradePrepare)},
		{name: "Kubernetes upgrade", seed: upgradeable, submit: upgrade(OperationKindKubeadmUpgrade)},
		{name: "bootstrap", seed: bootstrapping("control-plane"), submit: submit(submitRequest("init"))},
		{name: "join", seed: bootstrapping("worker"), submit: submit(join)},
		{name: "host upgrade", seed: writeKnownGoodHostUpgradeSource, submit: submit(hostUpgradeSubmitRequest("host-upgrade"))},
		{name: "host upgrade plan", seed: writeKnownGoodHostUpgradeSource, submit: submit(dryRunHostUpgrade)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The same request is admitted once activation has not failed.
			admitted := newTestServer(t)
			tc.seed(t, admitted)
			admitted.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })
			if err := tc.submit(admitted); err != nil {
				t.Fatalf("request on an activated node: %v", err)
			}
			server := newTestServer(t)
			tc.seed(t, server)
			failActivation(server)
			server.Dispatcher = dispatchFunc(func(_ context.Context, record operation.OperationRecord) error {
				t.Errorf("dispatched %s", record.OperationKind)
				return nil
			})
			before, err := server.Store.List()
			if err != nil {
				t.Fatal(err)
			}

			err = tc.submit(server)

			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "Generation activation failed") || !strings.Contains(err.Error(), "'--mode next-boot'") {
				t.Fatalf("error = %v, want a refusal that names the failed activation and next-boot mode", err)
			}
			after, err := server.Store.List()
			if err != nil || len(after) != len(before) {
				t.Fatalf("operation records = %+v, %v; want no new operation", after, err)
			}
		})
	}
}

// A live apply activates its candidate in place of the generation that failed,
// and would make it the persistent default without a boot having verified it.
func TestFailedActivationNeverPromotesLiveApply(t *testing.T) {
	server := failedActivationNode(t)
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.ConfigApplyRunner = &fakeConfigApplyRunner{}
	executor.ConfigApplyActivator = &fakeConfigApplyActivator{}
	server.Dispatcher = executor
	before, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	server.efi.defaultHook = func(entry string) error {
		t.Errorf("EFI default changed to %s", entry)
		return nil
	}

	_, err = server.ApplyGeneration(t.Context(), generationRequest("live", "candidate", configApplyLiveYAML()))

	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("ApplyGeneration() error = %v, want a refusal", err)
	}
	after, err := generation.ReadBootSelection(server.Root)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("boot selection = %+v, %v; want %+v", after, err, before)
	}
	if _, _, err := generation.ReadGeneration(server.Root, "candidate"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("candidate generation: %v, want none", err)
	}
}

func TestFailedActivationAcceptsNextBootStaging(t *testing.T) {
	server := failedActivationNode(t)
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	server.Dispatcher = executor

	accepted, err := server.StageGeneration(t.Context(), generationRequest("stage", "repair", configApplyYAML(generation.ApplyModeNextBoot)))
	if err != nil {
		t.Fatal(err)
	}

	completed, err := server.GetOperation(t.Context(), &agentapi.GetOperationRequest{OperationId: accepted.OperationId})
	if err != nil || completed.GetResult() != operation.ResultSucceeded {
		t.Fatalf("stage = %+v, %v; want success", completed, err)
	}
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	if selection.DefaultGenerationID != "generation-0" || selection.TargetBootGenerationID != "repair" || !selection.PendingHealthValidation {
		t.Fatalf("boot selection = %+v, want repair pending its boot and generation-0 still the default", selection)
	}
}
