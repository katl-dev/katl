package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/queuemarker"
	"github.com/katl-dev/katl/internal/reviewrecord"
)

// stackAdmission is what an enqueue recorded about a stacked pull request as it
// joined the queue.
type stackAdmission struct {
	// head and base give the change that was admitted, which is the only one
	// watch queues again.
	head, base string
	// removal identifies the latest removal before the admission, which says
	// nothing about it. It is "-" without one.
	removal string
}

func admissionMarker(a stackAdmission) queuemarker.Marker {
	return queuemarker.Marker{Kind: "stack-admitted", Value: a.head + ":" + a.base + ":" + a.removal}
}

// stackRetryMarker records that watch queued the stack again after a removal,
// which it does once for each admission.
func stackRetryMarker(stack int, removalID string) queuemarker.Marker {
	return queuemarker.Marker{Kind: "stack-retry", Value: fmt.Sprintf("%d@%s", stack, removalID)}
}

// recordAdmissions notes on each pull request about to join the queue the
// change it was admitted with.
func (g *gh) recordAdmissions(ctx context.Context, prefix stackPrefix) error {
	for _, pr := range prefix.joining {
		admission := stackAdmission{head: pr.HeadRefOid, base: prefix.snap.baseTip(pr.Number), removal: "-"}
		if removal := observe(pr).Removal; removal != nil {
			admission.removal = removal.ID
		}
		if err := g.comment(ctx, pr.Number, admissionMarker(admission).String()); err != nil {
			return fmt.Errorf("record the admission of #%d: %w", pr.Number, err)
		}
	}
	return nil
}

// stackHistory is what katl-queue's comments say about a stacked pull request
// since it was last enqueued.
type stackHistory struct {
	// admitted is the newest admission, nil without one.
	admitted *stackAdmission
	// retried is set when watch has queued it again since.
	retried bool
	// dequeued is set when katl-queue has removed it from the queue since.
	dequeued bool
}

// readStackHistory reads the markers in the viewer's comments, oldest first.
func readStackHistory(comments []reviewrecord.Comment, viewer string) stackHistory {
	comments = slices.SortedStableFunc(slices.Values(comments), func(a, b reviewrecord.Comment) int { return cmp.Compare(a.ID, b.ID) })

	var history stackHistory
	for _, m := range viewerMarkers(comments, viewer) {
		switch m.Kind {
		case "stack-admitted":
			if parts := strings.SplitN(m.Value, ":", 3); len(parts) == 3 {
				history = stackHistory{admitted: &stackAdmission{head: parts[0], base: parts[1], removal: parts[2]}}
			}
		case "stack-retry":
			history.retried = true
		case "dequeue":
			history.dequeued = true
		}
	}
	return history
}

// stackMemberState is what recovery knows about one member of a stack.
type stackMemberState struct {
	number int
	merged bool
	// closed is set for a member closed without merging.
	closed bool
	queued bool
	// removal is the latest removal from the queue, which GitHub also records
	// when an entry merges.
	removal *removalEvent
	history stackHistory
}

// out reports whether the member left the queue since it was last enqueued.
func (m stackMemberState) out() bool {
	if m.merged || m.closed || m.queued || m.removal == nil || m.removal.mergeRecord() {
		return false
	}
	return m.history.admitted == nil || m.history.admitted.removal != m.removal.ID
}

type recoveryKind int

const (
	// recoveryNone leaves the stack to be reported as it is.
	recoveryNone recoveryKind = iota
	// recoveryWait looks again at the next poll.
	recoveryWait
	// recoveryRun restacks the open pull requests and queues them again.
	recoveryRun
	// recoveryEscalate gives up on the stack.
	recoveryEscalate
)

type recoveryStep struct {
	kind recoveryKind
	// pr is the pull request the step is about.
	pr int
	// removal identifies the ejection a recovery answers.
	removal string
	reason  string
}

// decideStackRecovery decides what to do about the part of a stack, bottom
// first, that watch follows. Only an ejection that the merge of a pull request
// below explains is answered by queueing again, and only once for each enqueue.
func decideStackRecovery(members []stackMemberState) recoveryStep {
	escalate := func(number int, reason string) recoveryStep {
		return recoveryStep{kind: recoveryEscalate, pr: number, reason: reason}
	}
	wait := func(number int, reason string) recoveryStep {
		return recoveryStep{kind: recoveryWait, pr: number, reason: reason}
	}

	ejected := -1
	for i, m := range members {
		if !m.out() {
			continue
		}
		switch reason := m.removal.Reason; {
		// katl-queue removes what builds on a pull request that left.
		case reason == removalManual && m.history.dequeued:
		case reason != removalMergeConflict && reason != removalStackInvalidated:
			return escalate(m.number, fmt.Sprintf("#%d was removed from the queue: %s", m.number, cmp.Or(reason, "no reason given")))
		case ejected < 0:
			ejected = i
		}
	}
	if ejected < 0 {
		return recoveryStep{}
	}
	trigger := members[ejected]

	for _, m := range members {
		switch {
		case m.merged || m.closed || m.queued:
		case m.history.retried:
			return escalate(trigger.number, fmt.Sprintf("#%d was removed again after watch queued the stack again", trigger.number))
		case m.history.admitted == nil:
			return escalate(m.number, fmt.Sprintf("#%d was not queued by katl-queue enqueue", m.number))
		}
	}

	landing := false
	for _, m := range members[:ejected] {
		switch {
		case m.closed:
			return escalate(m.number, fmt.Sprintf("#%d below #%d was closed without merging", m.number, trigger.number))
		case m.queued:
			return wait(m.number, fmt.Sprintf("waiting for #%d to leave the queue", m.number))
		case m.merged:
			landing = true
		case m.removal != nil && m.removal.mergeRecord():
			return wait(m.number, fmt.Sprintf("waiting for GitHub to show #%d as merged", m.number))
		case !m.out():
			return escalate(m.number, fmt.Sprintf("#%d below #%d is not queued", m.number, trigger.number))
		}
	}
	if !landing {
		return escalate(trigger.number, fmt.Sprintf("#%d was removed from the queue (%s) with nothing below it merged or merging", trigger.number, trigger.removal.Reason))
	}
	for _, m := range members[ejected+1:] {
		if m.queued {
			return wait(m.number, fmt.Sprintf("waiting for #%d to leave the queue", m.number))
		}
	}
	return recoveryStep{kind: recoveryRun, pr: trigger.number, removal: trigger.removal.ID}
}

// followedStack is a native stack watch recovers.
type followedStack struct {
	number int
	// members lists the pull requests watch follows in it, bottom first,
	// ending at the highest one named.
	members []int
	// waiting is the last reason reported for waiting.
	waiting string
	// abandoned is set once recovery gives up.
	abandoned bool
}

func (s *followedStack) top() int { return s.members[len(s.members)-1] }

// stackWatch recovers the stacks of the pull requests watch was given.
type stackWatch struct {
	g       *gh
	rebaser rebaser
	stacks  []*followedStack
	out     io.Writer
	errOut  io.Writer
}

// follow adds to numbers the open pull requests below each stacked one, and
// remembers their stacks.
func (w *stackWatch) follow(ctx context.Context, numbers []int) ([]int, error) {
	var all []int
	add := func(number int) {
		if !slices.Contains(all, number) {
			all = append(all, number)
		}
	}
	for _, number := range numbers {
		native, ok, err := w.g.stackOf(ctx, number)
		if err != nil {
			return nil, err
		}
		var members []int
		for _, m := range native.PullRequests {
			if m.State == "open" {
				members = append(members, m.Number)
			}
			if m.Number == number {
				break
			}
		}
		if !ok || len(members) == 0 || members[len(members)-1] != number {
			add(number)
			continue
		}
		for _, member := range members {
			add(member)
		}

		i := slices.IndexFunc(w.stacks, func(s *followedStack) bool { return s.number == native.Number })
		switch {
		case i < 0:
			w.stacks = append(w.stacks, &followedStack{number: native.Number, members: members})
		case len(members) > len(w.stacks[i].members):
			w.stacks[i].members = members
		}
	}
	return all, nil
}

// stackReading is one reading of a followed stack.
type stackReading struct {
	snap queueSnapshot
	// states lists the members up to the followed one, bottom first.
	states []stackMemberState
	// open lists the open pull requests of those, bottom first.
	open []prResponse
}

func (w *stackWatch) read(ctx context.Context, s *followedStack) (stackReading, error) {
	snap, err := w.g.snapshot(ctx)
	if err != nil {
		return stackReading{}, err
	}
	native, ok, err := w.g.stackOf(ctx, s.top())
	if err != nil {
		return stackReading{}, err
	}
	if !ok || native.Number != s.number {
		return stackReading{}, fmt.Errorf("#%d left stack #%d", s.top(), s.number)
	}

	reading := stackReading{snap: snap}
	for _, member := range native.PullRequests {
		state := stackMemberState{number: member.Number}
		switch {
		case member.State == "open":
			i := slices.IndexFunc(snap.PRs, func(pr prResponse) bool {
				return pr.Number == member.Number && pr.HeadRefOid == member.Head.SHA
			})
			if i < 0 {
				return stackReading{}, fmt.Errorf("#%d changed while reading the queue", member.Number)
			}
			pr := snap.PRs[i]
			comments, err := w.g.comments(ctx, pr.Number)
			if err != nil {
				return stackReading{}, err
			}
			state.queued = pr.MergeQueueEntry != nil
			state.removal = observe(pr).Removal
			state.history = readStackHistory(comments, w.g.viewer)
			reading.open = append(reading.open, pr)
		case member.MergedAt != nil:
			state.merged = true
		default:
			state.closed = true
		}
		reading.states = append(reading.states, state)
		if member.Number == s.top() {
			break
		}
	}
	return reading, nil
}

// step recovers the followed stacks that have a pull request out of the queue,
// given the latest poll, and returns the pull requests watch must keep
// following although that poll shows them out of it. A failed read is reported
// and retried at the next poll.
func (w *stackWatch) step(ctx context.Context, prs map[int]prResponse) map[int]bool {
	held := map[int]bool{}
	removed := func(number int) bool {
		pr, ok := prs[number]
		if !ok {
			return false
		}
		obs := observe(pr)
		return !obs.Merged && !obs.Closed && !obs.InQueue && obs.Removal != nil && !obs.Removal.mergeRecord()
	}
	hold := func(numbers []int) {
		for _, number := range numbers {
			held[number] = true
		}
	}

	for _, s := range w.stacks {
		if s.abandoned || !slices.ContainsFunc(s.members, removed) {
			continue
		}
		reading, err := w.read(ctx, s)
		if err != nil {
			if ctx.Err() != nil {
				return held
			}
			fmt.Fprintf(w.errOut, "%s katl-queue: stack #%d: %v; looking again at the next poll\n", stamp(), s.number, err)
			hold(s.members)
			continue
		}

		next := decideStackRecovery(reading.states)
		if next.kind == recoveryRun {
			next = w.recover(ctx, s, reading, next)
		}
		switch next.kind {
		case recoveryEscalate:
			s.abandoned = true
			w.escalate(ctx, s, next)
		case recoveryWait:
			if next.reason != s.waiting {
				fmt.Fprintf(w.out, "%s stack #%d: %s\n", stamp(), s.number, next.reason)
				s.waiting = next.reason
			}
			hold(s.members)
		case recoveryRun:
			s.waiting = ""
			hold(s.members)
		case recoveryNone:
			// The reading is newer than the poll.
			for _, m := range reading.states {
				if m.queued {
					held[m.number] = true
				}
			}
		}
	}
	return held
}

func (w *stackWatch) escalate(ctx context.Context, s *followedStack, step recoveryStep) {
	fmt.Fprintf(w.out, "%s stack #%d: not queueing it again: %s; once that is resolved, run katl-queue enqueue %d\n", stamp(), s.number, step.reason, s.top())
	if err := why(ctx, w.g, step.pr, w.out); err != nil {
		fmt.Fprintf(w.errOut, "%s katl-queue: why #%d: %v\n", stamp(), step.pr, err)
	}
}

// errRecoveryUnsettled marks a recovery that GitHub has not caught up with,
// which the next poll takes up again.
var errRecoveryUnsettled = errors.New("GitHub does not show the restacked heads yet")

// recover restacks the open pull requests and queues them again. It returns
// recoveryRun once they are queued.
func (w *stackWatch) recover(ctx context.Context, s *followedStack, reading stackReading, run recoveryStep) recoveryStep {
	// GitHub retargets the lowest open member after the ones below it merge.
	if bottom := reading.open[0]; bottom.BaseRefName != reading.snap.Branch {
		return recoveryStep{kind: recoveryWait, pr: bottom.Number,
			reason: fmt.Sprintf("waiting for GitHub to retarget #%d to %s", bottom.Number, reading.snap.Branch)}
	}

	err := w.requeue(ctx, s, reading, run.removal)
	switch {
	case err == nil:
		return run
	case ctx.Err() != nil:
		return recoveryStep{kind: recoveryWait, pr: run.pr, reason: "interrupted"}
	case transientGH(err) || errors.Is(err, errRecoveryUnsettled):
		return recoveryStep{kind: recoveryWait, pr: run.pr, reason: "recovery will be tried again: " + err.Error()}
	case errors.Is(err, errConflict):
		return recoveryStep{kind: recoveryEscalate, pr: run.pr, reason: "enqueue refused it"}
	default:
		return recoveryStep{kind: recoveryEscalate, pr: run.pr, reason: err.Error()}
	}
}

func (w *stackWatch) requeue(ctx context.Context, s *followedStack, reading stackReading, removal string) error {
	objects, err := newRemoteObjects()
	if err != nil {
		return err
	}
	defer objects.Close()
	patchID := w.g.patchIdentity(ctx, objects)

	admitted := map[int]stackAdmission{}
	for _, m := range reading.states {
		if m.history.admitted != nil {
			admitted[m.number] = *m.history.admitted
		}
	}
	heads, err := w.restack(ctx, patchID, reading, admitted)
	if err != nil {
		return err
	}
	if err := w.awaitHeads(ctx, s, heads); err != nil {
		return fmt.Errorf("%w: %w", errRecoveryUnsettled, err)
	}

	// enqueueStack admits the stack as an explicit enqueue does. What it is
	// about to queue must still be the change recorded then, whoever pushed in
	// the meantime. The retry is recorded before the request, so a watch that
	// stops at any later point does not queue the stack a second time.
	record := func(ctx context.Context, prefix stackPrefix) error {
		for _, pr := range prefix.joining {
			a, ok := admitted[pr.Number]
			if ok {
				same, err := samePatch(patchID, a, prefix.snap.baseTip(pr.Number), pr.HeadRefOid)
				if err != nil {
					return err
				}
				ok = same
			}
			if !ok {
				return changedSinceEnqueued(pr.Number)
			}
		}
		for _, pr := range prefix.joining {
			if err := w.g.comment(ctx, pr.Number, stackRetryMarker(prefix.stack, removal).String()); err != nil {
				return fmt.Errorf("record the retry of #%d: %w", pr.Number, err)
			}
		}
		return nil
	}
	return enqueueStack(ctx, w.g, s.top(), "", false, record, w.out)
}

func changedSinceEnqueued(number int) error {
	return fmt.Errorf("#%d changed since it was enqueued", number)
}

// samePatch reports whether head adds to base the change that was admitted.
func samePatch(patchID reviewrecord.PatchIdentity, a stackAdmission, base, head string) (bool, error) {
	admitted, err := patchID(a.base, a.head)
	if err != nil {
		return false, fmt.Errorf("compare the change enqueued at %s: %w", short(a.head), err)
	}
	current, err := patchID(base, head)
	if err != nil {
		return false, fmt.Errorf("compare the change at %s: %w", short(head), err)
	}
	return admitted != "" && admitted == current, nil
}

// restack makes each open pull request build on the current head of the one
// below it, the lowest on the base branch, and returns the resulting heads.
// GitHub may have rebased some already.
func (w *stackWatch) restack(ctx context.Context, patchID reviewrecord.PatchIdentity, reading stackReading, admitted map[int]stackAdmission) (map[int]string, error) {
	// Everything is checked before anything is pushed: upstreams[i] is the
	// commit after which a head holds only the admitted change.
	var upstreams []string
	below := reading.snap.BaseOid
	for _, pr := range reading.open {
		upstream, err := w.upstream(ctx, patchID, admitted[pr.Number], below, pr.HeadRefOid)
		if err != nil {
			return nil, err
		}
		if upstream == "" {
			return nil, changedSinceEnqueued(pr.Number)
		}
		upstreams = append(upstreams, upstream)
		below = pr.HeadRefOid
	}

	heads := map[int]string{}
	below = reading.snap.BaseOid
	for i, pr := range reading.open {
		head := pr.HeadRefOid
		if upstreams[i] != below {
			res, err := w.rebaser.rebase(ctx, pr.HeadRefName, head, below, upstreams[i])
			if err != nil {
				return nil, fmt.Errorf("restack #%d: %w", pr.Number, err)
			}
			if len(res.Conflicts) > 0 {
				return nil, fmt.Errorf("#%d conflicts with %s below it in %s", pr.Number, short(below), strings.Join(res.Conflicts, ", "))
			}
			fmt.Fprintf(w.out, "%s #%d restacked onto %s as %s\n", stamp(), pr.Number, short(below), short(res.Head))
			head = res.Head
		}
		heads[pr.Number] = head
		below = head
	}
	return heads, nil
}

// upstream returns the commit after which head holds only the admitted change,
// or "" if there is none. It is below once head has been restacked onto it.
func (w *stackWatch) upstream(ctx context.Context, patchID reviewrecord.PatchIdentity, a stackAdmission, below, head string) (string, error) {
	fork, err := w.g.mergeBase(ctx, below, head)
	if err != nil {
		return "", err
	}
	recorded, err := w.g.mergeBase(ctx, a.base, head)
	if err != nil {
		return "", err
	}
	for _, candidate := range []struct {
		commit   string
		ancestor bool
	}{{below, fork == below}, {a.base, recorded == a.base}, {fork, true}} {
		if !candidate.ancestor {
			continue
		}
		same, err := samePatch(patchID, a, candidate.commit, head)
		if err != nil || same {
			return candidate.commit, err
		}
	}
	return "", nil
}

// awaitHeads blocks until both readings enqueue makes of the stack show heads.
func (w *stackWatch) awaitHeads(ctx context.Context, s *followedStack, heads map[int]string) error {
	return w.g.awaitReadback(ctx, func(ctx context.Context) (bool, error) {
		snap, err := w.g.snapshot(ctx)
		if err != nil {
			return false, err
		}
		native, _, err := w.g.stackOf(ctx, s.top())
		if err != nil {
			return false, err
		}
		shown := 0
		for _, m := range native.PullRequests {
			head, ok := heads[m.Number]
			if ok && m.Head.SHA == head && slices.ContainsFunc(snap.PRs, func(pr prResponse) bool {
				return pr.Number == m.Number && pr.HeadRefOid == head
			}) {
				shown++
			}
		}
		return shown == len(heads), nil
	}, transientGH)
}
