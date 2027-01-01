package agent

import (
	"context"
	"slices"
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
		domains  []string
		restored bool
	}{
		"activating":     {phase: generation.ConfigApplyPhaseActivating, mode: generation.ApplyModeLive, bootID: "boot-1", restored: true},
		"rolling back":   {phase: generation.ConfigApplyPhaseRollingBack, mode: generation.ApplyModeLive, bootID: "boot-1", restored: true},
		"not started":    {phase: generation.ConfigApplyPhasePlanned, mode: generation.ApplyModeLive, bootID: "boot-1"},
		"finished":       {phase: generation.ConfigApplyPhaseActive, mode: generation.ApplyModeLive, bootID: "boot-1"},
		"after a reboot": {phase: generation.ConfigApplyPhaseActivating, mode: generation.ApplyModeLive, bootID: "boot-2"},
		"staged":         {phase: generation.ConfigApplyPhaseActivating, mode: generation.ApplyModeNextBoot, bootID: "boot-1"},
		"with a domain that has no action": {
			phase: generation.ConfigApplyPhaseActivating, mode: generation.ApplyModeLive, bootID: "boot-1",
			domains: []string{configapply.DomainSystemExtensionAdmission}, restored: true,
		},
		// Only a running apply can replay the actions of another domain.
		"with a domain that has an action": {
			phase: generation.ConfigApplyPhaseActivating, mode: generation.ApplyModeLive, bootID: "boot-1",
			domains: []string{configapply.DomainResolved},
		},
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
				RequestedApplyMode: test.mode, ChangedDomains: append([]string{configapply.DomainSystemExtensions}, test.domains...),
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
			executor.ConfigApplyRunner = commandRunnerFunc(func(context.Context, configapply.Command) (configapply.CommandResult, error) {
				return configapply.CommandResult{}, nil
			})

			// The fixture's generations hold no extension state, so the
			// reverse switch itself fails.
			_ = executor.restoreInterruptedExtensions(context.Background(), test.bootID, nil)

			// A failed reversal leaves the candidate linked, which keeps the
			// images that may still be mounted.
			var want []string
			if test.restored {
				want = []string{record.ExpectedCurrentGenerationID, record.CandidateGenerationID}
			}
			if !slices.Equal(activator.rollbackTargets, want) {
				t.Fatalf("relinked %q, want %q", activator.rollbackTargets, want)
			}
		})
	}
}
