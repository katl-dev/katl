package generation

import (
	"context"
	"os"
	"strings"
	"testing"
)

// requireRecovery fails a trial of gen2 whose fallback lost its boot artifact,
// which leaves gen2 running as the default and gen3 as a healthy generation.
func requireRecovery(t *testing.T) *moveWorld {
	t.Helper()
	w := newMoveWorld(t)
	armTrial(t, w, "apply-7", "gen2")
	activate(t, w, "b-2", "gen2")
	if err := os.Remove(rootedPathUnchecked(w.root, "/efi/EFI/Linux/katl-gen1.efi")); err != nil {
		t.Fatal(err)
	}
	if result, err := w.mover(nil).FailTrial(trialDeadlineReason); err != nil || !result.RecoveryRequired {
		t.Fatalf("FailTrial() = %#v, %v; want recovery required", result, err)
	}
	return w
}

func TestRecoverySelect(t *testing.T) {
	w := requireRecovery(t)
	if err := w.mover(nil).Select(context.Background(), SelectRequest{GenerationID: "gen3"}); err != nil {
		t.Fatalf("Select() error = %v", err)
	}
	if got := w.selection(); !got.RecoveryRequired || got.DefaultGenerationID != "gen3" || got.PreviousKnownGoodGenerationID != "" {
		t.Fatalf("selection before the reboot = %#v, want gen3 default, recovery still required and no rollback to gen2", got)
	}
	if w.efi.entries.OneShot != "katl-gen3.conf" || w.efi.entries.Default != "katl-gen3.conf" {
		t.Fatalf("EFI entries = %#v, want gen3", w.efi.entries)
	}
	err := w.mover(nil).ValidateMutationBase("")
	if err == nil || !strings.Contains(err.Error(), "gen3 is selected: run 'katlctl node reboot") {
		t.Fatalf("ValidateMutationBase() error = %v, want the reboot as the next step", err)
	}

	activate(t, w, "b-3", "gen3")
	if _, err := w.mover(nil).ConfirmBoot("boot health passed"); err != nil {
		t.Fatalf("ConfirmBoot() error = %v", err)
	}
	if got := w.selection(); got.RecoveryRequired || got.DefaultGenerationID != "gen3" || got.FailedBootGenerationID != "" || got.PreviousKnownGoodGenerationID != "" {
		t.Fatalf("selection after a healthy boot = %#v, want gen3 default without recovery", got)
	}
	if err := w.mover(nil).ValidateMutationBase("gen3"); err != nil {
		t.Fatalf("ValidateMutationBase() after recovery = %v", err)
	}
}

// When the selected generation fails, another can be booted from the menu. The
// queued selection stands, so the operator selects again to leave recovery.
func TestRecoveryReselectAfterMenuBoot(t *testing.T) {
	w := requireRecovery(t)
	if err := w.mover(nil).Select(context.Background(), SelectRequest{GenerationID: "gen3"}); err != nil {
		t.Fatalf("Select() error = %v", err)
	}
	writeBootFixture(t, rootedPathUnchecked(w.root, "/efi/EFI/Linux/katl-gen1.efi"), []byte("uki"))
	activate(t, w, "b-3", "gen1")
	if _, err := w.mover(nil).ConfirmBoot("boot health passed"); err != nil {
		t.Fatalf("ConfirmBoot() error = %v", err)
	}

	if err := w.mover(nil).Select(context.Background(), SelectRequest{GenerationID: "gen1"}); err != nil {
		t.Fatalf("Select() of the running generation error = %v", err)
	}
	activate(t, w, "b-4", "gen1")
	if _, err := w.mover(nil).ConfirmBoot("boot health passed"); err != nil {
		t.Fatalf("ConfirmBoot() error = %v", err)
	}
	if got := w.selection(); got.RecoveryRequired || got.DefaultGenerationID != "gen1" {
		t.Fatalf("selection = %#v, want gen1 default without recovery", got)
	}
}

func TestRecoverySelectRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request SelectRequest
		damage  func(*testing.T, *moveWorld)
		want    []string
	}{
		{
			name: "failed generation", request: SelectRequest{GenerationID: "gen2"},
			want: []string{"has not passed boot health", "katlctl node generations list"},
		},
		{
			name: "not bootable", request: SelectRequest{GenerationID: "gen1"},
			want: []string{"gen1", "katlctl node generations list"},
		},
		{
			name: "missing record", request: SelectRequest{GenerationID: "gone"},
			want: []string{"does not exist", "katlctl node generations list"},
		},
		{
			name: "damaged record", request: SelectRequest{GenerationID: "gen3"},
			damage: func(t *testing.T, w *moveWorld) {
				dir, err := GenerationDir(w.root, "gen3")
				if err != nil {
					t.Fatal(err)
				}
				writeBootFixture(t, dir+"/spec.json", []byte("{"))
			},
			want: []string{"cannot be selected", "katlctl node generations list"},
		},
		{
			name: "one shot", request: SelectRequest{GenerationID: "gen3", OneShot: true},
			want: []string{"without --one-shot"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := requireRecovery(t)
			if tc.damage != nil {
				tc.damage(t, w)
			}
			before, efi := bootStateFiles(t, w.root), w.efi.entries

			err := w.mover(nil).Select(context.Background(), tc.request)
			if err == nil {
				t.Fatal("Select() succeeded")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Select() error = %v, want %q", err, want)
				}
			}
			assertBootStateUnchanged(t, w, before, efi)
		})
	}
}
