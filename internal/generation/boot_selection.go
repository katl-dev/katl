package generation

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/persistedrecord"
)

const (
	BootSelectionKind = "BootSelection"

	DefaultPromotionPending = "pending"
	DefaultPromotionDone    = "promoted"
)

type BootSelectionRecord struct {
	Revision                      uint64    `json:"revision,omitempty"`
	SpentRecoveryTrialID          string    `json:"spentRecoveryTrialID,omitempty"`
	OneShot                       bool      `json:"oneShot,omitempty"`
	APIVersion                    string    `json:"apiVersion"`
	Kind                          string    `json:"kind"`
	DefaultGenerationID           string    `json:"defaultGenerationID"`
	TargetBootGenerationID        string    `json:"targetBootGenerationID,omitempty"`
	TrialGenerationID             string    `json:"trialGenerationID,omitempty"`
	PreviousKnownGoodGenerationID string    `json:"previousKnownGoodGenerationID,omitempty"`
	BootedGenerationID            string    `json:"bootedGenerationID,omitempty"`
	BootedOneShot                 bool      `json:"bootedOneShot,omitempty"`
	ActiveGenerationID            string    `json:"activeGenerationID,omitempty"`
	Generation0FallbackID         string    `json:"generation0FallbackID,omitempty"`
	FailedBootGenerationID        string    `json:"failedBootGenerationID,omitempty"`
	DefaultBootEntry              string    `json:"defaultBootEntry,omitempty"`
	TargetBootEntry               string    `json:"targetBootEntry,omitempty"`
	TrialBootEntry                string    `json:"trialBootEntry,omitempty"`
	PreviousKnownGoodBootEntry    string    `json:"previousKnownGoodBootEntry,omitempty"`
	BootedBootEntry               string    `json:"bootedBootEntry,omitempty"`
	BootCountedTrialPath          string    `json:"bootCountedTrialPath,omitempty"`
	PendingTransactionID          string    `json:"pendingTransactionID,omitempty"`
	PendingHealthValidation       bool      `json:"pendingHealthValidation"`
	PersistentDefaultPromotion    string    `json:"persistentDefaultPromotion,omitempty"`
	RecoveryRequired              bool      `json:"recoveryRequired"`
	UpdatedAt                     time.Time `json:"updatedAt"`
}

// IsPendingBootTarget reports whether this generation's boot awaits health validation.
func (selection BootSelectionRecord) IsPendingBootTarget(generationID string) bool {
	return selection.PendingHealthValidation && generationID != "" &&
		(generationID == strings.TrimSpace(selection.TrialGenerationID) ||
			generationID == strings.TrimSpace(selection.TargetBootGenerationID))
}

// FirstBootUnproven reports that the node's first generation has never passed
// boot health. Configuration apply is refused and no fallback exists, so its
// configuration can only be replaced by installing again.
func (selection BootSelectionRecord) FirstBootUnproven() bool {
	first := selection.Generation0FallbackID
	return selection.PendingHealthValidation && selection.PreviousKnownGoodGenerationID == "" &&
		selection.DefaultGenerationID == first && selection.NextBootGenerationID() == first
}

// ReinstallForAbsentLink is the repair for a first boot whose configuration
// names an interface the node does not have.
const ReinstallForAbsentLink = "Fix the name in cluster.yaml, boot installer media and run 'katlctl install apply --config cluster.yaml --node <node>'; this first boot accepts no configuration change"

// NextBootGenerationID returns the recorded target or the persistent default.
func (selection BootSelectionRecord) NextBootGenerationID() string {
	if target := strings.TrimSpace(selection.TargetBootGenerationID); target != "" {
		return target
	}
	return strings.TrimSpace(selection.DefaultGenerationID)
}

func BootSelectionPath(root string) (string, error) {
	return rootedPath(root, bootStateDir+"/selection.json")
}

func ReadBootSelection(root string) (BootSelectionRecord, error) {
	path, err := BootSelectionPath(root)
	if err != nil {
		return BootSelectionRecord{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return BootSelectionRecord{}, fmt.Errorf("read boot selection: %w", err)
	}
	selection, err := decodeBootSelection(data)
	if err != nil {
		return BootSelectionRecord{}, err
	}
	if err := ValidateBootSelection(selection); err != nil {
		return BootSelectionRecord{}, err
	}
	return selection, nil
}

func WriteBootSelection(root string, selection BootSelectionRecord) error {
	if err := ValidateBootSelection(selection); err != nil {
		return err
	}
	path, err := BootSelectionPath(root)
	if err != nil {
		return err
	}
	data, err := marshalRecordEnvelope(BootSelectionRecordType, selection)
	if err != nil {
		return fmt.Errorf("marshal boot selection: %w", err)
	}
	if err := persistedrecord.WriteFileAtomic(path, data, 0o644); err != nil {
		return fmt.Errorf("write boot selection: %w", err)
	}
	return nil
}

func decodeBootSelection(data []byte) (BootSelectionRecord, error) {
	if selection, ok, err := decodeRecordEnvelope[BootSelectionRecord](data, BootSelectionRecordType); ok {
		if err != nil {
			return BootSelectionRecord{}, fmt.Errorf("decode boot selection envelope: %w", err)
		}
		return selection, nil
	}
	var selection BootSelectionRecord
	if err := json.Unmarshal(data, &selection); err != nil {
		return BootSelectionRecord{}, fmt.Errorf("decode boot selection: %w", err)
	}
	return selection, nil
}

func ValidateBootSelection(selection BootSelectionRecord) error {
	if selection.APIVersion != APIVersion {
		return fmt.Errorf("boot selection apiVersion must be %q", APIVersion)
	}
	if selection.Kind != BootSelectionKind {
		return fmt.Errorf("boot selection kind must be %q", BootSelectionKind)
	}
	if selection.SpentRecoveryTrialID != "" {
		if err := validateMoveID("spentRecoveryTrialID", selection.SpentRecoveryTrialID); err != nil {
			return err
		}
	}
	if strings.TrimSpace(selection.DefaultGenerationID) == "" && !selection.RecoveryRequired {
		return fmt.Errorf("boot selection defaultGenerationID is required")
	}
	for name, value := range map[string]string{
		"defaultGenerationID":           selection.DefaultGenerationID,
		"targetBootGenerationID":        selection.TargetBootGenerationID,
		"trialGenerationID":             selection.TrialGenerationID,
		"previousKnownGoodGenerationID": selection.PreviousKnownGoodGenerationID,
		"bootedGenerationID":            selection.BootedGenerationID,
		"activeGenerationID":            selection.ActiveGenerationID,
		"generation0FallbackID":         selection.Generation0FallbackID,
		"failedBootGenerationID":        selection.FailedBootGenerationID,
	} {
		if value == "" {
			continue
		}
		if err := validateMoveID(name, value); err != nil {
			return err
		}
	}
	if selection.OneShot && selection.PendingHealthValidation {
		return fmt.Errorf("one-shot selection cannot request persistent boot promotion")
	}
	if selection.PendingHealthValidation && strings.TrimSpace(selection.BootedGenerationID) == "" && strings.TrimSpace(selection.TargetBootGenerationID) == "" && strings.TrimSpace(selection.TrialGenerationID) == "" {
		return fmt.Errorf("pending health validation requires a booted, target, or trial generation")
	}
	if selection.PendingHealthValidation && selection.PersistentDefaultPromotion != DefaultPromotionPending {
		return fmt.Errorf("pending health validation requires pending persistent default promotion")
	}
	switch selection.PersistentDefaultPromotion {
	case "", DefaultPromotionPending, DefaultPromotionDone:
	default:
		return fmt.Errorf("unsupported persistent default promotion state %q", selection.PersistentDefaultPromotion)
	}
	if strings.TrimSpace(selection.FailedBootGenerationID) != "" && !selection.RecoveryRequired && strings.TrimSpace(selection.PreviousKnownGoodGenerationID) == "" {
		return fmt.Errorf("failed boot selection requires previous known-good generation or recoveryRequired")
	}
	if selection.UpdatedAt.IsZero() {
		return fmt.Errorf("boot selection updatedAt is required")
	}
	for name, value := range map[string]string{
		"defaultBootEntry":           selection.DefaultBootEntry,
		"targetBootEntry":            selection.TargetBootEntry,
		"trialBootEntry":             selection.TrialBootEntry,
		"previousKnownGoodBootEntry": selection.PreviousKnownGoodBootEntry,
		"bootedBootEntry":            selection.BootedBootEntry,
	} {
		if err := validateBootEntryPath(name, value); err != nil {
			return err
		}
	}
	return nil
}

func validateBootEntryPath(name string, value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if filepath.IsAbs(value) || strings.Contains(value, "..") {
		return fmt.Errorf("%s must be a $BOOT-relative path", name)
	}
	cleaned := filepath.ToSlash(filepath.Clean(value))
	if cleaned == "." || strings.HasPrefix(cleaned, "../") || cleaned != value {
		return fmt.Errorf("%s must be a clean $BOOT-relative path", name)
	}
	return nil
}
