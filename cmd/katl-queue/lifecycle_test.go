package main

import (
	"slices"
	"testing"
)

// Every state, the facts that lead to it and whether each enqueuer may take a
// pull request there into the queue. Only a person can clear a gate, so no
// state's label may replace it.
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

			// A draft is not managed, so its labels are never edited.
			if tt.state == stateDraft {
				return
			}
			pr.Labels = append(pr.Labels, blockedGate)
			if e := stateEdit(pr, tt.conflict); e.Add != "" || slices.Contains(e.Remove, blockedGate) {
				t.Errorf("label edit of a gated pull request = %v, want only %s to stay", e, blockedGate)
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

// A refused pull request is not enqueued and loses auto-merge, and the same
// pass labels it with why, keeping a gate only a person can set again.
func TestDecideRefusedStates(t *testing.T) {
	tests := []struct {
		name      string
		autoMerge bool
		facts     func(*openPR)
		want      string
	}{
		{"changes requested", true, func(p *openPR) { p.ChangesRequested = true }, blockedFixRound},
		{"gated", true, func(p *openPR) { p.Labels = append(p.Labels, blockedGate) }, blockedGate},
		{"gated, review owed", false, func(p *openPR) { p.Labels, p.ReviewOwed = []string{blockedGate}, true }, blockedGate},
		{"gated, checks failed", true, func(p *openPR) { p.Labels, p.ChecksFailed = []string{blockedGate}, true }, blockedGate},
		{"gated, conflicting", true, func(p *openPR) { p.Labels, p.BaseRef = []string{blockedGate}, "main" }, blockedGate},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newPlanFixture(t)
			main := f.base
			if tt.name == "gated, conflicting" {
				main = f.repo.commit(f.base, map[string]string{"a": "main\n"})
			}
			pr := openPR{candidate: candidate{Number: 1, Head: f.repo.commit(f.base, map[string]string{"a": "one\n"}), AutoMerge: tt.autoMerge}, BaseRef: "main"}
			if tt.autoMerge {
				pr.Labels = []string{labelAutomerge}
			}
			tt.facts(&pr)

			d, err := decide(t.Context(), f.objects, world{Branch: "main", Base: main, PRs: []openPR{pr}})
			if err != nil {
				t.Fatal(err)
			}

			labels := slices.Clone(pr.Labels)
			disabled := false
			for _, a := range d.Actions {
				switch a.Kind {
				case actionDisable:
					disabled = true
				case actionLabel:
					labels = slices.DeleteFunc(labels, func(l string) bool { return slices.Contains(a.Labels.Remove, l) })
					if a.Labels.Add != "" {
						labels = append(labels, a.Labels.Add)
					}
				}
			}
			if len(d.Plan.Enqueue) != 0 || disabled != tt.autoMerge {
				t.Errorf("enqueue = %v, auto-merge disabled = %v; want none and %v", d.Plan.Enqueue, disabled, tt.autoMerge)
			}
			if want := []string{tt.want}; !slices.Equal(labels, want) {
				t.Errorf("labels after the pass = %q, want %q", labels, want)
			}
		})
	}
}
