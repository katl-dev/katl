package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
)

// A status file that can no longer be written must not leave the new
// configuration live, or have it reported as never applied.
func TestLiveConfigApplyRollsBackWhenStatusCannotBeWritten(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	var accepted operation.OperationRecord
	server.Dispatcher = dispatchFunc(func(_ context.Context, record operation.OperationRecord) error {
		accepted = record
		return nil
	})
	if _, err := server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "req-status-write",
		Actor: "test-actor", CandidateGenerationId: "generation-status-write", ConfigYaml: configApplyLiveYAML(),
	}); err != nil {
		t.Fatal(err)
	}
	statusPath, err := generation.ConfigApplyStatusPath(server.Root, "generation-status-write")
	if err != nil {
		t.Fatal(err)
	}
	activator := &statusBreakingActivator{statusPath: statusPath}
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.ConfigApplyRunner = &fakeConfigApplyRunner{exitStatus: 1, stderr: "sysctl apply refused", failName: "sysctl-apply-net.ipv4.ip_forward"}
	executor.ConfigApplyActivator = activator

	if err := executor.Execute(context.Background(), accepted); err == nil {
		t.Fatal("Execute() error = nil, want live action failure")
	}

	if activator.rollbackTarget != "generation-0" {
		t.Errorf("rollback target = %q, want generation-0", activator.rollbackTarget)
	}
	record, err := server.Store.Read(accepted.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if record.Result != operation.ResultFailedRolledBack || record.RecoveryRequired {
		t.Fatalf("next action %[3]q; result = %[1]q recovery = %[2]t; want rolled back", record.Result, record.RecoveryRequired, record.NextAction)
	}
	if !strings.Contains(record.FailureReason, "sysctl apply refused") {
		t.Fatalf("failure reason = %q, want the action error", record.FailureReason)
	}
}

// statusBreakingActivator makes every status write after activation fail.
type statusBreakingActivator struct {
	fakeConfigApplyActivator
	statusPath string
}

func (a *statusBreakingActivator) Activate(ctx context.Context, record generation.Record) error {
	if err := os.Remove(a.statusPath); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(a.statusPath, "occupied"), 0o755); err != nil {
		return err
	}
	return a.fakeConfigApplyActivator.Activate(ctx, record)
}
