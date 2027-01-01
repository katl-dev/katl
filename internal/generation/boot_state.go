package generation

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/katl-dev/katl/internal/efiboot"
	"github.com/katl-dev/katl/internal/kernelcmdline"
)

// BootTargets identifies the running, next-boot and live-selected generations
// for status reporting. Next is empty when a boot move records no destination.
type BootTargets struct {
	Current          string
	Next             string
	Live             string
	RecoveryRequired bool // Reported by the pending intent.
}

// ReadBootTargets reports the pending move's desired target or the effective
// selection when there is no intent. Without EFI evidence it reports the
// recorded selection. Legacy callers may supply current-generation evidence
// from outside the generation store. An unreadable selection returns a
// *SelectionUnreadableError with the running generation as Current.
func ReadBootTargets(root string, legacyCurrent func(BootSelectionRecord) string, efi efiboot.Reader) (BootTargets, error) {
	root = cleanRoot(root)
	var targets BootTargets
	err := withBootStateLock(root, func() error {
		// Checked ahead of the intent, which cannot complete without the
		// record and must not hide the repair.
		selection, selectionErr := ReadBootSelection(root)
		if selectionErr != nil {
			if commandLine, err := kernelcmdline.ReadCurrent(root); err == nil {
				if running, err := SelectedGenerationFromCommandLine(strings.Join(commandLine, " ")); err == nil {
					targets = BootTargets{Current: running, Live: running}
					return moveSelectionReadError(running, selectionErr)
				}
			}
		}
		intent, err := readBootMoveIntent(root)
		if err != nil {
			return err
		}
		if intent != nil {
			current, _, err := CurrentBootGeneration(root)
			targets = BootTargets{
				Current:          current,
				Next:             intent.nextGenerationID(),
				Live:             current,
				RecoveryRequired: intent.DesiredSelection.RecoveryRequired,
			}
			return err
		}
		if selectionErr != nil {
			return selectionErr
		}
		var current string
		if legacyCurrent != nil {
			current = legacyCurrent(selection)
		}
		current = cmp.Or(current, strings.TrimSpace(selection.ActiveGenerationID), strings.TrimSpace(selection.BootedGenerationID), strings.TrimSpace(selection.DefaultGenerationID))
		// A live promotion can change Current without changing the kernel's
		// booted generation. Only the latter can have consumed the target.
		effective := selection
		if selection.TargetBootGenerationID != "" {
			if commandLine, err := kernelcmdline.ReadCurrent(root); err == nil {
				running, _ := SelectedGenerationFromCommandLine(strings.Join(commandLine, " "))
				effective, _ = observeEffectiveBootSelection(root, selection, running, nil, efi.Read)
			}
		}
		targets = BootTargets{
			Current: current,
			Next:    cmp.Or(effective.NextBootGenerationID(), current),
			Live:    cmp.Or(strings.TrimSpace(selection.TargetBootGenerationID), current),
		}
		return nil
	})
	return targets, err
}

func canConsumeManualTarget(selection BootSelectionRecord, running string, authority *bootMoveIntent) bool {
	return authority == nil && !selection.PendingHealthValidation && running != "" && selection.TargetBootGenerationID == running
}

// effectiveBootSelection projects the next boot without changing the record.
// Both manual selection modes arm LoaderEntryOneShot, which systemd-boot
// removes when it consumes the selection.
func effectiveBootSelection(selection BootSelectionRecord, running string, authority *bootMoveIntent, entries efiboot.Entries) BootSelectionRecord {
	if canConsumeManualTarget(selection, running, authority) && entries.OneShot == "" {
		return selection.withoutManualTarget()
	}
	return selection
}

func observeEffectiveBootSelection(root string, selection BootSelectionRecord, running string, authority *bootMoveIntent, readEFI func(string) (efiboot.Entries, error)) (BootSelectionRecord, error) {
	if !canConsumeManualTarget(selection, running, authority) {
		return selection, nil
	}
	entries, err := readEFI(root)
	if err != nil {
		return selection, err
	}
	return effectiveBootSelection(selection, running, authority, entries), nil
}

type bootGenerationState struct {
	spec   GenerationSpec
	status GenerationStatus
	err    error
}

type legacyBootState struct {
	selection         BootSelectionRecord
	generations       map[string]bootGenerationState
	trialGenerationID string
	// An EFI read error is indeterminate. Legacy activation uses the kernel's
	// identity and keeps working even when it cannot observe EFI.
	efi    efiboot.Entries
	efiErr error
}

// readLegacyBootState imports the selected generations and raw EFI variables.
// The caller holds the boot-state lock across the entire observation.
func readLegacyBootState(root, runningID string, readEFI func(string) (efiboot.Entries, error)) (*legacyBootState, error) {
	selection, err := ReadBootSelection(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	state := &legacyBootState{
		selection:   selection,
		generations: make(map[string]bootGenerationState),
	}
	for _, id := range []string{
		runningID, selection.DefaultGenerationID, selection.TargetBootGenerationID, selection.TrialGenerationID,
		selection.PreviousKnownGoodGenerationID, selection.BootedGenerationID, selection.ActiveGenerationID,
		selection.Generation0FallbackID, selection.FailedBootGenerationID,
	} {
		if _, exists := state.generations[id]; id == "" || exists {
			continue
		}
		spec, status, err := ReadGeneration(root, id)
		if err != nil {
			err = fmt.Errorf("read boot state for generation %s: %w", id, err)
		}
		state.generations[id] = bootGenerationState{spec: spec, status: status, err: err}
	}
	state.trialGenerationID = legacyTrialID(selection, func(id string) string {
		return state.generations[id].spec.PreviousGenerationID
	})
	state.efi, state.efiErr = readEFI(root)
	return state, nil
}

// legacyTrialID names the generation that a selection without an intent arms
// as a change-triggered trial, or returns "" when it arms none. Generation 0
// and manual selections can be pending without a change-triggered trial.
func legacyTrialID(selection BootSelectionRecord, previousGenerationID func(string) string) string {
	trialID := cmp.Or(selection.TrialGenerationID, selection.TargetBootGenerationID)
	if trialID != "" && selection.PendingHealthValidation && selection.PendingTransactionID != "" && previousGenerationID(trialID) != "" {
		return trialID
	}
	return ""
}
