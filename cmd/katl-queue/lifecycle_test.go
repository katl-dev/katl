package main

import (
	"slices"
	"testing"
)

// Every state, the facts that lead to it and whether each enqueuer may take a
// pull request there into the queue.
func TestPRLifecycle(t *testing.T) {
	removed := func(reason string) func(*openPR) {
		return func(p *openPR) {
			p.Removed, p.Removal = true, &removalEvent{Reason: reason}
		}
	}
	tests := []struct {
		state      prState
		facts      func(*openPR)
		conflict   bool
		hand, auto bool
	}{
		{state: stateReady, facts: func(*openPR) {}, hand: true, auto: true},
		{state: stateDraft, facts: func(p *openPR) { p.Draft = true }},
		{state: stateQueued, facts: func(p *openPR) { p.InQueue, p.Hold = true, "later" }, hand: true, auto: true},
		{state: stateLanding, facts: func(p *openPR) { p.AutoMerge = true }, hand: true, auto: true},
		{state: stateParentWait, facts: func(p *openPR) { p.StackWait = true }},
		{state: stateHeldAfter, facts: func(p *openPR) { p.Hold = "after #3" }},
		{state: stateHeldMaintainer, facts: func(p *openPR) { p.Hold = "maintainer setting" }},
		{state: stateHeld, facts: func(p *openPR) { p.Hold = "not yet" }},
		{state: stateChangesRequested, facts: func(p *openPR) { p.ChangesRequested = true }},
		{state: stateChecksFailed, facts: func(p *openPR) { p.ChecksFailed, p.AutoMerge = true, true }, hand: true},
		{state: stateConflicted, facts: func(*openPR) {}, conflict: true},
		{state: stateReviewOwed, facts: func(p *openPR) { p.ReviewOwed = true }},
		{state: stateReviewRequested, facts: func(p *openPR) { p.ReviewRequested = true }, hand: true, auto: true},
		{state: stateEjected, facts: func(p *openPR) { removed("failed_checks")(p); p.Ejected = true }, hand: true},
		{state: stateDequeued, facts: func(p *openPR) { removed(removalManual)(p); p.Dequeued = true }, hand: true},
		{state: stateSelfDequeued, facts: func(p *openPR) { removed(removalManual)(p); p.SelfDequeued = true }, hand: true},
		{state: stateRemovedForConflict, facts: removed(removalMergeConflict), hand: true, auto: true},
		{state: stateRemoved, facts: removed("unknown"), hand: true, auto: true},
		{state: stateGated, facts: func(p *openPR) { p.Labels = []string{blockedGate} }},
		{state: stateMaintainerLabelled, facts: func(p *openPR) { p.Labels = []string{blockedMaintainer} }, hand: true, auto: true},
	}
	for _, tt := range tests {
		t.Run(string(tt.state), func(t *testing.T) {
			var pr openPR
			tt.facts(&pr)

			if got := pr.state(tt.conflict); got != tt.state {
				t.Fatalf("state() = %s, want %s", got, tt.state)
			}
			for by, want := range map[enqueuer]bool{byHand: tt.hand, byAutopilot: tt.auto} {
				if got := !tt.state.refuses(by); got != want {
					t.Errorf("enqueue by %d allowed = %v, want %v", by, got, want)
				}
			}
		})
	}
}

// Auto-merge outranks what blocks a new enqueue in the state, but must not
// hide it from the refusal.
func TestRefusalSeesPastLanding(t *testing.T) {
	pr := openPR{candidate: candidate{AutoMerge: true, ChangesRequested: true}, ReviewRequested: true}

	if got := pr.state(false); got != stateLanding {
		t.Errorf("state() = %s, want %s", got, stateLanding)
	}
	if got, refused := refusal(pr.blockers(false), byHand); !refused || got != stateChangesRequested {
		t.Errorf("refusal() = %s, %v; want %s", got, refused, stateChangesRequested)
	}
}

func TestDecideRefusedStates(t *testing.T) {
	tests := []struct {
		name  string
		facts func(*openPR)
	}{
		{"changes requested", func(p *openPR) { p.ChangesRequested = true }},
		{"gated", func(p *openPR) { p.Labels = []string{blockedGate} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newPlanFixture(t)
			pr := openPR{candidate: candidate{Number: 1, Head: f.repo.commit(f.base, map[string]string{"one": "1\n"}), AutoMerge: true}, BaseRef: "main"}
			tt.facts(&pr)

			d, err := decide(t.Context(), f.objects, world{Branch: "main", Base: f.base, PRs: []openPR{pr}})
			if err != nil {
				t.Fatal(err)
			}

			var kinds []actionKind
			for _, a := range d.Actions {
				kinds = append(kinds, a.Kind)
			}
			if len(d.Plan.Enqueue) != 0 || !slices.Contains(kinds, actionDisable) {
				t.Errorf("enqueue = %v, actions = %v; want no enqueue and auto-merge disabled", d.Plan.Enqueue, kinds)
			}
		})
	}
}
