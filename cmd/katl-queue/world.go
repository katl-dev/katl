package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/queueadmission"
	"github.com/katl-dev/katl/internal/queuemarker"
	"github.com/katl-dev/katl/internal/reviewrecord"
)

// openPR is an open pull request as the planner and autopilot see it.
type openPR struct {
	candidate
	ID        string
	Title     string
	HeadRef   string
	BaseRef   string
	Milestone string
	Draft     bool
	Fork      bool
	InQueue   bool
	// Stacked is set when it is in a native stack.
	Stacked bool
	Author  queueadmission.Author
	// Removal is the latest removal from the merge queue, if any.
	Removal *removalEvent
	// Removed is set when the latest removal still holds: no push is recorded
	// after it and the head is the one it removed.
	Removed bool
	// RemovalHead is the head katl-queue recorded when it first observed
	// Removal, or empty when it has not yet.
	RemovalHead string
	// PushedAfterRemoval is set when GitHub records a push to the branch
	// after Removal.
	PushedAfterRemoval bool
	// OptionalReported is set when katl-queue already reported the failing
	// optional checks of this head.
	OptionalReported bool
	// DequeueMarked is set when katl-queue recorded that it dequeued this
	// head itself.
	DequeueMarked bool
	// RebaseConflicted is set when katl-queue recorded that rebasing this
	// head onto the base branch conflicts, so only a person can resolve it.
	RebaseConflicted bool
	// StackWait is set when it waits for a stack parent to merge or to queue
	// ahead of it.
	StackWait bool
	// ReviewRequested is set when GitHub has a review request open.
	ReviewRequested bool
	// ReviewApproved is set when a review record approves the current head.
	ReviewApproved bool
	// ReviewOwed is set when the changed paths require a review that has not
	// been recorded.
	ReviewOwed bool
	// History is what the markers say about it since a stack enqueue last
	// admitted it.
	History stackHistory
}

// queueEntryState is a merge-queue entry and its queue-assigned state.
type queueEntryState struct {
	Number int
	ID     string
	State  string
}

// world is everything planning and autopilot decide from.
type world struct {
	// Viewer is the login katl-queue acts as.
	Viewer         string
	Branch         string
	Base           string
	Queue          []queuedPR
	Entries        []queueEntryState
	PRs            []openPR
	Refs           map[int]externalRef
	Snapshot       queueSnapshot
	Stacks         stacks
	StackApprovals map[int]bool
	// Unreviewed says, for a pull request that could join the queue, which
	// review approval admission would still want from it.
	Unreviewed map[int]string
}

// eligible reports whether katl-queue may manage the pull request. Release
// branches and pull requests targeting them are never touched, and forks
// cannot be pushed to. A stacked pull request may also target the branch of
// its parent.
func (w world) eligible(pr openPR) bool {
	targets := pr.BaseRef == w.Branch || w.Stacks[pr.Number].admits(pr.BaseRef)
	return !pr.Draft && !pr.Fork && targets &&
		!releaseBranch(pr.BaseRef) && !releaseBranch(pr.HeadRef)
}

// releaseBranch reports whether the branch is a release/<version> branch.
func releaseBranch(name string) bool {
	return strings.HasPrefix(name, "release/")
}

// removalKind classifies the latest removal by how katl-queue treats it.
type removalKind int

const (
	// removalOther is a removal katl-queue takes no position on: none, or
	// the queue's own conflict or merge handling.
	removalOther removalKind = iota
	// removalEjected is the queue's removal for failed or timed-out checks.
	removalEjected
	// removalDequeued is a dequeue by hand, which is the operator's intent
	// to keep the pull request out.
	removalDequeued
	// removalSelf is katl-queue's own dequeue of an unmergeable entry. It
	// needs no record, and re-enqueueing the same head would only repeat it.
	removalSelf
)

// removalKind classifies a removal by what it records rather than who made
// it: katl-queue runs as the operator's own login, so a hand dequeue and
// katl-queue's own both appear as a manual removal by the viewer. Only the
// marker katl-queue posts before dequeuing tells them apart.
func (pr openPR) removalKind() removalKind {
	switch {
	case pr.Removal == nil:
		return removalOther
	case pr.Removal.forFailedChecks():
		return removalEjected
	case pr.Removal.Reason == removalManual && pr.DequeueMarked:
		return removalSelf
	case pr.Removal.Reason == removalManual:
		return removalDequeued
	}
	return removalOther
}

// removalMarker records the head a pull request had when katl-queue first
// observed a removal. The removal stays in force only while the head is
// unchanged, so no history of pushes is needed to tell that someone acted on
// it: katl-queue rebases only pull requests the removal no longer holds, and
// a head that differs from the recorded one is a settled removal whichever
// push produced it.
func removalMarker(removalID, head string) queuemarker.Marker {
	return queuemarker.Marker{Kind: "removal", Value: removalID + "@" + head}
}

// admissionMarker records, before a stack enqueue queues a pull request, the
// change it adds to its base.
func admissionMarker(a stackAdmission) queuemarker.Marker {
	return queuemarker.Marker{Kind: "stack-admitted", Value: fmt.Sprintf("%s:%s:%s:%d", a.head, a.base, a.removal, a.depth)}
}

// retryMarker records, before watch queues a stack again, the removal it
// answers. watch does so once for each admission.
func retryMarker(stack int, removalID string) queuemarker.Marker {
	return queuemarker.Marker{Kind: "stack-retry", Value: fmt.Sprintf("%d@%s", stack, removalID)}
}

// dequeueMarker records, before katl-queue dequeues a pull request, the head
// it had.
func dequeueMarker(head string) queuemarker.Marker {
	return queuemarker.Marker{Kind: "dequeue", Value: head}
}

// optionalMarker tags a comment that reported the failing optional checks of
// a head, so each head is reported once.
func optionalMarker(head string) queuemarker.Marker {
	return queuemarker.Marker{Kind: "optional", Value: head}
}

// settle reads the markers katl-queue left on the pull request to decide
// whether its latest removal still holds it and which reports were made.
// A removal that katl-queue has not recorded holds the pull request unless
// GitHub records a push after it; without that record katl-queue cannot tell
// whether the head changed, so it holds.
func (pr *openPR) settle(marks []queuemarker.Marker) {
	for _, m := range marks {
		switch m.Kind {
		case "removal":
			if id, head, ok := strings.Cut(m.Value, "@"); ok && pr.Removal != nil && id == pr.Removal.ID {
				pr.RemovalHead = head
			}
		// The markers are oldest first, so an admission starts the history
		// anew.
		case "stack-admitted":
			if parts := strings.Split(m.Value, ":"); len(parts) == 4 {
				if depth, err := strconv.Atoi(parts[3]); err == nil {
					pr.History = stackHistory{admitted: &stackAdmission{head: parts[0], base: parts[1], removal: parts[2], depth: depth}}
				}
			}
		case "stack-retry":
			pr.History.retried = true
		case "dequeue":
			pr.History.dequeued = true
			if m.Value == pr.Head {
				pr.DequeueMarked = true
			}
		case "needs-rebase":
			if m.Value == pr.Head {
				pr.RebaseConflicted = true
			}
		case "optional":
			if m.Value == pr.Head {
				pr.OptionalReported = true
			}
		}
	}
	held := queueadmission.Removal{HeadAtRemoval: pr.RemovalHead, PushedAfter: pr.PushedAfterRemoval}.InForce(pr.Head)
	kind := pr.removalKind()
	pr.Removed = pr.Removal != nil && held
	pr.Ejected = kind == removalEjected && held
	pr.Dequeued = kind == removalDequeued && held
	pr.SelfDequeued = kind == removalSelf && held
}

// readReview records what the review records in the comments say about the
// current head, given the tip of the pull request's base branch. Records are
// matched as stack admission matches them: by the change the head makes to that
// base, which a rebase can keep and a rewound or retargeted base can alter
// under an unchanged head. Without patchID a record counts only for the head it
// names.
func (pr *openPR) readReview(comments []reviewrecord.Comment, base string, patchID reviewrecord.PatchIdentity) error {
	rec, match, err := reviewrecord.Select(comments, pr.Head, base, patchID)
	if err != nil {
		return err
	}
	review := queueadmission.Review{Match: match, Verdict: rec.Verdict}
	pr.ReviewApproved = review.Approves()
	pr.ChangesRequested = pr.ChangesRequested || review.RequestsChanges()
	return nil
}

// unrecorded reports whether the latest removal is one katl-queue holds the
// pull request for but has not yet recorded.
func (pr openPR) unrecorded() bool {
	kind := pr.removalKind()
	return (kind == removalEjected || kind == removalDequeued) && pr.RemovalHead == "" && !pr.PushedAfterRemoval
}

// worldFrom derives the world from a snapshot. A non-empty milestone limits
// the pull requests to that milestone.
func worldFrom(snap queueSnapshot, milestone string) world {
	w := world{Viewer: snap.Viewer, Branch: snap.Branch, Base: snap.BaseOid, Snapshot: snap}
	for _, e := range snap.Entries {
		pr := e.PullRequest
		w.Queue = append(w.Queue, queuedPR{Number: pr.Number, Head: pr.HeadRefOid, Closes: pr.ClosingIssuesReferences.numbers()})
		w.Entries = append(w.Entries, queueEntryState{Number: pr.Number, ID: pr.ID, State: e.State})
	}

	for _, n := range snap.PRs {
		pr := openPRFrom(n)
		if milestone != "" && pr.Milestone != milestone {
			continue
		}
		w.PRs = append(w.PRs, pr)
	}
	return w
}

// openPRFrom reads what GitHub's own record of a pull request says about it.
// Comments, checks, dependencies and stacks add the rest.
func openPRFrom(n prResponse) openPR {
	obs := observe(n)
	pr := openPR{
		candidate: candidate{
			Number:           n.Number,
			Head:             n.HeadRefOid,
			Created:          n.CreatedAt,
			Closes:           n.ClosingIssuesReferences.numbers(),
			AutoMerge:        obs.AutoMerge,
			ChangesRequested: n.ReviewDecision == "CHANGES_REQUESTED",
		},
		ID: n.ID, Title: n.Title, Author: n.author(), HeadRef: n.HeadRefName, BaseRef: n.BaseRefName,
		Draft: n.IsDraft, Fork: n.IsCrossRepository, InQueue: obs.InQueue, Stacked: n.Stack != nil,
		ReviewRequested: n.ReviewRequests.TotalCount > 0,
	}
	if n.Milestone != nil {
		pr.Milestone = n.Milestone.Title
	}
	for _, l := range n.Labels.Nodes {
		pr.Labels = append(pr.Labels, l.Name)
	}

	if obs.Removal != nil && !obs.Removal.mergeRecord() {
		pr.Removal = obs.Removal
		for _, p := range n.Pushes.Nodes {
			if p.pushedAfter(obs.Removal.CreatedAt) {
				pr.PushedAfterRemoval = true
			}
		}
	}
	pr.Deps = declaredDeps(n.Body)
	pr.Hold, _ = queueadmission.DeclaredHold(n.Body)
	return pr
}

// author is who opened the pull request, or nobody if GitHub names no one.
func (pr prResponse) author() queueadmission.Author {
	if pr.Author == nil {
		return queueadmission.Author{}
	}
	return queueadmission.Author{Login: pr.Author.Login, Bot: pr.Author.Typename == "Bot"}
}

// world reads the queue and open pull requests, and resolves each
// candidate's declared dependencies. A non-empty milestone limits the pull
// requests to that milestone.
func (g *gh) world(ctx context.Context, milestone string) (world, error) {
	snap, err := g.snapshot(ctx)
	if err != nil {
		return world{}, err
	}
	w := worldFrom(snap, milestone)
	// Stacks decide which pull requests with another base branch are eligible.
	if w.Stacks, err = g.stacks(ctx, snap); err != nil {
		return w, err
	}

	var numbers []int
	for _, pr := range w.PRs {
		if w.eligible(pr) && !pr.InQueue {
			numbers = append(numbers, pr.Number)
		}
	}
	checks, err := g.pullRequestChecks(ctx, numbers)
	if err != nil {
		return w, err
	}
	var objects *scratchObjects
	for i := range w.PRs {
		pr := &w.PRs[i]
		if !w.eligible(*pr) || pr.InQueue {
			continue
		}
		pr.ChecksFailed = len(checks[pr.Number].Required) > 0
		pr.OptionalFailed = checks[pr.Number].Optional
		if objects == nil {
			if objects, err = newRemoteObjects(); err != nil {
				return w, err
			}
			defer objects.Close()
		}
		if err := g.readComments(ctx, pr, snap.baseTip(pr.Number), objects); err != nil {
			return w, err
		}
	}

	if err := g.loadDependencies(ctx, &w); err != nil {
		return w, err
	}
	return w, nil
}

// readComments reads what the conversation records about a pull request: the
// markers katl-queue left, and the review of its head. The paths it changes
// are read only when they decide whether a review is owed.
func (g *gh) readComments(ctx context.Context, pr *openPR, base string, objects *scratchObjects) error {
	if base == "" || pr.Head == "" {
		return fmt.Errorf("cannot assess review of #%d without its base and head commits", pr.Number)
	}
	comments, err := g.comments(ctx, pr.Number)
	if err != nil {
		return err
	}
	pr.settle(g.queueMarkers(comments))
	if err := pr.readReview(comments, base, g.patchIdentity(ctx, objects)); err != nil {
		return err
	}
	if pr.ReviewApproved || pr.ChangesRequested || pr.AutoMerge || pr.Hold != "" {
		return nil
	}
	paths, err := g.changedPaths(ctx, objects, base, pr.Head)
	if err != nil {
		return err
	}
	pr.ReviewOwed = queueadmission.ReviewRequired(pr.Author, pr.HeadRef, paths)
	return nil
}

// loadDependencies adds the native blocked-by dependencies of each eligible
// pull request and of the issues it closes, and reads the state of every
// dependency that is not a candidate.
func (g *gh) loadDependencies(ctx context.Context, w *world) error {
	for i := range w.PRs {
		pr := &w.PRs[i]
		if !w.eligible(*pr) || pr.InQueue {
			continue
		}
		for _, n := range append([]int{pr.Number}, pr.Closes...) {
			deps, external, err := g.blockedBy(ctx, n)
			if err != nil {
				return err
			}
			pr.Deps = append(pr.Deps, deps...)
			pr.External = append(pr.External, external...)
		}
		slices.Sort(pr.Deps)
		pr.Deps = slices.Compact(pr.Deps)
		slices.Sort(pr.External)
		pr.External = slices.Compact(pr.External)
	}

	var missing []int
	open := map[int]bool{}
	for _, pr := range w.PRs {
		open[pr.Number] = true
	}
	for _, pr := range w.PRs {
		for _, dep := range pr.Deps {
			if !open[dep] && !slices.Contains(missing, dep) {
				missing = append(missing, dep)
			}
		}
	}
	refs, err := g.references(ctx, missing)
	if err != nil {
		return err
	}
	w.Refs = refs
	return nil
}

// blockedBy lists what blocks an issue or pull request: the numbers of
// blockers in this repository, and the blockers elsewhere as owner/name#N,
// whose numbers mean nothing here.
func (g *gh) blockedBy(ctx context.Context, number int) (local []int, external []string, err error) {
	filter := fmt.Sprintf(`.[] | if (.repository_url | ascii_downcase | endswith(%q)) then (.number | tostring) else ((.repository_url | sub(".*/repos/"; "")) + "#" + (.number | tostring)) end`,
		strings.ToLower("/repos/"+g.owner+"/"+g.name))
	out, err := g.api(ctx, "--paginate", fmt.Sprintf("repos/%s/%s/issues/%d/dependencies/blocked_by", g.owner, g.name, number), "--jq", filter)
	if err != nil {
		return nil, nil, err
	}
	for _, field := range strings.Fields(string(out)) {
		if strings.Contains(field, "#") {
			external = append(external, field)
			continue
		}
		n, err := strconv.Atoi(field)
		if err != nil {
			return nil, nil, fmt.Errorf("unexpected blocker %q of #%d", field, number)
		}
		local = append(local, n)
	}
	return local, external, nil
}

// references reads the state of issues and pull requests by number. Numbers
// that do not exist are absent from the result.
func (g *gh) references(ctx context.Context, numbers []int) (map[int]externalRef, error) {
	if len(numbers) == 0 {
		return map[int]externalRef{}, nil
	}
	var query strings.Builder
	query.WriteString("query($owner: String!, $name: String!) {\n  repository(owner: $owner, name: $name) {\n")
	for _, n := range numbers {
		fmt.Fprintf(&query, "    n%d: issueOrPullRequest(number: %d) { __typename ... on Issue { state } ... on PullRequest { state } }\n", n, n)
	}
	query.WriteString("  }\n}\n")

	raw, err := g.queryRaw(ctx, query.String())
	if err != nil {
		return nil, err
	}
	return decodeReferences(raw, numbers)
}

// decodeReferences reads the response to a references query. A number that
// does not exist is absent from the result; any other error fails it.
func decodeReferences(raw []byte, numbers []int) (map[int]externalRef, error) {
	var resp struct {
		Repository map[string]*struct {
			Type  string `json:"__typename"`
			State string `json:"state"`
		} `json:"repository"`
	}
	var gqlErr *graphQLError
	if err := decodeGraphQL(raw, &resp); err != nil && !(errors.As(err, &gqlErr) && gqlErr.onlyNotFound()) {
		return nil, err
	}
	refs := map[int]externalRef{}
	for _, n := range numbers {
		if r := resp.Repository[fmt.Sprintf("n%d", n)]; r != nil {
			refs[n] = externalRef{Pull: r.Type == "PullRequest", State: r.State}
		}
	}
	return refs, nil
}

// milestoneIssues lists the open issues of a milestone with their blockers.
func (g *gh) milestoneIssues(ctx context.Context, milestone string) ([]issueInfo, map[int]externalRef, error) {
	args := []string{"issue", "list", "--repo", g.repo(), "--state", "open", "--limit", "500",
		"--json", "number,title,assignees,labels,createdAt"}
	if milestone != "" {
		args = append(args, "--milestone", milestone)
	}
	raw, err := runGH(ctx, args...)
	if err != nil {
		return nil, nil, err
	}
	var listed []struct {
		Number    int       `json:"number"`
		Title     string    `json:"title"`
		CreatedAt time.Time `json:"createdAt"`
		Assignees []struct {
			Login string `json:"login"`
		} `json:"assignees"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := decodeJSON(raw, &listed); err != nil {
		return nil, nil, err
	}

	var issues []issueInfo
	var blockers []int
	for _, l := range listed {
		issue := issueInfo{Number: l.Number, Title: l.Title, Created: l.CreatedAt, Assigned: len(l.Assignees) > 0}
		for _, label := range l.Labels {
			issue.Labels = append(issue.Labels, label.Name)
		}
		if !issue.Assigned {
			if issue.Blockers, issue.External, err = g.blockedBy(ctx, l.Number); err != nil {
				return nil, nil, err
			}
			blockers = append(blockers, issue.Blockers...)
		}
		issues = append(issues, issue)
	}
	slices.Sort(blockers)
	refs, err := g.references(ctx, slices.Compact(blockers))
	return issues, refs, err
}

// markStackWaits sets StackWait on the pull requests that wait for a stack
// parent in the current queue order.
func (w world) markStackWaits() {
	for i := range w.PRs {
		n := w.PRs[i].Number
		w.PRs[i].StackWait = stackWait(w.Stacks[n], w.Queue, n, nil).Blocker != 0
	}
}
