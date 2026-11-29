package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/queuemarker"
)

func stackPR(number int, head string) prResponse {
	return prResponse{Number: number, ID: fmt.Sprintf("id-%d", number), HeadRefOid: head, State: "OPEN",
		HeadRefName: fmt.Sprintf("branch-%d", number), BaseRefName: "main"}
}

func addQueueEntry(snap *queueSnapshot, pr prResponse) {
	entry := queueEntry{Position: len(snap.Entries) + 1, State: "AWAITING_CHECKS", EnqueuedAt: epoch}
	entry.PullRequest.Number, entry.PullRequest.ID, entry.PullRequest.HeadRefOid = pr.Number, pr.ID, pr.HeadRefOid
	snap.Entries = append(snap.Entries, entry)
	pr.IsInMergeQueue = true
	pr.MergeQueueEntry = &struct {
		Position int    `json:"position"`
		State    string `json:"state"`
	}{entry.Position, entry.State}
	snap.PRs[slices.IndexFunc(snap.PRs, func(p prResponse) bool { return p.Number == pr.Number })] = pr
}

func TestStackAncestry(t *testing.T) {
	f := newPlanFixture(t)
	parent := stackPR(40, f.repo.commit(f.base, map[string]string{"a": "parent"}))
	child := stackPR(20, f.repo.commit(parent.HeadRefOid, map[string]string{"b": "child"}))
	grandchild := stackPR(10, f.repo.commit(child.HeadRefOid, map[string]string{"c": "grandchild"}))
	onMain := stackPR(60, f.base)
	unrelated := stackPR(50, f.repo.commit(f.base, map[string]string{"c": "unrelated"}))
	snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: []prResponse{grandchild, onMain, unrelated, child, parent}}

	graph, err := deriveStacks(t.Context(), f.objects, snap, nil)
	if err != nil {
		t.Fatal(err)
	}

	if got := parentNumbers(graph[20].open); !slices.Equal(got, []int{40}) {
		t.Errorf("child parents = %v, want [40]", got)
	}
	if got := parentNumbers(graph[10].open); !slices.Equal(got, []int{20, 40}) {
		t.Errorf("grandchild parents = %v, want [20 40]", got)
	}
	for _, n := range []int{40, 50, 60} {
		if got := graph[n].open; len(got) != 0 {
			t.Errorf("#%d parents = %v, want none", n, got)
		}
	}
	var out bytes.Buffer
	reportStacks(&out, snap, graph)
	if !strings.Contains(out.String(), "#40, #20 -> #10") {
		t.Errorf("status lacks dependency order: %s", &out)
	}
}

func stackResponse(t *testing.T, repository map[string]any) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"data": map[string]any{
		"viewer": map[string]string{"login": viewer}, "repository": repository,
	}})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "response.json")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func snapshotFile(t *testing.T, snap queueSnapshot) string {
	t.Helper()
	return stackResponse(t, map[string]any{
		"defaultBranchRef": map[string]any{"name": snap.Branch, "target": map[string]string{"oid": snap.BaseOid}},
		"pullRequests":     map[string]any{"nodes": snap.PRs},
		"mergeQueue":       map[string]any{"entries": map[string]any{"nodes": snap.Entries}},
	})
}

func stackCheckout(t *testing.T, repo fixtureRepo) {
	t.Helper()
	local := fixtureRepo{t: t, dir: t.TempDir()}
	local.git("init", "--quiet")
	local.git("config", "url."+repo.dir+".insteadOf", newGH().remoteURL())
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Chdir(local.dir)
}

func TestEnqueueStackParent(t *testing.T) {
	f := newPlanFixture(t)
	riskyPath := ".github/workflows/ci.yml"
	if err := os.MkdirAll(filepath.Join(f.repo.dir, filepath.Dir(riskyPath)), 0o755); err != nil {
		t.Fatal(err)
	}
	parent := stackPR(1, f.repo.commit(f.base, map[string]string{riskyPath: "parent policy\n", "a": "parent\n"}))
	child := stackPR(2, f.repo.commit(parent.HeadRefOid, map[string]string{"a": "child\n"}))
	// Main took the parent's change to a but not its risky change. The child
	// conflicts with main by itself, yet merges over the queued parent.
	main := f.repo.commit(f.base, map[string]string{"a": "parent\n"})

	for _, tc := range []struct {
		name       string
		order      []int
		approval   string
		mutates    bool
		wantReport string
	}{
		{name: "parent only awaiting entry", wantReport: "parent #1 to merge or queue ahead"},
		{name: "parent behind child", order: []int{2, 1}, wantReport: "parent #1, which is queued behind it"},
		{name: "risk without a record", order: []int{1}, wantReport: "recorded approval of risky parent #1"},
		{name: "risk with only a stale record", order: []int{1}, approval: f.base, wantReport: "recorded approval of risky parent #1"},
		{name: "approved parent ahead", order: []int{1}, approval: parent.HeadRefOid, mutates: true, wantReport: "merges cleanly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stackCheckout(t, f.repo)
			snap := queueSnapshot{Branch: "main", BaseOid: main, PRs: []prResponse{parent, child}}
			if len(tc.order) == 0 {
				snap.PRs[0].AutoMergeRequest = &struct {
					EnabledAt time.Time `json:"enabledAt"`
				}{epoch}
			}
			for _, n := range tc.order {
				addQueueEntry(&snap, snap.PRs[n-1])
			}
			queued := snap
			queued.PRs = slices.Clone(snap.PRs)
			if !queued.PRs[1].IsInMergeQueue {
				addQueueEntry(&queued, child)
			}
			before := stackResponse(t, map[string]any{"pr2": snap.PRs[1]})
			after := stackResponse(t, map[string]any{"pr2": queued.PRs[1]})
			comments := "[]"
			if tc.approval != "" {
				mark := queuemarker.Marker{Kind: "review", Value: "approved:" + tc.approval + ":" + f.base}
				comments = fmt.Sprintf(`[[{"id":1,"body":%q,"author_association":"MEMBER"}]]`, mark.String())
			}
			calls := fakeGHCases(t, fmt.Sprintf(`
  *'defaultBranchRef'*) cat '%s' ;;
  *'pullRequest(number: 2)'*)
    if [ -f '%s' ]; then cat '%s'; else cat '%s'; fi ;;
  *'/issues/1/comments?'*) printf '%%s\n' '%s' ;;
  'pr merge 2 --auto --match-head-commit %s --repo '*)
    touch '%s' ;;`, snapshotFile(t, snap), after+".entered", after, before, comments, child.HeadRefOid, after+".entered"))

			var out bytes.Buffer
			err := enqueue(t.Context(), newGH(), 2, true, &out)
			if tc.mutates && err != nil || !tc.mutates && !errors.Is(err, errConflict) {
				t.Errorf("enqueue = %v, output = %s", err, &out)
			}
			if got := strings.Contains(strings.Join(calls(), "\n"), "pr merge 2 --auto"); got != tc.mutates {
				t.Errorf("enabled auto-merge = %t, want %t", got, tc.mutates)
			}
			if !strings.Contains(out.String(), tc.wantReport) {
				t.Errorf("output = %q, want %q", &out, tc.wantReport)
			}
		})
	}
}

func TestStackEjection(t *testing.T) {
	f := newPlanFixture(t)
	parent := stackPR(1, f.repo.commit(f.base, map[string]string{"a": "parent"}))
	child := stackPR(2, f.repo.commit(parent.HeadRefOid, map[string]string{"b": "child"}))
	grandchild := stackPR(3, f.repo.commit(child.HeadRefOid, map[string]string{"c": "grandchild"}))
	other := stackPR(4, f.repo.commit(f.base, map[string]string{"c": "other"}))
	parent.TimelineItems.Nodes = []removalEvent{checksRemoval}
	snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: []prResponse{parent, child, other, grandchild}}
	for _, pr := range []prResponse{child, other, grandchild} {
		addQueueEntry(&snap, pr)
	}

	t.Run("autopilot", func(t *testing.T) {
		w := worldFrom(snap, "")
		w.Refs = map[int]externalRef{}
		graph, err := deriveStacks(t.Context(), f.objects, snap, nil)
		if err != nil {
			t.Fatal(err)
		}
		w.Stacks = graph
		d, err := decide(t.Context(), f.objects, w)
		if err != nil {
			t.Fatal(err)
		}
		fx := &recorder{}
		var out bytes.Buffer
		if err := apply(t.Context(), fx, d.Actions, &out); err != nil {
			t.Fatal(err)
		}
		var removed []string
		for _, call := range fx.calls {
			if strings.HasPrefix(call, "dequeue ") {
				removed = append(removed, call)
			}
		}
		if !slices.Equal(removed, []string{"dequeue id-3", "dequeue id-2"}) {
			t.Errorf("removed %v, want the descendant entries", removed)
		}
		for _, n := range []int{2, 3} {
			if !strings.Contains(out.String(), fmt.Sprintf("dequeue #%d: parent #1", n)) {
				t.Errorf("output does not explain removal of #%d: %s", n, &out)
			}
		}
	})

	t.Run("watch parent only", func(t *testing.T) {
		stackCheckout(t, f.repo)
		calls := fakeGHCases(t, fmt.Sprintf(`
  *'defaultBranchRef'*) cat '%s' ;;
  *'states: [CLOSED]'*) cat '%s' ;;
  *'pullRequest(number: 1)'*) cat '%s' ;;
  *'--method POST'*) cat >/dev/null ;;
  *'mutation($id: ID!)'*) echo '{}' ;;`,
			snapshotFile(t, snap), stackResponse(t, nil), stackResponse(t, map[string]any{"pr1": parent})))
		var out, errs bytes.Buffer
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err := watch(ctx, newGH(), []int{1}, time.Millisecond, &out, &errs)
		if !errors.Is(err, errConflict) || errs.Len() != 0 {
			t.Fatalf("watch = %v, stderr = %s", err, &errs)
		}
		log := strings.Join(calls(), "\n")
		if strings.Count(log, "mutation($id: ID!)") != 2 || !strings.Contains(log, "id=id-2") ||
			!strings.Contains(log, "id=id-3") || strings.Contains(log, "id=id-4") {
			t.Errorf("incorrect dequeue calls: %s", log)
		}
		if !strings.Contains(out.String(), "dequeue #3: parent #1") {
			t.Errorf("output does not name the parent: %s", &out)
		}
	})
}

func TestStackStatusLabel(t *testing.T) {
	f := newPlanFixture(t)
	parent := stackPR(1, f.repo.commit(f.base, map[string]string{"a": "parent"}))
	child := stackPR(2, f.repo.commit(parent.HeadRefOid, map[string]string{"b": "child"}))
	snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: []prResponse{parent, child}}
	stackCheckout(t, f.repo)
	calls := fakeGHCases(t, fmt.Sprintf(`
  *'defaultBranchRef'*) cat '%s' ;;
  'label create blocked/dependency '*) ;;
  'pr edit 2 --add-label blocked/dependency --repo '*) ;;`, snapshotFile(t, snap)))

	if err := status(t.Context(), newGH(), io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(calls(), "\n"), "pr edit 2 --add-label blocked/dependency") {
		t.Fatalf("status did not apply blocked/dependency: %v", calls())
	}
}

func TestStackRebaseAfterSquash(t *testing.T) {
	f := newPlanFixture(t)
	first := f.repo.commit(f.base, map[string]string{"a": "intermediate parent edit\n"})
	parent := stackPR(40, f.repo.commit(first, map[string]string{"a": "final parent edit\n"}))
	child := stackPR(30, f.repo.commit(parent.HeadRefOid, map[string]string{"b": "child edit\n"}))
	queued := stackPR(20, f.repo.commit(parent.HeadRefOid, map[string]string{"c": "already queued\n"}))
	squash := f.repo.commit(f.base, map[string]string{"a": "final parent edit\n"})
	main := f.repo.commit(squash, map[string]string{"a": "later main edit\n"})

	parent.State = "MERGED"
	parent.MergeCommit = &struct {
		Oid string `json:"oid"`
	}{squash}
	snap := queueSnapshot{Branch: "main", BaseOid: main, PRs: []prResponse{child, queued}}
	addQueueEntry(&snap, queued)
	w := worldFrom(snap, "")
	graph, err := deriveStacks(t.Context(), f.objects, snap, []prResponse{parent})
	if err != nil {
		t.Fatal(err)
	}
	w.Stacks = graph

	d, err := decide(t.Context(), f.objects, w)
	if err != nil {
		t.Fatal(err)
	}
	if got := actionSummary(d); !slices.Equal(got, []string{"rebase #30"}) {
		t.Fatalf("actions = %v, want only a rebase of the unqueued child", got)
	}
	rebase := d.Actions[slices.IndexFunc(d.Actions, func(a action) bool { return a.Kind == actionRebase })]
	if rebase.Upstream != parent.HeadRefOid {
		t.Fatalf("cutoff = %s, want original parent head %s", rebase.Upstream, parent.HeadRefOid)
	}

	remote := t.TempDir()
	f.repo.git("init", "--quiet", "--bare", remote)
	push := func(head, branch string) {
		f.repo.git("push", "--quiet", remote, head+":refs/heads/"+branch)
	}
	push(main, "main")
	push(parent.HeadRefOid, parent.HeadRefName)
	push(child.HeadRefOid, child.HeadRefName)
	push(queued.HeadRefOid, queued.HeadRefName)
	r := rebaser{local: f.repo.dir, remote: remote, baseBranch: "main", env: os.Environ()}

	res, err := r.rebase(t.Context(), rebase.Branch, rebase.Head, main, rebase.Upstream)
	if err != nil || len(res.Conflicts) != 0 {
		t.Fatalf("rebase = %+v, %v", res, err)
	}
	childRef := "refs/heads/" + child.HeadRefName
	// Applying the parent's intermediate edit on top of main would conflict
	// with its later edit to a. The rebased branch should replay only b.
	if got := f.repo.git("--git-dir", remote, "rev-list", "--count", main+".."+childRef); got != "1" {
		t.Errorf("child has %s commits beyond main, want just its own commit", got)
	}
	if got := f.repo.git("--git-dir", remote, "diff", "--name-only", main, childRef); got != "b" {
		t.Errorf("child diff = %s, want only b", got)
	}
	for _, pr := range []prResponse{queued, parent} {
		if got := f.repo.git("--git-dir", remote, "rev-parse", "refs/heads/"+pr.HeadRefName); got != pr.HeadRefOid {
			t.Errorf("branch of #%d moved to %s", pr.Number, got)
		}
	}

	authorEdit := f.repo.commit(child.HeadRefOid, map[string]string{"b": "author edit\n"})
	f.repo.git("push", "--quiet", "--force", remote, authorEdit+":"+childRef)
	_, err = r.rebase(t.Context(), rebase.Branch, rebase.Head, main, rebase.Upstream)
	if err == nil || !strings.Contains(err.Error(), "stale info") {
		t.Fatalf("rebase with original snapshot = %v, want stale lease rejection", err)
	}
	if got := f.repo.git("--git-dir", remote, "rev-parse", childRef); got != authorEdit {
		t.Errorf("stale action changed child branch to %s, want the author's %s", got, authorEdit)
	}
}

func TestStackPlanUsesObservedQueue(t *testing.T) {
	f := newPlanFixture(t)
	parent := f.pr(1, "a", 0)
	child := f.pr(2, "b", 0)
	child.Head = f.repo.commit(parent.Head, map[string]string{"b": "child\n"})
	child.Deps = []int{1}
	graph := stacks{2: {open: []stackParent{{number: 1, head: parent.Head}}}}

	before := f.plan(planInput{Candidates: []candidate{parent, child}, Stacks: graph})
	f.expect(before, []int{1}, heldWant{2, 1, nil})

	after := f.plan(planInput{Queue: []queuedPR{{Number: 1, Head: parent.Head}}, Candidates: []candidate{child}, Stacks: graph})
	f.expect(after, []int{2})
}

func TestStackAfterParentRewrite(t *testing.T) {
	f := newPlanFixture(t)
	old := f.repo.commit(f.base, map[string]string{"a": "parent"})
	parent := stackPR(1, f.repo.commit(f.base, map[string]string{"a": "rewritten parent"}))
	parent.Pushes.Nodes = []pushEvent{{Type: "HeadRefForcePushedEvent", BeforeCommit: &struct {
		Oid string `json:"oid"`
	}{old}}}
	child := stackPR(2, f.repo.commit(old, map[string]string{"b": "child"}))
	snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: []prResponse{parent, child}}
	addQueueEntry(&snap, parent)

	graph, err := deriveStacks(t.Context(), f.objects, snap, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(graph[2].open) != 0 {
		t.Errorf("open parent derived from an old head: %v", graph[2].open)
	}
	if got := stackWait(graph[2], queueOf(snap), 2, nil); got.Blocker != 1 || !strings.Contains(got.Reason, "restack") {
		t.Errorf("child of rewritten parent = %+v, want instruction to restack behind #1", got)
	}
}
