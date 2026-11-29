package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/queueadmission"
	"github.com/katl-dev/katl/internal/retry"
)

// stackPrefix is the part of a native stack that enqueueing a pull request in
// it covers.
type stackPrefix struct {
	stack int
	// snap is the reading the prefix was admitted from.
	snap queueSnapshot
	// prs lists its open pull requests bottom first, ending at the one asked
	// for.
	prs []prResponse
	// joining lists those of prs that have not joined the queue.
	joining []prResponse
	// positions holds the queue positions of the others.
	positions []int
}

// enqueueStack queues the pull request and every open pull request below it in
// its stack with one request, after admitting each as though those below it
// had joined. GitHub does not hold a stack until its checks pass, so
// enqueueStack waits for the required ones first. A non-empty head is the one
// the pull request must still have, and marks a caller that does not wait.
// record sees what is about to join; its failure keeps it all out.
func enqueueStack(ctx context.Context, g *gh, number int, head string, allowPending bool, record func(context.Context, stackPrefix) error, out io.Writer) error {
	// Waiting must not change what was asked for: the heads of the first
	// admission are the only ones that may join.
	var admitted map[int]string
	for {
		prefix, err := g.admitStack(ctx, number, head, allowPending, out)
		if err != nil {
			return err
		}
		if len(prefix.joining) == 0 {
			prefix.report(out, "already queued", prefix.prs, prefix.positions)
			return nil
		}
		if admitted == nil {
			admitted = map[int]string{}
			for _, pr := range prefix.joining {
				admitted[pr.Number] = pr.HeadRefOid
			}
		}
		for _, pr := range prefix.joining {
			if admitted[pr.Number] != pr.HeadRefOid {
				return fmt.Errorf("#%d changed while waiting for checks; run enqueue again", pr.Number)
			}
		}

		checks, err := g.stackChecks(ctx, prefix.joining)
		if err != nil {
			return err
		}
		if checks.failed != "" {
			return prefix.refuse(out, checks.failed)
		}
		if checks.pending == "" {
			if err := record(ctx, prefix); err != nil {
				return err
			}
			return g.queueStack(ctx, prefix, out)
		}
		fmt.Fprintf(out, "stack #%d: waiting for %s\n", prefix.stack, checks.pending)
		if head != "" {
			return nil
		}
		if err := g.awaitStackChecks(ctx, prefix, checks.pending, out); err != nil {
			return err
		}
	}
}

// admitStack reads the queue and admits, bottom first, each pull request of the
// prefix that has not joined it. It reports a refusal and returns errConflict.
func (g *gh) admitStack(ctx context.Context, number int, head string, allowPending bool, out io.Writer) (stackPrefix, error) {
	snap, err := g.snapshot(ctx)
	if err != nil {
		return stackPrefix{}, err
	}
	native, ok, err := g.stackOf(ctx, number)
	if err != nil {
		return stackPrefix{}, err
	}
	if !ok {
		return stackPrefix{}, fmt.Errorf("#%d left its stack; try again", number)
	}
	prefix := stackPrefix{stack: native.Number, snap: snap}
	if native.Base.Ref != snap.Branch {
		return prefix, prefix.refuse(out, fmt.Sprintf("it merges into %s, not %s", native.Base.Ref, snap.Branch))
	}

	for _, member := range native.PullRequests {
		if member.State != "open" {
			switch {
			case member.Number == number && member.MergedAt != nil:
				return prefix, fmt.Errorf("#%d is merged", number)
			case member.Number == number:
				return prefix, fmt.Errorf("#%d is closed", number)
			case member.MergedAt == nil:
				return prefix, prefix.refuse(out, fmt.Sprintf("#%d below #%d was closed without merging", member.Number, number))
			}
			continue
		}
		i := slices.IndexFunc(snap.PRs, func(pr prResponse) bool {
			return pr.Number == member.Number && pr.HeadRefOid == member.Head.SHA
		})
		if i < 0 {
			return prefix, fmt.Errorf("#%d changed while reading the queue; try again", member.Number)
		}
		pr := snap.PRs[i]
		prefix.prs = append(prefix.prs, pr)
		if e := slices.IndexFunc(snap.Entries, func(e queueEntry) bool { return e.PullRequest.Number == pr.Number }); e >= 0 {
			prefix.positions = append(prefix.positions, snap.Entries[e].Position)
		} else {
			prefix.joining = append(prefix.joining, pr)
		}
		if member.Number == number {
			break
		}
	}
	if n := len(prefix.prs); n == 0 || prefix.prs[n-1].Number != number {
		return prefix, fmt.Errorf("#%d left its stack; try again", number)
	}
	if head != "" && prefix.prs[len(prefix.prs)-1].HeadRefOid != head {
		return prefix, fmt.Errorf("#%d changed before enqueue; run the plan again", number)
	}
	if len(prefix.joining) == 0 {
		return prefix, nil
	}

	// The request merges every change in the prefix, so one that is held or a
	// draft holds all of it. Each is judged as what it adds to the one below,
	// so it must be based on that one's branch.
	below := native.Base.Ref
	for _, pr := range prefix.prs {
		if pr.BaseRefName != below {
			return prefix, prefix.refuse(out, fmt.Sprintf("#%d is based on %s, not %s", pr.Number, pr.BaseRefName, below))
		}
		below = pr.HeadRefName
		// The request names only the one asked for, so a draft below is named
		// here.
		if pr.IsDraft && pr.Number != number {
			return prefix, prefix.refuse(out, fmt.Sprintf("#%d is a draft; mark it ready for review", pr.Number))
		}
		if reason, held := queueadmission.DeclaredHold(pr.Body); held {
			return prefix, prefix.refuse(out, fmt.Sprintf("#%d is held: %s", pr.Number, reason))
		}
	}

	read, err := g.readQueue(ctx, snap, native)
	if err != nil {
		return prefix, err
	}
	defer read.objects.Close()
	var ahead []queuedPR
	for _, pr := range prefix.joining {
		refusal, pending, err := read.admit(ctx, g, pr, ahead, head == "", out)
		if err != nil {
			return prefix, err
		}
		if refusal != "" {
			return prefix, prefix.refuse(out, fmt.Sprintf("#%d %s", pr.Number, refusal))
		}
		if err := admitPending(out, pr.Number, pending, allowPending); err != nil {
			return prefix, err
		}
		ahead = append(ahead, queuedPR{Number: pr.Number, Head: pr.HeadRefOid})
	}
	return prefix, nil
}

// refuse reports why none of the prefix joins the queue.
func (p stackPrefix) refuse(out io.Writer, reason string) error {
	fmt.Fprintf(out, "refusing to enqueue stack #%d: %s\n", p.stack, reason)
	return errConflict
}

// report prints where pull requests of the stack are in the queue.
func (p stackPrefix) report(out io.Writer, state string, prs []prResponse, positions []int) {
	var numbers []string
	for _, pr := range prs {
		numbers = append(numbers, fmt.Sprintf("#%d", pr.Number))
	}
	at := fmt.Sprintf("position %d", slices.Min(positions))
	if first, last := slices.Min(positions), slices.Max(positions); first != last {
		at = fmt.Sprintf("positions %d-%d", first, last)
	}
	fmt.Fprintf(out, "stack #%d: %s %s at %s\n", p.stack, state, strings.Join(numbers, " "), at)
}

// queueStack adds the joining pull requests to the queue and confirms that
// each has an entry at the head it was admitted with. If any has another head,
// it removes the entries again.
func (g *gh) queueStack(ctx context.Context, prefix stackPrefix, out io.Writer) error {
	refusal, err := g.mergeAsync(ctx, prefix.joining)
	if err != nil {
		return err
	}
	if refusal != "" {
		return prefix.refuse(out, "GitHub did not queue it: "+refusal)
	}

	// The request binds only the top head, so each one below joins at whatever
	// head it has by then, whose checks and approval nothing has read.
	var positions []int
	var removals []action
	var moved, missing int
	for _, pr := range prefix.joining {
		queued, err := g.awaitEntry(ctx, pr.Number)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			missing = cmp.Or(missing, pr.Number)
			continue
		}
		if queued.HeadRefOid != pr.HeadRefOid {
			moved = cmp.Or(moved, pr.Number)
		}
		positions = append(positions, queued.MergeQueueEntry.Position)
		removals = append(removals, action{Kind: actionDequeue, Number: pr.Number, ID: pr.ID, Head: queued.HeadRefOid})
	}
	if missing != 0 {
		fmt.Fprintf(out, "stack #%d: GitHub accepted the request, but #%d has no queue entry; run katl-queue why %d\n", prefix.stack, missing, missing)
		if moved == 0 {
			return errConflict
		}
	}
	if moved != 0 {
		refusal := prefix.refuse(out, fmt.Sprintf("#%d changed while joining the queue; removing the entries, run enqueue again", moved))
		for i := range removals {
			removals[i].Moved = moved
			removals[i].Detail = fmt.Sprintf("#%d changed while joining the queue", moved)
		}
		// A pull request leaves before the ones it builds on.
		slices.Reverse(removals)
		return errors.Join(refusal, apply(ctx, ghEffects{g: g}, removals, out))
	}
	prefix.report(out, "queued", prefix.joining, positions)
	return nil
}

// stackChecks describes the first required check that keeps pull requests from
// joining the queue.
type stackChecks struct {
	failed  string
	pending string
}

// stackChecks reads the required checks on the pull requests' heads. A failed
// one outweighs any still pending.
func (g *gh) stackChecks(ctx context.Context, prs []prResponse) (stackChecks, error) {
	var numbers []int
	for _, pr := range prs {
		numbers = append(numbers, pr.Number)
	}
	raw, err := g.queryHeadCommits(ctx, numbers)
	if err != nil {
		return stackChecks{}, err
	}
	commits, err := decodeHeadCommits(raw, numbers)
	if err != nil {
		return stackChecks{}, err
	}

	var result stackChecks
	for _, pr := range prs {
		nodes := commits[pr.Number].Nodes
		if len(nodes) == 0 || nodes[0].Commit.Oid != pr.HeadRefOid {
			return stackChecks{}, fmt.Errorf("#%d changed while reading its checks; run enqueue again", pr.Number)
		}
		var contexts []checkContext
		if rollup := nodes[0].Commit.StatusCheckRollup; rollup != nil {
			contexts = rollup.Contexts.Nodes
		}
		if failed, _ := unsuccessfulChecks(contexts); len(failed) > 0 {
			result.failed = fmt.Sprintf("#%d failed required check %s %s", pr.Number, failed[0].Name, failed[0].DetailsURL)
			return result, nil
		}

		required := slices.DeleteFunc(latestContexts(contexts), func(c checkContext) bool { return !c.IsRequired })
		waiting := ""
		if len(required) == 0 {
			// Checks appear on a new head only once their workflows start.
			waiting = fmt.Sprintf("a required check to report on #%d", pr.Number)
		}
		for _, c := range required {
			switch {
			case c.Type == "StatusContext" && (c.State == "PENDING" || c.State == "EXPECTED"):
				waiting = fmt.Sprintf("required check %s on #%d", c.Context, pr.Number)
			case c.Type != "StatusContext" && c.Conclusion == "":
				waiting = fmt.Sprintf("required check %s on #%d", c.Name, pr.Number)
			}
		}
		result.pending = cmp.Or(result.pending, waiting)
	}
	return result, nil
}

// awaitStackChecks blocks until no required check is pending, reporting each
// change in what it waits for.
func (g *gh) awaitStackChecks(ctx context.Context, prefix stackPrefix, waiting string, out io.Writer) error {
	backoff := retry.NewBackoff(cmp.Or(g.readDelay, defaultReadDelay), cmp.Or(g.readDelay, readDelayLimit))
	_, err := retry.Await(ctx, &backoff, func(ctx context.Context) (stackChecks, bool, error) {
		checks, err := g.stackChecks(ctx, prefix.joining)
		if err != nil {
			return checks, false, err
		}
		// A failed check also ends the wait; the next admission refuses it.
		done := checks.failed != "" || checks.pending == ""
		if !done && checks.pending != waiting {
			waiting = checks.pending
			fmt.Fprintf(out, "stack #%d: waiting for %s\n", prefix.stack, waiting)
		}
		return checks, done, nil
	}, transientGH)
	return err
}
