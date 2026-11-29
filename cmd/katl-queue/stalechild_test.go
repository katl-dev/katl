package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/queuemarker"
)

// TestMergeParentRefusesRewind checks the lease: when the author rewinds the
// branch to an older commit while the decision is pending, the merge, which
// descends from that older commit, must be refused rather than fast-forwarded
// over the rewind.
func TestMergeParentRefusesRewind(t *testing.T) {
	f := newPlanFixture(t)
	older := f.repo.commit(f.base, map[string]string{"a": "older\n"})
	head := f.repo.commit(older, map[string]string{"b": "observed\n"})
	tip := f.repo.commit(f.base, map[string]string{"c": "parent fix\n"})
	remote := t.TempDir()
	f.repo.git("init", "--quiet", "--bare", remote)
	f.repo.git("push", "--quiet", remote, head+":refs/heads/child")
	f.repo.git("push", "--quiet", remote, tip+":refs/heads/parent")
	f.repo.git("push", "--quiet", "--force", remote, older+":refs/heads/child")

	r := rebaser{local: f.repo.dir, remote: remote, env: os.Environ()}
	if _, err := r.mergeParent(t.Context(), "child", head, tip); err == nil {
		t.Fatal("merge from the observed head was pushed over the author's rewind")
	}
	if got := f.repo.git("--git-dir", remote, "rev-parse", "refs/heads/child"); got != older {
		t.Errorf("child branch = %s, want the rewound %s", got, older)
	}
}

// TestStaleParentFromPlainPush covers the normal fix round: the parent gets a
// new commit by an ordinary push, with no force-push event for GitHub to
// report. The child is stale by ancestry alone, and autopilot merges the
// parent's head into it. Siblings that share an open grandparent are not
// mistaken for parent and child.
func TestStaleParentFromPlainPush(t *testing.T) {
	f := newPlanFixture(t)
	v1 := f.repo.commit(f.base, map[string]string{"a": "parent\n"})
	parent := stackPR(1, f.repo.commit(v1, map[string]string{"a": "parent fix\n"}))
	child := stackPR(2, f.repo.commit(v1, map[string]string{"b": "child\n"}))
	grand := stackPR(3, f.repo.commit(f.base, map[string]string{"c": "grandparent\n"}))
	left := stackPR(4, f.repo.commit(grand.HeadRefOid, map[string]string{"d": "left\n"}))
	right := stackPR(5, f.repo.commit(grand.HeadRefOid, map[string]string{"e": "right\n"}))
	for i, pr := range []*prResponse{&grand, &parent, &child, &left, &right} {
		pr.CreatedAt = epoch.Add(time.Duration(i) * time.Hour)
	}
	snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: []prResponse{parent, child, grand, left, right}}

	graph, err := deriveStacks(t.Context(), f.objects, snap, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := parentNumbers(graph[2].stale); !slices.Equal(got, []int{1}) || graph[2].stale[0].tip != parent.HeadRefOid {
		t.Fatalf("stale parents of #2 = %+v, want #1 at its current head", graph[2].stale)
	}
	for _, n := range []int{1, 3, 4, 5} {
		if len(graph[n].stale) != 0 {
			t.Errorf("#%d has stale parents %+v, want none", n, graph[n].stale)
		}
	}
	if got := parentNumbers(graph[4].open); !slices.Equal(got, []int{3}) {
		t.Errorf("#4 parents = %v, want [3]", got)
	}

	w := worldFrom(snap, "")
	w.Stacks = graph
	d, err := decide(t.Context(), f.objects, w)
	if err != nil {
		t.Fatal(err)
	}
	var merges []action
	for _, a := range d.Actions {
		if a.Kind == actionMerge {
			merges = append(merges, a)
		}
	}
	if len(merges) != 1 || merges[0].Number != 2 || merges[0].ParentTip != parent.HeadRefOid {
		t.Fatalf("merge actions = %+v, want only #2 taking #1's head", merges)
	}
	if got := stackWait(graph[2], nil, 2, nil); got.Blocker != 1 || !strings.Contains(got.Reason, "merge the current head") {
		t.Errorf("stale child waits = %+v, want an instruction to merge #1", got)
	}
}

// TestEnqueueChildAfterParentFixRound walks a child through a plain-push fix
// round of its risky parent: it is refused while stale, refused after the
// merge until the parent is approved at its new head, and admitted then.
func TestEnqueueChildAfterParentFixRound(t *testing.T) {
	f := newPlanFixture(t)
	riskyPath := ".github/workflows/ci.yml"
	if err := os.MkdirAll(filepath.Join(f.repo.dir, filepath.Dir(riskyPath)), 0o755); err != nil {
		t.Fatal(err)
	}
	v1 := f.repo.commit(f.base, map[string]string{riskyPath: "policy\n", "a": "parent\n"})
	parent := stackPR(1, f.repo.commit(v1, map[string]string{"a": "parent fix\n"}))
	parent.CreatedAt = epoch
	stale := f.repo.commit(v1, map[string]string{"b": "child\n"})
	f.repo.git("checkout", "--quiet", "--detach", stale)
	f.repo.git("merge", "--quiet", "--no-edit", parent.HeadRefOid)
	mergedHead := f.repo.git("rev-parse", "HEAD")

	for _, tc := range []struct {
		name       string
		child      string
		approval   string
		mutates    bool
		wantReport string
	}{
		{name: "stale child", child: stale, wantReport: "merge the current head of parent #1"},
		{name: "merged, parent unapproved", child: mergedHead, approval: v1, wantReport: "recorded approval of risky parent #1"},
		{name: "merged, parent approved at its head", child: mergedHead, approval: parent.HeadRefOid, mutates: true, wantReport: "merges cleanly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stackCheckout(t, f.repo)
			child := stackPR(2, tc.child)
			child.CreatedAt = epoch.Add(time.Hour)
			snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: []prResponse{parent, child}}
			addQueueEntry(&snap, snap.PRs[0])
			queued := snap
			queued.PRs = slices.Clone(snap.PRs)
			addQueueEntry(&queued, child)
			before := stackResponse(t, map[string]any{"pr2": snap.PRs[1]})
			after := stackResponse(t, map[string]any{"pr2": queued.PRs[1]})
			mark := queuemarker.Marker{Kind: "review", Value: "approved:" + tc.approval + ":" + f.base}
			comments := fmt.Sprintf(`[[{"id":1,"body":%q,"author_association":"MEMBER"}]]`, mark.String())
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
