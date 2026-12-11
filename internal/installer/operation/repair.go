package operation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/nodeidentity"
)

// The one journal fork that shipped writers left on nodes: the boot
// reconciliation of an upgrade trial could not read a journal whose sequence 7
// the current transition rules refuse, so it appended its stale-ambiguous
// classification under sequence 7 beside the original entry. See
// reconcileOperation.
const (
	forkEventType = "boot-reconcile"
	forkEventID   = "boot-reconcile-" + StaleAmbiguous
)

const (
	RepairFork     = "fork"
	RepairRefused  = "refused"
	RepairRepaired = "repaired"
)

// RepairNode is the node the state volume belongs to.
type RepairNode struct {
	Name      string
	MachineID string
}

// JournalRepairEntry describes one operation of a node's state volume.
type JournalRepairEntry struct {
	OperationID string
	// Status is RepairFork for a known fork that apply accepts, RepairRefused
	// for a journal obstruction that is anything else, and RepairRepaired for
	// an operation with saved repair evidence.
	Status   string
	Sequence int
	// Original and Spurious name the two journal files that claim Sequence.
	Original string
	Spurious string
	// Cause explains a refusal.
	Cause string
	// Files are the journal files a refusal concerns.
	Files []string
}

type JournalRepairPlan struct {
	Node       RepairNode
	Operations []JournalRepairEntry
}

type JournalRepairResult struct {
	Node        RepairNode
	OperationID string
	// Status is RepairRepaired when this call finished the repair and
	// "already-repaired" when an earlier call had.
	Status       string
	Evidence     string
	Spurious     string
	SnapshotPath string
}

const repairAlready = "already-repaired"

// PlanJournalRepair reports the operations on the state volume mounted at
// stateMount whose journals carry the known fork. It writes nothing and takes
// no lock, so the volume may be mounted read-only.
func PlanJournalRepair(stateMount string) (JournalRepairPlan, error) {
	return journalRepair{stateMount: stateMount}.plan()
}

// ApplyJournalRepair removes the known fork's spurious entry from one
// operation's journal and rebuilds the operation's record. The installed
// agent must be offline.
func ApplyJournalRepair(stateMount string, operationID string) (JournalRepairResult, error) {
	return journalRepair{stateMount: stateMount}.apply(operationID)
}

type journalRepair struct {
	stateMount string
	// fault, set by tests, is called at each durable step and may fail it.
	fault func(point string) error
}

type journalFork struct {
	sequence int
	original publishedEvent
	spurious publishedEvent
	events   []JournalEvent
}

// repairEvidence is what apply preserves before it changes the journal, and
// what a later apply recognises as the repair it must finish.
type repairEvidence struct {
	OperationID    string    `json:"operationID"`
	Sequence       int       `json:"sequence"`
	Original       string    `json:"original"`
	Spurious       string    `json:"spurious"`
	SpuriousSHA256 string    `json:"spuriousSHA256"`
	PreservedAt    time.Time `json:"preservedAt"`
}

func (r journalRepair) stateDir() string { return filepath.Join(r.stateMount, "lib/katl") }

func (r journalRepair) store() Store { return Store{Root: filepath.Join(r.stateDir(), "operations")} }

// evidenceDir lies beside the operation store, not in it, so the store never
// enumerates it as an operation.
func (r journalRepair) evidenceDir(operationID string) string {
	return filepath.Join(r.stateDir(), "recovery-backups", "journal-fork-"+operationID)
}

func (r journalRepair) injectFault(point string) error {
	if r.fault == nil {
		return nil
	}
	return r.fault(point)
}

func (r journalRepair) identity() (RepairNode, error) {
	identityDir := filepath.Join(r.stateDir(), "identity")
	enrollment, err := nodeidentity.ReadEnrollmentFile(filepath.Join(identityDir, "enrollment.json"))
	if err != nil {
		return RepairNode{}, fmt.Errorf("verify node identity on %s: %w", r.stateMount, err)
	}
	machineID, err := nodeidentity.ReadMachineIDFile(filepath.Join(identityDir, "machine-id"))
	if err != nil {
		return RepairNode{}, fmt.Errorf("verify node identity on %s: %w", r.stateMount, err)
	}
	if machineID != enrollment.MachineID {
		return RepairNode{}, fmt.Errorf("verify node identity on %s: machine-id %s does not match enrollment machine ID %s", r.stateMount, machineID, enrollment.MachineID)
	}
	return RepairNode{Name: enrollment.InventoryNodeName, MachineID: machineID}, nil
}

func (r journalRepair) plan() (JournalRepairPlan, error) {
	node, err := r.identity()
	if err != nil {
		return JournalRepairPlan{}, err
	}
	store := r.store()
	ids, err := store.OperationIDs()
	if err != nil {
		return JournalRepairPlan{}, err
	}
	plan := JournalRepairPlan{Node: node}
	for _, id := range ids {
		dir, err := store.operationDir(id)
		if err != nil {
			return JournalRepairPlan{}, err
		}
		entry, ok := r.classify(node, id, dir)
		if ok {
			plan.Operations = append(plan.Operations, entry)
		}
	}
	return plan, nil
}

// classify reports an operation whose journal is not a plain healthy chain.
func (r journalRepair) classify(node RepairNode, id string, dir string) (JournalRepairEntry, bool) {
	_, readErr := readJournal(dir)
	if readErr == nil {
		if _, err := r.readEvidence(id); err != nil {
			return JournalRepairEntry{}, false
		}
		return JournalRepairEntry{OperationID: id, Status: RepairRepaired}, true
	}
	refused := JournalRepairEntry{OperationID: id, Status: RepairRefused, Cause: readErr.Error()}
	var journalErr *JournalError
	if errors.As(readErr, &journalErr) {
		refused.Files = journalErr.Files
	}
	fork, err := findFork(id, dir)
	if err == nil {
		err = checkExpectedMachine(node, fork.events)
	}
	if err != nil {
		refused.Cause = fmt.Sprintf("%v: not the known fork: %v", readErr, err)
		return refused, true
	}
	return JournalRepairEntry{
		OperationID: id,
		Status:      RepairFork,
		Sequence:    fork.sequence,
		Original:    fork.original.name,
		Spurious:    fork.spurious.name,
	}, true
}

// findFork accepts only the known fork: exactly one sequence claimed by two
// files, one of which is the boot reconciliation entry derived from the common
// predecessor, such that omitting it leaves one complete chain through
// terminal success.
func findFork(operationID string, dir string) (journalFork, error) {
	scan, err := scanJournal(filepath.Join(dir, "journal"))
	if err != nil {
		return journalFork{}, err
	}
	if len(scan.undecodable) > 0 {
		sort.Slice(scan.undecodable, func(i, j int) bool { return scan.undecodable[i].name < scan.undecodable[j].name })
		return journalFork{}, fmt.Errorf("journal file %s is undecodable: %v", scan.undecodable[0].name, scan.undecodable[0].cause)
	}
	claims := map[int][]publishedEvent{}
	for _, published := range scan.events {
		claims[published.event.Sequence] = append(claims[published.event.Sequence], published)
	}
	var contested []int
	for seq, published := range claims {
		if len(published) > 1 {
			contested = append(contested, seq)
		}
	}
	if len(contested) != 1 || len(claims[contested[0]]) != 2 {
		return journalFork{}, fmt.Errorf("want exactly one sequence claimed by exactly two files, found %d sequences claimed more than once", len(contested))
	}
	seq := contested[0]
	pair := claims[seq]
	sort.Slice(pair, func(i, j int) bool { return pair[i].name < pair[j].name })
	if seq < 2 {
		return journalFork{}, fmt.Errorf("sequence %d has no predecessor (%s, %s)", seq, pair[0].name, pair[1].name)
	}

	var forks []journalFork
	var causes []string
	for i, candidate := range pair {
		rest := journalScan{}
		for _, published := range scan.events {
			if published.name != candidate.name {
				rest.events = append(rest.events, published)
			}
		}
		events, err := verifyChain(operationID, rest)
		if err != nil {
			causes = append(causes, fmt.Sprintf("without %s: %v", candidate.name, err))
			continue
		}
		if err := verifyReconcileEntry(candidate.event, events[seq-2].Record); err != nil {
			causes = append(causes, fmt.Sprintf("%s: %v", candidate.name, err))
			continue
		}
		if last := events[len(events)-1].Record; !last.Terminal || last.Result != ResultSucceeded {
			causes = append(causes, fmt.Sprintf("without %s the journal ends at sequence %d, not in terminal success", candidate.name, len(events)))
			continue
		}
		forks = append(forks, journalFork{sequence: seq, original: pair[1-i], spurious: candidate, events: events})
	}
	if len(forks) != 1 {
		return journalFork{}, fmt.Errorf("sequence %d is claimed by %s and %s, and neither is a single stale-ambiguous reconciliation of the other's predecessor (%s)", seq, pair[0].name, pair[1].name, strings.Join(causes, "; "))
	}
	return forks[0], nil
}

// verifyReconcileEntry checks that entry is exactly what ReconcileBoot appends
// for a stale-ambiguous head, derived from the head predecessor.
func verifyReconcileEntry(entry JournalEvent, predecessor OperationRecord) error {
	if entry.EventType != forkEventType || entry.EventID != forkEventID {
		return fmt.Errorf("event %s/%s is not %s/%s", entry.EventType, entry.EventID, forkEventType, forkEventID)
	}
	if class := ClassifyStale(predecessor); class != StaleAmbiguous {
		return fmt.Errorf("predecessor classifies as %s, not %s", class, StaleAmbiguous)
	}
	expected := reconcileStaleRecord(cloneRecord(predecessor), StaleAmbiguous, entry.CreatedAt)
	expected.RecordRevision = predecessor.RecordRevision + 1
	expected.LatestJournalSeq = predecessor.LatestJournalSeq + 1
	want, err := marshalJSON(expected)
	if err != nil {
		return err
	}
	got, err := marshalJSON(entry.Record)
	if err != nil {
		return err
	}
	if string(want) != string(got) {
		return fmt.Errorf("record differs from the reconciliation of its predecessor at sequence %d", predecessor.LatestJournalSeq)
	}
	return nil
}

func checkExpectedMachine(node RepairNode, events []JournalEvent) error {
	expected := events[0].Record.ExpectedMachineID
	if expected != node.MachineID {
		return fmt.Errorf("operation expects machine %q, this node is %s (%s)", expected, node.Name, node.MachineID)
	}
	return nil
}

func (r journalRepair) apply(operationID string) (JournalRepairResult, error) {
	store := r.store()
	dir, err := store.operationDir(operationID)
	if err != nil {
		return JournalRepairResult{}, err
	}
	// Both locks: the agent's mutation lock proves nothing else is mutating
	// the node, and the operation lock excludes every journal writer.
	mutation, err := store.AcquireMutationLock()
	if err != nil {
		return JournalRepairResult{}, err
	}
	defer mutation.Close()

	var result JournalRepairResult
	_, err = withOperationLock(dir, false, func() (OperationRecord, error) {
		node, err := r.identity()
		if err != nil {
			return OperationRecord{}, err
		}
		result = JournalRepairResult{Node: node, OperationID: operationID, SnapshotPath: filepath.Join(dir, "record.json")}
		return OperationRecord{}, r.applyLocked(store, node, dir, &result)
	})
	return result, err
}

func (r journalRepair) applyLocked(store Store, node RepairNode, dir string, result *JournalRepairResult) error {
	id := result.OperationID
	result.Evidence = r.evidenceDir(id)

	events, readErr := readJournal(dir)
	if readErr == nil {
		return r.finish(store, node, dir, events, result)
	}

	fork, err := findFork(id, dir)
	if err != nil {
		return fmt.Errorf("refusing to repair %s: %v: not the known fork: %w", dir, readErr, err)
	}
	if err := checkExpectedMachine(node, fork.events); err != nil {
		return fmt.Errorf("refusing to repair %s: %w", dir, err)
	}
	spuriousPath := filepath.Join(dir, "journal", fork.spurious.name)
	data, err := os.ReadFile(spuriousPath)
	if err != nil {
		return err
	}
	evidence := repairEvidence{
		OperationID:    id,
		Sequence:       fork.sequence,
		Original:       fork.original.name,
		Spurious:       fork.spurious.name,
		SpuriousSHA256: sha256Hex(data),
		PreservedAt:    time.Now().UTC(),
	}
	if err := r.preserve(dir, evidence); err != nil {
		return err
	}
	if err := r.injectFault("after-preserve"); err != nil {
		return err
	}

	removed := filepath.Join(r.evidenceDir(id), "removed")
	if err := ensureDirMode(removed, 0o700); err != nil {
		return err
	}
	if err := os.Rename(spuriousPath, filepath.Join(removed, fork.spurious.name)); err != nil {
		return fmt.Errorf("move spurious journal entry out of %s: %w", filepath.Dir(spuriousPath), err)
	}
	if err := errors.Join(fsyncDir(filepath.Dir(spuriousPath)), fsyncDir(removed), fsyncDir(filepath.Dir(removed))); err != nil {
		return err
	}
	if err := r.injectFault("after-move"); err != nil {
		return err
	}

	events, err = readJournal(dir)
	if err != nil {
		return fmt.Errorf("journal is still unreadable after the move: %w", err)
	}
	result.Status = RepairRepaired
	result.Spurious = fork.spurious.name
	return r.finish(store, node, dir, events, result)
}

// finish completes a repair whose journal is a healthy chain: it checks the
// saved evidence, which proves the chain was repaired rather than never
// forked, and rebuilds the projection when it does not match the journal.
func (r journalRepair) finish(store Store, node RepairNode, dir string, events []JournalEvent, result *JournalRepairResult) error {
	evidence, err := r.readEvidence(result.OperationID)
	if err != nil {
		return fmt.Errorf("operation %s has no known fork to repair and no saved repair evidence: %w", result.OperationID, err)
	}
	result.Spurious = evidence.Spurious
	moved, err := os.ReadFile(filepath.Join(r.evidenceDir(result.OperationID), "removed", evidence.Spurious))
	if err != nil || sha256Hex(moved) != evidence.SpuriousSHA256 {
		return fmt.Errorf("repair evidence %s does not hold the removed entry %s intact", r.evidenceDir(result.OperationID), evidence.Spurious)
	}
	if err := checkExpectedMachine(node, events); err != nil {
		return err
	}
	if last := events[len(events)-1].Record; !last.Terminal || last.Result != ResultSucceeded {
		return fmt.Errorf("repaired journal of %s does not end in terminal success", result.OperationID)
	}
	if _, err := readSnapshot(result.SnapshotPath, events); err != nil {
		if err := store.writeSnapshot(dir, events); err != nil {
			return err
		}
		result.Status = RepairRepaired
	}
	if result.Status == "" {
		result.Status = repairAlready
	}
	return nil
}

// preserve saves a copy of the operation's record and journal, with both
// entries, before anything changes. The evidence directory appears complete or
// not at all: it is built beside its final name and renamed into place, so an
// existing one is trusted once it names the same entry.
func (r journalRepair) preserve(dir string, evidence repairEvidence) error {
	final := r.evidenceDir(evidence.OperationID)
	if _, err := os.Stat(final); err == nil {
		saved, err := r.readEvidence(evidence.OperationID)
		if err != nil {
			return err
		}
		if saved.Original != evidence.Original || saved.Spurious != evidence.Spurious || saved.SpuriousSHA256 != evidence.SpuriousSHA256 || saved.Sequence != evidence.Sequence {
			return fmt.Errorf("saved repair evidence %s concerns %s, not the fork found at %s; inspect both before retrying", final, saved.Spurious, evidence.Spurious)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	partial := final + ".partial"
	if err := os.RemoveAll(partial); err != nil {
		return err
	}
	if err := copyOperationFiles(dir, filepath.Join(partial, "operation")); err != nil {
		return err
	}
	manifest, err := marshalJSON(evidence)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(partial, "repair.json"), manifest, 0o600); err != nil {
		return err
	}
	if err := os.Rename(partial, final); err != nil {
		return err
	}
	parent := filepath.Dir(final)
	return errors.Join(fsyncDir(parent), fsyncDir(filepath.Dir(parent)))
}

func copyOperationFiles(dir string, target string) error {
	if err := ensureDirMode(filepath.Join(target, "journal"), 0o700); err != nil {
		return err
	}
	names, err := os.ReadDir(filepath.Join(dir, "journal"))
	if err != nil {
		return err
	}
	files := []string{"record.json"}
	for _, entry := range names {
		if !entry.IsDir() {
			files = append(files, filepath.Join("journal", entry.Name()))
		}
	}
	for _, name := range files {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) && name == "record.json" {
			continue
		}
		if err != nil {
			return err
		}
		if err := writeFileAtomic(filepath.Join(target, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (r journalRepair) readEvidence(operationID string) (repairEvidence, error) {
	data, err := os.ReadFile(filepath.Join(r.evidenceDir(operationID), "repair.json"))
	if err != nil {
		return repairEvidence{}, err
	}
	var evidence repairEvidence
	if err := json.Unmarshal(data, &evidence); err != nil {
		return repairEvidence{}, fmt.Errorf("decode repair evidence for %s: %w", operationID, err)
	}
	if evidence.OperationID != operationID {
		return repairEvidence{}, fmt.Errorf("repair evidence at %s names operation %q", r.evidenceDir(operationID), evidence.OperationID)
	}
	return evidence, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
