package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/queuemarker"
	"github.com/katl-dev/katl/internal/reviewrecord"
)

func TestStateLabel(t *testing.T) {
	removed := func(reason string) func(*openPR) {
		return func(p *openPR) { p.Removed = true; p.Removal = &removalEvent{Reason: reason} }
	}
	tests := []struct {
		name     string
		pr       func(*openPR)
		conflict bool
		want     string
	}{
		{"queued", func(p *openPR) { p.InQueue = true }, false, labelAutomerge},
		{"auto-merge on", func(p *openPR) { p.AutoMerge = true }, false, labelAutomerge},
		{"review requested", func(p *openPR) { p.ReviewRequested = true }, false, blockedReview},
		{"review owed", func(p *openPR) { p.ReviewOwed = true }, false, blockedReview},
		{"changes requested", func(p *openPR) { p.ChangesRequested = true }, false, blockedFixRound},
		{"conflict", func(p *openPR) {}, true, blockedConflict},
		{"stack parent", func(p *openPR) { p.StackWait = true }, false, blockedDependency},
		{"hold after a pull request", func(p *openPR) { p.Hold = "after #12 (needs its schema)" }, false, blockedDependency},
		{"hold after an issue, any case", func(p *openPR) { p.Hold = "After #7" }, false, blockedDependency},
		{"hold on a maintainer", func(p *openPR) { p.Hold = "maintainer must set the repository variable" }, false, blockedMaintainer},
		{"failed required check", func(p *openPR) { p.ChecksFailed = true }, false, blockedChecks},
		{"removed from the queue", removed("failed_checks"), false, blockedEjected},
		{"dequeued by hand", removed("manual"), false, blockedEjected},
		{"removed for a merge conflict", removed("merge_conflict"), false, blockedConflict},
		{"removed because its stack changed below it", removed("stack_invalidated"), false, blockedConflict},
		{"nothing explains it", func(p *openPR) {}, false, blockedUnknown},
		{"hand-set gate", func(p *openPR) { p.Labels = []string{blockedGate} }, false, blockedGate},
		{"hand-set maintainer", func(p *openPR) { p.Labels = []string{blockedMaintainer} }, false, blockedMaintainer},
		{"hold that names neither", func(p *openPR) { p.Hold = "awaiting the vmtest gate" }, false, blockedUnknown},
		{"hold word inside another word", func(p *openPR) { p.Hold = "awaiting the maintainers' tooling" }, false, blockedUnknown},
		{"hold with no reason", func(p *openPR) { p.Hold = "no reason given" }, false, blockedUnknown},
		{"hold that names neither keeps a hand-set gate", func(p *openPR) {
			p.Hold = "awaiting the vmtest gate"
			p.Labels = []string{blockedGate}
		}, false, blockedGate},

		// A stacked pull request has no auto-merge, so one with nothing in its
		// way waits for enqueue.
		{"stacked with nothing in its way", func(p *openPR) { p.Stacked = true }, false, blockedEnqueue},
		{"stacked with a failed required check", func(p *openPR) { p.Stacked, p.ChecksFailed = true, true }, false, blockedChecks},
		{"stacked with a hold that names neither", func(p *openPR) { p.Stacked, p.Hold = true, "awaiting the vmtest gate" }, false, blockedUnknown},
		{"stacked waiting for a parent", func(p *openPR) { p.Stacked, p.StackWait = true, true }, false, blockedDependency},
		{"stacked with a hand-set gate", func(p *openPR) { p.Stacked, p.Labels = true, []string{blockedGate} }, false, blockedGate},

		// Overlapping states: the first in the fixed order wins.
		{"auto-merge hides review and conflict", func(p *openPR) { p.AutoMerge = true; p.ReviewRequested = true }, true, labelAutomerge},
		{"queued hides everything", func(p *openPR) {
			p.InQueue = true
			p.ChangesRequested = true
			p.ChecksFailed = true
			p.Hold = "after #3"
		}, true, labelAutomerge},
		{"auto-merge with a failed check is blocked", func(p *openPR) { p.AutoMerge = true; p.ChecksFailed = true }, false, blockedChecks},
		{"stack parent before an unnamed hold", func(p *openPR) { p.StackWait = true; p.Hold = "awaiting the vmtest gate" }, true, blockedDependency},
		{"hold decides alone", func(p *openPR) {
			p.Hold = "after #3"
			p.ChangesRequested, p.ChecksFailed, p.ReviewOwed = true, true, true
		}, true, blockedDependency},
		{"unnamed hold hides the other reasons", func(p *openPR) {
			p.Hold = "awaiting the vmtest gate"
			p.ChecksFailed, p.ReviewOwed = true, true
		}, true, blockedUnknown},
		{"changes requested before a failed check", func(p *openPR) { p.ChangesRequested = true; p.ChecksFailed = true }, true, blockedFixRound},
		{"failed check before conflict", func(p *openPR) { p.ChecksFailed = true }, true, blockedChecks},
		{"conflict before review", func(p *openPR) { p.ReviewRequested = true; p.ReviewOwed = true }, true, blockedConflict},
		{"review before removal", func(p *openPR) { removed("failed_checks")(p); p.ReviewOwed = true }, false, blockedReview},
		{"failed check before removal", func(p *openPR) { removed("failed_checks")(p); p.ChecksFailed = true }, false, blockedChecks},
		{"hand-set gate before a derived reason", func(p *openPR) { p.ReviewRequested = true; p.Labels = []string{blockedGate} }, false, blockedGate},
		{"gate before maintainer when both are hand-set", func(p *openPR) { p.Labels = []string{blockedMaintainer, blockedGate} }, false, blockedGate},
		{"hand-set gate before auto-merge", func(p *openPR) { p.AutoMerge = true; p.Labels = []string{blockedGate} }, false, blockedGate},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var pr openPR
			tt.pr(&pr)

			if got := stateLabel(pr, tt.conflict); got != tt.want {
				t.Errorf("stateLabel = %q, want %q", got, tt.want)
			}
		})
	}
}

// Every state is set at once and then cleared in order, which fixes the order
// in which the states win independently of any pair of them.
func TestStateLabelOrder(t *testing.T) {
	pr := openPR{
		candidate: candidate{ChecksFailed: true, ChangesRequested: true, Hold: "after #3", Labels: []string{blockedGate}},
		StackWait: true, ReviewRequested: true, Removed: true, Stacked: true,
		Removal: &removalEvent{Reason: "failed_checks"},
	}
	steps := []struct {
		want  string
		clear func(*openPR)
	}{
		{blockedGate, func(p *openPR) { p.Labels = nil }},
		{blockedDependency, func(p *openPR) { p.StackWait = false }},
		{blockedDependency, func(p *openPR) { p.Hold = "" }},
		{blockedFixRound, func(p *openPR) { p.ChangesRequested = false }},
		{blockedChecks, func(p *openPR) { p.ChecksFailed = false }},
		{blockedReview, func(p *openPR) { p.ReviewRequested = false }},
		{blockedEjected, func(p *openPR) { p.Removed = false }},
		{blockedEnqueue, func(p *openPR) { p.Stacked = false }},
		{blockedUnknown, func(p *openPR) {}},
	}
	for i, step := range steps {
		if got := stateLabel(pr, false); got != step.want {
			t.Fatalf("step %d: stateLabel = %q, want %q", i, got, step.want)
		}
		step.clear(&pr)
	}
}

func TestStateLabelsAreProvisioned(t *testing.T) {
	var states []string
	for _, f := range []func(*openPR){
		func(p *openPR) { p.InQueue = true },
		func(p *openPR) { p.ReviewOwed = true },
		func(p *openPR) { p.ChangesRequested = true },
		func(p *openPR) { p.StackWait = true },
		func(p *openPR) { p.Hold = "maintainer" },
		func(p *openPR) { p.ChecksFailed = true },
		func(p *openPR) { p.Removed, p.Removal = true, &removalEvent{Reason: "failed_checks"} },
		func(p *openPR) {},
		func(p *openPR) { p.Labels = []string{blockedGate} },
		func(p *openPR) { p.Stacked = true },
	} {
		var pr openPR
		f(&pr)
		states = append(states, stateLabel(pr, false))
	}
	states = append(states, stateLabel(openPR{}, true))

	for _, l := range states {
		if !slices.Contains(stateLabels(), l) {
			t.Errorf("%q has no entry in stateLabelSpecs, so it is never created", l)
		}
	}
}

func TestStateEdit(t *testing.T) {
	tests := []struct {
		name       string
		labels     []string
		pr         func(*openPR)
		conflict   bool
		wantAdd    string
		wantRemove []string
	}{
		{name: "unknown is added", wantAdd: blockedUnknown},
		{name: "unrelated labels stay", labels: []string{"bug", "area: ci", "user-facing", blockedUnknown}},
		{name: "derived label is added", pr: func(p *openPR) { p.ReviewOwed = true }, wantAdd: blockedReview},
		{name: "derived label already present", labels: []string{blockedReview}, pr: func(p *openPR) { p.ReviewOwed = true }},
		{
			name: "stale label is replaced", labels: []string{"bug", blockedReview},
			pr: func(p *openPR) { p.ChangesRequested = true }, wantAdd: blockedFixRound, wantRemove: []string{blockedReview},
		},
		{
			name: "stale labels are replaced by unknown", labels: []string{blockedReview, blockedConflict, blockedFixRound, blockedDependency, blockedChecks, blockedEjected},
			wantAdd: blockedUnknown, wantRemove: []string{blockedReview, blockedConflict, blockedFixRound, blockedDependency, blockedChecks, blockedEjected},
		},
		{name: "one label only", labels: []string{blockedReview, blockedConflict}, conflict: true, wantRemove: []string{blockedReview}},
		{name: "hand-set gate stays", labels: []string{blockedGate}},
		{name: "hand-set gate beats hand-set maintainer", labels: []string{blockedGate, blockedMaintainer}, wantRemove: []string{blockedMaintainer}},
		{
			name: "hand-set gate replaces a derived reason", labels: []string{blockedReview, blockedGate},
			pr: func(p *openPR) { p.ReviewRequested = true }, wantRemove: []string{blockedReview},
		},
		{
			name: "hand-set maintainer stays under a hold that names neither", labels: []string{blockedMaintainer},
			pr: func(p *openPR) { p.Hold = "awaiting the vmtest gate" },
		},
		{name: "unmanaged blocked label stays", labels: []string{"blocked/permission", blockedUnknown}},
		{
			name: "queued pull request keeps only its gate", labels: []string{blockedReview, blockedGate, blockedMaintainer, "bug"},
			pr: func(p *openPR) { p.InQueue = true }, wantRemove: []string{blockedReview, blockedMaintainer},
		},
		{
			name: "automerge is replaced when auto-merge turns off", labels: []string{labelAutomerge},
			pr: func(p *openPR) { p.ReviewRequested = true }, wantAdd: blockedReview, wantRemove: []string{labelAutomerge},
		},
		{name: "automerge stays", labels: []string{labelAutomerge}, pr: func(p *openPR) { p.AutoMerge = true }},
		{
			name: "needs-rebase migrates to blocked/conflict", labels: []string{legacyConflictLabel},
			conflict: true, wantAdd: blockedConflict, wantRemove: []string{legacyConflictLabel},
		},
		{
			name: "needs-rebase goes when the conflict is gone", labels: []string{legacyConflictLabel, "bug"},
			wantAdd: blockedUnknown, wantRemove: []string{legacyConflictLabel},
		},
		{
			name: "needs-rebase goes with a derived conflict already labelled", labels: []string{legacyConflictLabel, blockedConflict},
			conflict: true, wantRemove: []string{legacyConflictLabel},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := openPR{candidate: candidate{Labels: tt.labels}}
			if tt.pr != nil {
				tt.pr(&pr)
			}

			got := stateEdit(pr, tt.conflict)

			if got.Add != tt.wantAdd || !slices.Equal(got.Remove, tt.wantRemove) {
				t.Errorf("stateEdit = +%q -%q, want +%q -%q", got.Add, got.Remove, tt.wantAdd, tt.wantRemove)
			}
		})
	}
}

func TestStateEditLeavesOneStateLabel(t *testing.T) {
	prior := append(stateLabels(), legacyConflictLabel, "bug", "blocked/permission")
	states := []func(*openPR){
		func(p *openPR) { p.InQueue = true },
		func(p *openPR) { p.StackWait = true },
		func(p *openPR) { p.ChecksFailed = true },
		func(p *openPR) { p.ReviewOwed = true },
		func(p *openPR) {},
	}
	for i, state := range states {
		pr := openPR{candidate: candidate{Labels: slices.Clone(prior)}}
		state(&pr)

		edit := stateEdit(pr, false)
		labels := slices.DeleteFunc(slices.Clone(pr.Labels), func(l string) bool { return slices.Contains(edit.Remove, l) })
		if edit.Add != "" {
			labels = append(labels, edit.Add)
		}

		var carried []string
		for _, l := range labels {
			if slices.Contains(stateLabels(), l) {
				carried = append(carried, l)
			}
		}
		if len(carried) != 1 {
			t.Errorf("state %d: state labels = %v, want exactly one", i, carried)
		}
		for _, other := range []string{"bug", "blocked/permission"} {
			if !slices.Contains(labels, other) {
				t.Errorf("state %d: %q was removed", i, other)
			}
		}
		if slices.Contains(labels, legacyConflictLabel) {
			t.Errorf("state %d: %q stays", i, legacyConflictLabel)
		}
	}
}

func TestStateEditConverges(t *testing.T) {
	pr := openPR{candidate: candidate{Labels: []string{"bug", legacyConflictLabel}}, ReviewRequested: true}

	edit := stateEdit(pr, true)
	pr.Labels = slices.DeleteFunc(slices.Clone(pr.Labels), func(l string) bool { return slices.Contains(edit.Remove, l) })
	if edit.Add != "" {
		pr.Labels = append(pr.Labels, edit.Add)
	}

	if again := stateEdit(pr, true); !again.empty() {
		t.Errorf("a second edit of %v = %v, want none", pr.Labels, again)
	}
	if want := []string{"bug", blockedConflict}; !slices.Equal(pr.Labels, want) {
		t.Errorf("labels = %v, want %v", pr.Labels, want)
	}
}

// labelStore is the labels and comments of pull requests, changed by the
// applier through the same effects interface the GitHub CLI implements.
type labelStore struct {
	*recorder
	labels   map[int][]string
	comments map[int][]string
}

func (s *labelStore) AddLabel(ctx context.Context, n int, l string) error {
	s.labels[n] = append(s.labels[n], l)
	return s.recorder.AddLabel(ctx, n, l)
}

func (s *labelStore) RemoveLabel(ctx context.Context, n int, l string) error {
	s.labels[n] = slices.DeleteFunc(s.labels[n], func(have string) bool { return have == l })
	return s.recorder.RemoveLabel(ctx, n, l)
}

func (s *labelStore) Comment(ctx context.Context, n int, body string) error {
	s.comments[n] = append(s.comments[n], body)
	return s.recorder.Comment(ctx, n, body)
}

func TestApplyLeavesOneStateLabel(t *testing.T) {
	f := newDecideFixture(t)
	labelled := func(labels ...string) func(*openPR) {
		return func(p *openPR) { p.Labels = labels }
	}
	prs := []openPR{
		f.clean(1, "b1", func(p *openPR) { p.AutoMerge = true; p.Labels = []string{blockedReview, blockedGate, "bug"} }),
		f.clean(2, "b2", func(p *openPR) { p.ChecksFailed = true; p.Labels = []string{labelAutomerge, blockedReview} }),
		f.clean(3, "b3", func(p *openPR) {
			p.ReviewRequested = true
			p.Deps = []int{4}
			p.Labels = []string{blockedConflict, legacyConflictLabel}
		}),
		f.stale(4, labelled()),
		f.clean(5, "b5", func(p *openPR) { p.Hold = "after #3"; p.Labels = []string{blockedUnknown} }),
		f.clean(6, "b6", func(p *openPR) { p.Hold = "awaiting the vmtest gate" }),
		f.clean(7, "b7", removedWith(checksRemoval, recordedAtHead)),
		f.clean(8, "b8", func(p *openPR) { p.Draft = true; p.Labels = []string{blockedReview} }),
	}
	store := &labelStore{recorder: &recorder{}, labels: map[int][]string{}, comments: map[int][]string{}}
	for _, pr := range prs {
		store.labels[pr.Number] = slices.Clone(pr.Labels)
	}
	w := world{PRs: prs}

	d := f.decide(w)
	if err := apply(t.Context(), store, d.Actions, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}

	stateLabelOf := func(n int) []string {
		var got []string
		for _, l := range store.labels[n] {
			if slices.Contains(stateLabels(), l) {
				got = append(got, l)
			}
		}
		return got
	}
	want := map[int]string{
		1: blockedGate,
		2: blockedChecks,
		3: blockedReview,
		4: blockedConflict,
		5: blockedDependency,
		6: blockedUnknown,
		7: blockedEjected,
		// A pull request katl-queue does not manage keeps the label it has.
		8: blockedReview,
	}
	for n, label := range want {
		if got := stateLabelOf(n); !slices.Equal(got, []string{label}) {
			t.Errorf("#%d state labels = %v, want [%s]", n, got, label)
		}
	}
	if !slices.Contains(store.labels[1], "bug") {
		t.Errorf("#1 labels = %v, want the unrelated label kept", store.labels[1])
	}
	if slices.Contains(store.labels[3], legacyConflictLabel) {
		t.Errorf("#3 labels = %v, want the legacy label removed", store.labels[3])
	}
	notes := map[int]int{}
	for n, comments := range store.comments {
		for _, c := range comments {
			if strings.Contains(c, blockedUnknown) {
				notes[n]++
				if !strings.Contains(c, fmt.Sprintf("katl-queue why %d", n)) {
					t.Errorf("#%d note = %q, want it to say what to check", n, c)
				}
			}
		}
	}
	if !maps.Equal(notes, map[int]int{6: 1}) {
		t.Errorf("notes per pull request = %v, want one on #6, the only one nothing explains", notes)
	}

	// Another pass finds nothing to change and posts no further comment.
	for i := range w.PRs {
		w.PRs[i].Labels = store.labels[w.PRs[i].Number]
	}
	again := f.decide(w)
	for _, a := range again.Actions {
		if a.Kind == actionLabel {
			t.Errorf("a second pass still changes labels: %v", a)
		}
	}
}

func reviewComment(verdict reviewrecord.Verdict, head string) reviewrecord.Comment {
	const base = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	marker := queuemarker.Marker{Kind: "review", Value: string(verdict) + ":" + head + ":" + base}
	return reviewrecord.Comment{ID: 1, Author: "reviewer", Member: true, Body: "## Review\n\n" + marker.String()}
}

func TestReadReview(t *testing.T) {
	const (
		head  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		older = "cccccccccccccccccccccccccccccccccccccccc"
	)
	tests := []struct {
		name         string
		comments     []reviewrecord.Comment
		decided      bool
		wantApproved bool
		wantChanges  bool
	}{
		{name: "no review"},
		{name: "approved head", comments: []reviewrecord.Comment{reviewComment(reviewrecord.Approved, head)}, wantApproved: true},
		{name: "changes requested on head", comments: []reviewrecord.Comment{reviewComment(reviewrecord.ChangesRequested, head)}, wantChanges: true},
		{name: "approval of an older head", comments: []reviewrecord.Comment{reviewComment(reviewrecord.Approved, older)}},
		{name: "changes requested of an older head", comments: []reviewrecord.Comment{reviewComment(reviewrecord.ChangesRequested, older)}},
		{
			name: "not a member", wantApproved: false,
			comments: []reviewrecord.Comment{{ID: 1, Author: "stranger", Body: reviewComment(reviewrecord.Approved, head).Body}},
		},
		{name: "GitHub review requests changes", decided: true, wantChanges: true},
		{
			name: "GitHub decision survives an approval", decided: true, wantApproved: true, wantChanges: true,
			comments: []reviewrecord.Comment{reviewComment(reviewrecord.Approved, head)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := openPR{candidate: candidate{Head: head, ChangesRequested: tt.decided}}

			if err := pr.readReview(tt.comments, "", nil); err != nil {
				t.Fatal(err)
			}

			if pr.ReviewApproved != tt.wantApproved || pr.ChangesRequested != tt.wantChanges {
				t.Errorf("approved = %v, changes requested = %v; want %v, %v", pr.ReviewApproved, pr.ChangesRequested, tt.wantApproved, tt.wantChanges)
			}
		})
	}
}

func TestWorldFromReadsBlockedState(t *testing.T) {
	var requested, changes, held, stacked prResponse
	stacked.Stack = &struct {
		Number int `json:"number"`
	}{57}
	requested.ReviewRequests.TotalCount = 1
	changes.ReviewDecision = "CHANGES_REQUESTED"
	held.Body = "Hold: after #9 (needs the schema)\n\nBody."
	for i, pr := range []*prResponse{&requested, &changes, &held, &stacked} {
		pr.Number, pr.HeadRefName, pr.BaseRefName = 10+i, "branch", "main"
	}

	w := worldFrom(queueSnapshot{Branch: "main", PRs: []prResponse{requested, changes, held, stacked}}, "")

	if got := w.PRs[0]; !got.ReviewRequested || got.ChangesRequested {
		t.Errorf("requested review: ReviewRequested = %v, ChangesRequested = %v", got.ReviewRequested, got.ChangesRequested)
	}
	if got := w.PRs[1]; got.ReviewRequested || !got.ChangesRequested {
		t.Errorf("GitHub changes requested: ReviewRequested = %v, ChangesRequested = %v", got.ReviewRequested, got.ChangesRequested)
	}
	if got := stateLabel(w.PRs[2], false); got != blockedDependency {
		t.Errorf("held pull request: stateLabel = %q, want %q", got, blockedDependency)
	}
	if got := stateLabel(w.PRs[3], false); got != blockedEnqueue {
		t.Errorf("stacked pull request: stateLabel = %q, want %q", got, blockedEnqueue)
	}
}

func TestSettleRecordsRebaseConflict(t *testing.T) {
	pr := openPR{candidate: candidate{Head: "h2"}}

	pr.settle([]queuemarker.Marker{{Kind: "needs-rebase", Value: "h1"}})
	if pr.RebaseConflicted {
		t.Error("RebaseConflicted for a conflict recorded at an older head; a new head is rebased again")
	}

	pr.settle([]queuemarker.Marker{{Kind: "needs-rebase", Value: "h2"}})
	if !pr.RebaseConflicted {
		t.Error("RebaseConflicted = false for a conflict recorded at this head")
	}
}

func TestDecideLabels(t *testing.T) {
	f := newDecideFixture(t)
	labelled := func(labels ...string) func(*openPR) {
		return func(p *openPR) { p.Labels = labels }
	}
	w := world{
		PRs: []openPR{
			f.clean(1, "b", labelled(blockedReview)),
			f.clean(2, "b2", func(p *openPR) { p.InQueue = true; p.Labels = []string{blockedReview, "bug"} }),
			f.clean(3, "b3", func(p *openPR) { p.ReviewRequested = true }),
			f.stale(4, labelled(legacyConflictLabel)),
			f.clean(5, "b5", func(p *openPR) { p.Draft = true; p.ReviewRequested = true }),
			f.clean(6, "b6", func(p *openPR) { p.Hold = "after #3" }),
		},
		Queue: []queuedPR{{Number: 2, Head: f.pr(2, "b2", 0).Head}},
	}

	got := map[int]string{}
	for _, a := range f.decide(w).Actions {
		if a.Kind == actionLabel {
			got[a.Number] = a.Labels.String()
		}
	}

	want := map[int]string{
		1: "+automerge -blocked/review",      // nothing holds it, so this pass enqueues it
		2: "+automerge -blocked/review",      // queued
		3: "+automerge",                      // a requested review does not keep it from auto-merge
		4: "+blocked/conflict -needs-rebase", // migrated
		6: "+blocked/dependency",
	}
	if !maps.Equal(got, want) {
		t.Errorf("label actions = %v, want %v; a draft is left alone", got, want)
	}
}

func TestLabelEditsJoining(t *testing.T) {
	w := world{Branch: "main", PRs: []openPR{{candidate: candidate{Number: 1}, BaseRef: "main"}}}

	only := labelEdits(w, nil, nil, nil)
	joining := labelEdits(w, nil, map[int]bool{1: true}, nil)

	if len(only) != 1 || only[0].Labels.Add != blockedUnknown {
		t.Errorf("labels without an enqueue = %v, want +%s", only, blockedUnknown)
	}
	if len(joining) != 1 || joining[0].Labels.Add != labelAutomerge {
		t.Errorf("labels with an enqueue = %v, want +%s", joining, labelAutomerge)
	}
}

func TestReportLegacy(t *testing.T) {
	labelled := openPR{candidate: candidate{Number: 4, Labels: []string{legacyConflictLabel}}}
	migrate := []action{{Kind: actionLabel, Number: 4, Labels: labelEdit{Remove: []string{legacyConflictLabel}}}}
	tests := []struct {
		name    string
		prs     []openPR
		actions []action
		applied bool
		want    string
	}{
		{"nobody carries it", []openPR{{}}, nil, true, "ready to delete"},
		{"migrated", []openPR{labelled}, migrate, true, "ready to delete"},
		{"dry run", []openPR{labelled}, migrate, false, "--apply migrates"},
		{"unmanaged pull request keeps it", []openPR{labelled}, nil, true, "stays on #4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder

			reportLegacy(world{PRs: tt.prs}, tt.actions, tt.applied, &out)

			if !strings.Contains(out.String(), tt.want) {
				t.Errorf("report = %q, want it to say %q", out.String(), tt.want)
			}
		})
	}
}

func TestReadComments(t *testing.T) {
	const (
		head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		base = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	conflictMarker := queuemarker.Marker{Kind: "needs-rebase", Value: head}
	approval := queuemarker.Marker{Kind: "review", Value: "approved:" + head + ":" + base}
	comments := `[[
 {"id": 1, "body": "` + conflictMarker.String() + `\nconflicts", "author_association": "OWNER", "user": {"login": "queue-bot"}},
 {"id": 2, "body": "` + conflictMarker.String() + `\nforged", "author_association": "NONE", "user": {"login": "stranger"}},
 {"id": 3, "body": "## Review: approved\n\n` + approval.String() + `", "author_association": "MEMBER", "user": {"login": "reviewer"}}
]]`
	tests := []struct {
		name         string
		file         string
		markerAuthor string
		// comments overrides the conversation.
		comments string
		want     openPR
		wantRead []string
	}{
		{
			name:         "workflow ignores markers from the bot and unrelated authors",
			markerAuthor: "maintainer",
			want:         openPR{ReviewApproved: true},
			wantRead:     []string{"issues/12/comments"},
		},
		{
			name:         "workflow reads maintainer markers",
			markerAuthor: "maintainer",
			comments:     strings.ReplaceAll(comments, "queue-bot", "maintainer"),
			want:         openPR{ReviewApproved: true, RebaseConflicted: true},
			wantRead:     []string{"issues/12/comments"},
		},
		{
			name:     "approved head, paths unread",
			want:     openPR{RebaseConflicted: true, ReviewApproved: true},
			wantRead: []string{"issues/12/comments"},
		},
		{
			name: "review owed for a risky path", file: "cmd/katl-queue/main.go", comments: `[[]]`,
			want:     openPR{ReviewOwed: true},
			wantRead: []string{"issues/12/comments"},
		},
		{
			name: "no review owed for other paths", file: "docs/development/agent-roles.md", comments: `[[]]`,
			wantRead: []string{"issues/12/comments"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, body string) string {
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			}
			conversation := comments
			if tt.comments != "" {
				conversation = tt.comments
			}
			log := fakeGH(t, map[string]string{
				"repos/katl-dev/katl/issues/12/comments?per_page=100": write("comments.json", conversation),
			}, "", 0, "")
			g := newGH()
			g.viewer = "queue-bot"
			g.markerAuthor = tt.markerAuthor
			pr := openPR{candidate: candidate{Number: 12, Head: head}, HeadRef: "branch"}
			baseTip := base
			var objects *scratchObjects
			if tt.file != "" {
				f := newPlanFixture(t)
				pr.Head = f.repo.commit(f.base, map[string]string{tt.file: "change\n"})
				baseTip = f.base
				stackCheckout(t, f.repo)
				var err error
				objects, err = newRemoteObjects()
				if err != nil {
					t.Fatal(err)
				}
				defer objects.Close()
			}

			if err := g.readComments(t.Context(), &pr, baseTip, objects); err != nil {
				t.Fatal(err)
			}

			if pr.ReviewApproved != tt.want.ReviewApproved || pr.ReviewOwed != tt.want.ReviewOwed || pr.RebaseConflicted != tt.want.RebaseConflicted {
				t.Errorf("approved = %v, owed = %v, rebase conflicted = %v; want %v, %v, %v",
					pr.ReviewApproved, pr.ReviewOwed, pr.RebaseConflicted, tt.want.ReviewApproved, tt.want.ReviewOwed, tt.want.RebaseConflicted)
			}
			raw, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			var read []string
			for line := range strings.Lines(string(raw)) {
				endpoint := strings.Fields(line)[3]
				read = append(read, strings.TrimSuffix(strings.TrimPrefix(endpoint, "repos/katl-dev/katl/"), "?per_page=100"))
			}
			if !slices.Equal(read, tt.wantRead) {
				t.Errorf("reads = %v, want %v", read, tt.wantRead)
			}
		})
	}
}
