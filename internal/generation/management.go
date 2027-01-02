package generation

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/persistedrecord"
)

type ManagedGeneration struct {
	Spec              GenerationSpec
	Status            GenerationStatus
	UnavailableReason string
	ProtectedBy       []string
	// Unreadable marks a published generation whose record cannot be read.
	// Only its ID is certain: Spec is whole when the spec alone was readable,
	// and otherwise names just the generation. Status is empty, which does not
	// mean that the generation was retired: its boot files are still there.
	Unreadable   bool
	specUnread   bool
	replaced     bool
	damagedEntry bool
	withheld     bool
}

// Inspect lists the effective boot selection and checks artifact presence
// without reading root images. An unreadable selection lists every generation
// with no boot role.
func (m *BootMover) Inspect() ([]ManagedGeneration, BootSelectionRecord, error) {
	var items []ManagedGeneration
	var selection BootSelectionRecord
	err := m.readWithAuthority(func(published BootSelectionRecord, running string, authority *bootMoveIntent) error {
		selection, _ = observeEffectiveBootSelection(m.root, published, running, authority, m.readEFI)
		var err error
		items, err = inspect(m.root, selection, false)
		return err
	})
	if unreadable := (*SelectionUnreadableError)(nil); errors.As(err, &unreadable) {
		err = withBootStateLock(m.root, func() error {
			var err error
			items, err = inspect(m.root, BootSelectionRecord{}, false)
			return err
		})
	}
	return items, selection, err
}

// readManagedGenerations returns every published generation. One whose record
// cannot be read is returned as Unreadable, so that it does not stop the others
// from being managed.
func readManagedGenerations(root string) ([]ManagedGeneration, error) {
	entries, err := os.ReadDir(rootedPathUnchecked(root, GenerationRecordsDir))
	if err != nil {
		return nil, err
	}
	var items []ManagedGeneration
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || !published(filepath.Join(rootedPathUnchecked(root, GenerationRecordsDir), entry.Name())) {
			continue
		}
		spec, status, err := ReadGeneration(root, entry.Name())
		if err != nil {
			items = append(items, unreadableGeneration(root, entry.Name(), err))
			continue
		}
		items = append(items, ManagedGeneration{Spec: spec, Status: status})
	}
	return items, nil
}

func unreadableGeneration(root, id string, cause error) ManagedGeneration {
	item := ManagedGeneration{Unreadable: true}
	spec, _, _, err := readGenerationMetadata(filepath.Join(rootedPathUnchecked(root, GenerationRecordsDir), id))
	if err != nil {
		item.specUnread = true
		spec = GenerationSpec{}
	}
	// A generation is its directory, so removal never follows the spec's ID.
	spec.GenerationID = id
	item.Spec = spec
	item.UnavailableReason = "record cannot be read: " + cause.Error()
	return item
}

// published reports whether dir holds a generation. WriteSplitRecords writes
// status.json last, and a legacy generation is its metadata.json alone. A
// directory with neither is still being staged, or was left by a writer that
// failed or was interrupted.
func published(dir string) bool {
	for _, name := range []string{"status.json", "metadata.json"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// DiscardUnpublished removes what a failed writer left of generation id. A
// published generation stays. The caller holds the node's mutation lock, which
// keeps another writer from staging the same directory.
func DiscardUnpublished(root, id string) error {
	dir, err := GenerationDir(root, id)
	if err != nil {
		return err
	}
	if published(dir) {
		return nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("discard unpublished generation %s: %w", id, err)
	}
	return nil
}

func inspect(root string, selection BootSelectionRecord, verifyRoot bool) ([]ManagedGeneration, error) {
	items, err := readManagedGenerations(root)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(items, func(a, b ManagedGeneration) int {
		if c := b.Spec.CreatedAt.Compare(a.Spec.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.Spec.GenerationID, a.Spec.GenerationID)
	})
	type slotArtifact struct{ uuid, digest string }
	acceptedArtifacts := map[slotArtifact]bool{}
	for _, item := range items {
		if verifyRoot && item.Status.UnavailableReason == "" && (item.Status.CommitState == CommitStateCommitted || item.Status.CommitState == CommitStateSuperseded) {
			acceptedArtifacts[slotArtifact{strings.ToLower(item.Spec.Root.PartitionUUID), strings.ToLower(item.Spec.Root.RuntimeArtifactSHA256)}] = true
		}
	}
	inUse, err := generationsInUse(root)
	if err != nil {
		return nil, err
	}
	check := bootabilityCheck{root: root}
	level := bootArtifacts
	if verifyRoot {
		level = bootFull
	}
	rollbackSlots := map[string]bool{}
	for i := range items {
		item := &items[i]
		id := item.Spec.GenerationID
		uuid := strings.ToLower(item.Spec.Root.PartitionUUID)
		if item.Unreadable {
			item.damagedEntry = true
		} else {
			result := check.check(item.Spec, item.Status, level)
			if err := manualBootEligibility(result, item.Status); err != nil {
				item.UnavailableReason = err.Error()
			}
			// A digest that matches another accepted generation shows this slot
			// was replaced. An unknown digest could indicate damage instead.
			item.damagedEntry = result.damagedEntry
			item.withheld = result.withheld
			item.replaced = result.state == bootUnavailable && acceptedArtifacts[slotArtifact{uuid, result.digest}]
			if result.state == bootIndeterminate {
				item.ProtectedBy = append(item.ProtectedBy, "bootability indeterminate")
			}
		}
		for _, p := range []struct{ id, reason string }{
			{selection.ActiveGenerationID, "active"},
			{selection.BootedGenerationID, "booted"},
			{selection.DefaultGenerationID, "default"},
			{selection.TargetBootGenerationID, "next boot"},
			{selection.TrialGenerationID, "trial"},
			{selection.PreviousKnownGoodGenerationID, "rollback"},
		} {
			// An unreadable generation cannot be the fallback it is named as.
			if id == p.id && !(item.Unreadable && p.reason == "rollback") {
				item.ProtectedBy = append(item.ProtectedBy, p.reason)
			}
		}
		if inUse[id] {
			item.ProtectedBy = append(item.ProtectedBy, "in use")
		}
		if item.UnavailableReason == "" && !rollbackSlots[uuid] {
			item.ProtectedBy = append(item.ProtectedBy, "slot rollback")
			rollbackSlots[uuid] = true
		}
	}
	// A generation can own extension files still referenced by another generation.
	for i := range items {
		prefix := filepath.ToSlash(filepath.Join(GenerationRecordsDir, items[i].Spec.GenerationID)) + "/"
		for _, other := range items {
			if other.Spec.GenerationID == items[i].Spec.GenerationID {
				continue
			}
			var paths []string
			for _, ref := range other.Spec.Sysexts {
				paths = append(paths, ref.Path)
			}
			for _, ref := range other.Spec.BundledConfexts {
				paths = append(paths, ref.Path)
			}
			for _, ref := range other.Spec.Confexts {
				paths = append(paths, ref.Path)
			}
			for _, path := range paths {
				if strings.HasPrefix(path+"/", prefix) {
					items[i].ProtectedBy = append(items[i].ProtectedBy, "referenced by "+other.Spec.GenerationID)
					break
				}
			}
		}
	}
	// Protections are final here, so the guidance matches what Remove will do.
	for i := range items {
		if !items[i].damagedEntry {
			continue
		}
		if items[i].removable() {
			items[i].UnavailableReason += fmt.Sprintf("; remove it with '%s'", NodeCommand(NodeName(root), "node generations remove", items[i].Spec.GenerationID))
		} else if items[i].Unreadable {
			items[i].UnavailableReason += "; it is protected as " + strings.Join(items[i].ProtectedBy, ", ") + ", so it is kept"
			if bootRole(selection, items[i].Spec.GenerationID) {
				node := NodeName(root)
				items[i].UnavailableReason += fmt.Sprintf("; to remove it, run '%s' with another listed generation as OTHER and '%s' first", NodeCommand(node, "node generations select", "OTHER"), NodeCommand(node, "node reboot"))
			}
		} else {
			items[i].UnavailableReason += "; it is protected as " + strings.Join(items[i].ProtectedBy, ", ") + ", so it cannot be removed until a later staged change moves that protection"
		}
	}
	return items, nil
}

// bootRole reports whether selecting another generation and rebooting releases
// the selection's hold on generation id.
func bootRole(selection BootSelectionRecord, id string) bool {
	return slices.Contains([]string{
		selection.ActiveGenerationID, selection.BootedGenerationID, selection.DefaultGenerationID,
		selection.TargetBootGenerationID,
	}, id)
}

// removable reports whether Remove and Prune may delete the generation.
func (item ManagedGeneration) removable() bool {
	return len(item.ProtectedBy) == 0
}

func manualBootEligibility(result bootability, status GenerationStatus) error {
	if err := result.problem(); err != nil {
		return err
	}
	if !IsKnownGood(status) {
		return fmt.Errorf("has not passed boot health; use the staged upgrade or configuration workflow")
	}
	return nil
}

// ReadSelectable reads the record of a generation that a manual selection
// names. A refusal tells the operator how to choose another.
func ReadSelectable(root, id string) (GenerationSpec, GenerationStatus, error) {
	spec, status, err := ReadGeneration(root, id)
	if errors.Is(err, os.ErrNotExist) {
		return spec, status, fmt.Errorf("generation %q does not exist or is incomplete; %s", id, chooseAnother(root))
	}
	if err != nil {
		return spec, status, fmt.Errorf("generation %s cannot be selected: %w; %s", id, err, chooseAnother(root))
	}
	return spec, status, nil
}

func chooseAnother(root string) string {
	return fmt.Sprintf("choose another from 'katlctl node generations list %s'", NodeName(root))
}

// selectedBoot builds a manual selection. Both modes arm the one-shot; a
// persistent selection also becomes the default. The caller refuses an
// unsettled boot first, other than required recovery.
func selectedBoot(root string, selection BootSelectionRecord, request SelectRequest) (*bootMoveRequest, error) {
	spec, status, err := ReadSelectable(root, request.GenerationID)
	if err != nil {
		return nil, err
	}
	check := bootabilityCheck{root: root}
	if err := manualBootEligibility(check.check(spec, status, bootFull), status); err != nil {
		return nil, fmt.Errorf("generation %s %w; %s", request.GenerationID, err, chooseAnother(root))
	}
	// The default of a node that requires recovery is not one to return to.
	if request.OneShot && selection.RecoveryRequired && selection.DefaultGenerationID != request.GenerationID {
		return nil, fmt.Errorf("recovery is required, so the node cannot return to generation %s after one boot; select %s without --one-shot", selection.DefaultGenerationID, request.GenerationID)
	}
	previous := selection
	if request.OneShot && selection.DefaultGenerationID != request.GenerationID && !recordReadable(root, selection.DefaultGenerationID) {
		return nil, fmt.Errorf("the record of the boot default, generation %s, cannot be read, so the node cannot return to it after one boot; select %s without --one-shot", selection.DefaultGenerationID, request.GenerationID)
	}
	selection.TargetBootGenerationID = request.GenerationID
	selection.TargetBootEntry = spec.Boot.LoaderEntryPath
	selection.OneShot = request.OneShot
	if !request.OneShot {
		// A default that cannot be read, or that recovery is leaving, is no
		// rollback, so the recorded one stays.
		if selection.DefaultGenerationID != request.GenerationID && !selection.RecoveryRequired && recordReadable(root, selection.DefaultGenerationID) {
			selection.PreviousKnownGoodGenerationID = previous.DefaultGenerationID
			selection.PreviousKnownGoodBootEntry = previous.DefaultBootEntry
		}
		selection.DefaultGenerationID = request.GenerationID
		selection.DefaultBootEntry = spec.Boot.LoaderEntryPath
	}
	return &bootMoveRequest{
		ExpectedRevision: previous.Revision, Source: previous.DefaultGenerationID, Destination: request.GenerationID,
		Selection: selection, OneShot: request.GenerationID,
	}, nil
}

// removalSpec returns what remove needs of item. Without its spec, a generation's
// entry is found by name, and its volume bindings are recorded as unknown before
// anything of it goes.
func removalSpec(root string, item ManagedGeneration) (GenerationSpec, error) {
	spec := item.Spec
	if item.specUnread {
		spec.Boot.LoaderEntryPath = HostUpgradeEntryPath(spec.GenerationID)
		if err := keepUnknownVolumeBindings(root, spec.GenerationID); err != nil {
			return GenerationSpec{}, fmt.Errorf("record that the volume bindings of generation %s are unknown: %w", spec.GenerationID, err)
		}
	}
	return spec, nil
}

func remove(root string, spec GenerationSpec) error {
	if err := removeEntries(root, spec); err != nil {
		return err
	}
	if err := keepVolumeBindings(root, spec.VolumeBindings); err != nil {
		return fmt.Errorf("keep the volume bindings of generation %s: %w", spec.GenerationID, err)
	}
	dir, err := GenerationDir(root, spec.GenerationID)
	if err != nil {
		return err
	}
	// Hide the complete record atomically before removing its artifacts. Readers
	// never interpret a partially deleted directory as a published generation.
	tombstone := filepath.Join(filepath.Dir(dir), ".removed-"+spec.GenerationID)
	if err := os.Rename(dir, tombstone); err != nil {
		return err
	}
	return os.RemoveAll(tombstone)
}

// loaderEntriesDir holds the loader entries the boot menu offers.
const loaderEntriesDir = "/efi/loader/entries"

// isLoaderEntryFile reports whether name in loaderEntriesDir is the loader
// entry at entry: as written, renamed by boot counting, or withheld.
func isLoaderEntryFile(entry, name string) bool {
	if entry == "" {
		return false
	}
	name = strings.TrimSuffix(name, withheldSuffix)
	base := strings.TrimSuffix(filepath.Base(entry), ".conf")
	return name == base+".conf" || (strings.HasPrefix(name, base+"+") && strings.HasSuffix(name, ".conf"))
}

func removeEntries(root string, spec GenerationSpec) error {
	entry := spec.Boot.LoaderEntryPath
	if entry == "" {
		return nil
	}
	if err := validateBootEntryPath("loader entry", entry); err != nil {
		return err
	}
	if filepath.Dir(entry) != "loader/entries" || filepath.Ext(entry) != ".conf" {
		return fmt.Errorf("unsupported loader entry %q", entry)
	}
	dir := rootedPathUnchecked(root, loaderEntriesDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, file := range entries {
		name := file.Name()
		if isLoaderEntryFile(entry, name) {
			if err := persistedrecord.RemoveFile(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

const slotReplaced = "OS slot has been replaced"

// retargetToRunning makes the running generation the only boot target when the
// selection targets a generation in dropped, so that no target is left without
// its boot entry.
func retargetToRunning(root string, selection BootSelectionRecord, running string, dropped map[string]bool) (BootSelectionRecord, error) {
	if !dropped[selection.DefaultGenerationID] && !dropped[selection.TargetBootGenerationID] && !dropped[selection.TrialGenerationID] {
		return selection, nil
	}
	spec, state, err := ReadGeneration(root, running)
	if err != nil {
		return BootSelectionRecord{}, err
	}
	if !IsKnownGood(state) {
		return BootSelectionRecord{}, fmt.Errorf("running generation %s is not a safe boot default", running)
	}
	// The running generation becomes the only boot target, so its own boot
	// files must be present; its root is the running root.
	if err := checkBootFiles(root, spec).problem(); err != nil {
		return BootSelectionRecord{}, fmt.Errorf("running generation %s %w. Restore its boot artifacts before retrying", running, err)
	}
	next := selection
	next.DefaultGenerationID = running
	next.DefaultBootEntry = spec.Boot.LoaderEntryPath
	next.TargetBootGenerationID, next.TargetBootEntry = "", ""
	next.TrialGenerationID, next.TrialBootEntry = "", ""
	next.OneShot = false
	next.PendingHealthValidation = false
	next.PendingTransactionID = ""
	next.PersistentDefaultPromotion = DefaultPromotionDone
	next.BootCountedTrialPath = ""
	return next, nil
}

// unknownRootSlot refuses to overwrite a root slot while a generation that the
// node boots next, by default or on trial has an unreadable spec, since that
// spec alone says which slot it boots from.
func unknownRootSlot(root string, selection BootSelectionRecord, items []ManagedGeneration) error {
	for _, item := range items {
		if !item.specUnread {
			continue
		}
		for _, p := range []struct{ id, role string }{
			{selection.DefaultGenerationID, "the boot default"},
			{selection.TargetBootGenerationID, "the next boot"},
			{selection.TrialGenerationID, "on trial"},
		} {
			if item.Spec.GenerationID != p.id {
				continue
			}
			node := NodeName(root)
			return fmt.Errorf("cannot overwrite a root slot: generation %s is %s and its record cannot be read, so the slot it boots from is unknown. Choose a readable generation from '%s', run '%s' with it as OTHER and then '%s', and retry",
				p.id, p.role, NodeCommand(node, "node generations list"), NodeCommand(node, "node generations select", "OTHER"), NodeCommand(node, "node reboot"))
		}
	}
	return nil
}

// invalidatedSlot builds the move that retires every generation in a root
// slot. When the slot holds a boot target, the running generation becomes the
// default, so a failed transfer still boots it; an armed trial whose
// candidate is in the slot is withdrawn. It returns the newly retired specs.
func invalidatedSlot(root string, selection BootSelectionRecord, authority *bootMoveIntent, running, partitionUUID string) (*bootMoveRequest, []GenerationSpec, error) {
	items, err := readManagedGenerations(root)
	if err != nil {
		return nil, nil, err
	}
	if err := unknownRootSlot(root, selection, items); err != nil {
		return nil, nil, err
	}
	invalid := map[string]bool{}
	for _, item := range items {
		if !strings.EqualFold(item.Spec.Root.PartitionUUID, partitionUUID) {
			continue
		}
		id := item.Spec.GenerationID
		if id == running || id == selection.ActiveGenerationID || id == selection.BootedGenerationID {
			return nil, nil, fmt.Errorf("cannot overwrite slot containing selected generation %s; boot and select the running slot first", id)
		}
		invalid[id] = true
	}
	next, err := retargetToRunning(root, selection, running, invalid)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot replace selected slot: %w", err)
	}
	trial := trialNone
	if next != selection && authority != nil && invalid[*authority.DestinationGenerationID] {
		trial = trialWithdraw
	}
	// Clear obsolete recovery pointers before invalidating their records.
	if invalid[next.PreviousKnownGoodGenerationID] {
		next = withoutRollback(next)
	}
	if invalid[next.Generation0FallbackID] {
		next.Generation0FallbackID = ""
	}
	if invalid[next.FailedBootGenerationID] {
		next.FailedBootGenerationID = ""
	}
	var changes []bootStatusChange
	var replaced []GenerationSpec
	for _, item := range items {
		if !invalid[item.Spec.GenerationID] {
			continue
		}
		// An interrupted invalidation can leave the entries of a generation
		// already marked replaced, so every attempt removes them again.
		replaced = append(replaced, item.Spec)
		// An unreadable status cannot record the replacement.
		if item.Unreadable || item.Status.UnavailableReason == slotReplaced {
			continue
		}
		status := item.Status
		changes = append(changes, bootStatusChange{
			GenerationID: item.Spec.GenerationID, Reason: slotReplaced,
			CommitState: status.CommitState, BootState: status.BootState, HealthState: status.HealthState,
			UnavailableReason: new(slotReplaced),
		})
	}
	// A slot that is already invalid leaves the boot state alone.
	if len(changes) == 0 && next == selection {
		return nil, replaced, nil
	}
	return &bootMoveRequest{
		ExpectedRevision: selection.Revision, Source: selection.DefaultGenerationID, Destination: next.DefaultGenerationID,
		Selection: next, OneShot: armedOneShot(next), StatusChanges: changes, Trial: trial,
	}, replaced, nil
}

// CandidateDisposition is what DiscardCandidate found and did.
type CandidateDisposition int

const (
	// CandidateDiscarded: no boot pointer named it, and nothing of it remains.
	CandidateDiscarded CandidateDisposition = iota
	// CandidateSelected: the boot selection names it, so it stays.
	CandidateSelected
	// CandidateKept: the caller asked to keep it, or its published record may
	// hold state that cannot be safely discarded.
	CandidateKept
	// CandidateLinked: no boot pointer names it, but the node runs from its
	// files.
	CandidateLinked
)

// DiscardCandidate removes what an interrupted operation left of its candidate
// generation, unless the boot selection names it or the node runs from it. A
// candidate in use, or one that keep says is still needed, keeps its records and
// files but loses its loader entry. The candidate may be complete, partial or
// only a loader entry: a host-upgrade handoff writes the entry before it
// publishes the records.
func (m *BootMover) DiscardCandidate(id string, keep bool) (CandidateDisposition, error) {
	if _, err := cleanSegment("generation id", id); err != nil {
		return CandidateKept, err
	}
	disposition := CandidateKept
	err := withBootStateLock(m.root, func() error {
		var selected bool
		result, err := m.moveWithLocked(func(selection BootSelectionRecord, _ *bootMoveIntent) (*bootMoveRequest, error) {
			selected = slices.Contains([]string{
				selection.DefaultGenerationID, selection.ActiveGenerationID, selection.BootedGenerationID,
				selection.TargetBootGenerationID, selection.TrialGenerationID, selection.PreviousKnownGoodGenerationID,
				selection.Generation0FallbackID, selection.FailedBootGenerationID,
			}, id)
			return nil, nil
		})
		if err != nil {
			return err
		}
		// An armed trial of the candidate stays unresolved until it boots.
		if selected {
			disposition = CandidateSelected
			return nil
		}
		if !result.Resolved {
			return fmt.Errorf("%w: the boot move did not resolve", ErrBootMoveBlocked)
		}
		disposition = CandidateDiscarded
		dir, err := GenerationDir(m.root, id)
		if err != nil {
			return err
		}
		inUse, err := generationsInUse(m.root)
		if err != nil {
			return err
		}
		var record *GenerationSpec
		if published(dir) {
			spec, status, err := ReadGeneration(m.root, id)
			// An interrupted recovery may already have abandoned a linked one.
			if err != nil || status.CommitState != CommitStateCandidate && !(inUse[id] && status.CommitState == CommitStateAbandoned) {
				disposition = CandidateKept
				return nil
			}
			record = &spec
		}
		if err := m.committing("discard-" + id); err != nil {
			return err
		}
		if inUse[id] || keep {
			disposition = CandidateKept
			if inUse[id] {
				disposition = CandidateLinked
			}
			if record == nil {
				return nil
			}
			// Promotion writes the entry before it moves the selection.
			return removeEntries(m.root, *record)
		}
		if record != nil {
			if err := remove(m.root, *record); err != nil {
				return err
			}
		} else {
			entry := GenerationSpec{Boot: BootSelection{LoaderEntryPath: HostUpgradeEntryPath(id)}}
			if err := removeEntries(m.root, entry); err != nil {
				return err
			}
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
		}
		if err := persistedrecord.SyncDir(filepath.Dir(dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
	if err != nil {
		return CandidateKept, err
	}
	return disposition, nil
}

// withoutRollback drops the previous known-good generation. A recorded failed
// boot needs one, so the default, which is known-good, then serves.
func withoutRollback(selection BootSelectionRecord) BootSelectionRecord {
	selection.PreviousKnownGoodGenerationID, selection.PreviousKnownGoodBootEntry = "", ""
	if selection.FailedBootGenerationID != "" && !selection.RecoveryRequired {
		selection.PreviousKnownGoodGenerationID, selection.PreviousKnownGoodBootEntry = selection.DefaultGenerationID, selection.DefaultBootEntry
	}
	return selection
}

// removedPointers builds the status-less move that drops the selection's
// pointers to a generation about to be removed.
func removedPointers(selection BootSelectionRecord, id string) *bootMoveRequest {
	next := selection
	if next.Generation0FallbackID == id {
		next.Generation0FallbackID = ""
	}
	if next.FailedBootGenerationID == id {
		next.FailedBootGenerationID = ""
	}
	// Only an unreadable generation can be removed while it is the fallback.
	if next.PreviousKnownGoodGenerationID == id {
		next = withoutRollback(next)
	}
	return &bootMoveRequest{
		OperationID: "remove-" + id, ExpectedRevision: selection.Revision,
		Source: selection.DefaultGenerationID, Destination: selection.DefaultGenerationID,
		Selection: next, OneShot: armedOneShot(next),
	}
}
