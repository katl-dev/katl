package main

import (
	"context"
	"slices"
	"strings"
)

// prState is where an open pull request stands. docs/internal/pr-lifecycle.md
// describes each state and the transitions between them.
type prState string

const (
	stateDraft              prState = "draft"
	stateQueued             prState = "queued"
	stateLanding            prState = "landing"
	stateParentWait         prState = "waiting-on-parent"
	stateHeldAfter          prState = "waiting-on-dependency"
	stateHeldMaintainer     prState = "waiting-on-maintainer"
	stateHeld               prState = "held"
	stateChangesRequested   prState = "changes-requested"
	stateChecksFailed       prState = "checks-failed"
	stateConflicted         prState = "conflicted"
	stateReviewOwed         prState = "review-owed"
	stateReviewRequested    prState = "review-requested"
	stateEjected            prState = "ejected"
	stateDequeued           prState = "dequeued"
	stateSelfDequeued       prState = "dequeued-unmergeable"
	stateRemovedForConflict prState = "removed-for-conflict"
	stateRemoved            prState = "removed"
	stateGated              prState = "gated"
	stateMaintainerLabelled prState = "maintainer-labelled"
	stateReady              prState = "ready"
)

// enqueuer is who asks to take a pull request into the queue.
type enqueuer int

const (
	// byHand is someone running katl-queue enqueue, which watch also does
	// when it queues a stack again.
	byHand enqueuer = iota
	byAutopilot
)

// refuses reports whether a pull request in state s may not be enqueued. A
// state it does not name is refused. A person may retry failed checks and
// removals that autopilot leaves alone.
func (s prState) refuses(by enqueuer) bool {
	switch s {
	case stateReady, stateLanding, stateQueued, stateReviewRequested, stateRemovedForConflict, stateRemoved, stateMaintainerLabelled:
		return false
	case stateChecksFailed, stateEjected, stateDequeued, stateSelfDequeued:
		return by == byAutopilot
	}
	return true
}

// holdState classifies what a Hold: line waits for.
func holdState(reason string) prState {
	switch {
	case holdAfter.MatchString(reason):
		return stateHeldAfter
	case holdMaintainer.MatchString(reason):
		return stateHeldMaintainer
	}
	return stateHeld
}

// blockers lists every state that stands between pr and the queue, the one
// that names it first. conflict is set when it conflicts with the base branch
// or a queued pull request. Facts the caller did not read add no state.
func (pr openPR) blockers(conflict bool) []prState {
	var states []prState
	add := func(applies bool, s prState) {
		if applies {
			states = append(states, s)
		}
	}
	add(pr.Draft, stateDraft)
	add(slices.Contains(pr.Labels, blockedGate), stateGated)
	add(pr.StackWait, stateParentWait)
	if pr.Hold != "" {
		add(true, holdState(pr.Hold))
	}
	add(pr.ChangesRequested, stateChangesRequested)
	add(pr.ChecksFailed, stateChecksFailed)
	add(conflict, stateConflicted)
	add(pr.ReviewOwed, stateReviewOwed)
	add(pr.ReviewRequested, stateReviewRequested)
	add(pr.Ejected, stateEjected)
	add(pr.Dequeued, stateDequeued)
	add(pr.SelfDequeued, stateSelfDequeued)
	if pr.Removed && !pr.Ejected && !pr.Dequeued && !pr.SelfDequeued {
		forConflict := pr.Removal.Reason == removalMergeConflict || pr.Removal.Reason == removalStackInvalidated
		add(forConflict, stateRemovedForConflict)
		add(!forConflict, stateRemoved)
	}
	add(slices.Contains(pr.Labels, blockedMaintainer), stateMaintainerLabelled)
	return states
}

// state is the one state of an open pull request. Being queued, or on
// auto-merge with no failed required check, outranks what would block a new
// enqueue. A gate outranks both: only a person can set or clear it, so its
// label must not give way to another.
func (pr openPR) state(conflict bool) prState {
	switch {
	case pr.Draft:
		return stateDraft
	case slices.Contains(pr.Labels, blockedGate):
		return stateGated
	case pr.InQueue:
		return stateQueued
	case pr.AutoMerge && !pr.ChecksFailed:
		return stateLanding
	}
	if states := pr.blockers(conflict); len(states) > 0 {
		return states[0]
	}
	return stateReady
}

// refusal returns the first state that refuses by, if any.
func refusal(states []prState, by enqueuer) (prState, bool) {
	i := slices.IndexFunc(states, func(s prState) bool { return s.refuses(by) })
	if i < 0 {
		return "", false
	}
	return states[i], true
}

// reason says why pr, in the refusing state s, is not enqueued, as a phrase
// that follows its number.
func (s prState) reason(pr openPR) string {
	switch s {
	case stateDraft:
		return "is a draft; mark it ready for review"
	case stateHeldAfter, stateHeldMaintainer, stateHeld:
		return "is held: " + pr.Hold
	case stateChangesRequested:
		return "has a review that requests changes; push a fix, and have a GitHub review renewed or dismissed"
	case stateChecksFailed:
		return "has failed checks; fix them and push (katl-queue never retries checks)"
	case stateEjected:
		return "was removed from the merge queue for failed checks and no push since is recorded; fix it and push (katl-queue never retries)"
	case stateDequeued:
		return "was dequeued by hand; katl-queue leaves it out until a new head is pushed"
	case stateSelfDequeued:
		return "was dequeued by katl-queue; autopilot leaves it out until a new head is pushed"
	case stateGated:
		return "is labelled " + blockedGate + "; remove the label once the gate passes"
	}
	return "is " + strings.ReplaceAll(string(s), "-", " ")
}

// handRefusal reads what GitHub and the review records say about pr and says
// why it may not be enqueued by hand, or nothing if nothing there refuses it.
// Review approval, stack order and conflicts are admission's to judge.
func (g *gh) handRefusal(ctx context.Context, objects *scratchObjects, snap queueSnapshot, pr prResponse) (string, error) {
	facts := openPRFrom(pr)
	comments, err := g.comments(ctx, pr.Number)
	if err != nil {
		return "", err
	}
	if err := facts.readReview(comments, snap.baseTip(pr.Number), g.patchIdentity(ctx, objects)); err != nil {
		return "", err
	}
	if s, refused := refusal(facts.blockers(false), byHand); refused {
		return s.reason(facts), nil
	}
	return "", nil
}
