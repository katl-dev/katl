package main

import (
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// The blocked/<reason> labels are the visible form of why an open pull
// request is neither in the merge queue nor on auto-merge. katl-queue derives
// them from the pull request's state, so they cannot drift from it.
const (
	blockedReview     = "blocked/review"
	blockedFixRound   = "blocked/fix-round"
	blockedConflict   = "blocked/conflict"
	blockedDependency = "blocked/dependency"
	blockedGate       = "blocked/gate"
	blockedMaintainer = "blocked/maintainer"

	// legacyConflictLabel is the label blockedConflict replaced.
	legacyConflictLabel = "needs-rebase"
)

var blockedLabels = []string{blockedReview, blockedFixRound, blockedConflict, blockedDependency, blockedGate, blockedMaintainer}

var (
	// holdAfter is a hold that waits for another pull request or issue.
	holdAfter = regexp.MustCompile(`(?i)^after\s+#\d+`)
	// holdMaintainer is a hold that waits for a maintainer's decision, setting
	// or precondition.
	holdMaintainer = regexp.MustCompile(`(?i)\bmaintainer\b`)
)

// blockedReason is the blocked/* label that names why the pull request
// waits, or empty when its state names none. conflict is set when the pull
// request conflicts with the base branch or a queued pull request.
//
// A pull request waiting for a stack parent is dependent whatever else is
// true. A declared hold decides alone: the author named what clears it, so the
// state behind it says nothing more. A hold that names neither a dependency
// nor a maintainer, such as one awaiting a gate, has no derived reason.
func blockedReason(pr openPR, conflict bool) string {
	switch {
	case pr.InQueue || pr.AutoMerge:
		return ""
	case pr.StackWait:
		return blockedDependency
	case pr.Hold != "":
		switch {
		case holdAfter.MatchString(pr.Hold):
			return blockedDependency
		case holdMaintainer.MatchString(pr.Hold):
			return blockedMaintainer
		}
		return ""
	case pr.ChangesRequested:
		return blockedFixRound
	case conflict:
		return blockedConflict
	case pr.ReviewRequested || pr.ReviewOwed:
		return blockedReview
	}
	return ""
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

// blockedEdit makes the pull request's blocked/* labels match blockedReason:
// the derived label is added and every other one removed, along with the
// legacy needs-rebase label. A pull request with no derived reason keeps
// blocked/gate and blocked/maintainer, which only a person can know to be
// true, unless it is queued or on auto-merge, where no blocked/* label is.
func blockedEdit(pr openPR, conflict bool) labelEdit {
	want := blockedReason(pr, conflict)
	idle := pr.InQueue || pr.AutoMerge

	var e labelEdit
	for _, l := range pr.Labels {
		switch {
		case l == want:
		case l == legacyConflictLabel:
			e.Remove = append(e.Remove, l)
		case !slices.Contains(blockedLabels, l):
		case want == "" && !idle && (l == blockedGate || l == blockedMaintainer):
		default:
			e.Remove = append(e.Remove, l)
		}
	}
	if want != "" && !slices.Contains(pr.Labels, want) {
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
		want := blockedReason(pr, false) == blockedDependency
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
// manages. conflicts holds the numbers of those that conflict.
func labelEdits(w world, conflicts map[int]bool) []action {
	var actions []action
	for _, pr := range w.PRs {
		if !w.eligible(pr) {
			continue
		}
		if e := blockedEdit(pr, conflicts[pr.Number]); !e.empty() {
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
