package generation

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/efiboot"
)

const waitReason = "systemd-networkd reports required link enp1s0 not online (carrier: no-carrier, address: off) (kernel carrier: down)"

// newWaitWorld is the world on a boot whose running gen1 has not passed boot
// health, in the shape the brief allows to wait: firstInstall is generation
// 0's pending first boot, otherwise gen1 is the unproven default.
func newWaitWorld(t *testing.T, firstInstall bool) *moveWorld {
	t.Helper()
	w := newMoveWorld(t)
	spec := unprove(t, w.root, "gen1")
	if firstInstall {
		selection := w.selection()
		selection.TargetBootGenerationID, selection.TargetBootEntry = "gen1", spec.Boot.LoaderEntryPath
		selection.Generation0FallbackID = "gen1"
		selection.PendingHealthValidation = true
		selection.PersistentDefaultPromotion = DefaultPromotionPending
		writeBootHealthSelection(t, w.root, selection)
	}
	activate(t, w, "b-2", "gen1")
	return w
}

func beginWait(t *testing.T, w *moveWorld) LinkWait {
	t.Helper()
	wait, began, err := w.mover(nil).BeginLinkWait(waitReason, []string{"enp1s0"}, "")
	if err != nil || !began {
		t.Fatalf("BeginLinkWait() = %v, %v, want a wait", began, err)
	}
	return wait
}

func linkWaitRecord(t *testing.T, root string) (LinkWait, []byte) {
	t.Helper()
	data, err := os.ReadFile(rootedPathUnchecked(root, linkWaitPath))
	if err != nil {
		t.Fatal(err)
	}
	wait, _, err := readLinkWait(root)
	if err != nil {
		t.Fatal(err)
	}
	return wait, data
}

func intentPresent(t *testing.T, root string) bool {
	t.Helper()
	intent, err := readBootMoveIntent(root)
	if err != nil {
		t.Fatal(err)
	}
	return intent != nil
}

// Every commit on a waiting boot withdraws the wait under the lock, so a
// later attempt confirms nothing whether the link is still down or now up.
// Two rows commit without changing the revision or the v1 content token.
func TestLinkWaitWithdrawnByCommit(t *testing.T) {
	for _, tc := range []struct {
		name, operation string
		setup           func(*testing.T, *moveWorld)
		commit          func(*testing.T, *moveWorld)
	}{
		{name: "live promotion", operation: "apply-8", commit: func(t *testing.T, w *moveWorld) {
			if err := w.mover(nil).PromoteLive(LivePromotionRequest{GenerationID: "gen3", OperationID: "apply-8", Reason: "validated live"}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "persistent selection", operation: "select-5", commit: func(t *testing.T, w *moveWorld) {
			if err := w.mover(nil).Select(context.Background(), SelectRequest{GenerationID: "gen3"}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "one-shot selection", operation: "select-5", commit: func(t *testing.T, w *moveWorld) {
			if err := w.mover(nil).Select(context.Background(), SelectRequest{GenerationID: "gen3", OneShot: true}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "remove an unreferenced generation", operation: "remove-gen3", commit: func(t *testing.T, w *moveWorld) {
			if err := w.mover(nil).Remove("gen3"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "v1 form, identical content republished", operation: "remove-gen3",
			setup: func(t *testing.T, w *moveWorld) { writeReleaseGeneration(t, w.root, "legacy", "2026.11.5") },
			commit: func(t *testing.T, w *moveWorld) {
				if err := w.mover(nil).Remove("gen3"); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "repeat activation that publishes", operation: "activate-b-2", commit: func(t *testing.T, w *moveWorld) {
			// A booted record naming another generation makes the repeat publish.
			selection := w.selection()
			selection.BootedGenerationID, selection.BootedBootEntry = "gen3", "loader/entries/katl-gen3.conf"
			writeBootHealthSelection(t, w.root, selection)
			if _, _, err := w.mover(nil).Activate("gen1"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		for _, link := range []string{"down", "up"} {
			t.Run(tc.name+"/link "+link, func(t *testing.T) {
				w := newWaitWorld(t, false)
				if tc.setup != nil {
					tc.setup(t, w)
				}
				began := beginWait(t, w)
				tc.commit(t, w)

				wait, _ := linkWaitRecord(t, w.root)
				if wait.State != LinkWaitWithdrawn || wait.WithdrawnBy != tc.operation {
					t.Fatalf("after the commit the wait is %s by %q, want withdrawn by %s", wait.State, wait.WithdrawnBy, tc.operation)
				}
				committed, statuses, efi := w.selection(), statusOf(t, w.root, "gen1"), w.efi.entries
				if tc.name == "v1 form, identical content republished" && selectionToken(lowerSelection(committed)) != began.Revision {
					t.Fatalf("v1 token changed from %d to %d; the row needs an unchanged token", began.Revision, selectionToken(lowerSelection(committed)))
				}

				if link == "down" {
					if wait, err := w.mover(nil).UpdateLinkWait(waitReason, []string{"enp1s0"}, ""); err != nil || wait.State != LinkWaitWithdrawn {
						t.Fatalf("UpdateLinkWait() = %s, %v, want withdrawn", wait.State, err)
					}
				} else {
					result, err := w.mover(nil).ConfirmBoot("link online")
					if err != nil || !result.Superseded || result.Promoted {
						t.Fatalf("ConfirmBoot() = %+v, %v, want superseded", result, err)
					}
				}
				if got := w.selection(); got != committed {
					t.Fatalf("selection after the attempt:\n%+v\nwant the committed one:\n%+v", got, committed)
				}
				if got := statusOf(t, w.root, "gen1"); !reflect.DeepEqual(got, statuses) || carriesOperation(got, began.ConfirmOperationID) {
					t.Fatalf("gen1 status changed after withdrawal: %+v", got)
				}
				if w.efi.entries != efi || intentPresent(t, w.root) {
					t.Fatalf("EFI %+v or intent changed after withdrawal", w.efi.entries)
				}
			})
		}
	}
}

// A confirm interrupted after it published, then superseded by a promotion,
// finishes as confirmed without a second confirm and without undoing the
// promotion.
func TestOwnConfirmCrashThenPromotion(t *testing.T) {
	w := newWaitWorld(t, true)
	began := beginWait(t, w)
	crash := func(step bootMoveStep) error {
		if step == stepPublished {
			return errCrash
		}
		return nil
	}
	if _, err := w.mover(crash).ConfirmBoot("link online"); !errors.Is(err, errCrash) {
		t.Fatalf("ConfirmBoot() error = %v, want the injected crash", err)
	}
	if wait, _ := linkWaitRecord(t, w.root); wait.State != LinkWaitConfirming {
		t.Fatalf("interrupted wait is %s, want confirming", wait.State)
	}
	if err := w.mover(nil).PromoteLive(LivePromotionRequest{GenerationID: "gen3", OperationID: "apply-8", Reason: "validated live"}); err != nil {
		t.Fatal(err)
	}
	promoted, status, efi := w.selection(), statusOf(t, w.root, "gen1"), w.efi.entries

	result, err := w.mover(nil).ConfirmBoot("link online")
	if err != nil || result.Superseded {
		t.Fatalf("retried ConfirmBoot() = %+v, %v", result, err)
	}
	if wait, _ := linkWaitRecord(t, w.root); wait.State != LinkWaitConfirmed {
		t.Fatalf("retried wait is %s, want confirmed", wait.State)
	}
	if got := w.selection(); got != promoted || got.DefaultGenerationID != "gen3" {
		t.Fatalf("selection = %+v, want the promotion's with default gen3", got)
	}
	if got := statusOf(t, w.root, "gen1"); !reflect.DeepEqual(got, status) {
		t.Fatalf("gen1 status changed by the retry: %+v", got)
	}
	confirms := 0
	for _, transition := range status.StatusTransitions {
		if transition.OperationID == began.ConfirmOperationID {
			confirms++
		}
	}
	if confirms != 1 {
		t.Fatalf("gen1 carries %d confirm transitions, want 1", confirms)
	}
	if w.efi.entries != efi || w.efi.entries != (efiboot.Entries{Default: "katl-gen3.conf"}) {
		t.Fatalf("EFI entries = %+v, want the promotion's default and no one-shot", w.efi.entries)
	}
}

// interruptPromotion leaves the promotion's intent on disk.
func interruptPromotion(t *testing.T, w *moveWorld) {
	t.Helper()
	crash := func(step bootMoveStep) error {
		if step == stepIntentWritten {
			return errCrash
		}
		return nil
	}
	err := w.mover(crash).PromoteLive(LivePromotionRequest{GenerationID: "gen3", OperationID: "apply-8", Reason: "validated live"})
	if !errors.Is(err, errCrash) || !intentPresent(t, w.root) {
		t.Fatalf("PromoteLive() error = %v, want an interrupted promotion", err)
	}
}

// A move left by the previous boot makes the boot ineligible even though
// reconciliation completes it before the wait could begin.
func TestBeginLinkWaitRefusesAfterInterruptedMove(t *testing.T) {
	w := newWaitWorld(t, false)
	interruptPromotion(t, w)
	restart(t, w.root, w.efi)
	w.bootID = "b-3"

	if _, began, err := w.mover(nil).BeginLinkWait(waitReason, []string{"enp1s0"}, ""); err != nil || began {
		t.Fatalf("BeginLinkWait() = %v, %v, want not eligible", began, err)
	}
	if _, present, _ := readLinkWait(w.root); present {
		t.Fatal("an ineligible boot recorded a wait")
	}
	if intentPresent(t, w.root) || w.selection().DefaultGenerationID != "gen3" {
		t.Fatalf("reconciliation did not complete the promotion: default %s", w.selection().DefaultGenerationID)
	}
}

// An intent written without the commit hook still ends the wait, on both the
// retry and the confirm path, and reconciliation completes it.
func TestLinkWaitOutstandingIntent(t *testing.T) {
	for _, path := range []string{"update", "confirm"} {
		t.Run(path, func(t *testing.T) {
			w := newWaitWorld(t, false)
			began := beginWait(t, w)
			interruptPromotion(t, w)
			// Undo what the hook recorded, as a writer outside it would leave.
			if err := writeLinkWait(w.root, began); err != nil {
				t.Fatal(err)
			}
			if err := writeCurrentBoot(w.root, currentBoot{GenerationID: "gen1"}); err != nil {
				t.Fatal(err)
			}

			if path == "update" {
				if wait, err := w.mover(nil).UpdateLinkWait("", nil, ""); err != nil || wait.State != LinkWaitWithdrawn || wait.WithdrawnBy != "apply-8" {
					t.Fatalf("UpdateLinkWait() = %+v, %v, want withdrawn by apply-8", wait, err)
				}
			} else if result, err := w.mover(nil).ConfirmBoot("link online"); err != nil || !result.Superseded {
				t.Fatalf("ConfirmBoot() = %+v, %v, want superseded", result, err)
			}
			if wait, _ := linkWaitRecord(t, w.root); wait.State != LinkWaitWithdrawn {
				t.Fatalf("wait is %s, want withdrawn", wait.State)
			}
			if intentPresent(t, w.root) || w.selection().DefaultGenerationID != "gen3" {
				t.Fatal("the outstanding promotion was not completed")
			}
			if carriesOperation(statusOf(t, w.root, "gen1"), began.ConfirmOperationID) {
				t.Fatal("gen1 was confirmed over the promotion")
			}
		})
	}
}

func TestBeginLinkWaitEligibility(t *testing.T) {
	for _, tc := range []struct {
		name     string
		world    func(*testing.T) *moveWorld
		eligible bool
	}{
		{name: "first install", world: func(t *testing.T) *moveWorld { return newWaitWorld(t, true) }, eligible: true},
		{name: "unproven default", world: func(t *testing.T) *moveWorld { return newWaitWorld(t, false) }, eligible: true},
		{name: "bound trial", world: func(t *testing.T) *moveWorld {
			w := newMoveWorld(t)
			armTrial(t, w, "apply-7", "gen2")
			activate(t, w, "b-2", "gen2")
			return w
		}},
		{name: "known-good", world: func(t *testing.T) *moveWorld {
			w := newMoveWorld(t)
			activate(t, w, "b-2", "gen1")
			return w
		}},
		{name: "failed trial on this boot", world: func(t *testing.T) *moveWorld {
			w := newWaitWorld(t, false)
			if err := writeCurrentBoot(w.root, currentBoot{GenerationID: "gen1", BootID: w.bootID, FailedTrial: "apply-7"}); err != nil {
				t.Fatal(err)
			}
			return w
		}},
		{name: "transition stamped on this boot", world: func(t *testing.T) *moveWorld {
			w := newWaitWorld(t, false)
			if err := writeCurrentBoot(w.root, currentBoot{GenerationID: "gen1", BootID: w.bootID, Transition: "apply-8"}); err != nil {
				t.Fatal(err)
			}
			return w
		}},
		{name: "menu boot of a generation that is not the default", world: func(t *testing.T) *moveWorld {
			w := newWaitWorld(t, false)
			spec := unprove(t, w.root, "gen2")
			// The previous known-good is what a menu boot may record as booted.
			selection := w.selection()
			selection.PreviousKnownGoodGenerationID, selection.PreviousKnownGoodBootEntry = "gen2", spec.Boot.LoaderEntryPath
			writeBootHealthSelection(t, w.root, selection)
			w.efi.entries.OneShot = "katl-gen2.conf"
			activate(t, w, "b-3", "gen2")
			return w
		}},
		{name: "consumed manual selection", world: func(t *testing.T) *moveWorld {
			w := newWaitWorld(t, false)
			selection := w.selection()
			selection.TargetBootGenerationID, selection.TargetBootEntry = "gen1", selection.DefaultBootEntry
			selection.OneShot = true
			writeBootHealthSelection(t, w.root, selection)
			return w
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tc.world(t)
			before, efi := bootStateFiles(t, w.root), w.efi.entries
			_, began, err := w.mover(nil).BeginLinkWait(waitReason, []string{"enp1s0"}, "")
			if err != nil || began != tc.eligible {
				t.Fatalf("BeginLinkWait() = %v, %v, want %v", began, err, tc.eligible)
			}
			if _, present, _ := readLinkWait(w.root); present != tc.eligible {
				t.Fatalf("wait recorded = %v, want %v", present, tc.eligible)
			}
			assertBootStateUnchanged(t, w, before, efi)
		})
	}
}

// Retries change the wait's text, never its token, and an attempt that
// observed nothing leaves the record as it was.
func TestUpdateLinkWaitKeepsToken(t *testing.T) {
	w := newWaitWorld(t, true)
	began := beginWait(t, w)

	for _, update := range []struct {
		reason string
		links  []string
	}{
		{"systemd-networkd reports required link enp2s0 not online", []string{"enp2s0"}},
		{"no systemd-networkd link is required for online", nil},
	} {
		wait, err := w.mover(nil).UpdateLinkWait(update.reason, update.links, "")
		if err != nil || wait.State != LinkWaitWaiting || wait.Reason != update.reason || len(wait.Links) != len(update.links) {
			t.Fatalf("UpdateLinkWait(%q) = %+v, %v", update.reason, wait, err)
		}
		if wait.BootID != began.BootID || wait.GenerationID != began.GenerationID || wait.Revision != began.Revision || wait.ConfirmOperationID != began.ConfirmOperationID {
			t.Fatalf("token changed from %+v to %+v", began, wait)
		}
	}

	// An interface appearing or going away changes only the absent text.
	const reason = "no systemd-networkd link is required for online"
	for _, absent := range []string{"10-lan.network names interface enp9s0, which this node does not have", ""} {
		wait, err := w.mover(nil).UpdateLinkWait(reason, nil, absent)
		if stored, _ := linkWaitRecord(t, w.root); err != nil || wait.Absent != absent || stored.Absent != absent {
			t.Fatalf("UpdateLinkWait(absent %q) = %+v, stored %q, %v", absent, wait, stored.Absent, err)
		}
		_, before := linkWaitRecord(t, w.root)
		if _, err := w.mover(nil).UpdateLinkWait(reason, nil, absent); err != nil {
			t.Fatal(err)
		}
		if _, after := linkWaitRecord(t, w.root); string(after) != string(before) {
			t.Fatalf("an unchanged observation changed the record:\n%s\nwant:\n%s", after, before)
		}
	}

	_, before := linkWaitRecord(t, w.root)
	if _, err := w.mover(nil).UpdateLinkWait("", nil, ""); err != nil {
		t.Fatal(err)
	}
	if _, after := linkWaitRecord(t, w.root); string(after) != string(before) {
		t.Fatalf("a read error changed the record:\n%s\nwant:\n%s", after, before)
	}
}

func TestDescribeLinkWait(t *testing.T) {
	waiting := LinkWait{GenerationID: "gen0", State: LinkWaitWaiting, Reason: "systemd-networkd reports required link enp1s0 not online", Links: []string{"enp1s0"}}
	withdrawn := waiting
	withdrawn.State, withdrawn.WithdrawnBy = LinkWaitWithdrawn, "apply-8"
	for _, tc := range []struct {
		name      string
		wait      LinkWait
		selection BootSelectionRecord
		want      string
	}{
		{name: "waiting", wait: waiting,
			want: "waiting for management link: systemd-networkd reports required link enp1s0 not online. Connect the link or check the switch port; boot health completes on this boot without a reboot"},
		{name: "withdrawn, same default", wait: withdrawn, selection: BootSelectionRecord{DefaultGenerationID: "gen0"},
			want: "generation gen0 was not confirmed on this boot: operation apply-8 changed the boot selection while it waited for management link enp1s0. Generation gen0 boots next and checks the link again. Run 'katlctl node reboot <node>'"},
		{name: "withdrawn, different default", wait: withdrawn, selection: BootSelectionRecord{DefaultGenerationID: "gen1"},
			want: "generation gen0 was not confirmed on this boot: operation apply-8 changed the boot selection while it waited for management link enp1s0. Generation gen1 boots next. Run 'katlctl node reboot <node>'"},
		{name: "withdrawn, one-shot next boot", wait: withdrawn, selection: BootSelectionRecord{DefaultGenerationID: "gen0", TargetBootGenerationID: "gen2", OneShot: true},
			want: "generation gen0 was not confirmed on this boot: operation apply-8 changed the boot selection while it waited for management link enp1s0. Generation gen2 boots next. Run 'katlctl node reboot <node>'"},
		{name: "withdrawn by a problem", wait: LinkWait{GenerationID: "gen0", State: LinkWaitWithdrawn, Problem: "the retry deadline failed"},
			selection: BootSelectionRecord{DefaultGenerationID: "gen0"},
			want:      "generation gen0 was not confirmed on this boot: the wait for the management link ended: the retry deadline failed. Generation gen0 boots next and checks the link again. Run 'katlctl node reboot <node>'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.wait.Describe(tc.selection); got != tc.want {
				t.Fatalf("Describe() =\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// The first boot's refusal of a mutation is the wait's own text.
func TestUnsettledBootDescribesLinkWait(t *testing.T) {
	w := newWaitWorld(t, true)
	wait := beginWait(t, w)
	err := w.mover(nil).ValidateMutationBase("")
	if err == nil || err.Error() != wait.Describe(w.selection()) {
		t.Fatalf("ValidateMutationBase() error = %v, want %q", err, wait.Describe(w.selection()))
	}
	if !strings.Contains(err.Error(), "enp1s0") {
		t.Fatalf("refusal %q does not name the link", err)
	}
}

// unprove rewrites a world generation as committed without a boot-health
// result, keeping its spec and artifacts.
func unprove(t *testing.T, root, id string) GenerationSpec {
	t.Helper()
	spec, _, err := ReadGeneration(root, id)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := GenerationDir(root, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	writeBootHealthGeneration(t, root, id, spec.PreviousGenerationID, CommitStateCommitted, BootStatePending, HealthStateUnknown, spec.CreatedAt)
	for _, ref := range spec.Sysexts {
		writeBootFixture(t, rootedPathUnchecked(root, ref.Path), []byte("sysext"))
	}
	for _, ref := range spec.Confexts {
		if err := os.MkdirAll(rootedPathUnchecked(root, ref.Path), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return spec
}
