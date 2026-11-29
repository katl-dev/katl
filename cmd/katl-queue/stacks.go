package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/queueadmission"
	"github.com/katl-dev/katl/internal/reviewrecord"
)

type stackParent struct {
	number int
	head   string
	branch string
}

// stack is what lies below a pull request in its native stack.
type stack struct {
	// open lists the open pull requests below, nearest first.
	open []stackParent
	// closed lists those closed without merging.
	closed []int
}

// admits reports whether base is the branch a stacked pull request with open
// parents may target: that of its nearest one.
func (s stack) admits(base string) bool {
	return len(s.open) > 0 && s.open[0].branch == base
}

type stacks map[int]stack

// openHeads lists the head of every open pull request.
func (snap queueSnapshot) openHeads() []string {
	var heads []string
	for _, pr := range snap.PRs {
		heads = append(heads, pr.HeadRefOid)
	}
	return heads
}

// baseTip is the tip of the open pull request's own base branch. Without one
// it is the queue's base, against which an approval of a stacked change does
// not carry over.
func (snap queueSnapshot) baseTip(number int) string {
	for _, pr := range snap.PRs {
		if pr.Number == number && pr.BaseRef != nil {
			return pr.BaseRef.Target.Oid
		}
	}
	return snap.BaseOid
}

// stackWait checks actual queue order. A parent that is not yet queued can
// still enter after its child.
func stackWait(s stack, queue []queuedPR, child int, approved map[int]bool) heldPR {
	for _, parent := range s.open {
		ahead := false
		for _, entry := range queue {
			if entry.Number == child {
				break
			}
			if entry.Number == parent.number && entry.Head == parent.head {
				ahead = true
				break
			}
		}
		if !ahead {
			if slices.ContainsFunc(queue, func(entry queuedPR) bool { return entry.Number == parent.number && entry.Head == parent.head }) {
				return heldPR{Blocker: parent.number, Reason: fmt.Sprintf("waits for parent #%d, which is queued behind it; the parent must merge or queue ahead", parent.number)}
			}
			return heldPR{Blocker: parent.number, Reason: fmt.Sprintf("waits for parent #%d to merge or queue ahead of it", parent.number)}
		}
		if ok, checked := approved[parent.number]; checked && !ok {
			return heldPR{Blocker: parent.number, Reason: fmt.Sprintf("waits for a recorded approval of risky parent #%d", parent.number)}
		}
	}
	return heldPR{}
}

// patchIdentity compares reviewed changes in objects, fetching the commits it
// needs.
func (g *gh) patchIdentity(ctx context.Context, objects *scratchObjects) reviewrecord.PatchIdentity {
	return func(base, head string) (string, error) {
		if err := objects.ensure(ctx, g.remoteURL(), base, head); err != nil {
			return "", err
		}
		return objects.patchID(ctx, base, head)
	}
}

// stackApprovals reads the review of each parent in queue that could otherwise
// admit one of these children.
func (g *gh) stackApprovals(ctx context.Context, objects *scratchObjects, snap queueSnapshot, queue []queuedPR, graph stacks, children []int) (map[int]bool, error) {
	approved := map[int]bool{}
	for _, child := range children {
		if stackWait(graph[child], queue, child, nil).Blocker != 0 {
			continue
		}
		for _, p := range graph[child].open {
			if _, checked := approved[p.number]; checked {
				continue
			}
			owed, err := g.reviewOwed(ctx, objects, snap, p.number, p.head)
			if err != nil {
				return nil, err
			}
			approved[p.number] = owed == ""
		}
	}
	return approved, nil
}

// reviewOwed says why the pull request may not be admitted at head for want of
// a review approval, or nothing if it may: it needs none, or a recorded one
// applies to what head adds to the pull request's own base branch.
func (g *gh) reviewOwed(ctx context.Context, objects *scratchObjects, snap queueSnapshot, number int, head string) (string, error) {
	base := snap.baseTip(number)
	if err := objects.ensure(ctx, g.remoteURL(), base, head); err != nil {
		return "", err
	}
	diff, err := objects.git(ctx, "diff", "--merge-base", "--name-only", "-z", "--no-renames", base, head, "--")
	if err != nil {
		return "", err
	}
	paths := queueadmission.ChangedPaths{Complete: true}
	if diff != "" {
		paths.Files = strings.Split(strings.TrimSuffix(diff, "\x00"), "\x00")
	}
	// A pull request the snapshot lacks has no author to exempt it.
	var pr prResponse
	if i := slices.IndexFunc(snap.PRs, func(p prResponse) bool { return p.Number == number }); i >= 0 {
		pr = snap.PRs[i]
	}
	if !queueadmission.ReviewRequired(pr.author(), pr.HeadRefName, paths) {
		return "", nil
	}

	comments, err := g.comments(ctx, number)
	if err != nil {
		return "", err
	}
	record, match, err := reviewrecord.Select(comments, head, base, g.patchIdentity(ctx, objects))
	if err != nil {
		return "", fmt.Errorf("read approval of #%d: %w", number, err)
	}
	if (queueadmission.Review{Match: match, Verdict: record.Verdict}).Approves() {
		return "", nil
	}
	found := "the review that applies requests changes"
	switch match {
	case reviewrecord.Missing:
		found = "none is recorded"
	case reviewrecord.Stale:
		found = "the newest record, of " + short(record.Head) + ", does not cover its current change"
	}
	return fmt.Sprintf("needs a recorded review approval of its head %s because its paths require review, and %s; post one with katl-queue review post %d verdict.json", short(head), found, number), nil
}

func stackQueue(queue []queuedPR, graph stacks) []queuedPR {
	queue = slices.Clone(queue)
	for i := range queue {
		s := graph[queue[i].Number]
		queue[i].Parents = parentNumbers(s.open)
		queue[i].StackBlocked = len(s.closed) > 0 || stackWait(s, queue, queue[i].Number, nil).Blocker != 0
	}
	return queue
}

func parentNumbers(parents []stackParent) []int {
	var numbers []int
	for _, p := range parents {
		numbers = append(numbers, p.number)
	}
	return numbers
}

// stackDequeues walks the queue backwards so every dependent is removed
// before a parent that this pass also needs to remove.
func stackDequeues(snap queueSnapshot, graph stacks, leaving map[int]bool, manage func(int) bool) []action {
	queue := queueOf(snap)
	var actions []action
	for i := len(snap.Entries) - 1; i >= 0; i-- {
		entry := snap.Entries[i]
		pr := entry.PullRequest
		if !manage(pr.Number) {
			continue
		}
		s := graph[pr.Number]
		parent := 0
		if len(s.closed) > 0 {
			parent = s.closed[0]
		}
		for _, p := range s.open {
			if leaving[p.number] {
				parent = p.number
				break
			}
		}
		if parent == 0 {
			parent = stackWait(s, queue, pr.Number, nil).Blocker
		}
		if parent != 0 {
			actions = append(actions, action{Kind: actionDequeue, Number: pr.Number, ID: pr.ID, Head: pr.HeadRefOid,
				Parent: parent, Detail: fmt.Sprintf("parent #%d is leaving or no longer queued ahead", parent)})
		}
	}
	return actions
}

func reportStacks(out io.Writer, snap queueSnapshot, graph stacks) {
	var children []int
	for n, s := range graph {
		if len(s.open) > 0 {
			children = append(children, n)
		}
	}
	if len(children) == 0 {
		return
	}
	slices.SortFunc(children, func(a, b int) int {
		return cmp.Or(cmp.Compare(len(graph[a].open), len(graph[b].open)), cmp.Compare(a, b))
	})
	fmt.Fprintln(out, "\nstacks (parents before children):")
	queue := queueOf(snap)
	for _, child := range children {
		s := graph[child]
		parents := parentNumbers(s.open)
		slices.Reverse(parents)
		fmt.Fprintf(out, "%s -> #%d", numbersText(parents), child)
		if wait := stackWait(graph[child], queue, child, nil); wait.Reason != "" {
			fmt.Fprintf(out, " (%s)", wait.Reason)
		}
		fmt.Fprintln(out)
	}
}

func (g *gh) stackWorld(ctx context.Context, w *world) (*scratchObjects, error) {
	snap := w.Snapshot
	objects, err := g.queueObjects(ctx, snap, snap.openHeads()...)
	if err != nil {
		return nil, err
	}
	var children []int
	w.Unreviewed = map[int]string{}
	for _, pr := range w.PRs {
		if !w.eligible(pr) || pr.InQueue {
			continue
		}
		children = append(children, pr.Number)
		// GitHub queues a pull request on auto-merge without katl-queue
		// admitting it.
		if pr.AutoMerge {
			continue
		}
		owed, err := g.reviewOwed(ctx, objects, snap, pr.Number, pr.Head)
		if err != nil {
			objects.Close()
			return nil, err
		}
		if owed != "" {
			w.Unreviewed[pr.Number] = owed
		}
	}
	w.StackApprovals, err = g.stackApprovals(ctx, objects, snap, queueOf(snap), w.Stacks, children)
	if err != nil {
		objects.Close()
		return nil, err
	}
	return objects, nil
}

func (g *gh) watchStacks(ctx context.Context, watched []int, observations map[int]prResponse, out io.Writer) error {
	snap, err := g.snapshot(ctx)
	if err != nil || len(snap.Entries)+len(snap.Pending) == 0 {
		return err
	}
	graph, err := g.stacks(ctx, snap)
	if err != nil {
		return err
	}
	related := func(child int) bool {
		s := graph[child]
		return slices.Contains(watched, child) ||
			slices.ContainsFunc(s.open, func(p stackParent) bool { return slices.Contains(watched, p.number) }) ||
			slices.ContainsFunc(s.closed, func(n int) bool { return slices.Contains(watched, n) })
	}
	leaving := map[int]bool{}
	for n, pr := range observations {
		o := observe(pr)
		if !o.InQueue && o.removedSince(observation{}) && !slices.ContainsFunc(snap.Entries, func(e queueEntry) bool {
			return e.PullRequest.Number == n && e.EnqueuedAt.After(o.Removal.CreatedAt)
		}) {
			leaving[n] = true
		}
	}
	for n, s := range graph {
		merged := func(p stackParent) bool { return observations[p.number].Merged }
		s.open = slices.DeleteFunc(s.open, merged)
		graph[n] = s
	}
	actions := stackDequeues(snap, graph, leaving, related)
	for _, action := range slices.Clone(actions) {
		if slices.ContainsFunc(snap.PRs, func(pr prResponse) bool {
			return pr.Number == action.Number && pr.AutoMergeRequest != nil
		}) {
			actions = append(actions, actionDisableForDequeue(action))
		}
	}
	queue := queueOf(snap)
	for _, pr := range snap.Pending {
		if related(pr.Number) {
			if wait := stackWait(graph[pr.Number], queue, pr.Number, nil); wait.Blocker != 0 {
				actions = append(actions, action{Kind: actionDisable, Number: pr.Number, Detail: wait.Reason})
			}
		}
	}
	return apply(ctx, ghEffects{g: g}, actions, out)
}

func actionDisableForDequeue(removal action) action {
	return action{Kind: actionDisable, Number: removal.Number, Detail: removal.Detail}
}
