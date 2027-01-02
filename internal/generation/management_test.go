package generation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSelectionBoots(t *testing.T) {
	for _, oneShot := range []bool{false, true} {
		t.Run(map[bool]string{false: "persistent", true: "one-shot"}[oneShot], func(t *testing.T) {
			root, now := managementFixture(t)
			managedFixture(t, root, "old", "root-a", "1", now.Add(-time.Hour))
			m, efi := moverOn(t, root, "current")
			req := SelectRequest{GenerationID: "old", OneShot: oneShot}
			for range 2 {
				if err := m.Select(t.Context(), req); err != nil {
					t.Fatal(err)
				}
			}
			wantDefault := "old"
			if oneShot {
				wantDefault = "current"
			}
			if efi.entries.OneShot != "katl-old.conf" || efi.entries.Default != "katl-"+wantDefault+".conf" {
				t.Fatalf("firmware = %+v, want one-shot katl-old.conf and default %s", efi.entries, wantDefault)
			}
			if got := selectionOf(t, root).Revision; got != 1 {
				t.Fatalf("repeating the selection moved the revision to %d, want 1", got)
			}

			// A health service replay before reboot cannot undo the operator's choice.
			if _, err := m.ConfirmBoot(""); err != nil {
				t.Fatal(err)
			}
			queued := selectionOf(t, root)
			if queued.TargetBootGenerationID != "old" || queued.DefaultGenerationID != wantDefault {
				t.Fatalf("health replay consumed selection: %+v", queued)
			}

			running := restart(t, root, efi)
			if running != "old" {
				t.Fatalf("firmware boots %q, want the selected generation", running)
			}
			booted := newMover(root, efi, "boot-2", running)
			if _, _, err := booted.Activate(running); err != nil {
				t.Fatal(err)
			}
			// Health replay must not promote a one-shot boot, including after restart.
			for range 2 {
				if _, err := booted.ConfirmBoot(""); err != nil {
					t.Fatal(err)
				}
				selection := selectionOf(t, root)
				if selection.DefaultGenerationID != wantDefault || selection.ActiveGenerationID != "old" || selection.TargetBootGenerationID != "" {
					t.Fatalf("selection after boot: %+v", selection)
				}
			}
			if oneShot {
				running = restart(t, root, efi)
				if running != "current" {
					t.Fatalf("firmware boots %q after the one-shot, want current", running)
				}
				returned := newMover(root, efi, "boot-3", running)
				if _, _, err := returned.Activate(running); err != nil {
					t.Fatal(err)
				}
				if _, err := returned.ConfirmBoot(""); err != nil {
					t.Fatal(err)
				}
				if selection := selectionOf(t, root); selection.ActiveGenerationID != "current" || selection.OneShot {
					t.Fatalf("return boot: %+v", selection)
				}
			}
		})
	}
}

func TestSelectionFaultLeavesIntentForNextCall(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "old", "root-a", "1", now.Add(-time.Hour))
	m, efi := moverOn(t, root, "current")
	req := SelectRequest{GenerationID: "old"}
	efi.fault = "write"

	if err := m.Select(t.Context(), req); !errors.Is(err, errEFIFault) {
		t.Fatalf("select = %v, want the firmware fault", err)
	}

	if selection := selectionOf(t, root); selection.DefaultGenerationID != "current" || selection.TargetBootGenerationID != "" {
		t.Fatalf("a failed select published %+v", selection)
	}
	if _, err := os.Stat(rootedPathUnchecked(root, bootMovePath)); err != nil {
		t.Fatalf("a failed select left no intent for the next call: %v", err)
	}

	efi.fault = ""
	if err := m.Select(t.Context(), req); err != nil {
		t.Fatalf("select after the fault cleared: %v", err)
	}

	selection := selectionOf(t, root)
	if selection.DefaultGenerationID != "old" || selection.TargetBootGenerationID != "old" || selection.Revision != 1 {
		t.Fatalf("selection = %+v, want old as default and next boot after one revision bump", selection)
	}
	if efi.entries.Default != "katl-old.conf" || efi.entries.OneShot != "katl-old.conf" {
		t.Fatalf("firmware = %+v, want old as default and one-shot", efi.entries)
	}
	if _, err := os.Stat(rootedPathUnchecked(root, bootMovePath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("intent remains after completion: %v", err)
	}
}

func TestExpiredSelectionLeavesBootTargetUnchanged(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "old", "root-a", "1", now.Add(-time.Hour))
	m, efi := moverOn(t, root, "current")
	kept := keepsBootState(t, root, efi)
	ctx, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()

	err := m.Select(ctx, SelectRequest{GenerationID: "old"})

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("select = %v, want expired deadline", err)
	}
	kept()
}

func TestSelectionRequiresKnownGood(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "old", "root-b", "1", now.Add(-time.Hour))
	spec, _, err := ReadGeneration(root, "old")
	if err != nil {
		t.Fatal(err)
	}
	state, err := NewGenerationStatus(spec, CommitStateCommitted, BootStateFailed, HealthStateUnhealthy, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteGenerationStatus(root, spec, state); err != nil {
		t.Fatal(err)
	}
	m, efi := moverOn(t, root, "current")
	kept := keepsBootState(t, root, efi)

	err = m.Select(t.Context(), SelectRequest{GenerationID: "old"})

	if err == nil || !strings.Contains(err.Error(), "has not passed boot health") {
		t.Fatalf("select = %v, want health refusal for a bootable generation", err)
	}
	kept()
}

func TestRetentionFloors(t *testing.T) {
	root, now := managementFixture(t)
	// Two versions, deliberately nonnumeric IDs. Newest and recent floors are independent.
	for _, f := range []struct {
		id, slot, version string
		age               time.Duration
	}{
		{"a-old", "root-a", "1", 90 * 24 * time.Hour},
		{"z-recent", "root-a", "1", time.Hour},
		{"b-old", "root-b", "0", 90 * 24 * time.Hour},
		{"b-newest", "root-b", "0", 80 * 24 * time.Hour},
		{"b-middle", "root-b", "0", 85 * 24 * time.Hour},
		{"a-middle", "root-a", "1", 85 * 24 * time.Hour},
	} {
		managedFixture(t, root, f.id, f.slot, f.version, now.Add(-f.age))
	}
	m, _ := moverOn(t, root, "current")
	count := 1
	removed, err := m.Prune(Retention{KeepLast: &count, MaxAge: "30d"}, now)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(removed)
	if !slices.Equal(removed, []string{"a-middle", "a-old", "b-middle", "b-old"}) {
		t.Fatalf("removed %v", removed)
	}
	for _, id := range removed {
		if _, err := os.Stat(filepath.Join(root, "efi/loader/entries/katl-"+id+".conf")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale boot entry %s: %v", id, err)
		}
		if _, _, err := ReadGeneration(root, id); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("record %s: %v", id, err)
		}
	}
	if again, err := m.Prune(Retention{KeepLast: &count, MaxAge: "30d"}, now); err != nil || len(again) != 0 {
		t.Fatalf("repeat: %v %v", again, err)
	}
	// The newest healthy generation of the previous OS remains even after aging.
	if err := m.Remove("b-newest"); err == nil || !strings.Contains(err.Error(), "slot rollback") {
		t.Fatalf("rollback removal: %v", err)
	}
}

func TestPruneReplacedOS(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "obsolete", "root-b", "0", now.Add(-time.Hour))
	managedFixture(t, root, "replacement", "root-b", "1", now)
	m, _ := moverOn(t, root, "current")

	items, _, err := m.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Spec.GenerationID == "obsolete" {
			if item.UnavailableReason != "" {
				t.Fatalf("obsolete generation availability = %+v", item)
			}
		}
	}
	removed, err := m.Prune(Retention{}, now)
	if err != nil || !slices.Equal(removed, []string{"obsolete"}) {
		t.Fatalf("replaced OS cleanup = %v, %v", removed, err)
	}
	if _, _, err := ReadGeneration(root, "replacement"); err != nil {
		t.Fatalf("replacement generation was removed: %v", err)
	}
}

// A node can hold a directory that a writer never published: releases before
// this one left them behind, and power loss still can.
func TestUnpublishedGenerationDoesNotBlockManagement(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "older", "root-a", "1", now.Add(-time.Hour))
	managedFixture(t, root, "interrupted", "root-a", "1", now)
	if err := os.Remove(filepath.Join(root, "var/lib/katl/generations/interrupted/status.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "var/lib/katl/generations/partial/sysext"), 0o755); err != nil {
		t.Fatal(err)
	}
	m, _ := moverOn(t, root, "current")

	items, _, err := m.Inspect()
	var ids []string
	for _, item := range items {
		ids = append(ids, item.Spec.GenerationID)
	}
	slices.Sort(ids)
	if err != nil || !slices.Equal(ids, []string{"current", "older"}) {
		t.Fatalf("Inspect() = %v, %v", ids, err)
	}
	if _, err := m.Prune(Retention{}, now); err != nil {
		t.Fatalf("Prune() error = %v", err)
	}
	if err := m.Select(t.Context(), SelectRequest{GenerationID: "older", OneShot: true}); err != nil {
		t.Fatalf("Select() error = %v", err)
	}
}

// One published generation with an unreadable record is reported and removable,
// and the others stay manageable.
func TestUnreadableGenerationDoesNotBlockManagement(t *testing.T) {
	bound := VolumeBinding{Name: "data", PartitionUUID: "data-partition"}
	for _, test := range []struct {
		name, record string
		// A removed generation's unreadable spec leaves bindings unknown.
		unknownBindings bool
	}{
		{name: "spec", record: "spec.json", unknownBindings: true},
		{name: "status", record: "status.json"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, now := managementFixture(t)
			managedFixture(t, root, "older", "root-a", "1", now.Add(-48*time.Hour))
			managedFixture(t, root, "damaged", "root-a", "1", now.Add(-24*time.Hour), bound)
			writeBootFixture(t, filepath.Join(root, "var/lib/katl/generations/damaged", test.record), []byte("{"))
			m, _ := moverOn(t, root, "current")

			items, _, err := m.Inspect()
			if err != nil {
				t.Fatalf("Inspect() error = %v", err)
			}
			listed := map[string]ManagedGeneration{}
			for _, item := range items {
				listed[item.Spec.GenerationID] = item
			}
			if len(listed) != 3 || !strings.Contains(listed["damaged"].UnavailableReason, "'katlctl node generations remove damaged <node> --config cluster.yaml'") {
				t.Fatalf("Inspect() = %+v", items)
			}

			keep := 1
			removed, err := m.Prune(Retention{KeepLast: &keep, MaxAge: "1h"}, now)
			if err != nil || slices.Contains(removed, "damaged") {
				t.Fatalf("Prune() = %v, %v", removed, err)
			}
			if err := m.Remove("damaged"); err != nil {
				t.Fatalf("Remove() error = %v", err)
			}
			for _, path := range []string{"var/lib/katl/generations/damaged", "efi/loader/entries/katl-damaged.conf"} {
				if _, err := os.Stat(filepath.Join(root, path)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s remains: %v", path, err)
				}
			}
			bindings, err := RecordedVolumeBindings(root)
			if test.unknownBindings {
				if err == nil || !strings.Contains(err.Error(), "damaged") {
					t.Fatalf("RecordedVolumeBindings() = %v, %v, want unread history", bindings, err)
				}
			} else if err != nil || !slices.Equal(bindings, []VolumeBinding{bound}) {
				t.Fatalf("RecordedVolumeBindings() = %v, %v", bindings, err)
			}
		})
	}
}

// An unreadable generation cannot boot, so a fallback pointer does not keep it,
// while the boot default does.
func TestUnreadableGenerationProtection(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "previous", "root-a", "1", now.Add(-time.Hour))
	writeBootHealthSelection(t, root, BootSelectionRecord{APIVersion: APIVersion, Kind: BootSelectionKind, DefaultGenerationID: "current", ActiveGenerationID: "current", BootedGenerationID: "current", DefaultBootEntry: "loader/entries/katl-current.conf", BootedBootEntry: "loader/entries/katl-current.conf", PreviousKnownGoodGenerationID: "previous", PreviousKnownGoodBootEntry: "loader/entries/katl-previous.conf", UpdatedAt: now})
	currentSpec := filepath.Join(root, "var/lib/katl/generations/current/spec.json")
	intact, err := os.ReadFile(currentSpec)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"previous", "current"} {
		writeBootFixture(t, filepath.Join(root, "var/lib/katl/generations", id, "spec.json"), []byte("{"))
	}
	m, _ := moverOn(t, root, "current")

	items, _, err := m.Inspect()
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	for _, item := range items {
		if item.Spec.GenerationID == "current" && !strings.Contains(item.UnavailableReason, "protected as active, booted, default, so it is kept; to remove it, run 'katlctl node generations select OTHER <node> --config cluster.yaml") {
			t.Fatalf("running generation reason = %q", item.UnavailableReason)
		}
	}
	if err := m.Remove("current"); err == nil || !strings.Contains(err.Error(), "booted") {
		t.Fatalf("Remove(booted) error = %v", err)
	}
	// Removing the fallback is a boot move, which reads the default's record.
	writeBootFixture(t, currentSpec, intact)

	if err := m.Remove("previous"); err != nil {
		t.Fatalf("Remove(previous) error = %v", err)
	}
	selection, err := ReadBootSelection(root)
	if err != nil || selection.PreviousKnownGoodGenerationID != "" {
		t.Fatalf("selection = %+v, %v", selection, err)
	}
}

// A node whose running boot default has an unreadable record moves to another
// generation, including the rollback, and can then remove the damaged one.
func TestMoveOffUnreadableGeneration(t *testing.T) {
	for _, test := range []struct{ record, target string }{
		{record: "spec.json", target: "other"},
		{record: "status.json", target: "other"},
		{record: "spec.json", target: "previous"},
	} {
		record, target := test.record, test.target
		t.Run(record+" to "+target, func(t *testing.T) {
			root, now := managementFixture(t)
			managedFixture(t, root, "previous", "root-a", "1", now.Add(-time.Hour))
			managedFixture(t, root, "other", "root-b", "2", now.Add(time.Hour))
			selection := selectionOf(t, root)
			selection.PreviousKnownGoodGenerationID, selection.PreviousKnownGoodBootEntry = "previous", "loader/entries/katl-previous.conf"
			writeBootHealthSelection(t, root, selection)
			writeBootFixture(t, filepath.Join(root, "var/lib/katl/generations/current", record), []byte("{"))
			m, efi := moverOn(t, root, "current")

			// A move that keeps the damaged default still needs its record.
			previousRecord := filepath.Join(root, "var/lib/katl/generations/previous", record)
			intact, readErr := os.ReadFile(previousRecord)
			if readErr != nil {
				t.Fatal(readErr)
			}
			writeBootFixture(t, previousRecord, []byte("{"))
			if err := m.Remove("previous"); err == nil || !strings.Contains(err.Error(), "read recorded boot target current") {
				t.Fatalf("Remove(previous) error = %v", err)
			}
			writeBootFixture(t, previousRecord, intact)

			err := m.Select(t.Context(), SelectRequest{GenerationID: target, OneShot: true})
			if err == nil || !strings.Contains(err.Error(), "without --one-shot") {
				t.Fatalf("one-shot Select() error = %v", err)
			}
			if err := m.Select(t.Context(), SelectRequest{GenerationID: target}); err != nil {
				t.Fatalf("Select() error = %v", err)
			}
			if efi.entries.Default != "katl-"+target+".conf" || efi.entries.OneShot != "katl-"+target+".conf" {
				t.Fatalf("firmware = %+v", efi.entries)
			}
			if got := selectionOf(t, root); got.DefaultGenerationID != target || got.PreviousKnownGoodGenerationID != "previous" {
				t.Fatalf("selection = %+v, want the readable rollback kept", got)
			}

			efi.entries.OneShot = ""
			next := newMover(root, efi, "boot-2", target)
			if target == "other" {
				next.commandLine = rootBCommandLine(target)
			}
			if _, _, err := next.Activate(target); err != nil {
				t.Fatalf("Activate() error = %v", err)
			}
			if _, err := next.ConfirmBoot("test"); err != nil {
				t.Fatalf("ConfirmBoot() error = %v", err)
			}
			if err := next.Remove("current"); err != nil {
				t.Fatalf("Remove(current) error = %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, "efi/loader/entries/katl-current.conf")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("damaged loader entry remains: %v", err)
			}
		})
	}
}

// A one-shot boot away from a damaged running generation keeps a readable
// default.
func TestOneShotFromUnreadableRunningGeneration(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "default", "root-a", "1", now.Add(-time.Hour))
	managedFixture(t, root, "other", "root-b", "2", now.Add(time.Hour))
	selection := selectionOf(t, root)
	selection.DefaultGenerationID, selection.DefaultBootEntry = "default", "loader/entries/katl-default.conf"
	writeBootHealthSelection(t, root, selection)
	writeBootFixture(t, filepath.Join(root, "var/lib/katl/generations/current/spec.json"), []byte("{"))
	m, efi := moverOn(t, root, "current")

	if err := m.Select(t.Context(), SelectRequest{GenerationID: "other", OneShot: true}); err != nil {
		t.Fatalf("Select() error = %v", err)
	}
	if efi.entries.Default != "katl-default.conf" || efi.entries.OneShot != "katl-other.conf" {
		t.Fatalf("firmware = %+v", efi.entries)
	}
}

func TestInterruptedMoveOffUnreadableGenerationCompletes(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "other", "root-b", "2", now.Add(time.Hour))
	writeBootFixture(t, filepath.Join(root, "var/lib/katl/generations/current/status.json"), []byte("{"))
	m, efi := moverOn(t, root, "current")
	interrupted := errors.New("interrupted")
	m.checkpoint = func(step bootMoveStep) error {
		if step == stepIntentWritten {
			return interrupted
		}
		return nil
	}
	if err := m.Select(t.Context(), SelectRequest{GenerationID: "other"}); !errors.Is(err, interrupted) {
		t.Fatalf("Select() error = %v", err)
	}
	m.checkpoint = nil

	if err := m.Select(t.Context(), SelectRequest{GenerationID: "other"}); err != nil {
		t.Fatalf("repeated Select() error = %v", err)
	}
	if got := selectionOf(t, root); got.DefaultGenerationID != "other" || efi.entries.Default != "katl-other.conf" {
		t.Fatalf("selection = %+v, firmware = %+v", got, efi.entries)
	}
}

// A boot-menu pick is confirmed although the default it replaces is damaged.
func TestBootMenuPickReplacesUnreadableDefault(t *testing.T) {
	for _, record := range []string{"spec.json", "status.json"} {
		t.Run(record, func(t *testing.T) {
			root, now := managementFixture(t)
			managedFixture(t, root, "other", "root-b", "2", now.Add(time.Hour))
			writeBootFixture(t, filepath.Join(root, "var/lib/katl/generations/current", record), []byte("{"))
			m, _ := moverOn(t, root, "other")
			m.commandLine = rootBCommandLine("other")

			if _, _, err := m.Activate("other"); err != nil {
				t.Fatalf("Activate() error = %v", err)
			}
			if _, err := m.ConfirmBoot("test"); err != nil {
				t.Fatalf("ConfirmBoot() error = %v", err)
			}
			if got := selectionOf(t, root); got.DefaultGenerationID != "other" || got.PreviousKnownGoodGenerationID == "current" {
				t.Fatalf("selection = %+v", got)
			}
		})
	}
}

// A recorded failed boot does not stop the previous known-good generation from
// being removed or its slot from being replaced.
func TestDropRollbackBesideFailedBoot(t *testing.T) {
	for _, test := range []struct {
		name string
		drop func(*BootMover) error
	}{
		{name: "remove unreadable", drop: func(m *BootMover) error {
			writeBootFixture(t, filepath.Join(m.root, "var/lib/katl/generations/previous/spec.json"), []byte("{"))
			return m.Remove("previous")
		}},
		{name: "replace slot", drop: func(m *BootMover) error {
			return m.InvalidateSlot("upgrade", "22222222-2222-3333-4444-555555555555")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, now := managementFixture(t)
			managedFixture(t, root, "previous", "root-b", "1", now.Add(-time.Hour))
			selection := selectionOf(t, root)
			selection.PreviousKnownGoodGenerationID, selection.PreviousKnownGoodBootEntry = "previous", "loader/entries/katl-previous.conf"
			selection.FailedBootGenerationID = "failed"
			writeBootHealthSelection(t, root, selection)
			m, _ := moverOn(t, root, "current")

			if err := test.drop(m); err != nil {
				t.Fatal(err)
			}
			got := selectionOf(t, root)
			if got.FailedBootGenerationID != "failed" || got.PreviousKnownGoodGenerationID != "current" {
				t.Fatalf("selection = %+v, want the default as the rollback", got)
			}
		})
	}
}

func TestLivePromotionKeepsRollbackBesideUnreadableDefault(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "next", "root-b", "2", now.Add(time.Hour))
	writeBootFixture(t, filepath.Join(root, "var/lib/katl/generations/current/status.json"), []byte("{"))

	request, err := livePromotion(root, selectionOf(t, root), "next", LivePromotionRequest{GenerationID: "next", OperationID: "promote", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if got := request.Selection; got.DefaultGenerationID != "next" || got.PreviousKnownGoodGenerationID != "" {
		t.Fatalf("selection = %+v", got)
	}
}

// A host upgrade and the boot offer keep working beside an unreadable record
// that no boot pointer names. The replaced slot's entry goes only when the spec
// says which slot the generation boots.
func TestUnreadableGenerationAllowsSlotReplacement(t *testing.T) {
	for _, test := range []struct {
		record string
		kept   bool
	}{
		{record: "spec.json", kept: true},
		{record: "status.json"},
	} {
		t.Run(test.record, func(t *testing.T) {
			root, now := managementFixture(t)
			managedFixture(t, root, "damaged", "root-b", "2", now.Add(-time.Hour))
			writeBootFixture(t, filepath.Join(root, "var/lib/katl/generations/damaged", test.record), []byte("{"))
			m, _ := moverOn(t, root, "current")

			if err := m.ValidateMutationBase("current"); err != nil {
				t.Fatalf("ValidateMutationBase() error = %v", err)
			}
			if err := m.OfferBootable(refusesNone); err != nil {
				t.Fatalf("OfferBootable() error = %v", err)
			}
			if err := m.InvalidateSlot("upgrade-1", "22222222-2222-3333-4444-555555555555"); err != nil {
				t.Fatalf("InvalidateSlot() error = %v", err)
			}
			_, err := os.Stat(filepath.Join(root, "efi/loader/entries/katl-damaged.conf"))
			if kept := err == nil; kept != test.kept {
				t.Fatalf("loader entry kept = %t, %v, want %t", kept, err, test.kept)
			}
		})
	}
}

// A boot default whose spec is unreadable may boot from any slot.
func TestUnreadableBootDefaultRefusesSlotReplacement(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "default", "root-b", "2", now.Add(-time.Hour))
	writeBootHealthSelection(t, root, BootSelectionRecord{APIVersion: APIVersion, Kind: BootSelectionKind, DefaultGenerationID: "default", ActiveGenerationID: "current", BootedGenerationID: "current", DefaultBootEntry: "loader/entries/katl-default.conf", BootedBootEntry: "loader/entries/katl-current.conf", UpdatedAt: now})
	writeBootFixture(t, filepath.Join(root, "var/lib/katl/generations/default/spec.json"), []byte("{"))
	m, _ := moverOn(t, root, "current")

	// Admission refuses what staging would, before anything changes.
	for name, err := range map[string]error{
		"CheckSlotReplacement": m.CheckSlotReplacement(),
		"InvalidateSlot":       m.InvalidateSlot("upgrade-1", "22222222-2222-3333-4444-555555555555"),
	} {
		if err == nil || !strings.Contains(err.Error(), "generation default is the boot default and its record cannot be read") {
			t.Fatalf("%s() error = %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "efi/loader/entries/katl-default.conf")); err != nil {
		t.Fatalf("default loader entry: %v", err)
	}
}

// An unreadable record is not a retirement: the offer keeps the image the node
// boots, and still judges a spec it can read.
func TestBootOfferBesideUnreadableRecords(t *testing.T) {
	refusesOther := func(string, []string) (BootConditions, error) {
		return BootConditions{
			Refusal: func(spec GenerationSpec) (string, error) {
				if spec.GenerationID == "other" {
					return "cannot unlock", nil
				}
				return "", nil
			},
			Restricted: func() (bool, error) { return true, nil },
		}, nil
	}
	for _, record := range []string{"spec.json", "status.json"} {
		t.Run(record, func(t *testing.T) {
			root, now := managementFixture(t)
			managedFixture(t, root, "other", "root-b", "2", now.Add(-time.Hour))
			// current boots a standalone image, which is discoverable by name.
			spec, status, err := ReadGeneration(root, "current")
			if err != nil {
				t.Fatal(err)
			}
			spec.Boot.UKIPath = standaloneUKIDirectory + "/katl-current.efi"
			dir := filepath.Join(root, "var/lib/katl/generations/current")
			removeBootFixture(t, filepath.Join(dir, "spec.json"))
			removeBootFixture(t, filepath.Join(dir, "status.json"))
			status.SpecDigest = ""
			if err := WriteGeneration(root, spec, status, ExtensionRecords{}); err != nil {
				t.Fatal(err)
			}
			image := rootedPathUnchecked(root, spec.Boot.UKIPath)
			writeBootFixture(t, image, []byte("uki"))
			writeBootFixture(t, filepath.Join(dir, record), []byte("{"))
			writeBootFixture(t, filepath.Join(root, "var/lib/katl/generations/other/status.json"), []byte("{"))
			m, _ := moverOn(t, root, "current")

			if err := m.OfferBootable(refusesOther); err != nil {
				t.Fatalf("OfferBootable() error = %v", err)
			}
			if _, err := os.Stat(image); err != nil {
				t.Fatalf("running image withheld: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, "efi/loader/entries/katl-other.conf")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refused generation stays offered: %v", err)
			}
		})
	}
}

func TestProtectedRemoval(t *testing.T) {
	for _, role := range []string{"active", "booted", "default", "target", "trial", "rollback"} {
		t.Run(role, func(t *testing.T) {
			root, now := managementFixture(t)
			managedFixture(t, root, "protected", "root-a", "1", now.Add(-time.Hour))
			selection, _ := ReadBootSelection(root)
			switch role {
			case "active":
				selection.ActiveGenerationID = "protected"
			case "booted":
				selection.BootedGenerationID = "protected"
			case "default":
				selection.DefaultGenerationID = "protected"
			case "target":
				selection.TargetBootGenerationID = "protected"
			case "trial":
				selection.TrialGenerationID = "protected"
			case "rollback":
				selection.PreviousKnownGoodGenerationID = "protected"
			}
			if err := WriteBootSelection(root, selection); err != nil {
				t.Fatal(err)
			}
			m, _ := moverOn(t, root, "current")
			if err := m.Remove("protected"); err == nil {
				t.Fatal("removed protected generation")
			}
		})
	}
}

func TestInvalidateSlot(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "obsolete", "root-b", "0", now.Add(-time.Hour))
	selection, _ := ReadBootSelection(root)
	selection.PreviousKnownGoodGenerationID = "obsolete"
	selection.PreviousKnownGoodBootEntry = "loader/entries/katl-obsolete.conf"
	selection.Generation0FallbackID = "obsolete"
	if err := WriteBootSelection(root, selection); err != nil {
		t.Fatal(err)
	}
	m, _ := moverOn(t, root, "current")
	if err := m.InvalidateSlot("upgrade-1", "22222222-2222-3333-4444-555555555555"); err != nil {
		t.Fatal(err)
	}
	state := statusOf(t, root, "obsolete")
	if state.UnavailableReason == "" || IsKnownGood(state) {
		t.Fatalf("invalidated state: %+v", state)
	}
	if _, err := os.Stat(filepath.Join(root, "efi/loader/entries/katl-obsolete.conf")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("obsolete boot entry survived")
	}
	items, selection, err := m.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if selection.PreviousKnownGoodGenerationID != "" || selection.Generation0FallbackID != "" {
		t.Fatalf("stale pointers: %+v", selection)
	}
	for _, item := range items {
		if item.Spec.GenerationID == "obsolete" && item.UnavailableReason == "" {
			t.Fatal("obsolete generation available")
		}
	}
	if err := m.InvalidateSlot("upgrade-2", "11111111-2222-3333-4444-555555555555"); err == nil {
		t.Fatal("invalidated running slot")
	}
	removed, err := m.Prune(Retention{}, now)
	if err != nil || !slices.Equal(removed, []string{"obsolete"}) {
		t.Fatalf("invalidated GC: %v %v", removed, err)
	}
}

func TestInvalidateSlotRemovesEntriesAnInterruptedAttemptLeft(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "obsolete", "root-b", "0", now.Add(-time.Hour))
	entry := filepath.Join(root, "efi/loader/entries/katl-obsolete.conf")
	content, err := os.ReadFile(entry)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := moverOn(t, root, "current")
	if err := m.InvalidateSlot("upgrade-1", "22222222-2222-3333-4444-555555555555"); err != nil {
		t.Fatal(err)
	}
	// Power lost after the status recorded the replacement and before the
	// entry's removal reached the disk.
	if err := os.WriteFile(entry, content, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := m.InvalidateSlot("upgrade-2", "22222222-2222-3333-4444-555555555555"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(entry); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a slot about to be overwritten keeps a boot entry: %v", err)
	}
}

// An upgrade stopped after it mounted its candidate's payload leaves the node
// running from a candidate that no activation link leads into.
func TestDiscardCandidateKeepsAMountedImage(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "candidate", "root-a", "1", now)
	_, status, err := ReadGeneration(root, "candidate")
	if err != nil {
		t.Fatal(err)
	}
	status.CommitState, status.BootState, status.HealthState = CommitStateCandidate, BootStatePending, HealthStateUnknown
	dir, err := GenerationDir(root, "candidate")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	writeBootFixture(t, filepath.Join(dir, "status.json"), data)
	path := rootedPathUnchecked(root, MountedImagesDir+"/kubernetes/digest")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(GenerationRecordsDir+"/candidate/sysext/kubernetes.raw", path); err != nil {
		t.Fatal(err)
	}
	m, _ := moverOn(t, root, "current")

	disposition, err := m.DiscardCandidate("candidate", false)

	if err != nil || disposition != CandidateLinked {
		t.Fatalf("DiscardCandidate() = %v, %v", disposition, err)
	}
	if _, _, err := ReadGeneration(root, "candidate"); err != nil {
		t.Fatalf("candidate was removed: %v", err)
	}
	// A mounted image is not merged configuration, so it leaves no apply to finish.
	if unfinished, err := UnfinishedLinkedApply(root); err != nil || unfinished != "" {
		t.Fatalf("UnfinishedLinkedApply() = %q, %v", unfinished, err)
	}
}

// A host-upgrade handoff writes the candidate's loader entry before it
// publishes the candidate's records.
func TestDiscardCandidateRemovesAnEntryWithoutRecords(t *testing.T) {
	root, _ := managementFixture(t)
	entry := filepath.Join(root, "efi/loader/entries/katl-unpublished.conf")
	if err := os.WriteFile(entry, []byte("title unpublished\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, _ := moverOn(t, root, "current")

	disposition, err := m.DiscardCandidate("unpublished", false)
	if err != nil || disposition != CandidateDiscarded {
		t.Fatalf("DiscardCandidate() = %v, %v", disposition, err)
	}
	if _, err := os.Stat(entry); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unpublished candidate keeps a boot entry: %v", err)
	}
	if disposition, err := m.DiscardCandidate("current", false); err != nil || disposition != CandidateSelected {
		t.Fatalf("DiscardCandidate(selected) = %v, %v", disposition, err)
	}
	if _, _, err := ReadGeneration(root, "current"); err != nil {
		t.Fatalf("selected generation: %v", err)
	}
}

func TestRetentionLimits(t *testing.T) {
	zero, negative := 0, -1
	for _, policy := range []Retention{{KeepLast: &zero}, {KeepLast: &negative}, {MaxAge: "-1d"}, {MaxAge: "9999999999999d"}, {MaxAge: "tomorrow"}} {
		if _, _, err := policy.Limits(); err == nil {
			t.Fatalf("accepted %+v", policy)
		}
	}
	count, age, err := (Retention{}).Limits()
	if err != nil || count != 5 || age != 30*24*time.Hour {
		t.Fatalf("defaults: %d %s %v", count, age, err)
	}
}

func managementFixture(t *testing.T) (string, time.Time) {
	t.Helper()
	root := t.TempDir()
	now := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)
	writeBootDisk(t, root)
	managedFixture(t, root, "current", "root-a", "1", now)
	writeBootHealthSelection(t, root, BootSelectionRecord{APIVersion: APIVersion, Kind: BootSelectionKind, DefaultGenerationID: "current", ActiveGenerationID: "current", BootedGenerationID: "current", DefaultBootEntry: "loader/entries/katl-current.conf", BootedBootEntry: "loader/entries/katl-current.conf", UpdatedAt: now})
	return root, now
}

func rootBCommandLine(id string) string {
	return strings.Replace(bootHealthCommandLine(id), "11111111-2222-3333-4444-555555555555", "22222222-2222-3333-4444-555555555555", 1)
}

func managedFixture(t *testing.T, root, id, slot, version string, created time.Time, bindings ...VolumeBinding) {
	t.Helper()
	uuid := "11111111-2222-3333-4444-555555555555"
	if slot == "root-b" {
		uuid = "22222222-2222-3333-4444-555555555555"
	}
	record := abRecord(t, id, slot, uuid, version, "v1.36.1", created)
	spec := SpecFromRecord(record)
	spec.VolumeBindings = bindings
	image := bootRootImage(version)
	spec.Root.RuntimeArtifactSHA256 = fmt.Sprintf("%x", sha256.Sum256(image))
	writeBootFixture(t, bootDevicePath(root, slot), append(image, []byte("old partition tail")...))
	spec.Boot.LoaderEntryPath = "loader/entries/katl-" + id + ".conf"
	spec.Boot.UKIPath = "/efi/EFI/katl/" + slot + ".efi"
	setExtensionDigests(t, &spec, "artifact")
	state, err := NewGenerationStatus(spec, CommitStateCommitted, BootStateGood, HealthStateHealthy, created)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteGeneration(root, spec, state, ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	paths := []string{spec.Boot.UKIPath, "/efi/" + spec.Boot.LoaderEntryPath}
	for _, ref := range spec.Sysexts {
		paths = append(paths, ref.Path)
	}
	for _, ref := range spec.Confexts {
		if err := os.MkdirAll(rootedPathUnchecked(root, ref.Path), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range paths {
		writeBootFixture(t, rootedPathUnchecked(root, path), bootFixtureContent(t, spec, path, "artifact"))
	}
}

func TestReplaceStagedSlot(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "staged", "root-b", "2", now.Add(time.Hour))
	spec, _, err := ReadGeneration(root, "staged")
	if err != nil {
		t.Fatal(err)
	}
	// A staged candidate has not been committed.
	dir, err := GenerationDir(root, "staged")
	if err != nil {
		t.Fatal(err)
	}
	removeBootFixture(t, filepath.Join(dir, "status.json"))
	candidate, err := NewGenerationStatus(spec, CommitStateCandidate, BootStatePending, HealthStateUnknown, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteGeneration(root, spec, candidate, ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	m, efi := moverOn(t, root, "current")
	if _, err := m.ArmTrial(TrialRequest{OperationID: "arm-staged", GenerationID: "staged", Reason: "test", Now: now}); err != nil {
		t.Fatal(err)
	}
	const partitionUUID = "22222222-2222-3333-4444-555555555555"
	if efi.entries.OneShot != "katl-staged.conf" {
		t.Fatalf("firmware one-shot = %q, want the armed candidate", efi.entries.OneShot)
	}

	if err := m.InvalidateSlot("upgrade-1", partitionUUID); err != nil {
		t.Fatal(err)
	}

	selection := selectionOf(t, root)
	if selection.DefaultGenerationID != "current" || selection.TrialGenerationID != "" || selection.TargetBootGenerationID != "" ||
		selection.PendingHealthValidation || selection.OneShot || selection.FailedBootGenerationID != "" || selection.RecoveryRequired {
		t.Fatalf("unsafe replacement: %+v", selection)
	}
	if efi.entries.Default != "katl-current.conf" || efi.entries.OneShot != "" {
		t.Fatalf("firmware = %+v, want the running generation and no one-shot", efi.entries)
	}
	staged := statusOf(t, root, "staged")
	if staged.UnavailableReason == "" || staged.BootState == BootStateFailed || staged.HealthState == HealthStateUnhealthy {
		t.Fatalf("withdrawn candidate status = %+v, want unavailable and not failed", staged)
	}
	if _, err := os.Stat(filepath.Join(root, "efi", spec.Boot.LoaderEntryPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged loader entry remains: %v", err)
	}
	if _, err := os.Stat(rootedPathUnchecked(root, bootMovePath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("withdrawal left an intent: %v", err)
	}
}

func TestFailTrialWithoutTrialWritesNothing(t *testing.T) {
	for _, tc := range []struct {
		name        string
		oneShot     bool
		armed       bool
		wantDefault string
		wantNext    string
	}{
		{name: "persistent consumed", wantDefault: "old", wantNext: "old"},
		{name: "persistent armed", armed: true, wantDefault: "old", wantNext: "old"},
		{name: "one-shot consumed", oneShot: true, wantDefault: "current", wantNext: "current"},
		{name: "one-shot armed", oneShot: true, armed: true, wantDefault: "current", wantNext: "old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, now := managementFixture(t)
			managedFixture(t, root, "old", "root-a", "1", now.Add(-time.Hour))
			m, efi := moverOn(t, root, "current")
			if err := m.Select(t.Context(), SelectRequest{GenerationID: "old", OneShot: tc.oneShot}); err != nil {
				t.Fatal(err)
			}
			running := restart(t, root, efi)
			if running != "old" {
				t.Fatalf("firmware boots %q, want the selected generation", running)
			}
			m = newMover(root, efi, "boot-2", running)
			if _, _, err := m.Activate(running); err != nil {
				t.Fatal(err)
			}
			if tc.armed {
				// Firmware has an entry for another boot of the running generation.
				efi.entries.OneShot = "katl-old.conf"
			}
			kept := keepsBootState(t, root, efi)

			result, err := m.FailTrial("health failed")
			if err != nil {
				t.Fatal(err)
			}

			if !result.ReportOnly || !result.KnownGood || result.Failed || result.RebootRequested || result.RecoveryRequired ||
				result.GenerationID != running || result.DefaultGeneration != tc.wantDefault || result.NextBootGeneration != tc.wantNext {
				t.Fatalf("boot health = %#v, want a known-good report with default %s and next boot %s", result, tc.wantDefault, tc.wantNext)
			}
			kept()
		})
	}
}

func TestInvalidateSlotLeavesSelectionUnchanged(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "obsolete", "root-b", "0", now.Add(-time.Hour))
	path, err := BootSelectionPath(root)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := moverOn(t, root, "current")
	if err := m.InvalidateSlot("upgrade-1", "22222222-2222-3333-4444-555555555555"); err != nil {
		t.Fatal(err)
	}
	invalidated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name, partitionUUID string
	}{
		{"already invalid slot", "22222222-2222-3333-4444-555555555555"},
		{"slot without generations", "99999999-2222-3333-4444-555555555555"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := m.InvalidateSlot("upgrade-2", test.partitionUUID); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, invalidated) {
				t.Fatalf("selection.json changed:\n%s\nwant:\n%s", after, invalidated)
			}
		})
	}
}

func TestValidateBootSelectionRejectsPaddedGenerationID(t *testing.T) {
	root, _ := managementFixture(t)
	selection := selectionOf(t, root)
	selection.PreviousKnownGoodGenerationID = " gen1"

	if err := ValidateBootSelection(selection); err == nil {
		t.Fatal("ValidateBootSelection accepted a generation ID with leading space")
	}
	data, err := json.Marshal(selection)
	if err != nil {
		t.Fatal(err)
	}
	path, err := BootSelectionPath(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadBootSelection(root); err == nil {
		t.Fatal("ReadBootSelection accepted a generation ID with leading space")
	}
}

// Replacing the slot of a selected target leaves the running generation as the
// only boot target, so its own boot files must be present.
func TestInvalidateSlotNeedsRunningBootFiles(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "other", "root-b", "2", now.Add(time.Hour))
	m, efi := moverOn(t, root, "current")
	if err := m.Select(context.Background(), SelectRequest{GenerationID: "other", OneShot: true}); err != nil {
		t.Fatal(err)
	}
	uki := filepath.Join(root, "efi/EFI/katl/root-a.efi")
	removeBootFixture(t, uki)
	unchanged := keepsBootState(t, root, efi)

	err := m.InvalidateSlot("upgrade-1", "22222222-2222-3333-4444-555555555555")
	if err == nil || !strings.Contains(err.Error(), "running generation current") || !strings.Contains(err.Error(), "root-a.efi") {
		t.Fatalf("replace without running UKI = %v, want refusal", err)
	}
	unchanged()

	writeBootFixture(t, uki, []byte("restored UKI"))
	if err := m.InvalidateSlot("upgrade-1", "22222222-2222-3333-4444-555555555555"); err != nil {
		t.Fatalf("replace after restoring the UKI = %v", err)
	}
	if got := selectionOf(t, root); got.DefaultGenerationID != "current" || got.TargetBootGenerationID != "" {
		t.Fatalf("selection after replacement = %+v", got)
	}
}

// A persistent selection of a generation that boots another runtime records no
// owner for it: nothing shows that runtime can return from a failed trial.
func TestSelectOtherRuntimeRecordsNoOwner(t *testing.T) {
	root, now := managementFixture(t)
	managedFixture(t, root, "other", "root-b", "2", now.Add(time.Hour))
	m, _ := moverOn(t, root, "current")
	if err := m.Select(context.Background(), SelectRequest{GenerationID: "other"}); err != nil {
		t.Fatal(err)
	}
	if got := selectionOf(t, root); got.DefaultGenerationID != "other" {
		t.Fatalf("default = %q, want other", got.DefaultGenerationID)
	}
	managedFixture(t, root, "next", "root-a", "1", now.Add(2*time.Hour))
	next, _, err := ReadGeneration(root, "next")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := NewGenerationStatus(next, CommitStateCommitted, BootStatePending, HealthStateUnknown, now)
	if err != nil {
		t.Fatal(err)
	}
	// WriteGeneration keeps an existing status, so replace the fixture's.
	dir, err := GenerationDir(root, "next")
	if err != nil {
		t.Fatal(err)
	}
	removeBootFixture(t, filepath.Join(dir, "status.json"))
	if err := WriteGeneration(root, next, pending, ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}

	_, err = m.ArmTrial(TrialRequest{OperationID: "apply-7", GenerationID: "next", Reason: "trial armed"})

	if err == nil || !strings.Contains(err.Error(), "select the running generation first") {
		t.Fatalf("ArmTrial() = %v, want the select guidance", err)
	}
	if _, err := os.Stat(rootedPathUnchecked(root, bootOwnersDir+"/other")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owner marker for other: %v, want none", err)
	}
}

// The files under a mounted confext or merged sysext must outlive the selection
// that activated them: Kubernetes upgrades and manual selections move the
// selection on without relinking.
func TestLinkedGenerationIsKept(t *testing.T) {
	for link, source := range map[string]string{
		DefaultConfextsActivationDir + "/katl-node":  "confext",
		DefaultExtensionsActivationDir + "/tool.raw": "sysext/tool.raw",
		MountedImagesDir + "/kubernetes/digest":      "sysext/kubernetes.raw",
	} {
		t.Run(link, func(t *testing.T) {
			root, now := managementFixture(t)
			for i := range 7 {
				managedFixture(t, root, fmt.Sprintf("gen-%d", i), "root-a", "1", now.Add(time.Duration(i-100)*24*time.Hour))
			}
			path := rootedPathUnchecked(root, link)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(GenerationRecordsDir+"/gen-0/"+source, path); err != nil {
				t.Fatal(err)
			}
			m, _ := moverOn(t, root, "current")

			removed, err := m.Prune(Retention{}, now)
			if err != nil || !slices.Contains(removed, "gen-1") || slices.Contains(removed, "gen-0") {
				t.Fatalf("Prune() = %v, %v; want gen-1 removed and linked gen-0 kept", removed, err)
			}
			if err := m.Remove("gen-0"); err == nil {
				t.Fatal("removed a linked generation")
			}
		})
	}
}

func refusesNone(string, []string) (BootConditions, error) {
	return BootConditions{
		Refusal:    func(GenerationSpec) (string, error) { return "", nil },
		Restricted: func() (bool, error) { return false, nil },
	}, nil
}
