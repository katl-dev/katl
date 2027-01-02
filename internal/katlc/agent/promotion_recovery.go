package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/kernelcmdline"
)

// Recovery derives eligibility from the durable health receipt written before
// promotion's external boot-default change. It never reruns workload mutation
// or infers success from a stale operation phase.
//
// A promotion that cannot be recovered is deferred: it keeps its record and
// locks for a later start, and never fails the others or this call. The error
// is only for the operation store as a whole.
func (e *Executor) recoverLivePromotions(ctx context.Context, bootID string) ([]string, error) {
	records, err := readableOperations(e.Store)
	if err != nil {
		return nil, err
	}
	var deferred []string
	for _, record := range records {
		id := record.OperationID
		if record.Terminal || record.CandidateGenerationID == "" {
			continue
		}
		if record.ConfigApplyRequest == nil && (record.KubernetesSysextUpdate == nil || record.KubeadmUpgradeEvidence == nil) {
			continue
		}
		spec, status, err := generation.ReadGeneration(e.Root, record.CandidateGenerationID)
		if err != nil {
			continue
		}
		// Boot identity and apply evidence can reflect a partially projected
		// promotion. Keep its receipt eligible for recovery on a later startup.
		deferPromotion := func(err error) {
			deferred = append(deferred, id)
			if e.unrecovered != nil {
				e.unrecovered(id, err)
			}
		}
		// A Kubernetes upgrade is promoted from the boot move intent on, which
		// can precede the committed status.
		committed := status.CommitState == generation.CommitStateCommitted && generation.IsKnownGood(status) && status.CommittedByOperation == id
		if !committed {
			if record.ConfigApplyRequest != nil {
				continue
			}
			decided, err := e.promotionDecided(record)
			if err != nil {
				deferPromotion(err)
				continue
			}
			if !decided {
				continue
			}
		}
		mover, err := e.bootMover()
		if err == nil {
			err = mover.Read(func(generation.BootSelectionRecord) error { return nil })
		}
		if err != nil {
			deferPromotion(err)
			continue
		}
		// Live health from another boot cannot establish which payload is active
		// now. Resume across a reboot only when this boot's activation recorded
		// the candidate. The agent also starts after a failed activation, so the
		// durable booted generation can still describe an earlier boot.
		sameBoot := ranInBoot(record, bootID)
		if !sameBoot {
			commandLine, err := kernelcmdline.ReadCurrent(e.Root)
			if err != nil {
				continue
			}
			selected, err := generation.SelectedGenerationFromCommandLine(strings.Join(commandLine, " "))
			if err != nil || selected != spec.GenerationID {
				continue
			}
			selection, err := generation.ReadBootSelection(e.Root)
			if err != nil || selection.BootedGenerationID != spec.GenerationID || selection.PendingHealthValidation {
				continue
			}
			activated, recorded, err := generation.CurrentBootGeneration(e.Root)
			if err != nil || !recorded || activated != spec.GenerationID {
				continue
			}
		}
		if err := e.recoverLivePromotion(ctx, record, spec); err != nil {
			// A Kubernetes upgrade this far stays promoted, whatever stopped
			// its recovery.
			if errors.Is(err, generation.ErrBootMoveBlocked) || record.ConfigApplyRequest == nil {
				deferPromotion(err)
				continue
			}
			_, persistErr := e.update(id, "promotion-recovery-failed", "promotion-recovery-failed", func(record operation.OperationRecord) (operation.OperationRecord, error) {
				record.FailNeedsRepair(e.clock(), err.Error(), "inspect generation and boot selection; live promotion recovery could not finish")
				return record, nil
			})
			if persistErr != nil {
				deferPromotion(errors.Join(err, persistErr))
			}
		}
	}
	return deferred, nil
}

func (e *Executor) recoverLivePromotion(ctx context.Context, record operation.OperationRecord, spec generation.GenerationSpec) error {
	id := record.OperationID
	var apply generation.ConfigApplyStatus
	var applyPath string
	if record.ConfigApplyRequest != nil {
		var err error
		applyPath, err = generation.ConfigApplyStatusPath(e.Root, spec.GenerationID)
		if err != nil {
			return err
		}
		apply, err = generation.ReadConfigApplyStatus(applyPath)
		if err != nil {
			return err
		}
		if apply.AcceptedApplyMode != generation.ApplyModeLive || apply.Phase != generation.ConfigApplyPhaseActive {
			return fmt.Errorf("promotion %s has no completed live apply evidence", id)
		}
	}

	if err := e.promoteLiveGeneration(ctx, record, e.clock(), "resume validated live promotion"); err != nil {
		return fmt.Errorf("resume live promotion %s: %w", id, err)
	}
	if record.ConfigApplyRequest == nil {
		return e.recordHealthyKubeadmUpgrade(id, e.clock())
	}
	apply.HealthState = generation.HealthStateHealthy
	apply.UpdatedAt = e.clock()
	if err := generation.WriteConfigApplyStatus(applyPath, apply); err != nil {
		return err
	}
	return e.completeConfigApply(id, spec, apply, e.clock())
}

// promotionDecided reports whether the boot move of record's candidate is past
// its intent.
func (e *Executor) promotionDecided(record operation.OperationRecord) (bool, error) {
	read := e.readDecision
	if read == nil {
		mover, err := e.bootMover()
		if err != nil {
			return false, err
		}
		read = mover.PromotionDecided
	}
	decided, err := read(record.CandidateGenerationID, record.OperationID)
	if err != nil {
		return false, fmt.Errorf("read promotion of operation %s: %w", record.OperationID, err)
	}
	return decided, nil
}

// ranInBoot reports whether the last executor of record ran in boot bootID.
func ranInBoot(record operation.OperationRecord, bootID string) bool {
	return len(record.Invocations) > 0 && bootID != "" && record.Invocations[len(record.Invocations)-1].BootID == bootID
}
