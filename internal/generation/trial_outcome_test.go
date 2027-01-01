package generation

import (
	"testing"
	"time"
)

func TestReadTrialOutcome(t *testing.T) {
	const staged = "gen1"
	for _, test := range []struct {
		name                 string
		commit, boot, health string
		owner, unavailable   string
		failedSelected       bool
		recoveryRequired     bool
		unpublished          bool
		want                 TrialOutcome
		noFallback           bool
	}{
		{name: "awaiting boot", commit: CommitStateCommitted, boot: BootStatePending, health: HealthStateUnknown, owner: "upgrade", want: TrialPending},
		{name: "healthy", commit: CommitStateCommitted, boot: BootStateGood, health: HealthStateHealthy, owner: "upgrade", want: TrialPassed},
		{name: "passed then replaced", commit: CommitStateSuperseded, boot: BootStateGood, health: HealthStateHealthy, owner: "upgrade", want: TrialPassed},
		{name: "committed by another operation", commit: CommitStateCommitted, boot: BootStateGood, health: HealthStateHealthy, owner: "other", want: TrialPending},
		// The selection forgets a failure at the next healthy boot.
		{name: "failed", commit: CommitStateCommitted, boot: BootStateFailed, health: HealthStateUnhealthy, owner: "upgrade", want: TrialFailed},
		{name: "selection records failure", commit: CommitStateCommitted, boot: BootStatePending, health: HealthStateUnknown, failedSelected: true, want: TrialFailed},
		{name: "failed without fallback", commit: CommitStateCommitted, boot: BootStateFailed, health: HealthStateUnhealthy, failedSelected: true, recoveryRequired: true, want: TrialFailed, noFallback: true},
		{name: "unreadable failure", unpublished: true, failedSelected: true, want: TrialFailed},
		{name: "rolled back without a boot", commit: CommitStateAbandoned, boot: BootStateFailed, health: HealthStateUnknown, want: TrialRetired},
		{name: "slot replaced", commit: CommitStateCommitted, boot: BootStatePending, health: HealthStateUnknown, unavailable: "slot replaced", want: TrialRetired},
		{name: "removed", unpublished: true, want: TrialRetired},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
			selection := BootSelectionRecord{
				APIVersion: APIVersion, Kind: BootSelectionKind, DefaultGenerationID: "gen0",
				PreviousKnownGoodGenerationID: "gen0", RecoveryRequired: test.recoveryRequired, UpdatedAt: now,
			}
			if test.failedSelected {
				selection.FailedBootGenerationID = staged
			}
			if err := WriteBootSelection(root, selection); err != nil {
				t.Fatal(err)
			}
			if !test.unpublished {
				spec := SpecFromRecord(abRecord(t, staged, "root-a", "11111111-2222-3333-4444-555555555555", "0.1.0", "v1.36.1", now))
				status, err := NewGenerationStatus(spec, test.commit, test.boot, test.health, now)
				if err != nil {
					t.Fatal(err)
				}
				status.CommittedByOperation, status.UnavailableReason = test.owner, test.unavailable
				if err := WriteGeneration(root, spec, status, ExtensionRecords{}); err != nil {
					t.Fatal(err)
				}
			}

			trial, _ := ReadTrialOutcome(root, staged, "upgrade")
			if trial.Outcome != test.want || trial.NoFallback != test.noFallback {
				t.Fatalf("ReadTrialOutcome() = %d noFallback=%t, want %d noFallback=%t", trial.Outcome, trial.NoFallback, test.want, test.noFallback)
			}
		})
	}
}
