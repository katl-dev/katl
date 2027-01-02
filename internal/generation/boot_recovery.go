package generation

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// CheckTrialFallback verifies the known-good generation that a staged trial can
// return to. Callers own when the trial is eligible to be armed.
func CheckTrialFallback(root string, selection BootSelectionRecord) error {
	_, err := checkTrialFallback(root, selection)
	return err
}

// CheckTrialReboot verifies the fallback before a reboot into a staged trial. A
// fallback whose record is lost does not hold the reboot: the node cannot boot
// it again, so the trial is the way off it.
func CheckTrialReboot(root string, selection BootSelectionRecord) error {
	verdict, err := checkTrialFallback(root, selection)
	if verdict.recordLost {
		return nil
	}
	return err
}

func checkTrialFallback(root string, selection BootSelectionRecord) (bootability, error) {
	id := selection.PreviousKnownGoodGenerationID
	if id == "" || selection.IsPendingBootTarget(id) {
		return bootability{}, fmt.Errorf("cannot arm trial without a distinct known-good fallback. Boot a known-good generation before retrying")
	}
	check := bootabilityCheck{root: root}
	entry := recoveryFallbackEntry(selection, id)
	_, verdict := check.knownGoodFallback(id, &entry, bootFull)
	if problem := verdict.problem(); problem != nil {
		return verdict, fmt.Errorf("cannot arm trial: fallback generation %s %w. Check 'katlctl node generations list' and restore the fallback or boot a known-good generation before retrying", id, problem)
	}
	return verdict, nil
}

func recoveryFallbackEntry(selection BootSelectionRecord, generationID string) string {
	entry := strings.TrimSpace(selection.PreviousKnownGoodBootEntry)
	if entry == "" && strings.TrimSpace(selection.DefaultGenerationID) == generationID {
		entry = strings.TrimSpace(selection.DefaultBootEntry)
	}
	return entry
}

// knownGoodFallback checks a candidate's own loader entry unless the selection
// recorded a fallback entry for it, in which case the binding must match.
func (check *bootabilityCheck) knownGoodFallback(generationID string, recordedEntry *string, level bootabilityLevel) (string, bootability) {
	spec, status, err := ReadGeneration(check.root, generationID)
	if errors.Is(err, os.ErrNotExist) {
		return "", bootability{state: bootUnavailable, evidence: "fallback generation record is missing", recordLost: true}
	}
	if recordDamaged(err) {
		return "", bootability{state: bootUnavailable, evidence: fmt.Sprintf("fallback generation record cannot be read: %v", err), recordLost: true}
	}
	if err != nil {
		return "", bootability{state: bootIndeterminate, err: fmt.Errorf("read fallback generation %s health: %w", generationID, err)}
	}
	entry := spec.Boot.LoaderEntryPath
	if !IsKnownGood(status) {
		return entry, bootability{state: bootUnavailable, evidence: "fallback generation is not known-good"}
	}
	if recordedEntry != nil && (*recordedEntry == "" || *recordedEntry != strings.TrimSpace(entry)) {
		return entry, bootability{state: bootUnavailable, evidence: "fallback loader entry does not match the generation"}
	}
	return entry, check.check(spec, status, level)
}
