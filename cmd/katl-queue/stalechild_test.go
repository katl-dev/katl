package main

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"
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

// TestSharedCommitsAreHeldNotGuessed covers branches that share unmerged
// commits where ancestry cannot tell which, if either, is the parent. Each
// shape is one a guess gets wrong, and none carries force-push evidence, so
// both pull requests must be held with no push, rebase or enqueue.
func TestSharedCommitsAreHeldNotGuessed(t *testing.T) {
	f := newPlanFixture(t)
	prs := func(heads ...string) []prResponse {
		var out []prResponse
		for i, head := range heads {
			pr := stackPR(i+1, head)
			pr.CreatedAt = epoch.Add(time.Duration(i) * time.Hour)
			out = append(out, pr)
		}
		return out
	}
	prerequisite := f.repo.commit(f.base, map[string]string{"a": "prerequisite\n"})
	abandoned := f.repo.commit(f.base, map[string]string{"b": "abandoned base\n"})

	for _, tc := range []struct {
		name  string
		prs   []prResponse
		held  []int
		other map[int]int // the PR each held PR must name
	}{
		{
			// #2 was split out of #1 and then amended; #1 still carries the
			// original commit.
			name: "split-out prerequisite",
			prs: prs(
				f.repo.commit(prerequisite, map[string]string{"c": "feature\n"}),
				f.repo.commit(prerequisite, map[string]string{"a": "prerequisite fixed\n"}),
			),
			held:  []int{1, 2},
			other: map[int]int{1: 2, 2: 1},
		},
		{
			// The pull request that owned the base was closed.
			name: "shared abandoned base",
			prs: prs(
				f.repo.commit(abandoned, map[string]string{"c": "one\n"}),
				f.repo.commit(abandoned, map[string]string{"d": "two\n"}),
			),
			held:  []int{1, 2},
			other: map[int]int{1: 2, 2: 1},
		},
		{
			// Each branch's shared commits are also held by a third, so no
			// commit is unique to a pair and none can be attributed to one.
			name: "siblings cancelling out",
			prs: prs(
				f.repo.commit(abandoned, map[string]string{"c": "one\n"}),
				f.repo.commit(abandoned, map[string]string{"d": "two\n"}),
				f.repo.commit(abandoned, map[string]string{"e": "three\n"}),
			),
			held:  []int{1, 2, 3},
			other: map[int]int{1: 2, 2: 1, 3: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: tc.prs}
			graph, err := deriveStacks(t.Context(), f.objects, snap, nil)
			if err != nil {
				t.Fatal(err)
			}
			w := worldFrom(snap, "")
			w.Stacks = graph
			d, err := decide(t.Context(), f.objects, w)
			if err != nil {
				t.Fatal(err)
			}

			for _, n := range tc.held {
				wait := stackWait(graph[n], nil, n, nil)
				if wait.Blocker != tc.other[n] || !strings.Contains(wait.Reason, "#1326") {
					t.Errorf("#%d waits = %+v, want a hold naming #%d and #1326", n, wait, tc.other[n])
				}
				if len(graph[n].stale) != 0 || len(graph[n].open) != 0 {
					t.Errorf("#%d was given a parent: %+v", n, graph[n])
				}
				if !slices.ContainsFunc(d.Plan.Held, func(h heldPR) bool { return h.Number == n && strings.Contains(h.Reason, "#1326") }) {
					t.Errorf("plan does not hold #%d: %+v", n, d.Plan.Held)
				}
				if slices.Contains(d.Plan.Enqueue, n) {
					t.Errorf("plan enqueues #%d", n)
				}
			}
			for _, a := range d.Actions {
				switch a.Kind {
				case actionMerge, actionRebase, actionEnqueue:
					t.Errorf("action %v for a held pull request", a)
				}
			}
		})
	}

	t.Run("siblings of an open grandparent are not held", func(t *testing.T) {
		grand := stackPR(1, f.repo.commit(f.base, map[string]string{"c": "grandparent\n"}))
		left := stackPR(2, f.repo.commit(grand.HeadRefOid, map[string]string{"d": "left\n"}))
		right := stackPR(3, f.repo.commit(grand.HeadRefOid, map[string]string{"e": "right\n"}))
		snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: []prResponse{grand, left, right}}
		graph, err := deriveStacks(t.Context(), f.objects, snap, nil)
		if err != nil {
			t.Fatal(err)
		}
		for n, s := range graph {
			if len(s.shared) != 0 {
				t.Errorf("#%d is held for sharing commits with %v", n, s.shared)
			}
		}
		for _, n := range []int{2, 3} {
			if got := parentNumbers(graph[n].open); !slices.Equal(got, []int{1}) {
				t.Errorf("#%d parents = %v, want [1]", n, got)
			}
		}
	})

	t.Run("a queued entry keeps its place", func(t *testing.T) {
		pair := prs(
			f.repo.commit(abandoned, map[string]string{"c": "one\n"}),
			f.repo.commit(abandoned, map[string]string{"d": "two\n"}),
		)
		snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: pair}
		addQueueEntry(&snap, snap.PRs[0])
		graph, err := deriveStacks(t.Context(), f.objects, snap, nil)
		if err != nil {
			t.Fatal(err)
		}
		queue := queueOf(snap)
		if got := stackWait(graph[1], queue, 1, nil); got.Blocker != 0 {
			t.Errorf("queued #1 waits = %+v, want its place kept", got)
		}
		if got := stackWait(graph[2], queue, 2, nil); got.Blocker != 1 {
			t.Errorf("unqueued #2 waits = %+v, want a hold naming #1", got)
		}
	})
}
