package operation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/katl-dev/katl/internal/installer/disk"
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
	// RepairAlready is the status of an operation that an earlier apply
	// repaired, in a plan and in an apply result alike.
	RepairAlready = "already-repaired"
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
	// for a journal obstruction that is anything else, and RepairAlready for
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
	// RepairAlready when an earlier call had.
	Status       string
	Evidence     string
	Spurious     string
	SnapshotPath string
}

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

// evidenceDir is where the repair of one spurious entry is saved. The directory
// is keyed by the operation and the entry's content hash, so a journal that
// forks again after a repair, with a different entry, is repaired again and
// keeps both copies. It lies beside the operation store, not in it, so the
// store never enumerates it as an operation.
func (r journalRepair) evidenceDir(operationID string, spuriousSHA256 string) string {
	return filepath.Join(r.evidenceRoot(), evidencePrefix+operationID+"-"+spuriousSHA256[:12])
}

func (r journalRepair) evidenceRoot() string {
	return filepath.Join(r.stateDir(), "recovery-backups")
}

const evidencePrefix = "journal-fork-"

// savedEvidence is a repair that was preserved, with the directory holding it.
type savedEvidence struct {
	repairEvidence
	dir string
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
		entry, ok, err := r.classify(node, id, dir)
		if err != nil {
			return JournalRepairPlan{}, err
		}
		if ok {
			plan.Operations = append(plan.Operations, entry)
		}
	}
	return plan, nil
}

// classify reports an operation whose journal is not a plain healthy chain.
// Unreadable evidence of a healthy journal is an error, as it is for apply.
func (r journalRepair) classify(node RepairNode, id string, dir string) (JournalRepairEntry, bool, error) {
	_, readErr := readJournal(dir)
	if readErr == nil {
		saved, err := r.readEvidence(id)
		if err != nil {
			return JournalRepairEntry{}, false, fmt.Errorf("operation %s: read saved repair evidence: %w", id, err)
		}
		if len(saved) == 0 {
			return JournalRepairEntry{}, false, nil
		}
		return JournalRepairEntry{OperationID: id, Status: RepairAlready}, true, nil
	}
	fork, err := checkFork(node, id, dir, readErr)
	if err != nil {
		refused := JournalRepairEntry{OperationID: id, Status: RepairRefused, Cause: err.Error()}
		var journalErr *JournalError
		if errors.As(readErr, &journalErr) {
			refused.Files = journalErr.Files
		}
		return refused, true, nil
	}
	return JournalRepairEntry{
		OperationID: id,
		Status:      RepairFork,
		Sequence:    fork.sequence,
		Original:    fork.original.name,
		Spurious:    fork.spurious.name,
	}, true, nil
}

// checkFork finds the known fork in the unreadable journal of an operation and
// checks it belongs to node. Its error is the one refusal message plan and
// apply both show; it states the obstruction once, without the journal's own
// wording of it.
func checkFork(node RepairNode, id string, dir string, readErr error) (journalFork, error) {
	fork, err := findFork(id, dir)
	if err == nil {
		err = checkExpectedMachine(node, fork.events)
	}
	if err != nil {
		if errors.Is(err, errNoSingleFork) {
			// The fork search says nothing of the obstruction it did not find.
			err = fmt.Errorf("%w; the journal is obstructed at %s", err, briefCause(readErr))
		}
		return journalFork{}, fmt.Errorf("not the known fork: %w", err)
	}
	return fork, nil
}

// briefCause is a journal error without the operation ID and the "incomplete"
// preamble that every message of the operation repeats.
func briefCause(err error) string {
	var journalErr *JournalError
	if errors.As(err, &journalErr) {
		return fmt.Sprintf("sequence %d: %v", journalErr.VerifiedSeq+1, journalErr.Cause)
	}
	return err.Error()
}

var errNoSingleFork = errors.New("want exactly one sequence claimed by exactly two files")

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
		return journalFork{}, fmt.Errorf("%w: found %d sequences claimed more than once", errNoSingleFork, len(contested))
	}
	seq := contested[0]
	pair := claims[seq]
	sort.Slice(pair, func(i, j int) bool { return pair[i].name < pair[j].name })
	if seq < 2 {
		return journalFork{}, fmt.Errorf("sequence %d has no predecessor (%s, %s)", seq, pair[0].name, pair[1].name)
	}

	var forks []journalFork
	var causes []forkCause
	for i, candidate := range pair {
		rest := journalScan{}
		for _, published := range scan.events {
			if published.name != candidate.name {
				rest.events = append(rest.events, published)
			}
		}
		events, err := verifyChain(operationID, rest)
		if err != nil {
			causes = append(causes, forkCause{candidate.name, "leaves a journal obstructed at " + briefCause(err)})
			continue
		}
		if err := verifyReconcileEntry(candidate.event, events[seq-2].Record); err != nil {
			causes = append(causes, forkCause{candidate.name, fmt.Sprintf("is not the reconciliation: %v", err)})
			continue
		}
		if last := events[len(events)-1].Record; !last.Terminal || last.Result != ResultSucceeded {
			causes = append(causes, forkCause{candidate.name, fmt.Sprintf("leaves a journal that ends at sequence %d, not in terminal success", len(events))})
			continue
		}
		forks = append(forks, journalFork{sequence: seq, original: pair[1-i], spurious: candidate, events: events})
	}
	if len(forks) != 1 {
		return journalFork{}, fmt.Errorf("sequence %d is claimed by %s and %s, and removing neither gives a healthy chain ending in success: %s", seq, pair[0].name, pair[1].name, joinCauses(causes))
	}
	return forks[0], nil
}

// forkCause is why removing one of the two entries does not give the known
// fork.
type forkCause struct{ entry, reason string }

// joinCauses states a reason once when both entries fail for it.
func joinCauses(causes []forkCause) string {
	if len(causes) == 0 {
		return "removing either would do, so neither is the stale entry"
	}
	if len(causes) == 2 && causes[0].reason == causes[1].reason {
		return "removing either " + causes[0].reason
	}
	parts := make([]string, len(causes))
	for i, cause := range causes {
		parts[i] = fmt.Sprintf("removing %s %s", cause.entry, cause.reason)
	}
	return strings.Join(parts, "; ")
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
		return JournalRepairResult{}, r.lockError(err)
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

// readWriteAdvice tells what to do when the state volume is read-only.
// mount -o remount,rw is not enough: a volume mounted with noload stays
// without journal replay when it is remounted, so the volume is mounted again.
// The advice names the device mounted now, which on an encrypted node is the
// mapping that unlocked the state partition and not the partition itself.
func readWriteAdvice(mount string) string {
	output, err := exec.Command("findmnt", "--noheadings", "--output", "SOURCE", "--mountpoint", mount).Output()
	device, note := strings.TrimSpace(string(output)), ""
	if err != nil || device == "" {
		device = "DEVICE"
		note = fmt.Sprintf(", where DEVICE is %s if the state volume is encrypted and /dev/disk/by-partlabel/%s if it is not", disk.StateMappingPath, disk.GPTLabelState)
	}
	return fmt.Sprintf("unmount the volume and mount it read-write again so that its journal replays (cd /; umount %s; mount %s %s%s)", mount, device, mount, note)
}

// lockError explains the failure to take the lock that apply takes first. The
// lock file is created on demand, so a read-only state volume fails there,
// before any check, and apply may leave an empty .mutation.lock behind.
func (r journalRepair) lockError(err error) error {
	if errors.Is(err, syscall.EROFS) {
		return fmt.Errorf("the state volume at %s is mounted read-only; %s, then run --apply again: %w", r.stateMount, readWriteAdvice(r.stateMount), err)
	}
	return err
}

func (r journalRepair) applyLocked(store Store, node RepairNode, dir string, result *JournalRepairResult) error {
	id := result.OperationID

	events, readErr := readJournal(dir)
	if readErr == nil {
		return r.finish(store, node, dir, events, result)
	}

	fork, err := checkFork(node, id, dir, readErr)
	if err != nil {
		return fmt.Errorf("refusing to repair %s: %w", id, err)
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
	evidenceDir := r.evidenceDir(id, evidence.SpuriousSHA256)
	result.Evidence = evidenceDir
	if err := r.preserve(dir, evidenceDir, evidence); err != nil {
		return err
	}
	if err := r.injectFault("after-preserve"); err != nil {
		return err
	}

	removed := filepath.Join(evidenceDir, "removed")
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
// forked, and rebuilds the projection when it does not match the journal. The
// operation may have been repaired more than once; every saved entry must be
// intact and the newest names the repair reported.
func (r journalRepair) finish(store Store, node RepairNode, dir string, events []JournalEvent, result *JournalRepairResult) error {
	saved, err := r.readEvidence(result.OperationID)
	if err == nil && len(saved) == 0 {
		err = errors.New("no repair evidence")
	}
	if err != nil {
		return fmt.Errorf("operation %s has no known fork to repair and no saved repair evidence: %w", result.OperationID, err)
	}
	for _, evidence := range saved {
		moved, err := os.ReadFile(filepath.Join(evidence.dir, "removed", evidence.Spurious))
		if err != nil || sha256Hex(moved) != evidence.SpuriousSHA256 {
			return fmt.Errorf("repair evidence %s does not hold the removed entry %s intact", evidence.dir, evidence.Spurious)
		}
	}
	newest := saved[len(saved)-1]
	result.Spurious = newest.Spurious
	result.Evidence = newest.dir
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
		result.Status = RepairAlready
	}
	return nil
}

// preserve saves a copy of the operation's record and journal, with both
// entries, before anything changes. The evidence directory appears complete or
// not at all: it is built beside its final name and renamed into place, so an
// existing one is trusted once it names the same entry.
func (r journalRepair) preserve(dir string, final string, evidence repairEvidence) error {
	if _, err := os.Stat(final); err == nil {
		saved, err := readEvidenceDir(final, evidence.OperationID)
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

// readEvidence returns the saved repairs of an operation, oldest first.
func (r journalRepair) readEvidence(operationID string) ([]savedEvidence, error) {
	entries, err := os.ReadDir(r.evidenceRoot())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var saved []savedEvidence
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !strings.HasPrefix(name, evidencePrefix+operationID+"-") || strings.HasSuffix(name, ".partial") {
			continue
		}
		evidence, err := readEvidenceDir(filepath.Join(r.evidenceRoot(), name), operationID)
		if errors.Is(err, errOtherOperation) {
			continue // an operation whose ID extends this one
		}
		if err != nil {
			return nil, err
		}
		saved = append(saved, evidence)
	}
	sort.Slice(saved, func(i, j int) bool { return saved[i].PreservedAt.Before(saved[j].PreservedAt) })
	return saved, nil
}

var errOtherOperation = errors.New("evidence of another operation")

func readEvidenceDir(dir string, operationID string) (savedEvidence, error) {
	data, err := os.ReadFile(filepath.Join(dir, "repair.json"))
	if err != nil {
		return savedEvidence{}, err
	}
	var evidence repairEvidence
	if err := json.Unmarshal(data, &evidence); err != nil {
		return savedEvidence{}, fmt.Errorf("decode repair evidence %s: %w", dir, err)
	}
	if evidence.OperationID != operationID {
		return savedEvidence{}, fmt.Errorf("%w: %s names operation %q", errOtherOperation, dir, evidence.OperationID)
	}
	return savedEvidence{repairEvidence: evidence, dir: dir}, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
