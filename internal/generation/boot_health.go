package generation

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootid"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

const (
	BootHealthSuccess = "success"
	BootHealthFailure = "failure"
	BootHealthTimeout = "timeout"
)

// BootHealthResult reports a boot health decision and the boot state it left.
type BootHealthResult struct {
	GenerationID string
	Result       string
	Promoted     bool
	// Failed reports that this boot resolved a bound trial as failed.
	Failed bool
	// ReportOnly reports that no trial was bound to this boot, so the failure
	// changed no boot target.
	ReportOnly bool
	// KnownGood reports that the running generation has passed boot health.
	KnownGood          bool
	RebootRequested    bool
	RecoveryRequired   bool
	DefaultGeneration  string
	NextBootGeneration string
	BootDefaultEntry   string
	FallbackProblem    string
	// LoaderDefaultProblem reports that the boot default on the EFI partition
	// could not be written. It does not change the health result.
	LoaderDefaultProblem string
	// Superseded reports that this boot's management-link wait ended before
	// it could confirm, so the health success changed nothing.
	Superseded bool
}

// currentBootPath records that activation has run since the kernel started.
// It lives on /run, so a missing record means this boot has not been
// activated yet. A systemd soft-reboot would keep /run; KatlOS does not use it.
const currentBootPath = "/run/katl/boot-health/current"

type currentBoot struct {
	GenerationID string `json:"generationID"`
	// BootID binds a failure to the kernel boot that decided it.
	BootID string `json:"bootID,omitempty"`
	// FailedTrial names the trial this boot failed, which no later health
	// result of the same boot may promote.
	FailedTrial string `json:"failedTrial,omitempty"`
	// Transition names the last operation committed on this boot, which then
	// no longer runs the selection it booted with.
	Transition string `json:"transition,omitempty"`
}

// CurrentBootGeneration returns the generation that activation recorded for
// this boot. It reports false when no activation run has recorded this boot.
func CurrentBootGeneration(root string) (string, bool, error) {
	boot, recorded, err := readCurrentBoot(cleanRoot(root))
	return boot.GenerationID, recorded, err
}

func readCurrentBoot(root string) (currentBoot, bool, error) {
	data, err := os.ReadFile(rootedPathUnchecked(root, currentBootPath))
	if errors.Is(err, os.ErrNotExist) {
		return currentBoot{}, false, nil
	}
	if err != nil {
		return currentBoot{}, false, fmt.Errorf("read current boot record: %w", err)
	}
	var boot currentBoot
	if err := json.Unmarshal(data, &boot); err != nil {
		return currentBoot{}, false, fmt.Errorf("decode current boot record: %w", err)
	}
	return boot, true, nil
}

func writeCurrentBoot(root string, boot currentBoot) error {
	data, err := json.Marshal(boot)
	if err != nil {
		return fmt.Errorf("marshal current boot record: %w", err)
	}
	if err := persistedrecord.WriteFileAtomic(rootedPathUnchecked(root, currentBootPath), append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write current boot record: %w", err)
	}
	return nil
}

// linkWaitPath records this boot's wait for a missing management link. It
// lives on /run, so it describes only the running boot.
const linkWaitPath = "/run/katl/boot-health/link-wait"

// LinkWaitState is the progress of a management-link wait. Confirmed and
// withdrawn are final for the boot.
type LinkWaitState string

const (
	LinkWaitWaiting    LinkWaitState = "waiting"
	LinkWaitConfirming LinkWaitState = "confirming"
	LinkWaitConfirmed  LinkWaitState = "confirmed"
	LinkWaitWithdrawn  LinkWaitState = "withdrawn"
)

// LinkWait records a boot without a trial whose management link was missing
// when boot health expired, so the boot waits for the link instead of
// failing. BootMover writes it. The bootID, generationID, revision and
// confirmOperationID fields are the wait's token and never change.
type LinkWait struct {
	BootID             string        `json:"bootID"`
	GenerationID       string        `json:"generationID"`
	Revision           uint64        `json:"revision"`
	ConfirmOperationID string        `json:"confirmOperationID"`
	State              LinkWaitState `json:"state"`
	Reason             string        `json:"reason"`
	Links              []string      `json:"links"`
	// WithdrawnBy names the operation whose commit ended the wait.
	WithdrawnBy string `json:"withdrawnBy,omitempty"`
	// Problem says why the wait ended when no operation ended it.
	Problem string `json:"problem,omitempty"`
}

// Final reports whether the wait has ended for this boot.
func (w LinkWait) Final() bool {
	return w.State == LinkWaitConfirmed || w.State == LinkWaitWithdrawn
}

// Describe is the only author of the wait's operator text. A withdrawn wait
// names what ended it and the generation that selection boots next.
func (w LinkWait) Describe(selection BootSelectionRecord) string {
	link := "the management link"
	if len(w.Links) > 0 {
		link = "management link " + strings.Join(w.Links, ", ")
	}
	switch w.State {
	case LinkWaitConfirmed:
		return fmt.Sprintf("generation %s passed boot health on this boot once %s came online", w.GenerationID, link)
	case LinkWaitWithdrawn:
		cause := fmt.Sprintf("operation %s changed the boot selection while it waited for %s", w.WithdrawnBy, link)
		if w.WithdrawnBy == "" {
			cause = fmt.Sprintf("the wait for %s ended: %s", link, w.Problem)
		}
		text := fmt.Sprintf("generation %s was not confirmed on this boot: %s.", w.GenerationID, cause)
		switch next := selection.NextBootGenerationID(); {
		case next == "":
		case next != w.GenerationID:
			text += fmt.Sprintf(" Generation %s boots next.", next)
		default:
			text += fmt.Sprintf(" Generation %s boots next and checks the link again.", next)
		}
		return text + " Run 'katlctl node reboot <node>'"
	default:
		return "waiting for management link: " + w.Reason +
			". Connect the link or check the switch port; boot health completes on this boot without a reboot"
	}
}

// ReadLinkWait returns the running boot's management-link wait, reporting
// false when this boot has none.
func ReadLinkWait(root string) (LinkWait, bool, error) {
	root = cleanRoot(root)
	wait, present, err := readLinkWait(root)
	if err != nil || !present {
		return LinkWait{}, false, err
	}
	id, err := bootid.Read(root)
	if err != nil {
		return LinkWait{}, false, err
	}
	if wait.BootID != id {
		return LinkWait{}, false, nil
	}
	return wait, true, nil
}

func readLinkWait(root string) (LinkWait, bool, error) {
	data, err := os.ReadFile(rootedPathUnchecked(root, linkWaitPath))
	if errors.Is(err, os.ErrNotExist) {
		return LinkWait{}, false, nil
	}
	if err != nil {
		return LinkWait{}, false, fmt.Errorf("read management-link wait record: %w", err)
	}
	var wait LinkWait
	if err := json.Unmarshal(data, &wait); err != nil {
		return LinkWait{}, false, fmt.Errorf("decode management-link wait record: %w", err)
	}
	return wait, true, nil
}

func writeLinkWait(root string, wait LinkWait) error {
	if wait.Links == nil {
		wait.Links = []string{}
	}
	data, err := json.Marshal(wait)
	if err != nil {
		return fmt.Errorf("marshal management-link wait record: %w", err)
	}
	if err := persistedrecord.WriteFileAtomic(rootedPathUnchecked(root, linkWaitPath), append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write management-link wait record: %w", err)
	}
	return nil
}

// observedBoot applies the booted-generation rules to the published selection
// for a boot with no trial authority. First activation replaces the active
// generation a previous boot left and retires a spent manual target for a
// different generation. Later runs preserve this boot's live promotion and
// any manual selection queued on this boot.
func observedBoot(selection BootSelectionRecord, spec GenerationSpec, generationID, commandLine string, knownGood, firstActivation bool) (BootSelectionRecord, error) {
	if err := validatePendingBootTarget(selection, generationID); err != nil {
		return BootSelectionRecord{}, err
	}
	observed := inferBootedSelection(selection, spec, generationID, commandLine, knownGood)
	if err := validateBootedSelection(observed, spec, generationID, commandLine); err != nil {
		return BootSelectionRecord{}, err
	}
	if firstActivation {
		observed.ActiveGenerationID = generationID
		observed.BootedOneShot = false
		// systemd-boot consumes the EFI one-shot before choosing an entry.
		// Keep a matching target for health confirmation of this boot.
		if !observed.PendingHealthValidation && observed.TargetBootGenerationID != "" && observed.TargetBootGenerationID != generationID {
			observed = observed.withoutManualTarget()
		}
	}
	return observed, nil
}

func (selection BootSelectionRecord) withoutManualTarget() BootSelectionRecord {
	selection.TargetBootGenerationID, selection.TargetBootEntry = "", ""
	selection.OneShot = false
	return selection
}

// LivePromotionRequest promotes a candidate whose complete runtime payload was
// activated and passed its product-specific live health checks, such as a
// Kubernetes-only sysext upgrade, without a disruptive trial reboot.
type LivePromotionRequest struct {
	GenerationID string
	OperationID  string
	Reason       string
	Now          time.Time
}

// livePromotion builds the move that makes a live-validated candidate the
// default. The previous known-good is the running generation when it is
// known-good, since it still boots from the menu after any number of live
// promotions in this boot; otherwise it is the old default. A repeat of a
// published promotion builds nothing.
func livePromotion(root string, selection BootSelectionRecord, running string, request LivePromotionRequest) (*bootMoveRequest, error) {
	id := request.GenerationID
	if id == "" || request.OperationID == "" {
		return nil, fmt.Errorf("live promotion requires a generation and an operation ID")
	}
	spec, status, err := ReadGeneration(root, id)
	if err != nil {
		return nil, err
	}
	if carriesOperation(status, request.OperationID) {
		if selection.DefaultGenerationID == id && !selection.PendingHealthValidation {
			return nil, nil
		}
		return nil, fmt.Errorf("live promotion %s of generation %s no longer follows the boot selection; read the node status before retrying", request.OperationID, id)
	}
	if status.CommitState != CommitStateCandidate && status.CommitState != CommitStateCommitted {
		return nil, fmt.Errorf("generation %s commitState %s cannot be promoted live", id, status.CommitState)
	}
	entry := spec.Boot.LoaderEntryPath
	if entry == "" {
		return nil, fmt.Errorf("generation %s loader entry is required for live promotion", id)
	}
	changes := []bootStatusChange{{
		GenerationID: id, At: request.Now.UTC(),
		Reason:      transitionReason(request.Reason, "live activation passed health checks and was promoted as known-good"),
		CommitState: CommitStateCommitted, BootState: BootStateGood, HealthState: HealthStateHealthy,
		UnavailableReason: new(status.UnavailableReason),
	}}
	previousID := selection.DefaultGenerationID
	if previousID != "" && previousID != id {
		superseded, err := supersededStatus(root, previousID, id, request.Now)
		if err != nil {
			return nil, err
		}
		changes = append(changes, superseded...)
		knownGood, knownGoodEntry := previousID, selection.DefaultBootEntry
		if running != id {
			runningSpec, runningStatus, err := ReadGeneration(root, running)
			if err != nil {
				return nil, err
			}
			// A menu boot can run a generation that is not known-good, which
			// no trial could fall back to.
			if runningEntry := runningSpec.Boot.LoaderEntryPath; IsKnownGood(runningStatus) && runningEntry != "" {
				knownGood, knownGoodEntry = running, runningEntry
			}
		}
		selection.PreviousKnownGoodGenerationID = knownGood
		selection.PreviousKnownGoodBootEntry = knownGoodEntry
	}
	selection.OneShot = false
	selection.DefaultGenerationID, selection.DefaultBootEntry = id, entry
	selection.TargetBootGenerationID, selection.TargetBootEntry = "", ""
	selection.TrialGenerationID, selection.TrialBootEntry = "", ""
	selection.ActiveGenerationID = id
	selection.PendingTransactionID = ""
	selection.PendingHealthValidation = false
	selection.PersistentDefaultPromotion = DefaultPromotionDone
	selection.FailedBootGenerationID = ""
	selection.RecoveryRequired = false
	selection.BootCountedTrialPath = ""
	return &bootMoveRequest{
		OperationID: request.OperationID, ExpectedRevision: selection.Revision,
		Source: previousID, Destination: id, Selection: selection, StatusChanges: changes,
	}, nil
}

// confirmedBoot builds the move that a healthy boot of generationID
// publishes, or nil when the selection already records it. A rollback runs the
// older release's rules on the selection this one publishes, so every field
// must stay meaningful to released runtimes.
func confirmedBoot(root string, selection BootSelectionRecord, generationID, commandLine, reason string, now time.Time) (*bootMoveRequest, error) {
	spec, status, err := ReadGeneration(root, generationID)
	if err != nil {
		return nil, err
	}
	if status.UnavailableReason != "" {
		return nil, fmt.Errorf("generation %s cannot boot: %s", generationID, status.UnavailableReason)
	}
	if err := validatePendingBootTarget(selection, generationID); err != nil {
		return nil, err
	}
	// Health retries preserve a consumed one-shot's temporary boot and any
	// manual selection queued for another generation.
	laterManualTarget := selection.TargetBootGenerationID != "" && selection.TargetBootGenerationID != generationID
	if !selection.PendingHealthValidation && generationID == selection.BootedGenerationID &&
		IsKnownGood(status) && (selection.BootedOneShot || laterManualTarget) {
		if err := validateBootedSelection(selection, spec, generationID, commandLine); err != nil {
			return nil, err
		}
		return nil, nil
	}
	publishedDefault := selection.DefaultGenerationID
	temporary := selection.OneShot && generationID != selection.DefaultGenerationID
	recoveryBoot := isRecoveryBoot(selection, generationID, IsKnownGood(status))
	fallbackRecovery := recoveryBoot || isFallbackRecovery(selection, generationID)
	menuRollback := !recoveryBoot && isManualKnownGoodFallback(selection, generationID)
	selection = inferBootedSelection(selection, spec, generationID, commandLine, IsKnownGood(status))
	if err := validateBootedSelection(selection, spec, generationID, commandLine); err != nil {
		return nil, err
	}
	if status.CommitState != CommitStateCommitted && status.CommitState != CommitStateSuperseded {
		return nil, fmt.Errorf("generation %s commitState %s cannot be promoted", generationID, status.CommitState)
	}
	previousID := strings.TrimSpace(selection.DefaultGenerationID)
	previousBootEntry := strings.TrimSpace(selection.DefaultBootEntry)
	// The default and its entry name one generation: a temporary boot keeps
	// the published pair, and any other healthy boot publishes the running
	// generation with its own loader entry.
	nextDefaultBootEntry := strings.TrimSpace(spec.Boot.LoaderEntryPath)
	if temporary {
		nextDefaultBootEntry = previousBootEntry
	}
	var changes []bootStatusChange
	if status.CommitState != CommitStateCommitted || status.BootState != BootStateGood || status.HealthState != HealthStateHealthy {
		changes = append(changes, bootStatusChange{
			GenerationID: generationID, At: now.UTC(),
			Reason:      transitionReason(reason, "katl boot health succeeded"),
			CommitState: CommitStateCommitted, BootState: BootStateGood, HealthState: HealthStateHealthy,
			UnavailableReason: new(status.UnavailableReason),
		})
	}
	if !temporary {
		selection.DefaultGenerationID = generationID
		selection.OneShot = false
	}
	selection.TargetBootGenerationID = ""
	selection.TrialGenerationID = ""
	selection.BootedGenerationID = generationID
	selection.ActiveGenerationID = generationID
	selection.PendingTransactionID = ""
	selection.PendingHealthValidation = false
	selection.PersistentDefaultPromotion = DefaultPromotionDone
	selection.FailedBootGenerationID = ""
	// Recovery ends with a healthy boot of the published default, or of a
	// known-good generation booted from the menu, which becomes the default.
	selection.RecoveryRequired = selection.RecoveryRequired && generationID != publishedDefault && !recoveryBoot
	selection.DefaultBootEntry = nextDefaultBootEntry
	selection.TargetBootEntry = ""
	selection.TrialBootEntry = ""
	selection.BootCountedTrialPath = ""
	// A healthy boot that leaves recovery or a failed generation keeps the
	// replaced default out of the rollback pointer. A menu rollback from a
	// known-good default records it, so the operator can return to it.
	recordReplaced := false
	if !temporary && previousID != "" && previousID != generationID {
		superseded, err := supersededStatus(root, previousID, generationID, now)
		if err != nil {
			return nil, err
		}
		changes = append(changes, superseded...)
		recordReplaced = !fallbackRecovery
		if menuRollback {
			_, previousStatus, err := ReadGeneration(root, previousID)
			if err != nil {
				return nil, err
			}
			recordReplaced = IsKnownGood(previousStatus)
		}
	}
	switch {
	case recordReplaced:
		selection.PreviousKnownGoodGenerationID = previousID
		selection.PreviousKnownGoodBootEntry = previousBootEntry
	case fallbackRecovery:
		selection.PreviousKnownGoodGenerationID = ""
		selection.PreviousKnownGoodBootEntry = ""
	}
	return &bootMoveRequest{
		ExpectedRevision: selection.Revision, Source: generationID, Destination: selection.DefaultGenerationID,
		Selection: selection, StatusChanges: changes,
	}, nil
}

// inferBootedSelection records the kernel-selected generation as booted. With
// no trial pending, one that differs from the recorded boot is a boot-menu
// pick, and any generation the menu offered is accepted: refusing it leaves the
// node without its configuration. A pending trial admits only its own targets.
func inferBootedSelection(selection BootSelectionRecord, spec GenerationSpec, generationID string, commandLine string, knownGood bool) BootSelectionRecord {
	cmdlineGeneration, err := SelectedGenerationFromCommandLine(commandLine)
	if err != nil || cmdlineGeneration != generationID {
		return selection
	}
	entry := strings.TrimSpace(spec.Boot.LoaderEntryPath)
	if selection.PendingHealthValidation {
		if !selection.IsPendingBootTarget(generationID) {
			return selection
		}
		switch {
		case generationID == strings.TrimSpace(selection.TrialGenerationID) && strings.TrimSpace(selection.TrialBootEntry) != "":
			entry = strings.TrimSpace(selection.TrialBootEntry)
		case generationID == strings.TrimSpace(selection.TargetBootGenerationID) && strings.TrimSpace(selection.TargetBootEntry) != "":
			entry = strings.TrimSpace(selection.TargetBootEntry)
		}
	} else {
		failedID := strings.TrimSpace(selection.FailedBootGenerationID)
		bootedID := strings.TrimSpace(selection.BootedGenerationID)
		atDefault := generationID == strings.TrimSpace(selection.DefaultGenerationID)
		switch {
		case generationID == selection.TargetBootGenerationID:
		case isManualKnownGoodFallback(selection, generationID):
		case isRecoveryBoot(selection, generationID, knownGood):
		case atDefault && (selection.OneShot || selection.BootedOneShot):
		case atDefault && generationID == strings.TrimSpace(selection.ActiveGenerationID) && generationID != bootedID:
		case atDefault && failedID != "" && bootedID == failedID:
		case bootedID != "" && generationID != bootedID:
		default:
			return selection
		}
	}
	if generationID != strings.TrimSpace(selection.BootedGenerationID) {
		selection.BootedOneShot = false
	}
	selection.BootedGenerationID = generationID
	selection.BootedBootEntry = entry
	return selection
}

// isRecoveryBoot reports a boot-menu boot of a known-good generation while
// recovery is required, which is how an operator leaves that state.
func isRecoveryBoot(selection BootSelectionRecord, generationID string, knownGood bool) bool {
	return !selection.PendingHealthValidation && selection.RecoveryRequired && knownGood &&
		generationID != "" && generationID != selection.DefaultGenerationID && selection.TargetBootGenerationID == ""
}

func isManualKnownGoodFallback(selection BootSelectionRecord, generationID string) bool {
	return !selection.PendingHealthValidation &&
		generationID != "" &&
		generationID != strings.TrimSpace(selection.DefaultGenerationID) &&
		generationID == strings.TrimSpace(selection.PreviousKnownGoodGenerationID)
}

func isFallbackRecovery(selection BootSelectionRecord, generationID string) bool {
	if isManualKnownGoodFallback(selection, generationID) {
		return true
	}
	failedID := strings.TrimSpace(selection.FailedBootGenerationID)
	if !selection.PendingHealthValidation && failedID != "" && generationID != failedID &&
		generationID == strings.TrimSpace(selection.DefaultGenerationID) &&
		generationID == strings.TrimSpace(selection.PreviousKnownGoodGenerationID) {
		return true
	}
	return !selection.PendingHealthValidation &&
		generationID != "" &&
		generationID != strings.TrimSpace(selection.DefaultGenerationID) &&
		generationID == strings.TrimSpace(selection.BootedGenerationID) &&
		generationID == strings.TrimSpace(selection.FailedBootGenerationID)
}

func validatePendingBootTarget(selection BootSelectionRecord, generationID string) error {
	if selection.PendingHealthValidation && !selection.IsPendingBootTarget(generationID) {
		targetID := strings.TrimSpace(selection.TargetBootGenerationID)
		trialID := strings.TrimSpace(selection.TrialGenerationID)
		return fmt.Errorf("selected generation %s does not match pending boot target %s", generationID, firstNonEmptyBootGeneration(targetID, trialID))
	}
	return nil
}

func validateBootedSelection(selection BootSelectionRecord, spec GenerationSpec, generationID string, commandLine string) error {
	if strings.TrimSpace(selection.BootedGenerationID) == "" {
		return fmt.Errorf("bootedGenerationID is required for boot health")
	}
	if strings.TrimSpace(selection.BootedGenerationID) != generationID {
		return fmt.Errorf("bootedGenerationID %s does not match selected generation %s", selection.BootedGenerationID, generationID)
	}
	cmdlineGeneration, err := SelectedGenerationFromCommandLine(commandLine)
	if err != nil {
		return err
	}
	if cmdlineGeneration != generationID {
		return fmt.Errorf("kernel command line generation %s does not match selected generation %s", cmdlineGeneration, generationID)
	}
	rootUUID, err := SelectedRootPartUUIDFromCommandLine(commandLine)
	if err != nil {
		return err
	}
	if !strings.EqualFold(rootUUID, spec.Root.PartitionUUID) {
		return fmt.Errorf("kernel command line root PARTUUID %s does not match generation root PARTUUID %s", rootUUID, spec.Root.PartitionUUID)
	}
	bootedEntry := strings.TrimSpace(selection.BootedBootEntry)
	if bootedEntry == "" {
		return fmt.Errorf("bootedBootEntry is required for boot health")
	}
	if strings.TrimSpace(spec.Boot.LoaderEntryPath) == "" {
		return fmt.Errorf("generation %s loaderEntryPath is required for boot health", generationID)
	}
	if bootedEntry != spec.Boot.LoaderEntryPath {
		return fmt.Errorf("bootedBootEntry %s does not match generation loader entry %s", bootedEntry, spec.Boot.LoaderEntryPath)
	}
	return nil
}

func firstNonEmptyBootGeneration(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return "<missing>"
}

func SelectedRootPartUUIDFromCommandLine(commandLine string) (string, error) {
	for _, field := range strings.Fields(commandLine) {
		value, ok := strings.CutPrefix(field, "root=PARTUUID=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return "", fmt.Errorf("root PARTUUID is empty")
		}
		return value, nil
	}
	return "", fmt.Errorf("kernel command line missing root=PARTUUID")
}

// supersededStatus is the status change that retires a committed previous
// default once another generation is known-good. Other states stay as they are.
func supersededStatus(root, previousID, replacementID string, now time.Time) ([]bootStatusChange, error) {
	_, status, err := ReadGeneration(root, previousID)
	if err != nil {
		return nil, err
	}
	if status.CommitState != CommitStateCommitted {
		return nil, nil
	}
	return []bootStatusChange{{
		GenerationID: previousID, At: now.UTC(),
		Reason:      "superseded by known-good generation " + replacementID,
		CommitState: CommitStateSuperseded, BootState: status.BootState, HealthState: status.HealthState,
		UnavailableReason: new(status.UnavailableReason),
	}}, nil
}

func transitionReason(value string, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	return value
}

func cleanRoot(root string) string {
	if strings.TrimSpace(root) == "" {
		return "/"
	}
	return root
}

func rootedPathUnchecked(root string, absolutePath string) string {
	root = cleanRoot(root)
	absolutePath = filepath.Clean("/" + strings.TrimPrefix(absolutePath, "/"))
	if root == "/" {
		return absolutePath
	}
	return filepath.Join(root, strings.TrimPrefix(absolutePath, "/"))
}
