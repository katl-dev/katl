package agent

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
)

// An interrupted operation has no executor left to finish it, and while it is
// active the node refuses every change. Before serving new requests, end each
// one, whatever its kind: complete what the boot selection shows was staged,
// discard a candidate generation that nothing selects, and fail the rest so
// that the request can be run again. A deferred promotion is finished by a
// later pass. The caller holds the node mutation lock.
func recoverInterruptedOperations(mover *generation.BootMover, store operation.Store, now time.Time, deferred ...string) error {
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
		if err := recoverInterruptedOperation(mover, store, record, now); err != nil {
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

func recoverInterruptedOperation(mover *generation.BootMover, store operation.Store, record operation.OperationRecord, now time.Time) error {
	candidate := record.CandidateGenerationID
	if candidate == record.ExpectedCurrentGenerationID {
		candidate = ""
	}
	disposition := generation.CandidateDiscarded
	if candidate != "" {
		if mover == nil {
			return fmt.Errorf("boot management is not configured")
		}
		var err error
		// The candidate must be gone before the operation is released: a
		// partly staged one must never be bootable.
		if disposition, err = mover.DiscardCandidate(candidate); err != nil {
			return err
		}
	}
	// A live activation can be interrupted with the node still using the
	// candidate. Only resuming a bootstrap still needs it as a candidate;
	// otherwise abandon it, so it does not refuse the next change.
	abandoned := disposition == generation.CandidateLinked && !bootstrapInvocationComplete(record)
	if abandoned {
		if err := abandonCandidateGeneration(mover.Root(), candidate, record.OperationID, "interrupted while the node was using it", now); err != nil {
			return err
		}
	}
	_, err := store.Update(record.OperationID, "interrupted-operation-recovered", "interrupted-operation-recovery", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		switch {
		case disposition == generation.CandidateSelected && current.HostUpgradeRequest != nil:
			completeHostUpgradeStaging(&current, current.ExpectedCurrentGenerationID, now,
				"the upgrade was staged before the agent stopped; check 'katlctl node status', and run 'katlctl node reboot' if the new release is not running")
		case disposition == generation.CandidateSelected && current.ConfigApplyRequest != nil:
			current.CompletePhase("render-generation")
			current.CompletePhase(operation.HostBookkeepingCompletionPhase)
			current.Phase = operation.HostBookkeepingCompletionPhase
			current.NextAction = "the configuration was staged before the agent stopped; check 'katlctl node status', and run 'katlctl node reboot' if it is not running"
			current.CompleteBootTrial(now)
		default:
			if candidate != "" && (disposition == generation.CandidateDiscarded || abandoned) {
				current.GenerationCommitState = operation.GenerationCommitAbandoned
			}
			next := interruptedNextAction(current)
			if disposition == generation.CandidateLinked && current.ConfigApplyRequest != nil {
				next = "the node may still run part of the interrupted configuration; run the same 'katlctl cluster apply' again, or 'katlctl node reboot' to return to the previous configuration"
			}
			current.Fail(now, "the agent stopped before this operation finished", next)
			if current.HostUpgradeRequest != nil && disposition == generation.CandidateDiscarded {
				// The partly written slot has no boot entry and the next
				// attempt overwrites it, so nothing needs repair.
				current.RecoveryRequired = false
				current.Result = "failed"
			}
		}
		return current, nil
	})
	return err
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
