package operation

import (
	"fmt"
	"slices"
	"time"
)

// An operation ends only through one of the outcomes in this file. No other
// package sets Terminal, Result or RecoveryRequired.

// NodeChange is how far an operation has got in changing the node.
type NodeChange int

const (
	NodeUnchanged NodeChange = iota
	// NodeActivated means a live activation began, without mutation evidence.
	NodeActivated
	// NodeMutated means the record holds evidence of external mutation.
	NodeMutated
)

func (r OperationRecord) NodeChange() NodeChange {
	switch {
	case r.ExternalMutationStarted || r.MutatingToolRan || len(r.PreExecMutationMarkers) > 0 || len(r.MutationScopes) > 0:
		return NodeMutated
	case r.ActivationState == ActivationStateActiveLive || r.ActivationState == ActivationStateActivating:
		return NodeActivated
	}
	return NodeUnchanged
}

// CompleteLiveGeneration records a validated live activation whose generation
// is also the persistent boot default. Operation history is a receipt for that
// transition; subsequent node health remains owned by the generation.
func (r *OperationRecord) CompleteLiveGeneration(now time.Time) {
	r.ActivationState = ActivationStateActiveLive
	r.BootHealthPending = false
	r.completeGeneration(now)
}

// CompleteBootTrial records staging, not boot-health success. ActivationState
// remains operation-specific: bootstrap may already be live while an OS
// upgrade has not activated its payload yet.
func (r *OperationRecord) CompleteBootTrial(now time.Time) {
	r.BootHealthPending = true
	r.completeGeneration(now)
}

func (r *OperationRecord) completeGeneration(now time.Time) {
	r.GenerationCommitState = GenerationCommitCommitted
	r.PhaseIndex = len(r.CompletedPhases)
	r.succeed(now)
}

// Succeed ends an operation that leaves no boot trial behind.
func (r *OperationRecord) Succeed(now time.Time) {
	r.BootHealthPending = false
	r.succeed(now)
}

func (r *OperationRecord) succeed(now time.Time) {
	r.RecoveryRequired = false
	r.FailureReason = ""
	r.end(now, ResultSucceeded)
}

// Fail preserves the distinction between a refused plan and an interrupted
// mutation. Only an operation that changed the node, or one already known to
// need repair, requires it.
func (r *OperationRecord) Fail(now time.Time, reason, nextAction string) {
	if r.RecoveryRequired || r.NodeChange() != NodeUnchanged {
		r.FailNeedsRepair(now, reason, nextAction)
		return
	}
	r.fail(now, ResultFailed, reason, nextAction)
}

// FailNeedsRepair ends an operation that the node cannot safely recover from
// without an explicit repair or retry.
func (r *OperationRecord) FailNeedsRepair(now time.Time, reason, nextAction string) {
	r.RecoveryRequired = true
	r.fail(now, ResultFailedNeedsRepair, reason, nextAction)
}

// RollBack ends an operation whose changes were reverted, leaving nothing to
// repair.
func (r *OperationRecord) RollBack(now time.Time, reason, nextAction string) {
	r.RecoveryRequired = false
	r.fail(now, ResultFailedRolledBack, reason, nextAction)
}

// Abort ends an operation whose caller has established that nothing it did
// needs repair, whatever it recorded on the way.
func (r *OperationRecord) Abort(now time.Time, reason, nextAction string) {
	r.RecoveryRequired = false
	r.fail(now, ResultFailed, reason, nextAction)
}

// Refuse ends a request that Katl does not support executing.
func (r *OperationRecord) Refuse(now time.Time, reason, nextAction string) {
	r.RecoveryRequired = false
	r.fail(now, ResultRefusedUnsupported, reason, nextAction)
}

// Interrupt ends an operation whose executor is gone. Startup reconciliation
// marks mutating kinds for repair before it knows whether they ran; one whose
// executor never began, as Store.Unstarted reports, did not.
func (r *OperationRecord) Interrupt(now time.Time, unstarted bool, reason, nextAction string) {
	if unstarted && r.NodeChange() == NodeUnchanged {
		r.RecoveryRequired = false
	}
	r.Fail(now, reason, nextAction)
}

func (r *OperationRecord) fail(now time.Time, result, reason, nextAction string) {
	// No boot trial follows a failed operation.
	r.BootHealthPending = false
	r.FailureReason = reason
	r.NextAction = nextAction
	r.end(now, result)
}

func (r *OperationRecord) end(now time.Time, result string) {
	now = now.UTC()
	r.Terminal = true
	r.Result = result
	r.CompletedAt = &now
	r.UpdatedAt = now
}

// validateOutcome rejects a lifecycle that contradicts itself. It applies to
// writes only: records written by released versions may hold one.
func validateOutcome(r OperationRecord) error {
	switch {
	case r.Terminal && r.Result == "":
		return fmt.Errorf("terminal operation requires a result")
	case r.Result == ResultSucceeded && !r.Terminal:
		return fmt.Errorf("succeeded operation must be terminal")
	case r.Result == ResultSucceeded && r.RecoveryRequired:
		return fmt.Errorf("succeeded operation cannot require recovery")
	case r.Result == ResultFailedNeedsRepair && !r.RecoveryRequired:
		return fmt.Errorf("operation result %s requires recoveryRequired", r.Result)
	case (r.Result == ResultFailed || r.Result == ResultFailedRolledBack || r.Result == ResultRefusedUnsupported) && r.RecoveryRequired:
		return fmt.Errorf("operation result %s cannot require recovery", r.Result)
	case r.Terminal && r.Result != ResultSucceeded && r.BootHealthPending:
		return fmt.Errorf("failed operation cannot await boot health")
	}
	return nil
}

// CompletePhase records that phase finished and that its outputs, and any
// digest or receipt of them recorded in the same update, may be trusted.
// It is the only way to add a completed phase. The store makes the node's
// state durable before it publishes the update.
func (r *OperationRecord) CompletePhase(phase string) {
	if !slices.Contains(r.CompletedPhases, phase) {
		r.CompletedPhases = append(r.CompletedPhases, phase)
	}
}
