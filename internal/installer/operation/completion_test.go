package operation

import (
	"testing"
	"time"
)

func TestGenerationCompletion(t *testing.T) {
	for _, live := range []bool{true, false} {
		name := "boot trial"
		if live {
			name = "live"
		}
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
			record := OperationRecord{CompletedPhases: []string{"accepted", "activated"}, PhaseIndex: 1, ActivationState: ActivationStatePending, RecoveryRequired: true, FailureReason: "interrupted", Result: ResultFailedNeedsRepair}
			if live {
				record.CompleteLiveGeneration(now)
			} else {
				record.CompleteBootTrial(now)
			}
			if !record.Terminal || record.Result != ResultSucceeded || record.CompletedAt == nil || !record.CompletedAt.Equal(now) || record.RecoveryRequired || record.FailureReason != "" {
				t.Fatalf("completion = %+v", record)
			}
			if record.GenerationCommitState != GenerationCommitCommitted || record.BootHealthPending == live || record.PhaseIndex != 2 {
				t.Fatalf("generation completion = %+v", record)
			}
			if live && record.ActivationState != ActivationStateActiveLive {
				t.Fatal("live activation not recorded")
			}
			if !live && record.ActivationState != ActivationStatePending {
				t.Fatal("boot staging claimed runtime activation")
			}
		})
	}
}

func TestFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		record OperationRecord
		repair bool
	}{
		{name: "refused plan"},
		{name: "external mutation", record: OperationRecord{ExternalMutationStarted: true}, repair: true},
		{name: "live activation", record: OperationRecord{ActivationState: ActivationStateActiveLive}, repair: true},
		{name: "interrupted activation", record: OperationRecord{ActivationState: ActivationStateActivating}, repair: true},
		{name: "existing recovery", record: OperationRecord{RecoveryRequired: true}, repair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := tc.record
			record.BootHealthPending = true
			record.Fail(time.Now(), "rejected", "correct configuration and retry")
			if record.RecoveryRequired != tc.repair || (record.Result == ResultFailedNeedsRepair) != tc.repair {
				t.Fatalf("failure=%+v, want recovery=%v", record, tc.repair)
			}
			if !record.Terminal || record.CompletedAt == nil || record.BootHealthPending {
				t.Fatal("failure left operation active or awaiting boot health")
			}
		})
	}
}

func TestInterruptRequiresRepairOnceExecutionBegan(t *testing.T) {
	for _, tc := range []struct {
		name   string
		record OperationRecord
		began  bool
		repair bool
	}{
		{name: "never began"},
		{name: "began in acceptance", began: true, repair: true},
		{name: "mutated", record: OperationRecord{MutationScopes: []string{"etcd-state"}}, repair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			record := tc.record
			record.OperationID, record.OperationKind, record.Scope, record.RequestDigest, record.Phase = "op", "node-inspection", "node", "digest", "accepted"
			record, err = store.Create(record, "accepted", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if tc.began {
				if err := store.Begin("op"); err != nil {
					t.Fatal(err)
				}
			}
			// Startup reconciliation marks a mutating kind for repair first.
			record.RecoveryRequired = true
			record.Interrupt(time.Now(), store.Unstarted("op"), "agent stopped", "submit again")
			if !record.Terminal || record.RecoveryRequired != tc.repair || (record.Result == ResultFailedNeedsRepair) != tc.repair {
				t.Fatalf("interrupted=%+v, want recovery=%v", record, tc.repair)
			}
		})
	}
}

func TestStoreRefusesNewContradictions(t *testing.T) {
	now := time.Now().UTC()
	valid := OperationRecord{OperationID: "op", OperationKind: "node-inspection", Scope: "node", RequestDigest: "digest", Phase: "accepted"}
	for name, contradict := range map[string]func(*OperationRecord){
		"terminal without result":   func(r *OperationRecord) { r.Terminal, r.CompletedAt = true, &now },
		"succeeded needing repair":  func(r *OperationRecord) { r.Succeed(now); r.RecoveryRequired = true },
		"repair without the flag":   func(r *OperationRecord) { r.FailNeedsRepair(now, "r", "n"); r.RecoveryRequired = false },
		"clean failure with repair": func(r *OperationRecord) { r.Fail(now, "r", "n"); r.RecoveryRequired = true },
		"failed awaiting boot":      func(r *OperationRecord) { r.Fail(now, "r", "n"); r.BootHealthPending = true },
	} {
		t.Run(name, func(t *testing.T) {
			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			record := valid
			contradict(&record)
			if _, err := store.Create(record, "accepted", now); err == nil {
				t.Error("Create accepted the contradiction")
			}
			if _, err := store.Create(valid, "accepted", now); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Update(valid.OperationID, "end", "end", func(current OperationRecord) (OperationRecord, error) {
				contradict(&current)
				return current, nil
			}); err == nil {
				t.Error("Update accepted the contradiction")
			}
		})
	}
}

// A record that already holds a contradiction can still be moved on.
func TestContradictoryRecordsStayUpdatable(t *testing.T) {
	released := OperationRecord{Result: ResultFailed, RecoveryRequired: true}
	if err := validateOutcome(released); err == nil {
		t.Fatal("fixture is not contradictory")
	}
	next := released
	next.NextAction = "submit again"
	if err := ValidateTransition(released, next); err != nil {
		t.Fatal(err)
	}
}
