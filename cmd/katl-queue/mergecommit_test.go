package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/gittest"
)

// stackedFixture is a parent that adds a line and a child that edits that
// line, the shape that conflicts once the parent lands as a squash commit.
type stackedFixture struct {
	planFixture
	parent, child prResponse
}

func newStackedFixture(t *testing.T) stackedFixture {
	t.Helper()
	f := newPlanFixture(t)
	root := f.repo.commit(f.base, map[string]string{"notes": "one\ntwo\nthree\n"})
	f.base = root
	parent := stackPR(1, f.repo.commit(root, map[string]string{"notes": "one\ntwo\nparent added\nthree\n"}))
	child := stackPR(2, f.repo.commit(parent.HeadRefOid, map[string]string{"notes": "one\ntwo\nchild edit\nthree\n"}))
	// The queue builds on a main that has not moved.
	return stackedFixture{planFixture: f, parent: parent, child: child}
}

// tryGit runs git in the fixture repository and reports whether it succeeded.
func (r fixtureRepo) tryGit(args ...string) bool {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	cmd.Env = gittest.Env(os.Environ(), r.dir)
	return cmd.Run() == nil
}

// TestStackedChildOverQueuedParent checks the shared premise first: with the
// same history, landing the parent as one squash commit leaves the child
// conflicting, while landing it as a merge commit does not. The simulation
// must then report the child clean behind its queued parent, which is how the
// queue now lands it.
func TestStackedChildOverQueuedParent(t *testing.T) {
	f := newStackedFixture(t)

	// Independent oracle: real git, not the simulation.
	f.repo.git("checkout", "--quiet", "--detach", f.base)
	f.repo.git("merge", "--quiet", "--squash", f.parent.HeadRefOid)
	f.repo.git("commit", "--quiet", "-m", "squashed parent")
	if f.repo.tryGit("merge", "--quiet", "--no-edit", f.child.HeadRefOid) {
		t.Fatal("child merged cleanly over a squashed parent; the fixture does not discriminate")
	}
	f.repo.git("merge", "--abort")
	f.repo.git("reset", "--quiet", "--hard", f.base)
	f.repo.git("merge", "--quiet", "--no-ff", "--no-edit", f.parent.HeadRefOid)
	if !f.repo.tryGit("merge", "--quiet", "--no-edit", f.child.HeadRefOid) {
		t.Fatal("child conflicts over a merge-commit parent")
	}

	queue := []queuedPR{{Number: 1, Head: f.parent.HeadRefOid}}
	child := queuedPR{Number: 2, Head: f.child.HeadRefOid, Parents: []int{1}}
	got, err := simulate(t.Context(), f.objects, f.base, queue, child)
	if err != nil {
		t.Fatal(err)
	}
	if want := (simulation{Applied: []int{1}}); !slices.Equal(got.Applied, want.Applied) || !got.clean() {
		t.Errorf("simulation = %+v, want clean after #1", got)
	}

	// A child queued behind its parent in the same group lands as well.
	group := []queuedPR{queue[0], child}
	other := queuedPR{Number: 3, Head: f.repo.commit(f.base, map[string]string{"c": "unrelated\n"})}
	got, err = simulate(t.Context(), f.objects, f.base, group, other)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Applied, []int{1, 2}) || len(got.Evicted) != 0 {
		t.Errorf("group simulation = %+v, want the parent and the stacked child applied", got)
	}
}

// TestEnqueueStackedChildBehindQueuedParent checks that admission lets a
// child whose parent is queued ahead join the queue, although the child edits
// a line the parent added.
func TestEnqueueStackedChildBehindQueuedParent(t *testing.T) {
	f := newStackedFixture(t)
	stackCheckout(t, f.repo)

	snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: []prResponse{f.parent, f.child}}
	addQueueEntry(&snap, snap.PRs[0])
	queued := snap
	queued.PRs = slices.Clone(snap.PRs)
	addQueueEntry(&queued, f.child)
	before := stackResponse(t, map[string]any{"pr2": snap.PRs[1]})
	after := stackResponse(t, map[string]any{"pr2": queued.PRs[1]})
	entered := after + ".entered"
	calls := fakeGHCases(t, fmt.Sprintf(`
  *'defaultBranchRef'*) cat '%s' ;;
  *'pullRequest(number: 2)'*)
    if [ -f '%s' ]; then cat '%s'; else cat '%s'; fi ;;
  'pr merge 2 --auto --match-head-commit %s --repo '*)
    touch '%s' ;;`, snapshotFile(t, snap), entered, after, before, f.child.HeadRefOid, entered))

	var out bytes.Buffer
	if err := enqueue(t.Context(), newGH(), 2, true, &out); err != nil {
		t.Fatalf("enqueue = %v, output = %s", err, &out)
	}
	if !strings.Contains(strings.Join(calls(), "\n"), "pr merge 2 --auto") {
		t.Errorf("auto-merge was not enabled for the child: %s", &out)
	}
}

// TestStaleParentMergedIntoChild covers a parent whose head moved after its
// child was stacked on it: autopilot brings the parent's current head into the
// child with a merge that keeps the child's commits, and leaves a conflicting
// merge to the author.
func TestStaleParentMergedIntoChild(t *testing.T) {
	f := newPlanFixture(t)
	old := f.repo.commit(f.base, map[string]string{"a": "parent\n"})
	// The rewritten parent carries the same change plus a fix.
	parent := stackPR(1, f.repo.commit(f.base, map[string]string{"a": "parent\n", "d": "fix\n"}))
	parent.Pushes.Nodes = []pushEvent{{Type: "HeadRefForcePushedEvent", BeforeCommit: &struct {
		Oid string `json:"oid"`
	}{old}}}
	child := stackPR(2, f.repo.commit(old, map[string]string{"b": "child\n"}))
	snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: []prResponse{parent, child}}
	w := worldFrom(snap, "")
	graph, err := deriveStacks(t.Context(), f.objects, snap, nil)
	if err != nil {
		t.Fatal(err)
	}
	w.Stacks = graph

	d, err := decide(t.Context(), f.objects, w)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(d.Actions, func(a action) bool { return a.Kind == actionMerge })
	if i < 0 {
		t.Fatalf("actions = %v, want a merge-parent action for #2", actionSummary(d))
	}
	merge := d.Actions[i]
	if merge.Number != 2 || merge.Parent != 1 || merge.ParentTip != parent.HeadRefOid || merge.Head != child.HeadRefOid {
		t.Errorf("merge action = %+v, want parent #1's current head merged into #2's head", merge)
	}
	if slices.ContainsFunc(d.Actions, func(a action) bool { return a.Kind == actionRebase && a.Number == 2 }) {
		t.Errorf("actions = %v, want no rebase of the stacked child", actionSummary(d))
	}

	remote := t.TempDir()
	f.repo.git("init", "--quiet", "--bare", remote)
	childRef := "refs/heads/" + child.HeadRefName
	f.repo.git("push", "--quiet", remote, child.HeadRefOid+":"+childRef)
	f.repo.git("push", "--quiet", remote, parent.HeadRefOid+":refs/heads/"+parent.HeadRefName)
	r := rebaser{local: f.repo.dir, remote: remote, env: os.Environ()}

	res, err := r.mergeParent(t.Context(), child.HeadRefName, merge.Head, merge.ParentTip)
	if err != nil || len(res.Conflicts) != 0 {
		t.Fatalf("mergeParent = %+v, %v", res, err)
	}
	if got := f.repo.git("--git-dir", remote, "rev-parse", childRef); got != res.Head {
		t.Errorf("child branch = %s, want the pushed %s", got, res.Head)
	}
	// Merging keeps the child's own commit, so anyone who fetched the old head
	// can fast-forward; a rebase would have replaced it.
	for _, ancestor := range []string{child.HeadRefOid, parent.HeadRefOid} {
		if !f.repo.tryGit("--git-dir", remote, "merge-base", "--is-ancestor", ancestor, res.Head) {
			t.Errorf("%s is not an ancestor of the merged head", ancestor)
		}
	}
	if got := f.repo.git("--git-dir", remote, "show", res.Head+":d"); got != "fix" {
		t.Errorf("merged head has d = %q, want the parent's fix", got)
	}

	// The author pushed meanwhile: the merge from the observed head must not
	// overwrite it.
	author := f.repo.commit(child.HeadRefOid, map[string]string{"b": "author edit\n"})
	f.repo.git("push", "--quiet", "--force", remote, author+":"+childRef)
	if _, err := r.mergeParent(t.Context(), child.HeadRefName, merge.Head, merge.ParentTip); err == nil {
		t.Error("merge from a stale head was pushed")
	}
	if got := f.repo.git("--git-dir", remote, "rev-parse", childRef); got != author {
		t.Errorf("stale action changed child branch to %s, want the author's %s", got, author)
	}

	// A parent edit that conflicts with the child's leaves the branch alone.
	clashing := f.repo.commit(f.base, map[string]string{"b": "parent edits b\n"})
	f.repo.git("push", "--quiet", remote, author+":"+childRef)
	res, err = r.mergeParent(t.Context(), child.HeadRefName, author, clashing)
	if err != nil || !slices.Equal(res.Conflicts, []string{"b"}) {
		t.Fatalf("conflicting mergeParent = %+v, %v, want a conflict in b", res, err)
	}
	if got := f.repo.git("--git-dir", remote, "rev-parse", childRef); got != author {
		t.Errorf("conflicting merge changed child branch to %s", got)
	}
}
