package generation

import "testing"

func TestClassifyBoot(t *testing.T) {
	// gen2 is the default and gen1 the previous known-good, both booted from
	// gen2 unless a case says otherwise.
	base := BootSelectionRecord{
		DefaultGenerationID:           "gen2",
		PreviousKnownGoodGenerationID: "gen1",
		BootedGenerationID:            "gen2",
		ActiveGenerationID:            "gen2",
	}
	for _, tc := range []struct {
		name   string
		change func(*BootSelectionRecord)
		boot   runningBoot
		want   bootKind
	}{
		{name: "ordinary boot of the default", boot: runningBoot{generationID: "gen2", knownGood: true}, want: bootRecorded},
		{
			name: "trial candidate", boot: runningBoot{generationID: "gen3", trialBound: true}, want: bootTrial,
			change: func(s *BootSelectionRecord) { s.PendingHealthValidation, s.TrialGenerationID = true, "gen3" },
		},
		{
			name: "first boot", boot: runningBoot{generationID: "gen2"}, want: bootPendingTarget,
			change: func(s *BootSelectionRecord) {
				*s = BootSelectionRecord{DefaultGenerationID: "gen2", TargetBootGenerationID: "gen2", PendingHealthValidation: true}
			},
		},
		{
			name: "fallback while a trial is pending", boot: runningBoot{generationID: "gen2", knownGood: true}, want: bootOffTarget,
			change: func(s *BootSelectionRecord) { s.PendingHealthValidation, s.TrialGenerationID = true, "gen3" },
		},
		{
			name: "live promotion over the booted generation", boot: runningBoot{generationID: "gen1", knownGood: true, livePromoted: true}, want: bootLivePromoted,
			change: func(s *BootSelectionRecord) { s.BootedGenerationID = "gen1" },
		},
		{name: "live promotion back to the booted generation", boot: runningBoot{generationID: "gen2", knownGood: true, livePromoted: true}, want: bootRecorded},
		{
			name: "queued manual selection", boot: runningBoot{generationID: "gen2", knownGood: true}, want: bootKept,
			change: func(s *BootSelectionRecord) { s.TargetBootGenerationID = "gen1" },
		},
		{
			name: "consumed one-shot of a released runtime", boot: runningBoot{generationID: "gen1", knownGood: true}, want: bootKept,
			change: func(s *BootSelectionRecord) { s.BootedGenerationID, s.BootedOneShot = "gen1", true },
		},
		{
			name: "one-shot of the previous known-good", boot: runningBoot{generationID: "gen1", knownGood: true}, want: bootOneShot,
			change: func(s *BootSelectionRecord) { s.OneShot, s.TargetBootGenerationID = true, "gen1" },
		},
		{name: "menu rollback", boot: runningBoot{generationID: "gen1", knownGood: true}, want: bootMenuRollback},
		{name: "older generation picked from the menu", boot: runningBoot{generationID: "gen0", knownGood: true}, want: bootChanged},
		{
			name: "newer generation picked again after a menu rollback", boot: runningBoot{generationID: "gen3", knownGood: true}, want: bootChanged,
			change: func(s *BootSelectionRecord) {
				s.DefaultGenerationID, s.BootedGenerationID, s.PreviousKnownGoodGenerationID = "gen1", "gen1", "gen0"
			},
		},
		{
			name: "menu pick while recovery is required", boot: runningBoot{generationID: "gen1", knownGood: true}, want: bootRecovery,
			change: func(s *BootSelectionRecord) { s.RecoveryRequired = true },
		},
		{
			name: "default reboot after another generation", boot: runningBoot{generationID: "gen2", knownGood: true}, want: bootChanged,
			change: func(s *BootSelectionRecord) { s.BootedGenerationID = "gen1" },
		},
		{
			name: "manual selection booted", boot: runningBoot{generationID: "gen3", knownGood: true}, want: bootSelected,
			change: func(s *BootSelectionRecord) { s.TargetBootGenerationID = "gen3" },
		},
		{
			name: "fallback after a failed trial", boot: runningBoot{generationID: "gen2", knownGood: true}, want: bootFallbackReturn,
			change: func(s *BootSelectionRecord) {
				s.FailedBootGenerationID, s.PreviousKnownGoodGenerationID, s.BootedGenerationID = "gen3", "gen2", "gen3"
			},
		},
		{
			name: "failed candidate still running", boot: runningBoot{generationID: "gen3"}, want: bootFailedTrial,
			change: func(s *BootSelectionRecord) { s.FailedBootGenerationID, s.BootedGenerationID = "gen3", "gen3" },
		},
		{
			name: "no booted evidence", boot: runningBoot{generationID: "gen2"}, want: bootUnrecorded,
			change: func(s *BootSelectionRecord) { s.BootedGenerationID, s.ActiveGenerationID = "", "" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selection := base
			if tc.change != nil {
				tc.change(&selection)
			}
			if got := classifyBoot(selection, tc.boot); got != tc.want {
				t.Fatalf("classifyBoot(%+v, %+v) = %d, want %d", selection, tc.boot, got, tc.want)
			}
		})
	}
}
