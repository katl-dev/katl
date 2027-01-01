package agent

import (
	"context"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/operation"
)

// A live extension change that the agent did not finish is reversed; one that
// never started, that finished, or that a reboot already undid is left alone.
func TestRestoreInterruptedExtensions(t *testing.T) {
	for name, test := range map[string]struct {
		phase    string
		mode     string
		bootID   string
		restored bool
	}{
		"activating":     {phase: generation.ConfigApplyPhaseActivating, mode: generation.ApplyModeLive, bootID: "boot-1", restored: true},
		"rolling back":   {phase: generation.ConfigApplyPhaseRollingBack, mode: generation.ApplyModeLive, bootID: "boot-1", restored: true},
		"not started":    {phase: generation.ConfigApplyPhasePlanned, mode: generation.ApplyModeLive, bootID: "boot-1"},
		"finished":       {phase: generation.ConfigApplyPhaseActive, mode: generation.ApplyModeLive, bootID: "boot-1"},
		"after a reboot": {phase: generation.ConfigApplyPhaseActivating, mode: generation.ApplyModeLive, bootID: "boot-2"},
		"staged":         {phase: generation.ConfigApplyPhaseActivating, mode: generation.ApplyModeNextBoot, bootID: "boot-1"},
	} {
		t.Run(name, func(t *testing.T) {
			server, id, _ := interruptedConfigRenderFixture(t)
			record, err := server.Store.Update(id, "invoked", "test", func(record operation.OperationRecord) (operation.OperationRecord, error) {
				record.Invocations = append(record.Invocations, operation.InvocationRecord{InvocationID: "one", BootID: "boot-1", AgentStartID: "agent", StartedAt: server.Now()})
				record.Interruption = "the agent stopped"
				return record, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			path, err := generation.ConfigApplyStatusPath(server.Root, record.CandidateGenerationID)
			if err != nil {
				t.Fatal(err)
			}
			status, err := generation.NewConfigApplyStatus(generation.ConfigApplyStatusRequest{
				GenerationID: record.CandidateGenerationID, PreviousGeneration: record.ExpectedCurrentGenerationID,
				RequestedApplyMode: test.mode, ChangedDomains: []string{configapply.DomainSystemExtensions},
			})
			if err != nil {
				t.Fatal(err)
			}
			status.Phase = test.phase
			if err := generation.WriteConfigApplyStatus(path, status); err != nil {
				t.Fatal(err)
			}
			activator := &fakeConfigApplyActivator{}
			executor := NewExecutor(server.Root, server.Store, "agent")
			executor.ConfigApplyActivator = activator

			// The fixture's generations hold no extension state, so the
			// switch itself fails; whether it was attempted is what matters.
			_ = executor.restoreInterruptedExtensions(context.Background(), test.bootID, nil)

			if restored := activator.rollbackTarget == record.ExpectedCurrentGenerationID; restored != test.restored {
				t.Fatalf("restored = %t, want %t", restored, test.restored)
			}
		})
	}
}
