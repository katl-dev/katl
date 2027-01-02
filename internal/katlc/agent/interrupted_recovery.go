package agent

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
)

// An interrupted operation has no executor left to finish it, and while it is
// active the node refuses every change. Before serving new requests, end each
// one, whatever its kind and whether or not its executor got as far as
// recording mutation evidence: fail what a boot trial has already rejected,
// complete what the boot selection shows was staged, discard a candidate
// generation that nothing selects, and fail the rest so that the request can be
// run again. A deferred promotion is finished by a
// later pass. unrestored holds why extensions of an operation could not be
// restored. The caller holds the node mutation lock.
func recoverInterruptedOperations(mover *generation.BootMover, store operation.Store, now time.Time, unrestored map[string]error, deferred ...string) error {
	records, err := readableOperations(store)
	if err != nil {
		return err
	}
	var failures []error
	for _, record := range records {
		// Reconciliation marks Interruption once it has proved the executor gone.
		if record.Terminal || record.Interruption == "" || slices.Contains(deferred, record.OperationID) {
			continue
		}
		if err := recoverInterruptedOperation(mover, store, record, now, unrestored[record.OperationID]); err != nil {
			failures = append(failures, &operationRecoveryError{operationID: record.OperationID, err: err})
		}
	}
	return errors.Join(failures...)
}

type operationRecoveryError struct {
	operationID string
	err         error
}

func (e *operationRecoveryError) Error() string {
	return fmt.Sprintf("recover operation %s: %v", e.operationID, e.err)
}

func (e *operationRecoveryError) Unwrap() error { return e.err }

func recoverInterruptedOperation(mover *generation.BootMover, store operation.Store, record operation.OperationRecord, now time.Time, unrestored error) error {
	candidate := record.CandidateGenerationID
	if candidate == record.ExpectedCurrentGenerationID {
		candidate = ""
	}
	disposition := generation.CandidateDiscarded
	// A Kubernetes upgrade that changed the node keeps its candidate, as one
	// that fails while the agent runs does.
	upgraded := candidate != "" && record.KubernetesSysextUpdate != nil && record.NodeChange() == operation.NodeMutated
	var trial generation.Trial
	if candidate != "" {
		if mover == nil {
			return fmt.Errorf("boot management is not configured")
		}
		var err error
		// The candidate must be gone before the operation is released: a
		// partly staged one must never be bootable.
		if disposition, err = mover.DiscardCandidate(candidate, upgraded); err != nil {
			return err
		}
		// The selection names a failed candidate too, so the disposition alone
		// does not show that staging succeeded. An unreadable generation is
		// pending unless the selection records its failure.
		trial, _ = mover.TrialOutcome(candidate, record.OperationID)
	}
	// A live activation can be interrupted with the node still using the
	// candidate. Only resuming a bootstrap still needs it as a candidate;
	// otherwise abandon it, so it does not refuse the next change.
	abandoned := disposition == generation.CandidateLinked && !upgraded && !bootstrapInvocationComplete(record)
	if abandoned {
		if err := abandonCandidateGeneration(mover.Root(), candidate, record.OperationID, "interrupted while the node was using it", now); err != nil {
			return err
		}
	}
	cleanupErr := removeOperationKubernetesIdentity(store, record.OperationID)
	progress, progressErr := store.VolumeProgress(record.OperationID)
	_, err := store.Update(record.OperationID, "interrupted-operation-recovered", "interrupted-operation-recovery", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		switch {
		case trial.Outcome == generation.TrialFailed:
			failInterruptedTrial(&current, trial, now)
		case disposition == generation.CandidateSelected && current.HostUpgradeRequest != nil:
			completeHostUpgradeStaging(&current, current.ExpectedCurrentGenerationID, now,
				"the upgrade was staged before the agent stopped; check 'katlctl node status', and run 'katlctl node reboot' if the new release is not running")
		case disposition == generation.CandidateSelected && current.ConfigApplyRequest != nil:
			current.CompletePhase("render-generation")
			current.CompletePhase(operation.HostBookkeepingCompletionPhase)
			current.Phase = operation.HostBookkeepingCompletionPhase
			current.NextAction = "the configuration was staged before the agent stopped; check 'katlctl node status', and run 'katlctl node reboot' if it is not running"
			current.CompleteBootTrial(now)
		case disposition == generation.CandidateSelected && current.KubernetesSysextUpdate != nil:
			// Promotion follows the upgrade's health checks. This boot does not
			// run the candidate, or promotion recovery would have ended it.
			current.PostKubeadmHealthState = operation.PostKubeadmHealthPassed
			current.ActivationState = operation.ActivationStatePending
			current.GenerationCommitState = operation.GenerationCommitCommitted
			current.NextAction = "the upgrade was promoted before the agent stopped; check 'katlctl node status', and run 'katlctl node reboot' if the node does not run the upgraded generation"
			current.Succeed(now)
		case upgraded && disposition != generation.CandidateSelected:
			current.GenerationCommitState = operation.GenerationCommitCandidate
			next := keptUpgradeNextAction(mover.Root(), &current)
			current.Interrupt(now, false, "the agent stopped before this operation finished", next)
		default:
			if candidate != "" && (disposition == generation.CandidateDiscarded || abandoned) {
				current.GenerationCommitState = operation.GenerationCommitAbandoned
			}
			next := interruptedNextAction(current)
			if disposition == generation.CandidateLinked && current.ConfigApplyRequest != nil {
				next = "the node may still run part of the interrupted configuration; run the same 'katlctl cluster apply' again, or 'katlctl node reboot' to return to the previous configuration"
			}
			cause := "the agent stopped before this operation finished"
			if unrestored != nil {
				cause = inventory.Redact(fmt.Sprintf("%s, and the extensions it changed could not be restored: %v", cause, unrestored))
			}
			reason, next := describeInterruptedVolumes(progress, progressErr, cause, next)
			if current.HostUpgradeRequest != nil && disposition == generation.CandidateDiscarded {
				// The partly written slot has no boot entry and the next
				// attempt overwrites it, so nothing needs repair.
				current.Abort(now, reason, next)
			} else {
				current.Interrupt(now, store.Unstarted(current.OperationID), reason, next)
			}
		}
		if cleanupErr != nil {
			current.FailureReason = inventory.Redact(errors.Join(errors.New(current.FailureReason), cleanupErr).Error())
			current.NextAction += "; remove the operation-scoped Kubernetes identity from node storage"
		}
		return current, nil
	})
	return errors.Join(cleanupErr, err)
}

// failInterruptedTrial ends an operation whose candidate failed its boot trial
// before the operation could record staging it.
func failInterruptedTrial(current *operation.OperationRecord, trial generation.Trial, now time.Time) {
	current.GenerationCommitState = trial.Status.CommitState
	reason := failedTrialReason(current.CandidateGenerationID)
	switch {
	case trial.NoFallback:
		current.FailNeedsRepair(now, reason, failedTrialNextAction(*current, trial))
	case current.HostUpgradeRequest != nil || current.ConfigApplyRequest != nil:
		// The node returned to its previous generation, which undoes all a
		// staged host change did.
		current.ActivationState = operation.ActivationStateFailed
		current.Abort(now, reason, failedTrialNextAction(*current, trial))
	default:
		current.Fail(now, reason, failedTrialNextAction(*current, trial))
	}
}

func failedTrialReason(generationID string) string {
	return fmt.Sprintf("generation %s failed its boot trial", generationID)
}

func failedTrialNextAction(record operation.OperationRecord, trial generation.Trial) string {
	if trial.NoFallback {
		return "no known-good generation was left to return to; boot a healthy generation from the boot menu, or reinstall the node"
	}
	const inspect = "check 'katlctl node status' and the failed boot's journal, correct the cause, then "
	switch {
	case record.HostUpgradeRequest != nil:
		return inspect + "run 'katlctl node upgrade' again"
	case record.ConfigApplyRequest != nil:
		return inspect + "run 'katlctl cluster apply' again"
	default:
		return inspect + "run the same command again"
	}
}

func interruptedNextAction(record operation.OperationRecord) string {
	switch {
	case record.HostUpgradeRequest != nil:
		return "the KatlOS release in use is unchanged; run the same upgrade again"
	case record.ConfigApplyRequest != nil:
		return "run the same 'katlctl cluster apply' again"
	case record.BootstrapRequest != nil:
		return "run the same command again; if it refuses the partly initialized node, reset it with 'katlctl cluster wipe'"
	case record.KubeadmUpgradeEvidence != nil && record.KubeadmUpgradeEvidence.KubeletGateState == upgradeGateReleaseFailed:
		return rebootToRelease("") + "check Kubernetes and etcd health before running the same command again; host rollback repairs neither"
	case record.KubernetesSysextUpdate != nil || record.KubeadmControlPlaneConfig != nil:
		return "check Kubernetes and etcd health before running the same command again; host rollback repairs neither"
	default:
		return "check 'katlctl node status', then run the same command again"
	}
}

// The operation receipt and generation status must agree that a rolled-back
// candidate is abandoned before another mutation can use the source generation.
func abandonCandidateGeneration(root, candidate, operationID, reason string, now time.Time) error {
	if candidate == "" {
		return nil
	}
	spec, status, err := generation.ReadGeneration(root, candidate)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if status.CommitState == generation.CommitStateAbandoned {
		return nil
	}
	if status.CommitState != generation.CommitStateCandidate {
		return fmt.Errorf("generation %s cannot be abandoned from commit state %s", candidate, status.CommitState)
	}
	status.CommitState = generation.CommitStateAbandoned
	status.BootState = generation.BootStateFailed
	status.UpdatedAt = now
	status.StatusTransitions = append(status.StatusTransitions, generation.StatusTransition{
		At: now, OperationID: operationID, Reason: reason,
		CommitState: status.CommitState, BootState: status.BootState, HealthState: status.HealthState,
	})
	return generation.WriteGenerationStatus(root, spec, status)
}
