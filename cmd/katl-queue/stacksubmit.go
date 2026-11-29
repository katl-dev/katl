package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/katl/internal/queueadmission"
)

const stackUsage = "usage: katl-queue stack submit PR PR [PR...]"

func stackCommand(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, stackUsage)
		return nil
	}
	if len(args) < 3 || args[0] != "submit" {
		return errors.New(stackUsage)
	}
	numbers, err := parseNumbers(args[1:])
	if err != nil {
		return err
	}
	for i, n := range numbers {
		if !validPRNumber(n) {
			return errPRNumberRange
		}
		if slices.Contains(numbers[:i], n) {
			return fmt.Errorf("#%d is listed twice", n)
		}
	}
	return submitStack(ctx, newGH(), numbers, out)
}

// submitStack creates or extends a native stack from the open pull requests,
// listed bottom first. It refuses before its first write, and each write is
// skipped when GitHub already shows its result, so running it again resumes.
func submitStack(ctx context.Context, g *gh, numbers []int, out io.Writer) error {
	snap, err := g.snapshot(ctx)
	if err != nil {
		return err
	}
	var prs []prResponse
	// bases holds the base branch each one gets in the stack.
	var bases []string
	base := snap.Branch
	for _, n := range numbers {
		i := slices.IndexFunc(snap.PRs, func(pr prResponse) bool { return pr.Number == n })
		switch {
		case i < 0:
			return refuseSubmit(out, fmt.Sprintf("#%d is not an open pull request", n))
		case snap.PRs[i].IsCrossRepository:
			return refuseSubmit(out, fmt.Sprintf("#%d comes from a fork", n))
		case snap.PRs[i].IsDraft:
			return refuseSubmit(out, fmt.Sprintf("#%d is a draft; mark it ready for review", n))
		}
		prs = append(prs, snap.PRs[i])
		bases = append(bases, base)
		base = snap.PRs[i].HeadRefName
	}
	for i := 1; i < len(prs); i++ {
		below, pr := prs[i-1], prs[i]
		common, err := g.mergeBase(ctx, below.HeadRefOid, pr.HeadRefOid)
		if err != nil {
			return err
		}
		if common != below.HeadRefOid {
			return refuseSubmit(out, fmt.Sprintf("#%d does not build on #%d; rebase it onto %s and push", pr.Number, below.Number, below.HeadRefName))
		}
	}
	stack, open, refusal, err := g.submitMembers(ctx, snap.Branch, numbers)
	if err != nil {
		return err
	}
	if refusal != "" {
		return refuseSubmit(out, refusal)
	}
	limit := snap.BuildLimit
	if limit < 1 {
		return fmt.Errorf("GitHub reported no max_entries_to_build for the merge queue on %s", snap.Branch)
	}
	if refusal := tooDeep(limit, stack, open, numbers); refusal != "" {
		return refuseSubmit(out, refusal)
	}
	for i, pr := range prs {
		if observe(pr).InQueue && (pr.BaseRefName != bases[i] || !slices.Contains(open, pr.Number)) {
			return refuseSubmit(out, fmt.Sprintf("#%d is in the merge queue, and GitHub does not add a queued pull request to a stack; dequeue it with: gh api graphql -f id=%s -f query='%s'; then run stack submit again", pr.Number, pr.ID, dequeueMutation))
		}
	}

	for i, pr := range prs {
		if err := g.retarget(ctx, pr.Number, bases[i], out); err != nil {
			return err
		}
	}
	for _, pr := range prs {
		if err := g.stripFooter(ctx, pr.Number); err != nil {
			return err
		}
	}
	return g.joinStack(ctx, snap.Branch, numbers, out)
}

// refuseSubmit reports why submit does not make the stack.
func refuseSubmit(out io.Writer, reason string) error {
	fmt.Fprintf(out, "refusing to submit the stack: %s\n", reason)
	return errConflict
}

// tooDeep says why the stack would hold more open pull requests than the merge
// queue builds at once, or returns "". The queue gives a member above that depth
// no merge group, and ejects it when the members below it merge.
func tooDeep(limit, stack int, open, numbers []int) string {
	reason := func(depth int) string {
		return fmt.Sprintf("%d open pull requests are more than the merge queue builds at once (max_entries_to_build is %d)", depth, limit)
	}
	switch {
	case len(open) > limit:
		return fmt.Sprintf("stack #%d is too deep: %s; unstack it and submit the lowest %d", stack, reason(len(open)), limit)
	case len(numbers) > limit:
		var lowest []string
		for _, n := range numbers[:limit] {
			lowest = append(lowest, strconv.Itoa(n))
		}
		return fmt.Sprintf("%s; split the stack: run katl-queue stack submit %s now, and add #%d once #%d merges",
			reason(len(numbers)), strings.Join(lowest, " "), numbers[limit], numbers[0])
	}
	return ""
}

// submitMembers reads the native stack that holds any of the pull requests and
// lists its open members bottom first; stack is zero when none is in one. A
// non-empty refusal says why that membership cannot become the requested order
// on branch by adding to the top of a stack.
func (g *gh) submitMembers(ctx context.Context, branch string, numbers []int) (stack int, open []int, refusal string, err error) {
	for _, n := range numbers {
		if slices.Contains(open, n) {
			continue
		}
		native, ok, err := g.stackOf(ctx, n)
		switch {
		case err != nil:
			return 0, nil, "", err
		case !ok:
			continue
		case stack != 0 && native.Number != stack:
			return 0, nil, fmt.Sprintf("#%d is in stack #%d, not stack #%d; unstack it", n, native.Number, stack), nil
		case native.Base.Ref != branch:
			return 0, nil, fmt.Sprintf("#%d is in stack #%d, which merges into %s; unstack it", n, native.Number, native.Base.Ref), nil
		}
		stack, open = native.Number, nil
		for _, member := range native.PullRequests {
			if member.State == "open" {
				open = append(open, member.Number)
			}
		}
	}

	for i := range min(len(open), len(numbers)) {
		if open[i] == numbers[i] {
			continue
		}
		named := open[i]
		if slices.Contains(open, numbers[i]) {
			named = numbers[i]
		}
		return 0, nil, fmt.Sprintf("#%d is in stack #%d in another order; fix the order or unstack it", named, stack), nil
	}
	return stack, open, "", nil
}

// restPull is a pull request as the REST API reports it.
type restPull struct {
	Body string `json:"body"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (g *gh) restPull(ctx context.Context, number int) (restPull, error) {
	var pr restPull
	raw, err := g.read(ctx, fmt.Sprintf("%s/pulls/%d", g.repoPath(), number))
	if err != nil {
		return pr, err
	}
	if err := decodeJSON(raw, &pr); err != nil {
		return pr, fmt.Errorf("read #%d: %w", number, err)
	}
	return pr, nil
}

// writeOnce makes a write that must not be repeated blindly. A server error or
// a dropped connection leaves its outcome unknown, so GitHub is then read until
// shows reports the intended result.
func (g *gh) writeOnce(ctx context.Context, write func(context.Context) error, shows func(context.Context) (bool, error)) error {
	err := write(ctx)
	if err == nil || !transientGH(err) {
		return err
	}
	if readback := g.awaitReadback(ctx, shows, transientGH); readback != nil {
		return errors.Join(err, readback)
	}
	return nil
}

// retarget bases the pull request on the branch, unless it already is.
func (g *gh) retarget(ctx context.Context, number int, base string, out io.Writer) error {
	based := func(ctx context.Context) (bool, error) {
		pr, err := g.restPull(ctx, number)
		return pr.Base.Ref == base, err
	}
	if done, err := based(ctx); done || err != nil {
		return err
	}
	payload, err := json.Marshal(struct {
		Base string `json:"base"`
	}{base})
	if err != nil {
		return err
	}
	err = g.writeOnce(ctx, func(ctx context.Context) error {
		_, err := g.apiWithInput(ctx, string(payload), "--method", "PATCH", fmt.Sprintf("%s/pulls/%d", g.repoPath(), number), "--input", "-")
		return err
	}, based)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "#%d base -> %s\n", number, base)
	return nil
}

// stripFooter removes the stack footer from the pull request body, which it
// reads afresh so that no later edit is overwritten with an older body.
func (g *gh) stripFooter(ctx context.Context, number int) error {
	pr, err := g.restPull(ctx, number)
	if err != nil {
		return err
	}
	return g.writeOnce(ctx, func(ctx context.Context) error {
		return g.prepareSquashBody(ctx, prResponse{Number: number, Body: pr.Body})
	}, func(ctx context.Context) (bool, error) {
		pr, err := g.restPull(ctx, number)
		return queueadmission.StripStackFooter(pr.Body) == pr.Body, err
	})
}

// joinStack creates the stack, or adds to its top the pull requests it lacks,
// and reports the result as GitHub shows it.
func (g *gh) joinStack(ctx context.Context, branch string, numbers []int, out io.Writer) error {
	stack, open, refusal, err := g.submitMembers(ctx, branch, numbers)
	if err != nil {
		return err
	}
	if refusal != "" {
		return refuseSubmit(out, refusal)
	}

	state := "unchanged"
	if len(open) < len(numbers) {
		path, joining := g.repoPath()+"/stacks", numbers
		state = "created"
		if stack != 0 {
			path, joining = fmt.Sprintf("%s/%d/add", path, stack), numbers[len(open):]
			state = "extended"
		}
		payload, err := json.Marshal(struct {
			PullRequests []int `json:"pull_requests"`
		}{joining})
		if err != nil {
			return err
		}
		joined := func(ctx context.Context) (bool, error) {
			var refusal string
			var err error
			stack, open, refusal, err = g.submitMembers(ctx, branch, numbers)
			return refusal == "" && len(open) >= len(numbers), err
		}
		err = g.writeOnce(ctx, func(ctx context.Context) error {
			_, err := g.apiWithInput(ctx, string(payload), "--method", "POST", path, "--input", "-")
			return err
		}, joined)
		if err != nil {
			return err
		}
		// GitHub may not show an accepted write at once.
		if err := g.awaitReadback(ctx, joined, transientGH); err != nil {
			return fmt.Errorf("read the stack back: %w", err)
		}
	}

	var members []string
	for _, n := range open {
		members = append(members, fmt.Sprintf("#%d", n))
	}
	fmt.Fprintf(out, "stack #%d: %s (%s)\n", stack, strings.Join(members, " <- "), state)
	return nil
}
