package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/boothealth"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

func TestFailedExtensionRestoreIsReported(t *testing.T) {
	const candidate = "config-interrupted"
	server, id, candidateDir := interruptedConfigRenderFixture(t)
	unit := &healthUnit{}
	unit.set(healthSucceeded)
	server.RunBootHealthStatus = unit.run
	writeProcCmdline(t, server.Root, "root=PARTUUID=11111111-1111-1111-1111-111111111111 katl.generation=generation-0")

	// A live extension apply that the agent left while activating.
	if err := os.RemoveAll(candidateDir); err != nil {
		t.Fatal(err)
	}
	spec, status, err := generation.ReadGeneration(server.Root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	spec.GenerationID, spec.PreviousGenerationID = candidate, "generation-0"
	spec.Confexts[0].Path = generation.GenerationRecordsDir + "/" + candidate + "/confext"
	spec.Sysexts = nil
	status, err = generation.NewGenerationStatus(spec, generation.CommitStateCandidate, generation.BootStatePending, generation.HealthStateUnknown, status.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(server.Root, spec, status, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	path, err := generation.ConfigApplyStatusPath(server.Root, candidate)
	if err != nil {
		t.Fatal(err)
	}
	applying, err := generation.NewConfigApplyStatus(generation.ConfigApplyStatusRequest{
		GenerationID: candidate, PreviousGeneration: "generation-0",
		RequestedApplyMode: generation.ApplyModeLive, ChangedDomains: []string{configapply.DomainSystemExtensions},
	})
	if err != nil {
		t.Fatal(err)
	}
	applying.Phase = generation.ConfigApplyPhaseActivating
	if err := generation.WriteConfigApplyStatus(path, applying); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(server.Root, "run/confexts/katl-node")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(link)
	if err := os.Symlink(generation.GenerationRecordsDir+"/"+candidate+"/confext", link); err != nil {
		t.Fatal(err)
	}
	if _, err := server.Store.Update(id, "invoked", "test", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Invocations = append(record.Invocations, operation.InvocationRecord{InvocationID: "one", BootID: currentBootID(), AgentStartID: "agent", StartedAt: server.Now()})
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	nodeStatus := func() *agentapi.NodeStatus {
		t.Helper()
		node, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return node
	}

	// A running apply uses its candidate by design.
	before := nodeStatus()
	if strings.Contains(before.GetBootHealthDiagnostic(), "unfinished live apply") {
		t.Fatalf("running apply reported as unfinished: %q", before.GetBootHealthDiagnostic())
	}

	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	// The fixture's generations hold no extension state, so the restore fails.
	executor.ConfigApplyActivator = &fakeConfigApplyActivator{}
	executor.ConfigApplyRunner = commandRunnerFunc(func(context.Context, configapply.Command) (configapply.CommandResult, error) {
		return configapply.CommandResult{}, nil
	})
	if !server.recoverStartup(context.Background(), executor, []string{id}) {
		t.Fatal("recovery did not settle, so the operation still refuses the next change")
	}

	record, err := server.Store.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || !strings.Contains(record.FailureReason, "could not be restored") || !strings.Contains(record.NextAction, "katlctl node reboot") {
		t.Fatalf("recovered apply = %+v", record)
	}
	after := nodeStatus()
	diagnostic := after.GetBootHealthDiagnostic()
	if before.GetBootHealthState() != boothealth.Healthy || after.GetBootHealthState() != boothealth.Unhealthy {
		t.Fatalf("node reads healthy while it links the interrupted generation (%q)", diagnostic)
	}
	for _, want := range []string{"generation " + candidate, "katlctl node reboot", "katlctl operations status " + id} {
		if !strings.Contains(diagnostic, want) {
			t.Fatalf("diagnostic = %q, want %q", diagnostic, want)
		}
	}

	// A reboot activates the selected generation.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	rebooted := nodeStatus()
	if rebooted.GetBootHealthState() != before.GetBootHealthState() || strings.Contains(rebooted.GetBootHealthDiagnostic(), "unfinished live apply") {
		t.Fatalf("status after relinking = %s (%q)", rebooted.GetBootHealthState(), rebooted.GetBootHealthDiagnostic())
	}
}
