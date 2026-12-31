package generation

import (
	"errors"
	"os"
	"slices"
)

// TrialOutcome is what became of a generation that an operation staged for a
// boot trial.
type TrialOutcome uint8

const (
	TrialPending TrialOutcome = iota // no boot has decided it
	TrialPassed                      // the operation's boot passed health
	TrialFailed                      // it failed health and must not be reported as staged
	TrialRetired                     // it can no longer boot
)

// Trial is the outcome of a staged generation and the evidence behind it.
type Trial struct {
	Outcome TrialOutcome
	// NoFallback reports that the failure left no known-good generation to
	// return to, so the node needs repair.
	NoFallback bool
	// Spec and Status are set when the generation is readable.
	Spec   GenerationSpec
	Status GenerationStatus
}

// ReadTrialOutcome decides the trial of generationID, which operationID staged.
// The generation status is the durable record; the boot selection names a
// failed generation only until the next healthy boot. A read error leaves the
// outcome pending unless the selection records the failure.
func ReadTrialOutcome(root, generationID, operationID string) (Trial, error) {
	spec, status, err := ReadGeneration(root, generationID)
	selection, selectionErr := ReadBootSelection(root)
	recorded := selectionErr == nil && selection.FailedBootGenerationID == generationID
	trial := Trial{NoFallback: recorded && selection.RecoveryRequired}
	if err != nil {
		switch {
		case recorded:
			trial.Outcome = TrialFailed
		case errors.Is(err, os.ErrNotExist) && selectionErr == nil && !slices.Contains([]string{
			selection.ActiveGenerationID, selection.BootedGenerationID, selection.DefaultGenerationID,
			selection.TargetBootGenerationID, selection.TrialGenerationID,
		}, generationID):
			trial.Outcome = TrialRetired
		}
		return trial, err
	}
	trial.Spec, trial.Status = spec, status
	switch {
	case status.CommitState == CommitStateAbandoned:
		// A rolled-back candidate was never tried by a boot.
		trial.Outcome = TrialRetired
	case IsKnownGood(status) && status.CommittedByOperation == operationID:
		trial.Outcome = TrialPassed
	case status.BootState == BootStateFailed || recorded && !IsKnownGood(status):
		trial.Outcome = TrialFailed
	case status.UnavailableReason != "":
		trial.Outcome = TrialRetired
	}
	return trial, nil
}

// TrialOutcome is ReadTrialOutcome against the root this mover manages.
func (m *BootMover) TrialOutcome(generationID, operationID string) (Trial, error) {
	return ReadTrialOutcome(m.root, generationID, operationID)
}
