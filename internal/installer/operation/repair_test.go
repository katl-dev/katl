package operation

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

const (
	septemberMachineID = "3f0c9a7e2b1d4c58a6e90f17d2b8c4e1"
	forkFile           = "00000000000000000007.boot-reconcile-stale-ambiguous.json"
	originalSeven      = "00000000000000000007.kubelet-config-backup-complete.json"
)

// repairVolume is a state volume holding the september journal for a node
// with the given machine ID, plus the fork entry unless noFork is set.
func repairVolume(t *testing.T, noFork bool) (journalRepair, string) {
	t.Helper()
	mount := t.TempDir()
	identity := filepath.Join(mount, "lib/katl/identity")
	writeFile(t, filepath.Join(identity, "machine-id"), septemberMachineID+"\n")
	writeFile(t, filepath.Join(identity, "enrollment.json"), `{"apiVersion":"katl.dev/v1alpha1","kind":"NodeEnrollment","id":"0123456789abcdef0123456789abcdef","inventoryNodeName":"cp-1","machineID":"`+septemberMachineID+`"}`)
	repair := journalRepair{stateMount: mount}
	copySeptemberJournal(t, repair.store())
	dir := filepath.Join(repair.store().Root, septemberOperationID)
	if !noFork {
		data, err := os.ReadFile(filepath.Join("testdata", "september-fork", forkFile))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "journal", forkFile), string(data))
	}
	return repair, dir
}

// readVolume returns every file under the volume, keyed by relative path,
// except the lock files taking a lock creates.
func readVolume(t *testing.T, mount string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(mount, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || strings.HasPrefix(entry.Name(), ".lock") || entry.Name() == ".lock" || entry.Name() == ".mutation.lock" {
			return err
		}
		data, err := os.ReadFile(path)
		rel, _ := filepath.Rel(mount, path)
		tree[rel] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// editFork rewrites the fork entry's JSON payload.
func editFork(t *testing.T, dir string, edit func(payload map[string]any)) {
	t.Helper()
	path := filepath.Join(dir, "journal", forkFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatal(err)
	}
	edit(envelope["payload"].(map[string]any))
	data, err = json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(data))
}

func septemberFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "september", "journal", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// assertOriginalChain checks the journal holds exactly the 17 shipped
// entries, byte for byte, and that the projection is valid for them.
func assertOriginalChain(t *testing.T, repair journalRepair, dir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join("testdata", "september", "journal"))
	if err != nil {
		t.Fatal(err)
	}
	published, err := os.ReadDir(filepath.Join(dir, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	if len(published) != len(entries) || len(entries) != 17 {
		t.Fatalf("journal has %d files, want the %d shipped entries", len(published), len(entries))
	}
	for _, entry := range entries {
		got, err := os.ReadFile(filepath.Join(dir, "journal", entry.Name()))
		if err != nil || string(got) != septemberFixture(t, entry.Name()) {
			t.Fatalf("journal entry %s differs from the shipped entry (read error %v)", entry.Name(), err)
		}
	}
	events, err := readJournal(dir)
	if err != nil {
		t.Fatalf("repaired journal is unreadable: %v", err)
	}
	if head := events[len(events)-1].Record; len(events) != 17 || !head.Terminal || head.Result != ResultSucceeded {
		t.Fatalf("repaired journal has %d events ending %+v, want 17 ending in success", len(events), head.Result)
	}
	if _, err := readSnapshot(filepath.Join(dir, "record.json"), events); err != nil {
		t.Fatalf("projection was not rebuilt from the replayed chain: %v", err)
	}
}

func TestPlanNamesBothForkedEntriesAndChangesNothing(t *testing.T) {
	repair, _ := repairVolume(t, false)
	before := readVolume(t, repair.stateMount)

	plan, err := PlanJournalRepair(repair.stateMount)
	if err != nil {
		t.Fatal(err)
	}

	want := JournalRepairEntry{OperationID: septemberOperationID, Status: RepairFork, Sequence: 7, Original: originalSeven, Spurious: forkFile}
	if plan.Node.Name != "cp-1" || plan.Node.MachineID != septemberMachineID || !reflect.DeepEqual(plan.Operations, []JournalRepairEntry{want}) {
		t.Fatalf("plan = %+v, want node cp-1 and %+v", plan, want)
	}
	if after := readVolume(t, repair.stateMount); !reflect.DeepEqual(before, after) {
		t.Fatal("plan changed the volume")
	}
}

func TestApplyRestoresOriginalChainAndIsIdempotent(t *testing.T) {
	repair, dir := repairVolume(t, false)

	result, err := ApplyJournalRepair(repair.stateMount, septemberOperationID)
	if err != nil || result.Status != RepairRepaired || result.Spurious != forkFile {
		t.Fatalf("ApplyJournalRepair() = %+v, %v; want repaired", result, err)
	}

	assertOriginalChain(t, repair, dir)
	saved := filepath.Join(result.Evidence, "operation/journal")
	for _, name := range []string{forkFile, originalSeven} {
		if _, err := os.Stat(filepath.Join(saved, name)); err != nil {
			t.Fatalf("evidence lacks the preserved entry %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(result.Evidence, "removed", forkFile)); err != nil {
		t.Fatalf("the spurious entry was not moved into the evidence: %v", err)
	}
	if ids, err := repair.store().OperationIDs(); err != nil || len(ids) != 1 {
		t.Fatalf("OperationIDs() = %v, %v; evidence must lie outside the enumerated operation root", ids, err)
	}
	if plan, err := PlanJournalRepair(repair.stateMount); err != nil || plan.Operations[0].Status != RepairAlready {
		t.Fatalf("plan after apply = %+v, %v; want already repaired", plan, err)
	}

	before := readVolume(t, repair.stateMount)
	again, err := ApplyJournalRepair(repair.stateMount, septemberOperationID)
	if err != nil || again.Status != RepairAlready {
		t.Fatalf("second apply = %+v, %v; want already repaired", again, err)
	}
	if after := readVolume(t, repair.stateMount); !reflect.DeepEqual(before, after) {
		t.Fatal("second apply changed the volume")
	}
}

// A rerun after a crash must converge on what an uninterrupted run leaves.
func TestApplyConvergesAfterInterruption(t *testing.T) {
	for _, point := range []string{"after-preserve", "after-move"} {
		t.Run(point, func(t *testing.T) {
			clean, _ := repairVolume(t, false)
			if _, err := ApplyJournalRepair(clean.stateMount, septemberOperationID); err != nil {
				t.Fatal(err)
			}

			repair, dir := repairVolume(t, false)
			crash := errors.New("crash at " + point)
			interrupted := journalRepair{stateMount: repair.stateMount, fault: func(p string) error {
				if p == point {
					return crash
				}
				return nil
			}}
			if _, err := interrupted.apply(septemberOperationID); !errors.Is(err, crash) {
				t.Fatalf("apply() error = %v, want the injected fault", err)
			}
			if _, err := os.Stat(filepath.Join(interrupted.evidenceDir(septemberOperationID, forkSHA(t)), "repair.json")); err != nil {
				t.Fatalf("evidence was not durable at %s: %v", point, err)
			}

			result, err := ApplyJournalRepair(repair.stateMount, septemberOperationID)
			if err != nil || result.Status != RepairRepaired {
				t.Fatalf("rerun = %+v, %v; want the repair finished", result, err)
			}
			assertOriginalChain(t, repair, dir)
			want, got := readVolume(t, clean.stateMount), readVolume(t, repair.stateMount)
			for path := range want {
				if strings.HasSuffix(path, "repair.json") || path == "lib/katl/operations/"+septemberOperationID+"/record.json" {
					continue // timestamps differ between runs
				}
				if want[path] != got[path] {
					t.Fatalf("%s differs from an uninterrupted run", path)
				}
			}
			if len(want) != len(got) {
				t.Fatalf("files %v differ from an uninterrupted run %v", keys(got), keys(want))
			}
		})
	}
}

func TestRepairRefusesEverythingButTheKnownFork(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"different event type": func(t *testing.T, dir string) {
			editFork(t, dir, func(p map[string]any) { p["eventType"] = "operation-complete" })
		},
		"different event id": func(t *testing.T, dir string) {
			editFork(t, dir, func(p map[string]any) { p["eventID"] = "boot-reconcile-post-mutation" })
		},
		"record altered": func(t *testing.T, dir string) {
			editFork(t, dir, func(p map[string]any) { p["record"].(map[string]any)["nextAction"] = "something else" })
		},
		"not from the common predecessor": func(t *testing.T, dir string) {
			editFork(t, dir, func(p map[string]any) {
				p["sequence"] = 9
				p["record"].(map[string]any)["latestJournalSeq"] = 9
			})
		},
		"missing predecessor": func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "journal", "00000000000000000006.preflight-complete.json")); err != nil {
				t.Fatal(err)
			}
		},
		"second fork": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "journal", "00000000000000000012.copy.json"), septemberFixture(t, "00000000000000000012.kubelet-config-complete.json"))
		},
		"original chain not terminal": func(t *testing.T, dir string) {
			for _, name := range []string{"00000000000000000016.record-operation-complete.json", "00000000000000000017.operation-complete.json"} {
				if err := os.Remove(filepath.Join(dir, "journal", name)); err != nil {
					t.Fatal(err)
				}
			}
		},
		"undecodable file": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "journal", "00000000000000000018.json"), "{not json")
		},
		"competing valid history": func(t *testing.T, dir string) {
			// A second writer's valid sequence 7, not the reconciliation.
			writeFile(t, filepath.Join(dir, "journal", forkFile), septemberFixture(t, originalSeven))
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			repair, dir := repairVolume(t, false)
			mutate(t, dir)
			before := readVolume(t, repair.stateMount)

			plan, err := PlanJournalRepair(repair.stateMount)
			if err != nil || len(plan.Operations) != 1 || plan.Operations[0].Status != RepairRefused || plan.Operations[0].Cause == "" {
				t.Fatalf("plan = %+v, %v; want the operation refused with a cause", plan, err)
			}
			if _, err := ApplyJournalRepair(repair.stateMount, septemberOperationID); err == nil || !strings.Contains(err.Error(), "not the known fork") {
				t.Fatalf("apply error = %v, want a refusal", err)
			}
			if after := readVolume(t, repair.stateMount); !reflect.DeepEqual(before, after) {
				t.Fatalf("refused repair changed the volume: %v -> %v", keys(before), keys(after))
			}
		})
	}
}

func TestApplyRefusesAnIdentityMismatch(t *testing.T) {
	cases := map[string]func(t *testing.T, repair journalRepair){
		"machine-id differs from enrollment": func(t *testing.T, repair journalRepair) {
			writeFile(t, filepath.Join(repair.stateDir(), "identity/machine-id"), strings.Repeat("a", 32)+"\n")
		},
		"operation belongs to another machine": func(t *testing.T, repair journalRepair) {
			other := strings.Repeat("b", 32)
			writeFile(t, filepath.Join(repair.stateDir(), "identity/machine-id"), other+"\n")
			writeFile(t, filepath.Join(repair.stateDir(), "identity/enrollment.json"), `{"apiVersion":"katl.dev/v1alpha1","kind":"NodeEnrollment","id":"0123456789abcdef0123456789abcdef","inventoryNodeName":"cp-2","machineID":"`+other+`"}`)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			repair, _ := repairVolume(t, false)
			mutate(t, repair)
			before := readVolume(t, repair.stateMount)

			if _, err := ApplyJournalRepair(repair.stateMount, septemberOperationID); err == nil {
				t.Fatal("apply accepted a mismatched node identity")
			}
			if after := readVolume(t, repair.stateMount); !reflect.DeepEqual(before, after) {
				t.Fatal("refused repair changed the volume")
			}
		})
	}
}

func TestApplyRefusesAHealthyJournalWithoutEvidence(t *testing.T) {
	repair, _ := repairVolume(t, true)
	before := readVolume(t, repair.stateMount)

	plan, err := PlanJournalRepair(repair.stateMount)
	if err != nil || len(plan.Operations) != 0 {
		t.Fatalf("plan = %+v, %v; want nothing to repair", plan, err)
	}
	if _, err := ApplyJournalRepair(repair.stateMount, septemberOperationID); err == nil {
		t.Fatal("apply accepted a journal that never forked")
	}
	if after := readVolume(t, repair.stateMount); !reflect.DeepEqual(before, after) {
		t.Fatal("apply changed a healthy volume")
	}
}

// A wrong implementation passes the kernel's "read-only file system" through,
// which does not tell an operator at a recovery shell what to do next, or names
// the state partition of an encrypted node, which holds LUKS2 and does not
// mount.
func TestApplyOnAReadOnlyVolumeSaysToRemountIt(t *testing.T) {
	tests := []struct {
		name    string
		findmnt string
		want    string
	}{
		{name: "encrypted", findmnt: "echo /dev/mapper/katl-state", want: "mount /dev/mapper/katl-state /mnt/katl-var)"},
		{name: "plaintext", findmnt: "echo /dev/vda6", want: "mount /dev/vda6 /mnt/katl-var)"},
		{name: "unknown device", findmnt: "exit 1", want: "mount DEVICE /mnt/katl-var, where DEVICE is /dev/mapper/katl-state if the state volume is encrypted and /dev/disk/by-partlabel/KATL_STATE if it is not)"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bin := t.TempDir()
			script := "#!/bin/sh\n[ \"$*\" = \"--noheadings --output SOURCE --mountpoint /mnt/katl-var\" ] || exit 2\n" + test.findmnt + "\n"
			if err := os.WriteFile(filepath.Join(bin, "findmnt"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			repair := journalRepair{stateMount: "/mnt/katl-var"}
			err := repair.lockError(&os.PathError{Op: "open", Path: "/mnt/katl-var/lib/katl/operations/.mutation.lock", Err: syscall.EROFS})
			for _, want := range []string{"mounted read-only", "unmount the volume and mount it read-write again", "umount /mnt/katl-var", test.want} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("lock error = %v, want %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "remount,rw") {
				t.Fatalf("lock error %v recommends remount,rw, which keeps a noload mount without journal replay", err)
			}
		})
	}
	repair := journalRepair{stateMount: "/mnt/katl-var"}
	if other := errors.New("busy"); repair.lockError(other) != other {
		t.Fatal("an unrelated lock error was reworded")
	}
}

// A wrong implementation restates the obstruction in each layer that wraps it:
// the journal's own message, the fork search and every candidate.
func TestRefusalStatesEachFactOnce(t *testing.T) {
	repair, dir := repairVolume(t, false)
	if err := os.Remove(filepath.Join(dir, "journal", "00000000000000000012.kubelet-config-complete.json")); err != nil {
		t.Fatal(err)
	}

	plan, err := PlanJournalRepair(repair.stateMount)
	if err != nil || len(plan.Operations) != 1 {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
	_, applyErr := ApplyJournalRepair(repair.stateMount, septemberOperationID)
	if applyErr == nil {
		t.Fatal("apply accepted a journal with a missing entry")
	}
	for name, message := range map[string]string{"plan": plan.Operations[0].Cause, "apply": applyErr.Error()} {
		for _, once := range []string{"missing, but sequence 17 exists", forkFile, originalSeven, septemberOperationID} {
			if n := strings.Count(message, once); n > 1 {
				t.Errorf("%s message states %q %d times: %s", name, once, n, message)
			}
		}
	}
}

// A wrong implementation drops unreadable evidence from the plan, so plan
// reports nothing to repair while apply refuses the same operation.
func TestPlanAndApplyBothSurfaceUnreadableEvidenceOfAHealthyJournal(t *testing.T) {
	repair, _ := repairVolume(t, true)
	writeFile(t, filepath.Join(repair.evidenceRoot(), evidencePrefix+septemberOperationID+"-000000000000", "repair.json"), "not json")

	_, planErr := PlanJournalRepair(repair.stateMount)
	_, applyErr := ApplyJournalRepair(repair.stateMount, septemberOperationID)
	if planErr == nil || applyErr == nil {
		t.Fatalf("plan error %v, apply error %v; want both to refuse", planErr, applyErr)
	}
	if !strings.Contains(planErr.Error(), "decode repair evidence") || !strings.Contains(applyErr.Error(), "decode repair evidence") {
		t.Fatalf("errors do not name the unreadable evidence:\nplan: %v\napply: %v", planErr, applyErr)
	}
}

func TestPlanNamesAlreadyRepairedAsApplyDoes(t *testing.T) {
	repair, _ := repairVolume(t, false)
	if _, err := ApplyJournalRepair(repair.stateMount, septemberOperationID); err != nil {
		t.Fatal(err)
	}
	again, err := ApplyJournalRepair(repair.stateMount, septemberOperationID)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanJournalRepair(repair.stateMount)
	if err != nil || len(plan.Operations) != 1 {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
	if again.Status != RepairAlready || plan.Operations[0].Status != RepairAlready {
		t.Fatalf("apply says %q, plan says %q; want both %q", again.Status, plan.Operations[0].Status, RepairAlready)
	}
}

func forkSHA(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "september-fork", forkFile))
	if err != nil {
		t.Fatal(err)
	}
	return sha256Hex(data)
}

// refork writes the fork again under the same file name with other content, as
// a shipped agent does when it boots a repaired journal.
func refork(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "september-fork", forkFile))
	if err != nil {
		t.Fatal(err)
	}
	again := string(data) + "\n"
	writeFile(t, filepath.Join(dir, "journal", forkFile), again)
	return sha256Hex([]byte(again))
}

// A wrong implementation keys the saved evidence by operation ID alone, so the
// second fork, which has the same name and other content, is refused.
func TestApplyRepairsAReforkedJournalAndKeepsBothCopies(t *testing.T) {
	repair, dir := repairVolume(t, false)
	first, err := ApplyJournalRepair(repair.stateMount, septemberOperationID)
	if err != nil || first.Status != RepairRepaired {
		t.Fatalf("first apply = %+v, %v", first, err)
	}
	secondSHA := refork(t, dir)

	plan, err := PlanJournalRepair(repair.stateMount)
	if err != nil || len(plan.Operations) != 1 || plan.Operations[0].Status != RepairFork {
		t.Fatalf("plan = %+v, %v; want the known fork", plan, err)
	}
	second, err := ApplyJournalRepair(repair.stateMount, septemberOperationID)
	if err != nil || second.Status != RepairRepaired {
		t.Fatalf("apply after the fork returned = %+v, %v; want repaired", second, err)
	}

	assertOriginalChain(t, repair, dir)
	if second.Evidence == first.Evidence || second.Evidence != repair.evidenceDir(septemberOperationID, secondSHA) {
		t.Fatalf("evidence %s and %s must be distinct and keyed by the entry hash", first.Evidence, second.Evidence)
	}
	for _, evidence := range []string{first.Evidence, second.Evidence} {
		if _, err := os.Stat(filepath.Join(evidence, "removed", forkFile)); err != nil {
			t.Fatalf("preserved copy missing: %v", err)
		}
	}
	again, err := ApplyJournalRepair(repair.stateMount, septemberOperationID)
	if err != nil || again.Status != RepairAlready {
		t.Fatalf("repeat = %+v, %v; want already repaired", again, err)
	}
}

func TestApplyConvergesAfterAnInterruptedRepairOfARefork(t *testing.T) {
	// The record of the first repair is still valid after the second move, so
	// the rerun has nothing left to rebuild there.
	for point, want := range map[string]string{"after-preserve": RepairRepaired, "after-move": RepairAlready} {
		t.Run(point, func(t *testing.T) {
			repair, dir := repairVolume(t, false)
			if _, err := ApplyJournalRepair(repair.stateMount, septemberOperationID); err != nil {
				t.Fatal(err)
			}
			refork(t, dir)
			crash := errors.New("crash at " + point)
			interrupted := journalRepair{stateMount: repair.stateMount, fault: func(p string) error {
				if p == point {
					return crash
				}
				return nil
			}}
			if _, err := interrupted.apply(septemberOperationID); !errors.Is(err, crash) {
				t.Fatalf("apply() error = %v, want the injected fault", err)
			}

			result, err := ApplyJournalRepair(repair.stateMount, septemberOperationID)
			if err != nil || result.Status != want {
				t.Fatalf("rerun = %+v, %v; want %s", result, err, want)
			}
			assertOriginalChain(t, repair, dir)
			saved, err := repair.readEvidence(septemberOperationID)
			if err != nil || len(saved) != 2 {
				t.Fatalf("saved evidence = %v, %v; want both repairs", saved, err)
			}
		})
	}
}
