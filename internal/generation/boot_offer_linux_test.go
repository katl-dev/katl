package generation

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testRefusal = "its runtime does not declare the capability"

// refusing is a node whose conditions the named generations cannot meet.
func refusing(restricted bool, refused ...string) BootConditionsSource {
	return func(string, []string) (BootConditions, error) {
		return BootConditions{
			Refusal: func(spec GenerationSpec) (string, error) {
				if slices.Contains(refused, spec.GenerationID) {
					return testRefusal, nil
				}
				return "", nil
			},
			Restricted: func() (bool, error) { return restricted, nil },
		}, nil
	}
}

// espFiles returns the files of an ESP directory by name, with their content.
func espFiles(t *testing.T, root, dir string) map[string]string {
	t.Helper()
	path := rootedPathUnchecked(root, dir)
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(path, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = string(data)
	}
	return files
}

// offeredByBootLoader returns the names with a suffix systemd-boot reads that
// start with prefix.
func offeredByBootLoader(files map[string]string, prefix, suffix string) []string {
	var names []string
	for name := range files {
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(strings.ToLower(name), suffix) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func listed(t *testing.T, mover *BootMover, id string) ManagedGeneration {
	t.Helper()
	items, _, err := mover.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Spec.GenerationID == id {
			return item
		}
	}
	t.Fatalf("generation %s is not listed", id)
	return ManagedGeneration{}
}

func TestOfferBootableKeepsAWithheldGenerationUnbootableUntilAllowed(t *testing.T) {
	w := newMoveWorld(t)
	entries := rootedPathUnchecked(w.root, loaderEntriesDir)
	// systemd-boot renames an entry it is counting boots of.
	if err := os.Rename(filepath.Join(entries, "katl-gen3.conf"), filepath.Join(entries, "katl-gen3+2-1.conf")); err != nil {
		t.Fatal(err)
	}
	before := espFiles(t, w.root, loaderEntriesDir)
	listedBefore := listed(t, w.mover(nil), "gen3").UnavailableReason

	if err := w.mover(nil).OfferBootable(refusing(true, "gen3")); err != nil {
		t.Fatal(err)
	}

	withheld := espFiles(t, w.root, loaderEntriesDir)
	if got := offeredByBootLoader(withheld, "katl-gen3", ".conf"); len(got) != 0 {
		t.Fatalf("boot menu still offers %v", got)
	}
	if withheld["katl-gen1.conf"] != before["katl-gen1.conf"] || withheld["katl-outside.conf"] != before["katl-outside.conf"] {
		t.Error("entries of allowed generations changed")
	}
	item := listed(t, w.mover(nil), "gen3")
	if item.UnavailableReason != "cannot boot: "+testRefusal {
		t.Errorf("listed reason = %q", item.UnavailableReason)
	}
	if err := w.mover(nil).Select(t.Context(), SelectRequest{GenerationID: "gen3"}); err == nil || !strings.Contains(err.Error(), testRefusal) {
		t.Errorf("select = %v, want refusal naming the reason", err)
	}
	// It is kept past the age and count that would remove it.
	keepLast := 1
	removed, err := w.mover(nil).Prune(Retention{KeepLast: &keepLast, MaxAge: "1d"}, item.Spec.CreatedAt.AddDate(1, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(removed, "gen3") {
		t.Errorf("cleanup removed %v", removed)
	}

	if err := w.mover(nil).OfferBootable(refusing(false)); err != nil {
		t.Fatal(err)
	}

	restored := espFiles(t, w.root, loaderEntriesDir)
	if got := offeredByBootLoader(restored, "katl-gen3", ".conf"); !slices.Equal(got, []string{"katl-gen3+2-1.conf"}) || restored[got[0]] != before[got[0]] {
		t.Errorf("restored entries = %v, want the counted entry with its content", got)
	}
	if reason := listed(t, w.mover(nil), "gen3").UnavailableReason; reason != listedBefore {
		t.Errorf("listed reason after restore = %q, want %q", reason, listedBefore)
	}
}

// A power loss between writing the withheld file and removing the offered one
// leaves both.
func TestOfferBootableFinishesAnInterruptedRename(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		w := newMoveWorld(t)
		entries := rootedPathUnchecked(w.root, loaderEntriesDir)
		content := espFiles(t, w.root, loaderEntriesDir)["katl-gen3.conf"]
		writeBootFixture(t, filepath.Join(entries, "katl-gen3.conf"+withheldSuffix), []byte(withheldReasonLine+testRefusal+"\n"+content))

		source := refusing(true, "gen3")
		if allowed {
			source = refusing(false)
		}
		if err := w.mover(nil).OfferBootable(source); err != nil {
			t.Fatal(err)
		}

		files := espFiles(t, w.root, loaderEntriesDir)
		offered := offeredByBootLoader(files, "katl-gen3", ".conf")
		if allowed && (!slices.Equal(offered, []string{"katl-gen3.conf"}) || files["katl-gen3.conf"] != content) {
			t.Errorf("allowed: offered entries = %v", offered)
		}
		if !allowed && len(offered) != 0 {
			t.Errorf("refused: boot menu still offers %v", offered)
		}
		if allowed && len(offeredByBootLoader(files, "katl-gen3", withheldSuffix)) != 0 {
			t.Errorf("allowed: withheld file remains")
		}
	}
}

func TestOfferBootableMovesTheDefaultOffAWithheldGeneration(t *testing.T) {
	w := newMoveWorld(t)
	if err := w.mover(nil).Select(t.Context(), SelectRequest{GenerationID: "gen3"}); err != nil {
		t.Fatal(err)
	}

	if err := w.mover(nil).OfferBootable(refusing(true, "gen3")); err != nil {
		t.Fatal(err)
	}

	if selection := w.selection(); selection.DefaultGenerationID != "gen1" || selection.TargetBootGenerationID != "" {
		t.Errorf("selection default = %q, target = %q, want the running generation alone", selection.DefaultGenerationID, selection.TargetBootGenerationID)
	}
	if w.efi.entries.Default != "katl-gen1.conf" || w.efi.entries.OneShot != "" {
		t.Errorf("EFI entries = %#v", w.efi.entries)
	}
}

// Releases before 2026.10 installed images where systemd-boot offers them
// without a loader entry.
func TestOfferBootableHidesDiscoverableImagesNoOfferedEntryBoots(t *testing.T) {
	w := newMoveWorld(t)
	images := rootedPathUnchecked(w.root, standaloneUKIDirectory)
	writeBootFixture(t, filepath.Join(images, "katl-orphan.efi"), []byte("orphan"))
	writeBootFixture(t, filepath.Join(images, "other-os.efi"), []byte("other"))
	before := espFiles(t, w.root, standaloneUKIDirectory)

	if err := w.mover(nil).OfferBootable(refusing(true, "gen3")); err != nil {
		t.Fatal(err)
	}

	hidden := espFiles(t, w.root, standaloneUKIDirectory)
	want := []string{"katl-gen1.efi", "katl-gen2.efi", "katl-outside.efi"}
	if got := offeredByBootLoader(hidden, "katl", ".efi"); !slices.Equal(got, want) {
		t.Errorf("discoverable images = %v, want %v", got, want)
	}
	if hidden["other-os.efi"] != "other" {
		t.Error("an image that is not Katl's changed")
	}

	if err := w.mover(nil).OfferBootable(refusing(false)); err != nil {
		t.Fatal(err)
	}

	restored := espFiles(t, w.root, standaloneUKIDirectory)
	if len(restored) != len(before) {
		t.Errorf("images = %v, want %v", restored, before)
	}
	for name, content := range before {
		if restored[name] != content {
			t.Errorf("image %s = %q, want %q", name, restored[name], content)
		}
	}
}

func TestPreviewOfferNamesWhatWouldBeLost(t *testing.T) {
	for _, test := range []struct {
		name string
		// otherRelease adds a known-good generation of another release.
		otherRelease bool
		refused      []string
		withheld     []string
		remains      bool
	}{
		{name: "no other release", refused: []string{"gen3"}, withheld: []string{"gen3"}},
		{name: "other release stays", otherRelease: true, refused: []string{"gen3"}, withheld: []string{"gen3"}, remains: true},
		{name: "other release lost", otherRelease: true, refused: []string{"earlier"}, withheld: []string{"earlier"}},
		// gen1 is running, and has booted already.
		{name: "running generation", refused: []string{"gen1"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newMoveWorld(t)
			if test.otherRelease {
				writeReleaseGeneration(t, w.root, "earlier", "0.0.9")
			}
			before := espFiles(t, w.root, loaderEntriesDir)

			preview, err := w.mover(nil).PreviewOffer(refusing(true, test.refused...))
			if err != nil {
				t.Fatal(err)
			}

			var withheld []string
			for _, item := range preview.Withheld {
				withheld = append(withheld, item.GenerationID)
				if item.Reason != testRefusal || item.RuntimeVersion == "" {
					t.Errorf("withheld = %+v", item)
				}
			}
			if !slices.Equal(withheld, test.withheld) || preview.OtherReleaseRemains != test.remains {
				t.Errorf("preview = %v, other release remains %t; want %v, %t", withheld, preview.OtherReleaseRemains, test.withheld, test.remains)
			}
			if after := espFiles(t, w.root, loaderEntriesDir); len(after) != len(before) || len(offeredByBootLoader(after, "katl", ".conf")) != len(before) {
				t.Errorf("preview changed loader entries: %v", after)
			}
		})
	}
}
