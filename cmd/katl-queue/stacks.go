package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/queueadmission"
	"github.com/katl-dev/katl/internal/reviewrecord"
)

type stackParent struct {
	number int
	// head is the parent head the child carries; tip is the parent's current
	// head, which differs for a stale parent.
	head string
	tip  string
}

// stack lists a pull request's parents by how it relates to them. A merged
// parent never appears: its commits are on the base branch, so the child no
// longer carries them.
type stack struct {
	open   []stackParent
	stale  []stackParent
	closed []int
	// shared lists open pull requests that share unmerged commits with this
	// one without either being stacked on the other.
	shared []int
}

type stacks map[int]stack

// terminalPRs reads the original heads of closed PRs. Only heads still in an
// open branch's history can affect a stack.
func (g *gh) terminalPRs(ctx context.Context) ([]prResponse, error) {
	return readGitHubPages(ctx, "null", func(ctx context.Context, cursor string) (githubConnection[prResponse], error) {
		query := fmt.Sprintf(`query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    pullRequests(states: [CLOSED], first: 100, after: %s) {
      %s
      nodes {
        number state headRefOid baseRefName closedAt
        pushes: timelineItems(last: 30, itemTypes: [HEAD_REF_FORCE_PUSHED_EVENT]) {
          nodes { ... on HeadRefForcePushedEvent { beforeCommit { oid } } }
        }
      }
    }
  }
}`, cursor, githubPageInfo)
		var resp struct {
			Repository struct{ PullRequests githubConnection[prResponse] }
		}
		err := g.graphql(ctx, query, &resp)
		return resp.Repository.PullRequests, err
	})
}

func (snap queueSnapshot) stackHeads() []string {
	var heads []string
	for _, pr := range snap.PRs {
		heads = append(heads, pr.HeadRefOid)
	}
	return heads
}

// branchHistory is the part of a branch outside the base, newest first.
type branchHistory struct {
	head  string
	order []string
	set   map[string]bool
}

// sharesUnexplained reports whether two open branches share commits that
// neither branch's head contains in the other and that no open pull request
// both are built on accounts for. Ancestry alone cannot say which of them,
// if either, is the parent: the commits may be a split-out prerequisite or a
// base whose pull request was abandoned. A shared open grandparent explains
// the commits, which is how siblings stack.
func sharesUnexplained(hists map[int]branchHistory, a, b prResponse) bool {
	ha, hb := hists[a.Number], hists[b.Number]
	if ha.set[b.HeadRefOid] || hb.set[a.HeadRefOid] {
		return false
	}
	unexplained := map[string]bool{}
	for _, c := range ha.order {
		if hb.set[c] {
			unexplained[c] = true
		}
	}
	for n, other := range hists {
		if n == a.Number || n == b.Number {
			continue
		}
		// Only a pull request both branches are built on explains commits
		// they share.
		if ha.set[other.head] && hb.set[other.head] {
			for c := range other.set {
				delete(unexplained, c)
			}
		}
	}
	return len(unexplained) > 0
}

// deriveStacks walks the portion of each branch outside main. A parent whose
// current head is not in the child is stale only when GitHub's old heads show
// that the parent was force-pushed after the child carried it: the child must
// then take the parent's current head before it can follow that parent into
// the queue. Branches that share unmerged commits without that evidence are
// held instead of guessed at.
func deriveStacks(ctx context.Context, objects *scratchObjects, snap queueSnapshot, terminal []prResponse) (stacks, error) {
	byNumber := map[int]prResponse{}
	for _, prs := range [][]prResponse{snap.PRs, terminal} {
		for _, pr := range prs {
			if pr.State != "OPEN" && pr.BaseRefName != snap.Branch {
				continue
			}
			byNumber[pr.Number] = pr
		}
	}
	byHead := map[string][]prResponse{}
	for _, n := range slices.Sorted(maps.Keys(byNumber)) {
		pr := byNumber[n]
		byHead[pr.HeadRefOid] = append(byHead[pr.HeadRefOid], pr)
		for _, push := range pr.Pushes.Nodes {
			if push.BeforeCommit != nil {
				old := push.BeforeCommit.Oid
				byHead[old] = append(byHead[old], pr)
			}
		}
	}
	queuedAt := map[int]time.Time{}
	for _, entry := range snap.Entries {
		queuedAt[entry.PullRequest.Number] = entry.EnqueuedAt
	}
	result := stacks{}
	var open []prResponse
	hists := map[int]branchHistory{}
	for _, pr := range snap.PRs {
		if pr.BaseRefName != snap.Branch || byNumber[pr.Number].State != "OPEN" {
			continue
		}
		history, err := objects.git(ctx, "rev-list", "--topo-order", pr.HeadRefOid, "^"+snap.BaseOid)
		if err != nil {
			return nil, err
		}
		order := strings.Fields(history)
		hists[pr.Number] = branchHistory{head: pr.HeadRefOid, order: order, set: map[string]bool{}}
		for _, c := range order {
			hists[pr.Number].set[c] = true
		}
		open = append(open, pr)
	}
	for _, pr := range open {
		heads := hists[pr.Number].order
		var s stack
		seen := map[int]bool{pr.Number: true}
		for _, head := range heads {
			for _, parent := range byHead[head] {
				if seen[parent.Number] {
					continue
				}
				// Prefer the current head when both versions are ancestors.
				if head != parent.HeadRefOid && slices.Contains(heads, parent.HeadRefOid) {
					continue
				}
				seen[parent.Number] = true
				ref := stackParent{number: parent.Number, head: head, tip: parent.HeadRefOid}
				switch parent.State {
				case "OPEN":
					if head != parent.HeadRefOid {
						onMain, err := objects.isAncestor(ctx, parent.HeadRefOid, snap.BaseOid)
						if err != nil {
							return nil, err
						}
						if !onMain {
							s.stale = append(s.stale, ref)
						}
					} else {
						s.open = append(s.open, ref)
					}
				case "CLOSED":
					if joined, ok := queuedAt[pr.Number]; ok && !parent.ClosedAt.Before(joined) {
						s.closed = append(s.closed, parent.Number)
					}
				}
			}
		}
		for _, other := range open {
			// A parent found above, current or stale, is not a guess.
			if !seen[other.Number] && sharesUnexplained(hists, pr, other) {
				s.shared = append(s.shared, other.Number)
			}
		}
		result[pr.Number] = s
	}
	// A pair in which one is the other's parent, found from either side, is
	// not ambiguous.
	for n, s := range result {
		s.shared = slices.DeleteFunc(s.shared, func(m int) bool {
			isParent := func(p stackParent) bool { return p.number == n }
			return slices.ContainsFunc(result[m].open, isParent) || slices.ContainsFunc(result[m].stale, isParent)
		})
		result[n] = s
	}
	maps.DeleteFunc(result, func(_ int, s stack) bool {
		return len(s.open)+len(s.stale)+len(s.closed)+len(s.shared) == 0
	})
	return result, nil
}

// stackWait checks actual queue order. A parent that merely has auto-merge
// enabled can still enter after its child.
func stackWait(s stack, queue []queuedPR, child int, approved map[int]bool) heldPR {
	if len(s.stale) > 0 {
		n := s.stale[0].number
		return heldPR{Blocker: n, Reason: fmt.Sprintf("merge the current head of parent #%d into it or wait for it to merge", n)}
	}
	// A queued entry keeps its place; the hold only keeps these pull
	// requests from entering the queue, where the wrong guess would push or
	// queue one of them.
	if len(s.shared) > 0 && !slices.ContainsFunc(queue, func(entry queuedPR) bool { return entry.Number == child }) {
		n := s.shared[0]
		return heldPR{Blocker: n, Reason: fmt.Sprintf("shares unmerged commits with #%d and neither is stacked on the other, so the parent is unknown; see #1326", n)}
	}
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

// stackApprovals applies the existing path policy and recorded-review reader
// to the queued parents that could otherwise admit one of these children.
func (g *gh) stackApprovals(ctx context.Context, objects *scratchObjects, snap queueSnapshot, graph stacks, children []int) (map[int]bool, error) {
	approved := map[int]bool{}
	queue := queueOf(snap)
	for _, child := range children {
		if stackWait(graph[child], queue, child, nil).Blocker != 0 {
			continue
		}
		for _, p := range graph[child].open {
			if _, checked := approved[p.number]; checked {
				continue
			}
			diff, err := objects.git(ctx, "diff", "--merge-base", "--name-only", "-z", "--no-renames", snap.BaseOid, p.head, "--")
			if err != nil {
				return nil, err
			}
			paths := queueadmission.ChangedPaths{Complete: true}
			if diff != "" {
				paths.Files = strings.Split(strings.TrimSuffix(diff, "\x00"), "\x00")
			}
			approved[p.number] = true
			if !paths.ReviewRequired() {
				continue
			}
			comments, err := g.comments(ctx, p.number)
			if err != nil {
				return nil, err
			}
			record, match, err := reviewrecord.Select(comments, p.head, snap.BaseOid, func(base, head string) (string, error) {
				for _, oid := range []string{base, head} {
					if _, err := objects.git(ctx, "cat-file", "-e", oid+"^{commit}"); err != nil {
						if err := objects.fetch(ctx, g.remoteURL(), oid); err != nil {
							return "", err
						}
					}
				}
				return objects.patchID(ctx, base, head)
			})
			if err != nil {
				return nil, fmt.Errorf("read approval for parent #%d: %w", p.number, err)
			}
			approved[p.number] = queueadmission.Review{Match: match, Verdict: record.Verdict}.Approves()
		}
	}
	return approved, nil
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
		if len(s.open)+len(s.stale) > 0 {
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
		parents := append(parentNumbers(s.open), parentNumbers(s.stale)...)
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
	objects, err := g.queueObjects(ctx, snap, snap.stackHeads()...)
	if err != nil {
		return nil, err
	}
	var terminal []prResponse
	if len(snap.PRs) > 0 {
		terminal, err = g.terminalPRs(ctx)
	}
	if err == nil {
		w.Stacks, err = deriveStacks(ctx, objects, snap, terminal)
	}
	if err == nil {
		var children []int
		for _, pr := range w.PRs {
			if w.eligible(pr) && !pr.InQueue {
				children = append(children, pr.Number)
			}
		}
		w.StackApprovals, err = g.stackApprovals(ctx, objects, snap, w.Stacks, children)
	}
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
	objects, err := g.queueObjects(ctx, snap, snap.stackHeads()...)
	if err != nil {
		return err
	}
	defer objects.Close()
	var terminal []prResponse
	if len(snap.Entries) > 0 {
		terminal, err = g.terminalPRs(ctx)
		if err != nil {
			return err
		}
	}
	graph, err := deriveStacks(ctx, objects, snap, terminal)
	if err != nil {
		return err
	}
	related := func(child int) bool {
		s := graph[child]
		return slices.Contains(watched, child) ||
			slices.ContainsFunc(s.open, func(p stackParent) bool { return slices.Contains(watched, p.number) }) ||
			slices.ContainsFunc(s.stale, func(p stackParent) bool { return slices.Contains(watched, p.number) }) ||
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
		s.stale = slices.DeleteFunc(s.stale, merged)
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
