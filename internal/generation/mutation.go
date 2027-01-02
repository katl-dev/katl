package generation

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/katl-dev/katl/internal/nodeidentity"
)

// RecoveryGuidance tells the operator how to leave required recovery.
const RecoveryGuidance = "Repair the cause, then run 'katlctl node reboot <node>'; a healthy boot clears the recovery state. " +
	"Otherwise select a known-good generation with 'katlctl node generations select <generation> <node>' and reboot, or boot one from the boot menu; " +
	"its healthy boot makes it the default and clears the recovery state. " +
	"If none boots, reinstall the node"

// NodeCommand is the katlctl command that operator messages from a node name
// to act on it. words are the command and the arguments ahead of the node name.
func NodeCommand(node string, words ...string) string {
	return fmt.Sprintf("katlctl %s %s --config cluster.yaml", strings.Join(words, " "), node)
}

// CandidateRemovalSteps tells the operator how to remove pending candidate
// generation id. Removal is refused while the node runs from the candidate, as a
// failed live change or upgrade leaves it, until a reboot releases it.
// rebootFirst asks for that reboot whether or not the candidate needs it, so a
// caller with its own reason to reboot does not name a second one.
func CandidateRemovalSteps(root, id string, rebootFirst bool) string {
	node := NodeName(root)
	steps := fmt.Sprintf("run '%s'", NodeCommand(node, "node generations remove", id))
	// Rebooting is safe when the links cannot be read; a refused removal is not.
	if inUse, err := generationsInUse(root); rebootFirst || err != nil || inUse[id] {
		steps = fmt.Sprintf("run '%s', then %s", NodeCommand(node, "node reboot"), steps)
	}
	return steps
}

// NodeName is the inventory name the node at root enrolled with, for commands
// in operator messages. It is "<node>" when the enrollment cannot be read, so
// that an unreadable record never hides the refusal it belongs to.
func NodeName(root string) string {
	enrollment, err := nodeidentity.ReadEnrollment(root)
	if err != nil {
		return "<node>"
	}
	return cmp.Or(enrollment.InventoryNodeName, "<node>")
}

// named fills the node's name into a message's commands.
func (m *BootMover) named(message string) string {
	return strings.ReplaceAll(message, "<node>", NodeName(m.root))
}

// ValidateMutationBase checks durable boot state as well as the active base.
// Callers must exclude other mutations until they publish their candidate.
func (m *BootMover) ValidateMutationBase(expected string) error {
	return m.readWithAuthority(func(selection BootSelectionRecord, _ string, authority *bootMoveIntent) error {
		if authority != nil {
			return m.pendingTrialError(authority, "the configuration apply or upgrade")
		}
		if err := m.unsettledBoot(selection, "applying configuration or upgrading"); err != nil {
			return err
		}
		active := cmp.Or(selection.ActiveGenerationID, selection.BootedGenerationID, selection.DefaultGenerationID)
		if expected != "" && active != expected {
			return fmt.Errorf("current generation changed from %q to %q; replan the operation", expected, active)
		}
		if selection.TargetBootGenerationID != "" && selection.TargetBootGenerationID != active {
			return fmt.Errorf("generation %q is selected for the next boot; complete or explicitly change that selection first", selection.TargetBootGenerationID)
		}
		items, err := readManagedGenerations(m.root)
		if err != nil {
			return err
		}
		for _, item := range items {
			if item.Status.CommitState == CommitStateCandidate {
				return fmt.Errorf("candidate generation %q is pending, which refuses configuration apply and upgrades. A failed bootstrap or join can be run again. To remove the candidate, %s", item.Spec.GenerationID, CandidateRemovalSteps(m.root, item.Spec.GenerationID, false))
			}
		}
		return nil
	})
}

// RefuseDuringTrial refuses action while a boot trial is pending.
func (m *BootMover) RefuseDuringTrial(action string) error {
	return m.readWithAuthority(func(_ BootSelectionRecord, _ string, authority *bootMoveIntent) error {
		if authority != nil {
			return m.pendingTrialError(authority, action)
		}
		return nil
	})
}

// unsettledBoot refuses action while boot health has not settled outside a
// trial: required recovery, or a first boot not yet healthy, which a boot
// waiting for its management link reports with the wait's own text. A pending
// trial is the trial authority's to report, so callers check it first. Each
// refusal names the command that settles it.
func (m *BootMover) unsettledBoot(selection BootSelectionRecord, action string) error {
	switch {
	case selection.RecoveryRequired && selection.TargetBootGenerationID != "":
		return fmt.Errorf(m.named("recovery is required until a boot passes health, and generation %s is selected: run 'katlctl node reboot <node>'. If it has already failed, select another generation"), selection.TargetBootGenerationID)
	case selection.RecoveryRequired:
		return fmt.Errorf("recovery is required: generation %s failed boot health and no fallback could be used. %s", selection.DefaultGenerationID, m.named(RecoveryGuidance))
	case selection.PendingHealthValidation:
		running, err := m.runningGenerationID()
		if err != nil {
			return err
		}
		if wait, waited, err := m.linkWaitOf(running); err != nil {
			return err
		} else if waited && wait.State != LinkWaitConfirmed {
			return errors.New(wait.Describe(selection))
		}
		return fmt.Errorf(m.named("the first boot of generation %s is not yet healthy; see 'katlctl node status <node>', fix the cause, then run 'katlctl node reboot <node>' before %s"), cmp.Or(selection.TargetBootGenerationID, selection.DefaultGenerationID), action)
	}
	return nil
}
