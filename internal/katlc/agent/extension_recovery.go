package agent

import (
	"context"
	"errors"
	"log"
	"os"
	"slices"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/operation"
)

// restoreInterruptedExtensions returns the extensions of a live apply that the
// agent did not finish to those of the generation it started from, where
// RevertExtensions can reverse the apply. It runs
// before the candidate is discarded, because that reads the candidate's images.
// After a reboot there is nothing to restore: the boot activated the selected
// generation. It returns why it could not, by operation, for the
// outcome of that operation. The caller holds the node mutation lock.
func (e *Executor) restoreInterruptedExtensions(ctx context.Context, bootID string, deferred []string) map[string]error {
	records, err := readableOperations(e.Store)
	if err != nil {
		// recoverInterruptedOperations reads the same records and reports it.
		return nil
	}
	failures := map[string]error{}
	for _, record := range records {
		if record.Terminal || record.Interruption == "" || slices.Contains(deferred, record.OperationID) || !ranInBoot(record, bootID) {
			continue
		}
		if record.ConfigApplyRequest == nil || record.CandidateGenerationID == "" || record.ExpectedCurrentGenerationID == "" {
			continue
		}
		if err := e.restoreExtensions(ctx, record); err != nil {
			log.Printf("restore extensions of operation %s: %v", record.OperationID, err)
			failures[record.OperationID] = err
		}
	}
	return failures
}

func (e *Executor) restoreExtensions(ctx context.Context, record operation.OperationRecord) error {
	path, err := generation.ConfigApplyStatusPath(e.Root, record.CandidateGenerationID)
	if err != nil {
		return err
	}
	status, err := generation.ReadConfigApplyStatus(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// Only an apply that reached activation and did not finish or reverse it has
	// touched the running node.
	switch status.Phase {
	case generation.ConfigApplyPhaseActivating, generation.ConfigApplyPhaseRollingBack, generation.ConfigApplyPhaseFailed:
	default:
		return nil
	}
	if status.AcceptedApplyMode != generation.ApplyModeLive || !slices.Contains(status.ChangedDomains, configapply.DomainSystemExtensions) {
		return nil
	}
	return e.configApplyExecutor().RevertExtensions(ctx, configapply.ExtensionSwitch{From: record.CandidateGenerationID, To: record.ExpectedCurrentGenerationID}, status.ChangedDomains)
}

// detachReplacedExtensions releases the payloads that a committed live apply
// replaced. A mount that stays is gone at the next boot, so this does not fail
// the apply.
func (e *Executor) detachReplacedExtensions(ctx context.Context, result configapply.TrustedBundleResult) {
	if !slices.Contains(result.Status.ChangedDomains, configapply.DomainSystemExtensions) {
		return
	}
	change := configapply.ExtensionSwitch{From: result.Status.PreviousGeneration, To: result.Status.GenerationID}
	if err := e.configApplyExecutor().DetachReplaced(ctx, change); err != nil {
		log.Printf("detach replaced extensions of generation %s: %v", change.From, err)
	}
}

// configApplyExecutor runs configuration changes on the running node.
func (e *Executor) configApplyExecutor() configapply.Executor {
	runner := e.ConfigApplyRunner
	if runner == nil {
		runner = commandRunnerFunc(runConfigApplyCommand)
	}
	activator := e.ConfigApplyActivator
	if activator == nil {
		activator = generationActivator{root: e.Root, run: e.toolRunner()}
	}
	return configapply.Executor{Root: e.Root, Runner: runner, Activator: activator, Now: e.clock}
}
