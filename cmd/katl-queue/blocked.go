package main

import (
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// Every open pull request katl-queue manages carries exactly one state label,
// derived from its state by stateLabel so that the labels cannot drift from
// it: labelAutomerge when it is queued or on auto-merge, and otherwise the
// blocked/<reason> label that says why it is not.
const (
	labelAutomerge    = "automerge"
	blockedReview     = "blocked/review"
	blockedFixRound   = "blocked/fix-round"
	blockedConflict   = "blocked/conflict"
	blockedDependency = "blocked/dependency"
	blockedGate       = "blocked/gate"
	blockedMaintainer = "blocked/maintainer"
	blockedChecks     = "blocked/checks"
	blockedEjected    = "blocked/ejected"
	blockedEnqueue    = "blocked/enqueue"
	blockedUnknown    = "blocked/unknown"

	// legacyConflictLabel is the label blockedConflict replaced.
	legacyConflictLabel = "needs-rebase"

	// removalMergeConflict is the queue's removal reason for an entry that
	// conflicts with the base branch or an entry ahead of it.
	removalMergeConflict = "merge_conflict"
	// removalStackInvalidated is the queue's removal reason for a stacked
	// entry whose pull requests below changed.
	removalStackInvalidated = "stack_invalidated"
	// removalManual is the removal reason for a dequeue, by hand or by
	// katl-queue.
	removalManual = "manual"
)

// stateLabelSpec is how a state label is created on the repository.
type stateLabelSpec struct {
	Name, Description, Color string
}

// stateLabelSpecs lists the labels stateLabel can return. The blocked/* ones
// share a colour so that they read as one family.
var stateLabelSpecs = []stateLabelSpec{
	{labelAutomerge, "Auto-merge is on or the PR is in the merge queue", "0E8A16"},
	{blockedReview, "Waits for an independent review before auto-merge", "D93F0B"},
	{blockedFixRound, "A review or gate asked for changes; a fix round is in progress", "D93F0B"},
	{blockedConflict, "Conflicts with main or a queued PR; waits for a rebase", "D93F0B"},
	{blockedDependency, "Waits for another PR or issue, named in the body's Hold: line", "D93F0B"},
	{blockedGate, "Waits for a required local gate, such as a VM test, before enqueueing", "D93F0B"},
	{blockedMaintainer, "Waits for a maintainer decision, setting or precondition", "D93F0B"},
	{blockedChecks, "A required check failed on the head; push a fix", "D93F0B"},
	{blockedEjected, "Removed from the merge queue; push a new head or link the cause", "D93F0B"},
	{blockedEnqueue, "Stacked PR that waits for its checks or for katl-queue enqueue", "D93F0B"},
	{blockedUnknown, "katl-queue cannot say why the PR is not on auto-merge; see its comment", "D93F0B"},
}

var (
	// holdAfter is a hold that waits for another pull request or issue.
	holdAfter = regexp.MustCompile(`(?i)^after\s+#\d+`)
	// holdMaintainer is a hold that waits for a maintainer's decision, setting
	// or precondition.
	holdMaintainer = regexp.MustCompile(`(?i)\bmaintainer\b`)
)

// stateLabel is the one state label the pull request carries, the rendering of
// its state. conflict is set when it conflicts with the base branch or a
// queued pull request.
//
// A held pull request says only that it is held, since its author named what
// clears the hold. A blocked/maintainer label a person set stays while nothing
// else is derived, since only a person can know it to be true. A ready stacked pull request waits to be enqueued, having no
// auto-merge to wait on, and for any other the reason is unknown.
func stateLabel(pr openPR, conflict bool) string {
	switch pr.state(conflict) {
	case stateQueued, stateLanding:
		return labelAutomerge
	case stateParentWait, stateHeldAfter:
		return blockedDependency
	case stateHeldMaintainer, stateMaintainerLabelled:
		return blockedMaintainer
	case stateChangesRequested:
		return blockedFixRound
	case stateChecksFailed:
		return blockedChecks
	case stateConflicted, stateRemovedForConflict:
		return blockedConflict
	case stateReviewOwed, stateReviewRequested:
		return blockedReview
	case stateEjected, stateDequeued, stateSelfDequeued, stateRemoved:
		return blockedEjected
	case stateGated:
		return blockedGate
	case stateHeld:
		if slices.Contains(pr.Labels, blockedMaintainer) {
			return blockedMaintainer
		}
	case stateReady:
		if pr.Stacked {
			return blockedEnqueue
		}
	}
	return blockedUnknown
}

// stateLabels lists the labels katl-queue sets and removes.
func stateLabels() []string {
	names := make([]string, len(stateLabelSpecs))
	for i, s := range stateLabelSpecs {
		names[i] = s.Name
	}
	return names
}

// labelEdit changes a pull request's labels.
type labelEdit struct {
	Add    string
	Remove []string
}

func (e labelEdit) empty() bool { return e.Add == "" && len(e.Remove) == 0 }

func (e labelEdit) String() string {
	var parts []string
	if e.Add != "" {
		parts = append(parts, "+"+e.Add)
	}
	for _, l := range e.Remove {
		parts = append(parts, "-"+l)
	}
	return strings.Join(parts, " ")
}

// stateEdit makes the pull request's state labels match stateLabel: the
// derived label is added and every other one removed, along with the legacy
// needs-rebase label. Labels that are not state labels stay.
func stateEdit(pr openPR, conflict bool) labelEdit {
	want := stateLabel(pr, conflict)
	managed := stateLabels()

	var e labelEdit
	for _, l := range pr.Labels {
		if l != want && (l == legacyConflictLabel || slices.Contains(managed, l)) {
			e.Remove = append(e.Remove, l)
		}
	}
	if !slices.Contains(pr.Labels, want) {
		e.Add = want
	}
	return e
}

// dependencyEdits lists the changes to the blocked/dependency label alone.
// Whether a pull request depends on another follows from its stack and body
// hold, so it is known without the review and conflict state that the other
// labels need.
func dependencyEdits(w world) []action {
	var actions []action
	for _, pr := range w.PRs {
		if !w.eligible(pr) {
			continue
		}
		want := stateLabel(pr, false) == blockedDependency
		has := slices.Contains(pr.Labels, blockedDependency)
		var e labelEdit
		switch {
		case want && !has:
			e.Add = blockedDependency
		case !want && has:
			e.Remove = []string{blockedDependency}
		default:
			continue
		}
		actions = append(actions, action{Kind: actionLabel, Number: pr.Number, Labels: e, Detail: e.String()})
	}
	return actions
}

// labelEdits lists the label changes for every pull request katl-queue
// manages. conflicts holds the numbers of those that conflict, and joining
// those the same pass enqueues, which carry the label of a queued one. leaving
// holds those the same pass turns auto-merge off for.
func labelEdits(w world, conflicts, joining, leaving map[int]bool) []action {
	var actions []action
	for _, pr := range w.PRs {
		if !w.eligible(pr) {
			continue
		}
		pr.InQueue = pr.InQueue || joining[pr.Number]
		pr.AutoMerge = pr.AutoMerge && !leaving[pr.Number]
		e := stateEdit(pr, conflicts[pr.Number])
		// Some holds are no lifecycle state. The next pass names what such a
		// pull request waits for.
		if leaving[pr.Number] && e.Add == blockedUnknown {
			e.Add = ""
		}
		if !e.empty() {
			actions = append(actions, action{Kind: actionLabel, Number: pr.Number, Labels: e, Detail: e.String()})
		}
	}
	return actions
}

// legacyHolders lists the open pull requests that still carry the legacy
// needs-rebase label once the actions have run.
func legacyHolders(w world, actions []action) []int {
	var left []int
	for _, pr := range w.PRs {
		if !slices.Contains(pr.Labels, legacyConflictLabel) {
			continue
		}
		migrated := slices.ContainsFunc(actions, func(a action) bool {
			return a.Kind == actionLabel && a.Number == pr.Number && slices.Contains(a.Labels.Remove, legacyConflictLabel)
		})
		if !migrated {
			left = append(left, pr.Number)
		}
	}
	return left
}

// reportLegacy says whether the legacy label is ready to delete: no open pull
// request carries it once the actions have run.
func reportLegacy(w world, actions []action, applied bool, out io.Writer) {
	left := legacyHolders(w, actions)
	switch {
	case len(left) > 0:
		fmt.Fprintf(out, "%s stays on %s: katl-queue does not manage those pull requests\n", legacyConflictLabel, numbersList(left))
	case slices.ContainsFunc(w.PRs, func(pr openPR) bool { return slices.Contains(pr.Labels, legacyConflictLabel) }) && !applied:
		fmt.Fprintf(out, "%s would no longer label any open pull request; --apply migrates them to %s\n", legacyConflictLabel, blockedConflict)
	default:
		fmt.Fprintf(out, "no open pull request carries %s; the label is ready to delete\n", legacyConflictLabel)
	}
}

func numbersList(numbers []int) string {
	var parts []string
	for _, n := range numbers {
		parts = append(parts, fmt.Sprintf("#%d", n))
	}
	return strings.Join(parts, ", ")
}

// unknownStateNote is the comment that goes with blocked/unknown. The label
// is the only record that it was posted, so it is posted when the label is
// added and not again while the label stays.
func unknownStateNote(number int) string {
	return fmt.Sprintf("katl-queue could not derive why this pull request is not on auto-merge, so it is labelled `%[1]s`. "+
		"No hold, review, failed check, conflict or queue removal explains it. "+
		"Run `katl-queue why %[2]d` to see what GitHub reports. "+
		"If nothing blocks it, run `katl-queue enqueue %[2]d`. "+
		"Otherwise add a `Hold:` line to the description that names what it waits for.", blockedUnknown, number)
}
