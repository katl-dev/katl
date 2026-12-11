package operation

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const septemberOperationID = "kubeadm-control-plane-config-20260930T221748Z-e493620dfa73"

// copySeptemberJournal installs a sanitized copy of a journal that shipped
// writers left on a node: the kubelet-config-backup-complete event at
// sequence 7 records the backup digest and keeps the completed phases of
// sequence 6, and sequence 17 is the terminal success. The current writer
// refuses sequence 7. record.json is not copied: its recorded digest is a
// placeholder, so tests write a snapshot through the store when they need one.
func copySeptemberJournal(t *testing.T, store Store) []JournalEvent {
	t.Helper()
	journalDir := filepath.Join(store.Root, septemberOperationID, "journal")
	entries, err := os.ReadDir(filepath.Join("testdata", "september", "journal"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join("testdata", "september", "journal", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(journalDir, entry.Name()), string(data))
	}
	events, err := readJournal(filepath.Join(store.Root, septemberOperationID))
	if err != nil {
		t.Fatalf("fixture journal is not readable as history: %v", err)
	}
	if len(events) != 17 || !events[16].Record.Terminal || events[16].Record.Result != ResultSucceeded {
		t.Fatalf("fixture has %d events, terminal %v; want 17 ending in success", len(events), events[16].Record.Terminal)
	}
	if err := ValidateTransition(events[5].Record, events[6].Record); err == nil {
		t.Fatal("fixture is wrong: the current writer accepts the sequence 7 event")
	}
	return events
}

// readTree returns the content of the journal and the snapshot, keyed by
// path, so a test can compare history before and after an operation.
func readTree(t *testing.T, operationDir string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	entries, err := os.ReadDir(filepath.Join(operationDir, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(operationDir, "journal", entry.Name()))
		if err != nil {
			tree["journal/"+entry.Name()] = "unreadable: " + err.Error()
			continue
		}
		tree["journal/"+entry.Name()] = string(data)
	}
	if data, err := os.ReadFile(filepath.Join(operationDir, "record.json")); err == nil {
		tree["record.json"] = string(data)
	}
	return tree
}

func TestStoreReadsShippedJournalAsRecorded(t *testing.T) {
	for _, withSnapshot := range []bool{true, false} {
		t.Run(fmt.Sprintf("snapshot=%v", withSnapshot), func(t *testing.T) {
			store := testStore(t)
			events := copySeptemberJournal(t, store)
			dir := filepath.Join(store.Root, septemberOperationID)
			if withSnapshot {
				stale := events[:6]
				if err := store.writeSnapshot(dir, stale); err != nil {
					t.Fatal(err)
				}
			}
			journalBefore := readTree(t, dir)
			treeBefore := readTree(t, dir)
			delete(journalBefore, "record.json")

			read, err := store.Read(septemberOperationID)
			if err != nil {
				t.Fatalf("Read() error = %v", err)
			}
			if !read.Terminal || read.Result != ResultSucceeded || read.LatestJournalSeq != 17 {
				t.Fatalf("Read() = terminal %v, result %q, seq %d; want the recorded terminal success at 17", read.Terminal, read.Result, read.LatestJournalSeq)
			}
			if !reflect.DeepEqual(read, events[16].Record) {
				t.Fatalf("Read() replayed %+v, want the recorded head", read)
			}
			listed, err := store.List()
			if err != nil || len(listed) != 1 || !listed[0].Terminal {
				t.Fatalf("List() = %+v, %v", listed, err)
			}
			after, err := store.EventsAfter(septemberOperationID, 5)
			if err != nil || len(after) != 12 || after[1].EventType != "kubelet-config-backup-complete" {
				t.Fatalf("EventsAfter() = %d events, %v", len(after), err)
			}
			if treeAfterReads := readTree(t, dir); !reflect.DeepEqual(treeBefore, treeAfterReads) {
				t.Fatalf("reads changed the operation directory: %v -> %v", keys(treeBefore), keys(treeAfterReads))
			}
			report, err := store.ReconcileBoot(time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC), "boot-1", nil)
			if err != nil {
				t.Fatalf("ReconcileBoot() error = %v", err)
			}
			if len(report.Operations) != 1 || report.Operations[0].StaleClass != StaleNotStale || report.Operations[0].Result != ResultSucceeded {
				t.Fatalf("report = %+v, want the terminal success left alone", report.Operations)
			}

			journalAfter := readTree(t, dir)
			snapshot, ok := journalAfter["record.json"]
			if !ok {
				t.Fatal("record.json was not rebuilt from the complete chain")
			}
			if !strings.Contains(snapshot, `"latestJournalSeq": 17`) {
				t.Fatalf("record.json does not carry the terminal head:\n%s", snapshot)
			}
			delete(journalAfter, "record.json")
			if !reflect.DeepEqual(journalBefore, journalAfter) {
				t.Fatalf("journal entries changed:\nbefore %v\nafter  %v", keys(journalBefore), keys(journalAfter))
			}
		})
	}
}

func TestStoreRefusesEvidenceOnlyUpdateTheShippedJournalContains(t *testing.T) {
	store := testStore(t)
	record := baseRecord("op-evidence-only")
	record.OperationKind = "kubeadm-control-plane-config"
	record.KubeadmControlPlaneConfig = validControlPlaneConfigBody()
	created, err := store.Create(record, "accepted", time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(store.Root, created.OperationID)
	before := readTree(t, dir)

	_, err = store.Update(created.OperationID, "kubelet-config-backup-complete", "kubelet-config-backup-complete", func(record OperationRecord) (OperationRecord, error) {
		record.KubeadmControlPlaneConfig.BeforeKubeletConfigSHA256 = strings.Repeat("9", 64)
		return record, nil
	})
	if err == nil || !strings.Contains(err.Error(), "output evidence changes only with a completed phase") {
		t.Fatalf("Update() error = %v, want the completed-phase rule", err)
	}
	if after := readTree(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatalf("a refused update changed history: %v -> %v", keys(before), keys(after))
	}
}

func TestStoreIgnoresUnpublishedJournalTempFiles(t *testing.T) {
	store := testStore(t)
	created := mustCreate(t, store, "op-temp-file")
	writeFile(t, filepath.Join(store.Root, created.OperationID, "journal", ".00000000000000000002.phase.json.tmp-123"), "{partial")

	read, err := store.Read(created.OperationID)
	if err != nil || read.LatestJournalSeq != 1 {
		t.Fatalf("Read() = seq %d, %v; want the chain through 1", read.LatestJournalSeq, err)
	}
	updated, err := store.Update(created.OperationID, "phase", "phase", func(record OperationRecord) (OperationRecord, error) {
		record.Phase = "prepare"
		return record, nil
	})
	if err != nil || updated.LatestJournalSeq != 2 {
		t.Fatalf("Update() = %+v, %v", updated, err)
	}
}

func TestStoreLeavesObstructedJournalUntouched(t *testing.T) {
	journalFile := func(seq int, id string) string {
		return fmt.Sprintf("%020d.%s.json", seq, id)
	}
	for _, tt := range []struct {
		name         string
		obstruct     func(t *testing.T, journalDir string)
		wantVerified int
		wantFile     string
	}{
		{
			name: "undecodable occupied next sequence",
			obstruct: func(t *testing.T, journalDir string) {
				writeFile(t, filepath.Join(journalDir, journalFile(3, "garbled")), "{bad-json")
			},
			wantVerified: 2,
			wantFile:     journalFile(3, "garbled"),
		},
		{
			name: "next file holds an event whose content claims another sequence",
			obstruct: func(t *testing.T, journalDir string) {
				data, err := os.ReadFile(filepath.Join(journalDir, journalFileName(2)))
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(journalDir, journalFile(3, "misnumbered")), string(data))
			},
			wantVerified: 1,
			wantFile:     journalFile(3, "misnumbered"),
		},
		{
			name: "unreadable suffix after valid events",
			obstruct: func(t *testing.T, journalDir string) {
				writeFile(t, filepath.Join(journalDir, journalFile(3, "garbled")), "{bad-json")
				writeFile(t, filepath.Join(journalDir, journalFile(4, "after")), "{bad-json")
			},
			wantVerified: 2,
			wantFile:     journalFile(3, "garbled"),
		},
		{
			name: "gap",
			obstruct: func(t *testing.T, journalDir string) {
				data, err := os.ReadFile(filepath.Join(journalDir, journalFileName(2)))
				if err != nil {
					t.Fatal(err)
				}
				event, err := DecodeJournalEvent(data)
				if err != nil {
					t.Fatal(err)
				}
				event.Sequence = 4
				event.Record.LatestJournalSeq = 4
				event.Record.RecordRevision = 4
				later, err := marshalEnvelope(RecordTypeJournal, event)
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(journalDir, journalFile(4, "later")), string(later))
			},
			wantVerified: 2,
			wantFile:     "no file",
		},
		{
			name: "duplicate sequence with another event id",
			obstruct: func(t *testing.T, journalDir string) {
				data, err := os.ReadFile(filepath.Join(journalDir, journalFileName(2)))
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(journalDir, journalFile(2, "boot-reconcile-ambiguous")), string(data))
			},
			wantVerified: 1,
			wantFile:     journalFile(2, "boot-reconcile-ambiguous"),
		},
		{
			name: "rejected transition",
			obstruct: func(t *testing.T, journalDir string) {
				data, err := os.ReadFile(filepath.Join(journalDir, journalFileName(2)))
				if err != nil {
					t.Fatal(err)
				}
				event, err := DecodeJournalEvent(data)
				if err != nil {
					t.Fatal(err)
				}
				event.Sequence = 3
				event.Record.LatestJournalSeq = 3
				event.Record.RecordRevision = 3
				event.Record.ExpectedMachineID = "another-machine"
				mutated, err := marshalEnvelope(RecordTypeJournal, event)
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(journalDir, journalFile(3, "retargeted")), string(mutated))
			},
			wantVerified: 2,
			wantFile:     journalFile(3, "retargeted"),
		},
	} {
		for _, withSnapshot := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/snapshot=%v", tt.name, withSnapshot), func(t *testing.T) {
				store := testStore(t)
				created := mustCreate(t, store, "op-obstructed")
				if _, err := store.Update(created.OperationID, "phase", "phase", func(record OperationRecord) (OperationRecord, error) {
					record.Phase = "prepare"
					record.PhaseIndex = 1
					return record, nil
				}); err != nil {
					t.Fatal(err)
				}
				dir := filepath.Join(store.Root, created.OperationID)
				tt.obstruct(t, filepath.Join(dir, "journal"))
				if !withSnapshot {
					if err := os.Remove(filepath.Join(dir, "record.json")); err != nil {
						t.Fatal(err)
					}
				}
				before := readTree(t, dir)

				requireJournalError := func(what string, err error) {
					t.Helper()
					var journalErr *JournalError
					if !errors.As(err, &journalErr) {
						t.Fatalf("%s error = %v, want *JournalError", what, err)
					}
					if journalErr.OperationID != created.OperationID || journalErr.VerifiedSeq != tt.wantVerified {
						t.Fatalf("%s error = %+v, want operation %s verified through %d", what, journalErr, created.OperationID, tt.wantVerified)
					}
					if !strings.Contains(err.Error(), created.OperationID) || !strings.Contains(err.Error(), tt.wantFile) {
						t.Fatalf("%s error = %q, want the operation and %q named", what, err, tt.wantFile)
					}
				}
				now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
				for range 2 {
					report, err := store.ReconcileBoot(now, "boot-1", nil)
					if err != nil || len(report.Obstructed) != 1 {
						t.Fatalf("ReconcileBoot() = %+v, %v, want the obstruction reported and no failure", report, err)
					}
					requireJournalError("ReconcileBoot() obstruction", report.Obstructed[0])
				}
				_, err := store.Read(created.OperationID)
				requireJournalError("Read()", err)
				_, err = store.List()
				requireJournalError("List()", err)
				_, err = store.Update(created.OperationID, "after", "phase", func(record OperationRecord) (OperationRecord, error) {
					record.Phase = "run"
					return record, nil
				})
				requireJournalError("Update()", err)
				_, err = store.AddPreExecMutationMarker(created.OperationID, PreExecMutationMarker{
					MarkerID: "marker", Tool: "kubeadm", ArgvDigest: "sha256:" + strings.Repeat("a", 64), MarkedAt: now,
				})
				requireJournalError("AddPreExecMutationMarker()", err)

				if after := readTree(t, dir); !reflect.DeepEqual(before, after) {
					t.Fatalf("an obstructed journal changed:\nbefore %v\nafter  %v", keys(before), keys(after))
				}
			})
		}
	}
}

// A writer that finishes the operation while boot reconciliation waits for the
// lock must be seen: the class recorded by a reconcile event is the class of
// the head that event was appended to.
func TestReconcileBootClassifiesTheHeadItUpdates(t *testing.T) {
	store := testStore(t)
	created := mustCreate(t, store, "op-reconcile-race")
	dir := filepath.Join(store.Root, created.OperationID)

	held := make(chan struct{})
	release := make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		_, err := withOperationLock(dir, false, func() (OperationRecord, error) {
			close(held)
			<-release
			head, err := store.readHead(dir)
			if err != nil {
				return OperationRecord{}, err
			}
			// The writer's marker moves the head from ambiguous to post-mutation.
			return store.appendLocked(dir, head, "marker", "pre-exec-mutation", func(record OperationRecord) (OperationRecord, error) {
				record.ExternalMutationStarted = true
				return record, nil
			})
		})
		writerDone <- err
	}()
	<-held

	type result struct {
		report ReconcileReport
		err    error
	}
	reconciled := make(chan result, 1)
	go func() {
		report, err := store.ReconcileBoot(time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC), "boot-1", nil)
		reconciled <- result{report, err}
	}()
	// Give reconciliation time to read the head before the writer changes it.
	// The assertions below hold whichever side runs first.
	time.Sleep(50 * time.Millisecond)
	close(release)
	if err := <-writerDone; err != nil {
		t.Fatalf("writer error = %v", err)
	}
	got := <-reconciled
	if got.err != nil {
		t.Fatalf("ReconcileBoot() error = %v", got.err)
	}

	events, err := readJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, event := range events {
		if event.EventType != "boot-reconcile" {
			continue
		}
		want := "boot-reconcile-" + ClassifyStale(events[i-1].Record)
		if event.EventID != want {
			t.Fatalf("event %d is %q but the head it updated classifies as %q", event.Sequence, event.EventID, want)
		}
	}
	final := events[len(events)-1].Record
	if got.report.Operations[0].StaleClass != StalePostMutation || final.Interruption != StalePostMutation {
		t.Fatalf("report %+v, interruption %q; want the writer's post-mutation head classified", got.report.Operations, final.Interruption)
	}
}

func TestStoreWritesSequenceOnlyJournalNames(t *testing.T) {
	store := testStore(t)
	created := mustCreate(t, store, "op-names")
	if _, err := store.Update(created.OperationID, "phase", "phase", func(record OperationRecord) (OperationRecord, error) {
		record.Phase = "prepare"
		record.PhaseIndex = 1
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(store.Root, created.OperationID, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	want := []string{"00000000000000000001.json", "00000000000000000002.json"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("journal files = %v, want %v", names, want)
	}
}

// Two writers that reach the same sequence with different event IDs must not
// both publish: readers refuse two files for one sequence.
func TestStoreRefusesSecondEventForClaimedSequence(t *testing.T) {
	next := func(store Store, id string) JournalEvent {
		created := mustCreate(t, store, "op-"+id)
		head := created
		head.Phase = "prepare"
		head.PhaseIndex = 1
		head.RecordRevision = 2
		head.LatestJournalSeq = 2
		head.UpdatedAt = created.UpdatedAt.Add(time.Second)
		return JournalEvent{APIVersion: APIVersion, Kind: EventKind, Sequence: 2, EventID: id, EventType: "phase", Record: head, CreatedAt: head.UpdatedAt}
	}

	t.Run("racing writers", func(t *testing.T) {
		store := testStore(t)
		first := next(store, "race")
		dir := filepath.Join(store.Root, first.Record.OperationID)
		second := first
		second.EventID = "other"

		errs := make(chan error, 2)
		start := make(chan struct{})
		for _, event := range []JournalEvent{first, second} {
			go func() {
				<-start
				errs <- store.writeEventAndSnapshot(dir, event)
			}()
		}
		close(start)
		failures := 0
		for range 2 {
			if err := <-errs; err != nil {
				failures++
			}
		}
		if failures != 1 {
			t.Fatalf("%d of 2 racing writers failed, want exactly 1", failures)
		}
		if _, err := store.Read(first.Record.OperationID); err != nil {
			t.Fatalf("Read() after the race = %v, want one valid chain", err)
		}
	})

	t.Run("differently named occupant", func(t *testing.T) {
		store := testStore(t)
		event := next(store, "new")
		dir := filepath.Join(store.Root, event.Record.OperationID)
		occupant := event
		occupant.EventID = "shipped"
		data, err := marshalEnvelope(RecordTypeJournal, occupant)
		if err != nil {
			t.Fatal(err)
		}
		// Shipped names, and any other name, claim the sequence by content.
		writeFile(t, filepath.Join(dir, "journal", "00000000000000000002.shipped.json"), string(data))
		before := readTree(t, dir)

		err = store.writeEventAndSnapshot(dir, event)
		if err == nil || !strings.Contains(err.Error(), "00000000000000000002.shipped.json") {
			t.Fatalf("writeEventAndSnapshot() error = %v, want the occupant named", err)
		}
		if after := readTree(t, dir); !reflect.DeepEqual(before, after) {
			t.Fatalf("a refused append changed the journal: %v -> %v", keys(before), keys(after))
		}
	})

	t.Run("occupant named for another sequence", func(t *testing.T) {
		store := testStore(t)
		event := next(store, "new")
		dir := filepath.Join(store.Root, event.Record.OperationID)
		data, err := marshalEnvelope(RecordTypeJournal, event)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "journal", "00000000000000000009.elsewhere.json"), string(data))

		if err := store.writeEventAndSnapshot(dir, event); err == nil {
			t.Fatal("append succeeded although a file's content claims the sequence")
		}
	})
}

// Identity comes from the event's content: a file named for another sequence
// takes the sequence it claims, and the chain reads as if it were named for it.
func TestStoreJudgesJournalFilesByContent(t *testing.T) {
	store := testStore(t)
	created := mustCreate(t, store, "op-content")
	updated, err := store.Update(created.OperationID, "phase", "phase", func(record OperationRecord) (OperationRecord, error) {
		record.Phase = "prepare"
		record.PhaseIndex = 1
		return record, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	journalDir := filepath.Join(store.Root, created.OperationID, "journal")
	if err := os.Rename(filepath.Join(journalDir, journalFileName(2)), filepath.Join(journalDir, "00000000000000000007.misnamed.json")); err != nil {
		t.Fatal(err)
	}

	read, err := store.Read(created.OperationID)
	if err != nil || read.LatestJournalSeq != updated.LatestJournalSeq {
		t.Fatalf("Read() = %+v, %v; want the head by content sequence", read, err)
	}
}

func keys(tree map[string]string) []string {
	names := make([]string, 0, len(tree))
	for name := range tree {
		names = append(names, name)
	}
	return names
}

// The node's journal also holds the entry that boot reconciliation of the
// failed upgrade wrote beside sequence 7.
func TestStoreLeavesForkedShippedJournalUntouched(t *testing.T) {
	store := testStore(t)
	copySeptemberJournal(t, store)
	dir := filepath.Join(store.Root, septemberOperationID)
	fork := "00000000000000000007.boot-reconcile-stale-ambiguous.json"
	data, err := os.ReadFile(filepath.Join("testdata", "september-fork", fork))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "journal", fork), string(data))
	before := readTree(t, dir)

	for range 2 {
		report, err := store.ReconcileBoot(time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC), "boot-1", nil)
		if err != nil {
			t.Fatalf("ReconcileBoot() = %v, want the obstructed operation skipped", err)
		}
		if len(report.Obstructed) != 1 || report.Obstructed[0].VerifiedSeq != 6 || !strings.Contains(report.Obstructed[0].Error(), fork) {
			t.Fatalf("ReconcileBoot() obstructed = %v, want the conflict at sequence 7 named", report.Obstructed)
		}
	}
	inventory, err := store.Inventory()
	if err != nil || len(inventory.Records) != 0 || len(inventory.Obstructed) != 1 || inventory.Obstructed[0].OperationID != septemberOperationID {
		t.Fatalf("Inventory() = %+v, %v, want the operation reported as obstructed", inventory, err)
	}
	var journalErr *JournalError
	if _, err := store.List(); !errors.As(err, &journalErr) {
		t.Fatalf("List() error = %v, want *JournalError", err)
	}
	if _, err := store.Read(septemberOperationID); err == nil {
		t.Fatal("Read() accepted a journal with two entries for sequence 7")
	}
	if after := readTree(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatalf("journal changed: %v -> %v", keys(before), keys(after))
	}
}

// A lock-free reader can list sequence 3 before sequence 2 while an append is
// in flight. A wrong implementation reports that gap as an obstruction on the
// first read; the journal is healthy once the append settles.
func TestReadersReportObstructionOnlyAfterLockedReread(t *testing.T) {
	store := testStore(t)
	created := mustCreate(t, store, "op-transient")
	for i, phase := range []string{"prepare", "run"} {
		if _, err := store.Update(created.OperationID, phase, "phase", func(record OperationRecord) (OperationRecord, error) {
			record.Phase = phase
			record.PhaseIndex = i + 1
			return record, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	journalDir := filepath.Join(store.Root, created.OperationID, "journal")
	second := filepath.Join(journalDir, journalFileName(2))
	hidden := filepath.Join(store.Root, "hidden-seq-2")
	hide := func() {
		t.Helper()
		if err := os.Rename(second, hidden); err != nil {
			t.Fatal(err)
		}
	}
	heal := func() {
		t.Helper()
		if err := os.Rename(hidden, second); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { beforeSettledReread = nil })

	hide()
	beforeSettledReread = heal
	record, err := store.Read(created.OperationID)
	if err != nil || record.Phase != "run" {
		t.Fatalf("Read() = %+v, %v, want the settled journal", record, err)
	}

	hide()
	beforeSettledReread = heal
	inventory, err := store.Inventory()
	if err != nil || len(inventory.Obstructed) != 0 || len(inventory.Records) != 1 {
		t.Fatalf("Inventory() = %+v, %v, want the operation readable", inventory, err)
	}

	hide()
	beforeSettledReread = heal
	if events, err := store.EventsAfter(created.OperationID, 0); err != nil || len(events) != 3 {
		t.Fatalf("EventsAfter() = %d events, %v, want 3", len(events), err)
	}

	hide()
	beforeSettledReread = nil
	_, err = store.Read(created.OperationID)
	var journalErr *JournalError
	if !errors.As(err, &journalErr) || journalErr.VerifiedSeq != 1 {
		t.Fatalf("Read() = %v, want the obstruction when the locked re-read fails too", err)
	}
}

// fileStates lists every path under root with its mode and modification time,
// so a test sees a created file, a chmod or a touched directory.
func fileStates(t *testing.T, root string) map[string]string {
	t.Helper()
	states := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		states[path] = fmt.Sprintf("%v %d", info.Mode(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return states
}

// Reading an obstructed journal must not create the lock file, change a mode or
// touch a timestamp, because the repair runbook reads a state volume mounted
// read-only. A wrong implementation settles the read under the writers' lock,
// which creates .lock and chmods the operation directory.
func TestReadersNeverWriteObstructedJournal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		keepLock bool
		readOnly bool
	}{
		{name: "existing lock", keepLock: true},
		{name: "no lock"},
		{name: "no lock on read-only directory", readOnly: true},
		{name: "existing lock on read-only directory", keepLock: true, readOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := testStore(t)
			created := mustCreate(t, store, "op-obstructed")
			for i, phase := range []string{"prepare", "run"} {
				if _, err := store.Update(created.OperationID, phase, "phase", func(record OperationRecord) (OperationRecord, error) {
					record.Phase = phase
					record.PhaseIndex = i + 1
					return record, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			dir := filepath.Join(store.Root, created.OperationID)
			if err := os.Remove(filepath.Join(dir, "journal", journalFileName(2))); err != nil {
				t.Fatal(err)
			}
			if !tc.keepLock {
				if err := os.Remove(filepath.Join(dir, ".lock")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.readOnly {
				var dirs []string
				if err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
					if err == nil && entry.IsDir() {
						dirs = append(dirs, path)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				for i := len(dirs) - 1; i >= 0; i-- {
					if err := os.Chmod(dirs[i], 0o500); err != nil {
						t.Fatal(err)
					}
				}
				t.Cleanup(func() {
					for _, path := range dirs {
						_ = os.Chmod(path, 0o700)
					}
				})
			}
			before := fileStates(t, dir)

			var journalErr *JournalError
			if _, err := store.Read(created.OperationID); !errors.As(err, &journalErr) {
				t.Fatalf("Read() error = %v, want *JournalError", err)
			}
			if _, err := store.List(); !errors.As(err, &journalErr) {
				t.Fatalf("List() error = %v, want *JournalError", err)
			}
			if _, err := store.EventsAfter(created.OperationID, 0); !errors.As(err, &journalErr) {
				t.Fatalf("EventsAfter() error = %v, want *JournalError", err)
			}
			inventory, err := store.Inventory()
			if err != nil || len(inventory.Obstructed) != 1 {
				t.Fatalf("Inventory() = %+v, %v, want the operation obstructed", inventory, err)
			}

			if after := fileStates(t, dir); !reflect.DeepEqual(before, after) {
				t.Fatalf("reads changed the operation directory:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

// With no lock file to wait on, the second read still heals a gap that closes
// between the reads.
func TestReadersSettleTransientGapWithoutLock(t *testing.T) {
	store := testStore(t)
	created := mustCreate(t, store, "op-no-lock")
	if _, err := store.Update(created.OperationID, "prepare", "phase", func(record OperationRecord) (OperationRecord, error) {
		record.Phase = "prepare"
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(store.Root, created.OperationID)
	if err := os.Remove(filepath.Join(dir, ".lock")); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(dir, "journal", journalFileName(1))
	hidden := filepath.Join(store.Root, "hidden-seq-1")
	if err := os.Rename(first, hidden); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { beforeSettledReread = nil })
	beforeSettledReread = func() {
		if err := os.Rename(hidden, first); err != nil {
			t.Error(err)
		}
	}

	record, err := store.Read(created.OperationID)
	if err != nil || record.Phase != "prepare" {
		t.Fatalf("Read() = %+v, %v, want the settled journal", record, err)
	}
}
