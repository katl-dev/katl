package generation

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/efiboot"
)

func damageSelection(t *testing.T, root string) []byte {
	t.Helper()
	data := []byte(`{"truncated":`)
	path, err := BootSelectionPath(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return data
}

func selectIn(w *moveWorld, id string, oneShot bool) error {
	return w.mover(nil).Select(w.t.Context(), SelectRequest{GenerationID: id, OneShot: oneShot})
}

// bootHealthy activates and confirms the generation the firmware booted.
func bootHealthy(w *moveWorld, bootID string) {
	w.t.Helper()
	w.powerLoss(bootID)
	m := w.mover(nil)
	if _, _, err := m.Activate(w.running); err != nil {
		w.t.Fatalf("activate %s after the rebuild: %v", w.running, err)
	}
	if _, err := m.ConfirmBoot("test"); err != nil {
		w.t.Fatalf("confirm %s after the rebuild: %v", w.running, err)
	}
}

func TestSelectRebuildsUnreadableSelection(t *testing.T) {
	for name, tc := range map[string]struct {
		running string
		oneShot bool
	}{
		"default":            {running: "gen1"},
		"boot menu pick":     {running: "gen3"},
		"one-shot selection": {running: "gen1", oneShot: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newMoveWorld(t)
			w.running = tc.running
			w.efi.entries = efiboot.Entries{Default: "katl-outside.conf", OneShot: "katl-outside.conf"}
			damageSelection(t, w.root)

			if err := selectIn(w, tc.running, tc.oneShot); err != nil {
				t.Fatalf("select the running generation: %v", err)
			}

			entry := "katl-" + tc.running + ".conf"
			if w.efi.entries != (efiboot.Entries{Default: entry, OneShot: entry}) {
				t.Fatalf("firmware = %+v, want %s as default and one-shot", w.efi.entries, entry)
			}
			bootHealthy(w, "b-2")
			got := w.selection()
			if w.running != tc.running || got.DefaultGenerationID != tc.running || got.BootedGenerationID != tc.running || got.TargetBootGenerationID != "" {
				t.Fatalf("running %s, selection %+v, want %s booted as the default", w.running, got, tc.running)
			}
			if err := selectIn(w, "outside", false); err != nil {
				t.Fatalf("select another generation after the repair: %v", err)
			}
		})
	}
}

func TestRebuildDiscardsOutstandingIntent(t *testing.T) {
	w := newMoveWorld(t)
	w.efi.fault = "write"
	if err := selectIn(w, "gen3", false); !errors.Is(err, errEFIFault) {
		t.Fatalf("select = %v, want the firmware fault that leaves an intent", err)
	}
	w.efi.fault = ""
	damageSelection(t, w.root)

	writeBootFixture(t, rootedPathUnchecked(w.root, "proc/cmdline"), []byte(bootHealthCommandLine("gen1")))
	targets, err := ReadBootTargets(w.root, nil, efiboot.Reader{})
	var unreadable *SelectionUnreadableError
	if !errors.As(err, &unreadable) {
		t.Fatalf("boot targets = %+v, %v, want the unreadable selection ahead of the intent", targets, err)
	}
	if err := selectIn(w, "gen1", false); err != nil {
		t.Fatalf("select the running generation: %v", err)
	}
	if err := selectIn(w, "gen3", false); err != nil {
		t.Fatalf("select after the repair: %v", err)
	}
	if got := w.selection().DefaultGenerationID; got != "gen3" {
		t.Fatalf("default = %s, want gen3", got)
	}
}

func TestRebuildRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		setup      func(*moveWorld)
		running    string
		selected   string
		unreadable bool
		want       string
	}{
		"another generation": {running: "gen1", selected: "gen3", unreadable: true},
		"not known-good":     {running: "gen2", selected: "gen2", want: "has not passed boot health"},
		"live promotion": {running: "gen1", selected: "gen1", want: "live change promoted", setup: func(w *moveWorld) {
			if err := writeCurrentBoot(w.root, currentBoot{GenerationID: "gen1", BootID: "b-1", LivePromotion: true}); err != nil {
				w.t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newMoveWorld(t)
			w.running = tc.running
			if tc.setup != nil {
				tc.setup(w)
			}
			damaged := damageSelection(t, w.root)
			before := w.efi.entries

			err := selectIn(w, tc.selected, false)

			var unreadable *SelectionUnreadableError
			if tc.unreadable && (!errors.As(err, &unreadable) || unreadable.Running != tc.running) {
				t.Fatalf("select = %v, want the unreadable selection naming %s", err, tc.running)
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("select = %v, want %q", err, tc.want)
			}
			path, _ := BootSelectionPath(w.root)
			if data, err := os.ReadFile(path); err != nil || !slices.Equal(data, damaged) || w.efi.entries != before {
				t.Fatalf("a refused select changed boot state: %q, %v, %+v", data, err, w.efi.entries)
			}
		})
	}
}

func TestInspectListsWithUnreadableSelection(t *testing.T) {
	w := newMoveWorld(t)
	damageSelection(t, w.root)

	items, selection, err := w.mover(nil).Inspect()

	if err != nil || len(items) != 4 || selection.DefaultGenerationID != "" {
		t.Fatalf("inspect = %d items, selection %+v, %v, want all four generations without roles", len(items), selection, err)
	}
}
