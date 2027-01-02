package generation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// armTrial arms gen2 as config apply and host upgrade do, from running.
func armCandidateTrial(w *moveWorld, running string) {
	w.t.Helper()
	w.running = running
	if _, err := w.mover(nil).ArmTrial(TrialRequest{OperationID: "apply-7", GenerationID: "gen2", Reason: "trial armed", Now: time.Date(2026, 11, 27, 9, 30, 0, 0, time.UTC)}); err != nil {
		w.t.Fatal(err)
	}
}

// damage truncates a record file, or with no file name removes the record.
func damage(w *moveWorld, generationID, record string) {
	w.t.Helper()
	dir := filepath.Join(w.root, "var/lib/katl/generations", generationID)
	if record != "" {
		writeBootFixture(w.t, filepath.Join(dir, record), []byte("{"))
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		w.t.Fatal(err)
	}
}

func activateAndConfirm(w *moveWorld) {
	w.t.Helper()
	m := w.mover(nil)
	if _, _, err := m.Activate(w.running); err != nil {
		w.t.Fatalf("Activate(%s) error = %v", w.running, err)
	}
	if _, err := m.ConfirmBoot("test"); err != nil {
		w.t.Fatalf("ConfirmBoot() on %s error = %v", w.running, err)
	}
}

func removeDamaged(w *moveWorld, id string) {
	w.t.Helper()
	if _, err := os.Stat(filepath.Join(w.root, "var/lib/katl/generations", id)); os.IsNotExist(err) {
		return
	}
	if err := w.mover(nil).Remove(id); err != nil {
		w.t.Fatalf("Remove(%s) error = %v", id, err)
	}
	if _, err := os.Stat(filepath.Join(w.root, "var/lib/katl/generations", id)); !os.IsNotExist(err) {
		w.t.Fatalf("generation %s remains: %v", id, err)
	}
}

// A record damaged or lost after a trial is armed does not stop the trial from
// resolving, and can then be removed.
func TestTrialResolvesWithDamagedRecord(t *testing.T) {
	for _, record := range []string{"spec.json", "status.json", ""} {
		t.Run("promote over damaged fallback "+record, func(t *testing.T) {
			w := newMoveWorld(t)
			armCandidateTrial(w, "gen1")
			damage(w, "gen1", record)
			w.reboot("b-2", "gen2")

			activateAndConfirm(w)

			if got := w.selection(); got.DefaultGenerationID != "gen2" || got.PendingHealthValidation {
				t.Fatalf("selection = %+v, want gen2 promoted", got)
			}
			removeDamaged(w, "gen1")
		})

		t.Run("fail over damaged fallback "+record, func(t *testing.T) {
			w := newMoveWorld(t)
			armCandidateTrial(w, "gen1")
			damage(w, "gen1", record)
			w.reboot("b-2", "gen2")
			if _, _, err := w.mover(nil).Activate("gen2"); err != nil {
				t.Fatalf("Activate() error = %v", err)
			}

			result, err := w.mover(nil).FailTrial("health failed")
			if err != nil || !result.RecoveryRequired || result.RebootRequested || !strings.Contains(result.FallbackProblem, "gen1") {
				t.Fatalf("FailTrial() = %+v, %v, want recovery required on gen2", result, err)
			}

			// The repaired candidate's healthy boot leaves recovery.
			w.reboot("b-3", "gen2")
			activateAndConfirm(w)
			removeDamaged(w, "gen1")
		})

		t.Run("unconfirmed over damaged default "+record, func(t *testing.T) {
			w := newMoveWorld(t)
			armFromGen3(w)
			damage(w, "gen1", record)

			activateAndConfirm(w)

			if got := w.selection(); got.DefaultGenerationID != "gen3" || got.PendingHealthValidation {
				t.Fatalf("selection = %+v, want the failed trial resolved to gen3", got)
			}
			removeDamaged(w, "gen1")
		})

		t.Run("abandon before reboot into damaged candidate "+record, func(t *testing.T) {
			w := newMoveWorld(t)
			armCandidateTrial(w, "gen1")
			damage(w, "gen2", record)

			if err := w.mover(nil).Select(t.Context(), SelectRequest{GenerationID: "gen3"}); err != nil {
				t.Fatalf("Select(gen3) error = %v", err)
			}

			if got := w.selection(); got.DefaultGenerationID != "gen3" || got.PendingHealthValidation {
				t.Fatalf("selection = %+v, want gen3 selected", got)
			}
			if got := w.efi.entries.OneShot; got == "katl-gen2.conf" {
				t.Fatalf("one-shot = %q, want the damaged candidate disarmed", got)
			}
			removeDamaged(w, "gen2")
		})

		t.Run("unconfirmed damaged candidate "+record, func(t *testing.T) {
			w := newMoveWorld(t)
			armCandidateTrial(w, "gen1")
			damage(w, "gen2", record)
			w.reboot("b-2", "gen1")

			activateAndConfirm(w)

			if got := w.selection(); got.DefaultGenerationID != "gen1" || got.PendingHealthValidation {
				t.Fatalf("selection = %+v, want the trial of gen2 resolved to gen1", got)
			}
			removeDamaged(w, "gen2")
		})
	}
}

// A damaged or lost predecessor cannot be compared, which must not stop the boot of the
// generation the node is set to boot.
func TestActivationWithDamagedPredecessor(t *testing.T) {
	w := newMoveWorld(t)
	armCandidateTrial(w, "gen1")
	record, err := plainActivationRecord(w.root, "gen2")
	if err != nil {
		t.Fatal(err)
	}
	record.Sysexts = append(record.Sysexts, ExtensionRef{Name: KubernetesExtensionName, PayloadVersion: "v1.36.0", SHA256: strings.Repeat("a", 64)})
	record.PreviousGenerationID = "gen1"
	for _, lost := range []string{"spec.json", ""} {
		damage(w, "gen1", lost)
		if err := rejectKubernetesSysextChange(w.root, record); err != nil {
			t.Fatalf("trial target with %q lost: %v", lost, err)
		}
	}
	record.GenerationID = "gen3"
	if err := rejectKubernetesSysextChange(w.root, record); err == nil {
		t.Fatal("a generation outside the boot selection activated without a comparison")
	}
}
