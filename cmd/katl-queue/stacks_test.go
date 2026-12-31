package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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
	pr.MergeQueueEntry = &prQueueEntry{Position: entry.Position, State: entry.State}
	snap.PRs[slices.IndexFunc(snap.PRs, func(p prResponse) bool { return p.Number == pr.Number })] = pr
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
		"mergeQueue": map[string]any{
			"configuration": map[string]int{"maximumEntriesToBuild": snap.BuildLimit},
			"entries":       map[string]any{"nodes": snap.Entries},
		},
	})
}

// nativeStackFile makes the numbered pull requests, bottom first, native stack
// 57: it marks those in the snapshot, bases each on the one below it, and
// returns a file holding the stacks API answer. A number the snapshot lacks is
// a member closed without merging.
func nativeStackFile(t *testing.T, snap queueSnapshot, numbers ...int) string {
	t.Helper()
	var members []map[string]any
	var below *prResponse
	for _, n := range numbers {
		i := slices.IndexFunc(snap.PRs, func(pr prResponse) bool { return pr.Number == n })
		if i < 0 {
			members = append(members, map[string]any{"number": n, "state": "closed", "merged_at": nil})
			continue
		}
		pr := &snap.PRs[i]
		fields := map[string]any{"stack": map[string]int{"number": 57}}
		if below != nil {
			fields["baseRefName"] = below.HeadRefName
			fields["baseRef"] = map[string]any{"target": map[string]string{"oid": below.HeadRefOid}}
		}
		data, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, pr); err != nil {
			t.Fatal(err)
		}
		members = append(members, map[string]any{"number": n, "state": "open",
			"head": map[string]string{"ref": pr.HeadRefName, "sha": pr.HeadRefOid}})
		below = pr
	}
	data, err := json.Marshal([]map[string]any{{"number": 57, "base": map[string]string{"ref": snap.Branch}, "pull_requests": members}})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "stack.json")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func stackCheckout(t *testing.T, repo fixtureRepo) {
	t.Helper()
	local := fixtureRepo{t: t, dir: t.TempDir()}
	local.git("init", "--quiet")
	local.git("config", "url."+repo.dir+".insteadOf", newGH().remoteURL())
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Chdir(local.dir)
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
	native := nativeStackFile(t, snap, 1, 2, 3)

	t.Run("autopilot", func(t *testing.T) {
		w := worldFrom(snap, "")
		w.Refs = map[int]externalRef{}
		below := func(prs ...prResponse) stack {
			var s stack
			for _, pr := range prs {
				s.open = append(s.open, stackParent{number: pr.Number, head: pr.HeadRefOid, branch: pr.HeadRefName})
			}
			return s
		}
		w.Stacks = stacks{2: below(parent), 3: below(child, parent)}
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
  *'stacks?pull_request='*) cat '%s' ;;
  *'pullRequest(number: 1)'*) cat '%s' ;;
  *'issues/'*'/comments'*) echo '[[]]' ;;
  *'--method POST'*) cat >/dev/null ;;
  *'mutation($id: ID!)'*) echo '{}' ;;`,
			snapshotFile(t, snap), native, stackResponse(t, map[string]any{"pr1": parent})))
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
	native := nativeStackFile(t, snap, 1, 2)
	stackCheckout(t, f.repo)
	checks := map[string]any{"pr1": commitChecks(parent.HeadRefOid, nil), "pr2": commitChecks(child.HeadRefOid, nil)}
	calls := fakeGHCases(t, fmt.Sprintf(`
  *'defaultBranchRef'*) cat '%s' ;;
  *'stacks?pull_request='*) cat '%s' ;;
  *'{ commits: commits'*) cat '%s' ;;
  *'/comments?'*) echo '[]' ;;
  *'/files?'*) echo '[[]]' ;;
  *'/dependencies/blocked_by'*) ;;
  'label create blocked/dependency '*) ;;
  'pr edit 2 --add-label blocked/dependency --repo '*) ;;`, snapshotFile(t, snap), native, stackResponse(t, checks)))

	var out bytes.Buffer
	if err := status(t.Context(), newGH(), &out); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(strings.Join(calls(), "\n"), "pr edit 2 --add-label blocked/dependency") {
		t.Fatalf("status did not apply blocked/dependency: %v", calls())
	}
	var states [][]string
	for _, line := range strings.Split(out.String(), "\n") {
		if fields := strings.Fields(line); len(fields) > 1 && (fields[1] == string(stateReady) || fields[1] == string(stateParentWait)) {
			states = append(states, fields[:2])
		}
	}
	want := [][]string{{"#1", string(stateReady)}, {"#2", string(stateParentWait)}}
	if !reflect.DeepEqual(states, want) {
		t.Errorf("states = %v, want %v; output:\n%s", states, want, &out)
	}
}

func TestRebaseDropsMergedParent(t *testing.T) {
	f := newPlanFixture(t)
	first := f.repo.commit(f.base, map[string]string{"a": "intermediate parent edit\n"})
	parent := f.repo.commit(first, map[string]string{"a": "final parent edit\n"})
	child := f.repo.commit(parent, map[string]string{"b": "child edit\n"})
	squash := f.repo.commit(f.base, map[string]string{"a": "final parent edit\n"})
	main := f.repo.commit(squash, map[string]string{"a": "later main edit\n"})

	remote := t.TempDir()
	f.repo.git("init", "--quiet", "--bare", remote)
	f.repo.git("push", "--quiet", remote, main+":refs/heads/main", child+":refs/heads/child")
	r := rebaser{local: f.repo.dir, remote: remote, env: os.Environ()}

	res, err := r.rebase(t.Context(), "child", child, main, parent)
	if err != nil || len(res.Conflicts) != 0 {
		t.Fatalf("rebase = %+v, %v", res, err)
	}
	// Applying the parent's intermediate edit on top of main would conflict
	// with its later edit to a. The rebased branch should replay only b.
	if got := f.repo.git("--git-dir", remote, "rev-list", "--count", main+"..refs/heads/child"); got != "1" {
		t.Errorf("child has %s commits beyond main, want just its own commit", got)
	}
	if got := f.repo.git("--git-dir", remote, "diff", "--name-only", main, "refs/heads/child"); got != "b" {
		t.Errorf("child diff = %s, want only b", got)
	}

	authorEdit := f.repo.commit(child, map[string]string{"b": "author edit\n"})
	f.repo.git("push", "--quiet", "--force", remote, authorEdit+":refs/heads/child")
	_, err = r.rebase(t.Context(), "child", child, main, parent)
	if err == nil || !strings.Contains(err.Error(), "stale info") {
		t.Fatalf("rebase with the original head = %v, want stale lease rejection", err)
	}
	if got := f.repo.git("--git-dir", remote, "rev-parse", "refs/heads/child"); got != authorEdit {
		t.Errorf("stale rebase changed the child branch to %s, want the author's %s", got, authorEdit)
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

// An approval of a stacked pull request covers what it adds to its own base,
// wherever that base has moved since.
func TestStackApprovalFollowsOwnChange(t *testing.T) {
	const policy = ".github/workflows/ci.yml"
	f := newPlanFixture(t)
	own := map[string]string{policy: "policy\n"}
	grandparent := f.repo.commit(f.base, map[string]string{"a": "grandparent\n"})
	reviewed := f.repo.commit(grandparent, own)
	squash := f.repo.commit(f.base, map[string]string{"a": "grandparent\n"})
	restacked := f.repo.commit(f.base, map[string]string{"a": "grandparent, amended\n"})
	onTop := f.repo.commit(reviewed, map[string]string{policy: "child policy\n"})
	advanced := f.repo.commit(reviewed, map[string]string{"c": "later on the base\n"})

	for _, tc := range []struct {
		name string
		// base is the tip of the parent's base branch, and head its head.
		base string
		head string
		main string
		// approved and over are the head and base the recorded approval
		// names, where they differ from reviewed and grandparent.
		approved, over string
		want           bool
	}{
		{name: "rebased onto main after its base was squashed", base: squash, head: f.repo.commit(squash, own), main: squash, want: true},
		{name: "rewritten on an open base",
			base: grandparent, head: f.repo.commit(f.repo.commit(grandparent, map[string]string{policy: "draft\n"}), own), main: f.base, want: true},
		{name: "rebased onto its restacked base", base: restacked, head: f.repo.commit(restacked, own), main: f.base, want: true},
		{name: "changed", base: grandparent, head: f.repo.commit(grandparent, map[string]string{policy: "other policy\n"}), main: f.base},
		{name: "a base that gained commits under an unchanged head",
			base: advanced, head: onTop, main: f.base, approved: onTop, over: reviewed, want: true},
		// The head still holds the removed commit, which the pull request now
		// adds itself.
		{name: "a base rewound under an unchanged head",
			base: grandparent, head: onTop, main: f.base, approved: onTop, over: reviewed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mark := queuemarker.Marker{Kind: "review", Value: "approved:" + cmp.Or(tc.approved, reviewed) + ":" + cmp.Or(tc.over, grandparent)}
			fakeGHCases(t, fmt.Sprintf(`
  *'/issues/2/comments?'*) printf '%%s\n' '[[{"id":1,"body":%q,"author_association":"MEMBER"}]]' ;;`, mark.String()))
			parent := stackPR(2, tc.head)
			parent.BaseRef = &struct {
				Target struct {
					Oid string `json:"oid"`
				} `json:"target"`
			}{}
			parent.BaseRef.Target.Oid = tc.base
			snap := queueSnapshot{Branch: "main", BaseOid: tc.main, PRs: []prResponse{parent}}
			graph := stacks{3: {open: []stackParent{{number: 2, head: tc.head}}}}

			approved, err := newGH().stackApprovals(t.Context(), f.objects, snap,
				[]queuedPR{{Number: 2, Head: tc.head}}, graph, []int{3})
			if err != nil {
				t.Fatal(err)
			}

			if approved[2] != tc.want {
				t.Errorf("approved = %t, want %t", approved[2], tc.want)
			}
		})
	}
}

// The planner's reading of a stacked review is bound to the base like the
// admission gate's, so a rewound base owes a review again.
func TestStackReviewOwedAfterBaseRewind(t *testing.T) {
	const policy = ".github/workflows/ci.yml"
	f := newPlanFixture(t)
	kept := f.repo.commit(f.base, map[string]string{"a": "parent\n"})
	removed := f.repo.commit(kept, map[string]string{policy: "policy\n"})
	head := f.repo.commit(removed, map[string]string{"b": "child\n"})

	for _, tc := range []struct {
		name   string
		parent string
		want   bool
	}{
		{name: "as reviewed", parent: removed},
		{name: "rewound", parent: kept, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: []prResponse{stackPR(1, tc.parent), stackPR(2, head)}}
			native := nativeStackFile(t, snap, 1, 2)
			mark := queuemarker.Marker{Kind: "review", Value: "approved:" + head + ":" + removed}
			stackCheckout(t, f.repo)
			fakeGHCases(t, fmt.Sprintf(`
  *'defaultBranchRef'*) cat '%s' ;;
  *'stacks?pull_request='*) cat '%s' ;;
  *'{ commits: commits'*) cat '%s' ;;
  *'/issues/2/comments?'*) printf '%%s\n' '[[{"id":1,"body":%q,"author_association":"MEMBER"}]]' ;;
  *'/comments?'*) echo '[]' ;;
  *'/files?'*) echo '[[{"filename":"%s"}]]' ;;
  *'/dependencies/blocked_by'*) ;;`,
				snapshotFile(t, snap), native,
				stackResponse(t, map[string]any{"pr1": commitChecks(tc.parent, nil), "pr2": commitChecks(head, nil)}),
				mark.String(), policy))

			w, err := newGH().world(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}

			child := w.PRs[1]
			if child.ReviewOwed != tc.want || child.ReviewApproved == tc.want {
				t.Errorf("owed = %t, approved = %t; want owed %t", child.ReviewOwed, child.ReviewApproved, tc.want)
			}
		})
	}
}

// A pull request that GitHub retargeted to the base branch once those below it
// merged keeps its review while its change is the same, whatever its head.
func TestReviewFollowsRetargetedChange(t *testing.T) {
	const policy = ".github/workflows/ci.yml"
	f := newPlanFixture(t)
	own := map[string]string{policy: "policy\n"}
	parent := f.repo.commit(f.base, map[string]string{"a": "parent\n", "c": "also parent\n"})
	reviewed := f.repo.commit(parent, own)
	ahead := f.repo.commit(f.base, map[string]string{"b": "ahead of the parent\n"})
	squash := f.repo.commit(ahead, map[string]string{"a": "parent\n", "c": "also parent\n"})
	partial := f.repo.commit(f.base, map[string]string{"a": "parent\n"})
	onMain := f.repo.commit(f.base, own)

	for _, tc := range []struct {
		name       string
		head, main string
		// approved and over are the head and base the recorded approval names.
		approved, over string
		want           bool
	}{
		{name: "rebased onto the squash of its parent",
			head: f.repo.commit(squash, own), main: squash, approved: reviewed, over: parent},
		// The head adds to the base branch what the parent did not land.
		{name: "retargeted at the reviewed head",
			head: reviewed, main: partial, approved: reviewed, over: parent, want: true},
		{name: "changed in the rebase",
			head: f.repo.commit(squash, map[string]string{policy: "other policy\n"}), main: squash, approved: reviewed, over: parent, want: true},
		{name: "the base branch moved under an unchanged head",
			head: onMain, main: squash, approved: onMain, over: f.base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := queueSnapshot{Branch: "main", BaseOid: tc.main, PRs: []prResponse{stackPR(1, tc.head)}}
			mark := queuemarker.Marker{Kind: "review", Value: "approved:" + tc.approved + ":" + tc.over}
			stackCheckout(t, f.repo)
			fakeGHCases(t, fmt.Sprintf(`
  *'defaultBranchRef'*) cat '%s' ;;
  *'{ commits: commits'*) cat '%s' ;;
  *'/issues/1/comments?'*) printf '%%s\n' '[[{"id":1,"body":%q,"author_association":"MEMBER"}]]' ;;
  *'/files?'*) echo '[[{"filename":"%s"}]]' ;;
  *'/dependencies/blocked_by'*) ;;`,
				snapshotFile(t, snap), stackResponse(t, map[string]any{"pr1": commitChecks(tc.head, nil)}),
				mark.String(), policy))

			w, err := newGH().world(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}

			pr := w.PRs[0]
			if pr.ReviewOwed != tc.want || pr.ReviewApproved == tc.want {
				t.Errorf("owed = %t, approved = %t; want owed %t", pr.ReviewOwed, pr.ReviewApproved, tc.want)
			}
		})
	}
}

// A rebase of a stacked pull request onto the base branch would take it off its
// parent, so one that conflicts with that branch is held for its author.
func TestStackConflictWithBaseIsNotRebased(t *testing.T) {
	f := newPlanFixture(t)
	parent := stackPR(1, f.repo.commit(f.base, map[string]string{"a": "parent\n"}))
	child := stackPR(2, f.repo.commit(parent.HeadRefOid, map[string]string{"c": "child\n"}))
	child.BaseRefName = parent.HeadRefName
	unrelated := stackPR(7, f.repo.commit(f.base, map[string]string{"b": "unrelated\n"}))
	moved := f.repo.commit(f.base, map[string]string{"c": "main\n"})
	snap := queueSnapshot{Branch: "main", BaseOid: moved, PRs: []prResponse{parent, child, unrelated}}
	addQueueEntry(&snap, unrelated)
	addQueueEntry(&snap, parent)
	w := worldFrom(snap, "")
	w.Refs = map[int]externalRef{}
	w.Stacks = stacks{2: {open: []stackParent{{number: 1, head: parent.HeadRefOid, branch: parent.HeadRefName}}}}

	d, err := decide(t.Context(), f.objects, w)
	if err != nil {
		t.Fatal(err)
	}

	if len(d.Plan.Held) != 1 || d.Plan.Held[0].Blocker != 0 || !d.Conflicts[2] {
		t.Errorf("held = %+v, want #2 held for a conflict that no pull request causes", d.Plan.Held)
	}
	for _, a := range d.Actions {
		if a.Kind == actionRebase || a.Kind == actionEnqueue {
			t.Errorf("unexpected action: %s", a)
		}
	}
}
