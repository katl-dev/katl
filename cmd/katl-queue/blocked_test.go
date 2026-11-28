package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/queuemarker"
	"github.com/katl-dev/katl/internal/reviewrecord"
)

func TestBlockedReason(t *testing.T) {
	tests := []struct {
		name     string
		pr       func(*openPR)
		conflict bool
		want     string
	}{
		{"nothing to wait for", func(p *openPR) {}, false, ""},
		{"review requested", func(p *openPR) { p.ReviewRequested = true }, false, blockedReview},
		{"review owed", func(p *openPR) { p.ReviewOwed = true }, false, blockedReview},
		{"changes requested", func(p *openPR) { p.ChangesRequested = true }, false, blockedFixRound},
		{"conflict", func(p *openPR) {}, true, blockedConflict},
		{"stack parent", func(p *openPR) { p.StackWait = true }, false, blockedDependency},
		{"stack parent before an unnamed hold", func(p *openPR) { p.StackWait = true; p.Hold = "awaiting the vmtest gate" }, true, blockedDependency},
		{"hold after a pull request", func(p *openPR) { p.Hold = "after #12 (needs its schema)" }, false, blockedDependency},
		{"hold after an issue, any case", func(p *openPR) { p.Hold = "After #7" }, false, blockedDependency},
		{"hold on a maintainer", func(p *openPR) { p.Hold = "maintainer must set the repository variable" }, false, blockedMaintainer},
		{"hold that names neither", func(p *openPR) { p.Hold = "awaiting the vmtest gate" }, false, ""},
		{"hold with no reason", func(p *openPR) { p.Hold = "no reason given" }, false, ""},
		{"hold word inside another word", func(p *openPR) { p.Hold = "awaiting the maintainers' tooling" }, false, ""},

		// The first reason that applies wins.
		{"hold decides alone", func(p *openPR) { p.Hold = "after #3"; p.ChangesRequested = true; p.ReviewOwed = true }, true, blockedDependency},
		{"unnamed hold hides the other reasons", func(p *openPR) { p.Hold = "awaiting the vmtest gate"; p.ReviewOwed = true }, true, ""},
		{"changes requested before conflict", func(p *openPR) { p.ChangesRequested = true }, true, blockedFixRound},
		{"conflict before review", func(p *openPR) { p.ReviewRequested = true; p.ReviewOwed = true }, true, blockedConflict},

		{"queued", func(p *openPR) { p.InQueue = true; p.ChangesRequested = true; p.Hold = "after #3" }, true, ""},
		{"auto-merge on", func(p *openPR) { p.AutoMerge = true; p.ReviewRequested = true }, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var pr openPR
			tt.pr(&pr)

			if got := blockedReason(pr, tt.conflict); got != tt.want {
				t.Errorf("blockedReason = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBlockedEdit(t *testing.T) {
	tests := []struct {
		name       string
		labels     []string
		pr         func(*openPR)
		conflict   bool
		wantAdd    string
		wantRemove []string
	}{
		{name: "none derived and none present"},
		{name: "unrelated labels stay", labels: []string{"bug", "area: ci", "user-facing"}},
		{name: "derived label is added", pr: func(p *openPR) { p.ReviewOwed = true }, wantAdd: blockedReview},
		{name: "derived label already present", labels: []string{blockedReview}, pr: func(p *openPR) { p.ReviewOwed = true }},
		{
			name: "stale label is replaced", labels: []string{"bug", blockedReview},
			pr: func(p *openPR) { p.ChangesRequested = true }, wantAdd: blockedFixRound, wantRemove: []string{blockedReview},
		},
		{name: "stale label is removed when nothing is derived", labels: []string{blockedReview, blockedConflict, blockedFixRound, blockedDependency},
			wantRemove: []string{blockedReview, blockedConflict, blockedFixRound, blockedDependency}},
		{name: "one label only", labels: []string{blockedReview, blockedConflict}, conflict: true, wantRemove: []string{blockedReview}},
		{name: "hand-set gate and maintainer stay", labels: []string{blockedGate, blockedMaintainer}},
		{
			name: "hand-set gate yields to a derived reason", labels: []string{blockedGate},
			pr: func(p *openPR) { p.ReviewRequested = true }, wantAdd: blockedReview, wantRemove: []string{blockedGate},
		},
		{
			name: "hand-set maintainer stays under a hold that names neither", labels: []string{blockedMaintainer},
			pr: func(p *openPR) { p.Hold = "awaiting the vmtest gate" },
		},
		{name: "unknown blocked label is not managed", labels: []string{"blocked/elsewhere"}},
		{
			name: "queued pull request carries none", labels: []string{blockedReview, blockedGate, blockedMaintainer, "bug"},
			pr: func(p *openPR) { p.InQueue = true }, wantRemove: []string{blockedReview, blockedGate, blockedMaintainer},
		},
		{
			name: "auto-merge carries none", labels: []string{blockedConflict, blockedGate},
			pr: func(p *openPR) { p.AutoMerge = true }, wantRemove: []string{blockedConflict, blockedGate},
		},
		{
			name: "needs-rebase migrates to blocked/conflict", labels: []string{legacyConflictLabel},
			conflict: true, wantAdd: blockedConflict, wantRemove: []string{legacyConflictLabel},
		},
		{
			name: "needs-rebase goes when the conflict is gone", labels: []string{legacyConflictLabel, "bug"},
			wantRemove: []string{legacyConflictLabel},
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

			got := blockedEdit(pr, tt.conflict)

			if got.Add != tt.wantAdd || !slices.Equal(got.Remove, tt.wantRemove) {
				t.Errorf("blockedEdit = +%q -%q, want +%q -%q", got.Add, got.Remove, tt.wantAdd, tt.wantRemove)
			}
		})
	}
}

func TestBlockedEditConverges(t *testing.T) {
	pr := openPR{candidate: candidate{Labels: []string{"bug", blockedGate, legacyConflictLabel}}, ReviewRequested: true}

	edit := blockedEdit(pr, true)
	pr.Labels = slices.DeleteFunc(slices.Clone(pr.Labels), func(l string) bool { return slices.Contains(edit.Remove, l) })
	if edit.Add != "" {
		pr.Labels = append(pr.Labels, edit.Add)
	}

	if again := blockedEdit(pr, true); !again.empty() {
		t.Errorf("a second edit of %v = %v, want none", pr.Labels, again)
	}
	if want := []string{"bug", blockedConflict}; !slices.Equal(pr.Labels, want) {
		t.Errorf("labels = %v, want %v", pr.Labels, want)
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
			pr := openPR{candidate: candidate{Head: head}, ChangesRequested: tt.decided}

			if err := pr.readReview(tt.comments); err != nil {
				t.Fatal(err)
			}

			if pr.ReviewApproved != tt.wantApproved || pr.ChangesRequested != tt.wantChanges {
				t.Errorf("approved = %v, changes requested = %v; want %v, %v", pr.ReviewApproved, pr.ChangesRequested, tt.wantApproved, tt.wantChanges)
			}
		})
	}
}

func TestWorldFromReadsBlockedState(t *testing.T) {
	var requested, changes, held prResponse
	requested.ReviewRequests.TotalCount = 1
	changes.ReviewDecision = "CHANGES_REQUESTED"
	held.Body = "Hold: after #9 (needs the schema)\n\nBody."
	for i, pr := range []*prResponse{&requested, &changes, &held} {
		pr.Number, pr.HeadRefName, pr.BaseRefName = 10+i, "branch", "main"
	}

	w := worldFrom(queueSnapshot{Branch: "main", PRs: []prResponse{requested, changes, held}}, "")

	if got := w.PRs[0]; !got.ReviewRequested || got.ChangesRequested {
		t.Errorf("requested review: ReviewRequested = %v, ChangesRequested = %v", got.ReviewRequested, got.ChangesRequested)
	}
	if got := w.PRs[1]; got.ReviewRequested || !got.ChangesRequested {
		t.Errorf("GitHub changes requested: ReviewRequested = %v, ChangesRequested = %v", got.ReviewRequested, got.ChangesRequested)
	}
	if got := blockedReason(w.PRs[2], false); got != blockedDependency {
		t.Errorf("held pull request: blockedReason = %q, want %q", got, blockedDependency)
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
		1: "-blocked/review",                 // nothing waits on it any more
		2: "-blocked/review",                 // queued
		3: "+blocked/review",                 // a review is requested
		4: "+blocked/conflict -needs-rebase", // migrated
		6: "+blocked/dependency",
	}
	if !maps.Equal(got, want) {
		t.Errorf("label actions = %v, want %v; a draft is left alone", got, want)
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
		name  string
		files string
		// comments overrides the conversation.
		comments string
		want     openPR
		wantRead []string
	}{
		{
			name: "approved head, paths unread", files: `[[{"filename": "cmd/katl-queue/main.go"}]]`,
			want:     openPR{RebaseConflicted: true, ReviewApproved: true},
			wantRead: []string{"issues/12/comments"},
		},
		{
			name: "review owed for a risky path", files: `[[{"filename": "cmd/katl-queue/main.go"}]]`, comments: `[[]]`,
			want:     openPR{ReviewOwed: true},
			wantRead: []string{"issues/12/comments", "pulls/12/files"},
		},
		{
			name: "no review owed for other paths", files: `[[{"filename": "docs/development/agent-roles.md"}]]`, comments: `[[]]`,
			wantRead: []string{"issues/12/comments", "pulls/12/files"},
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
				"repos/katl-dev/katl/pulls/12/files?per_page=100":     write("files.json", tt.files),
			}, "", 0, "")
			g := newGH()
			g.viewer = "queue-bot"
			pr := openPR{candidate: candidate{Number: 12, Head: head}, HeadRef: "branch"}

			if err := g.readComments(t.Context(), &pr); err != nil {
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
