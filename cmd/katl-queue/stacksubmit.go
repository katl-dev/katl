package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/katl/internal/queueadmission"
)

const stackUsage = "usage: katl-queue stack submit PR|BRANCH PR|BRANCH [PR|BRANCH...]"

// stackRef names a stack member by pull request number or by head branch. A
// branch without an open pull request gets one when the stack is submitted.
type stackRef struct {
	Number int
	Branch string
}

var prNumber = regexp.MustCompile(`^#?[0-9]+$`)

var branchName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

func parseStackRefs(args []string) ([]stackRef, error) {
	var refs []stackRef
	for _, arg := range args {
		ref := stackRef{Branch: arg}
		if prNumber.MatchString(arg) {
			n, err := strconv.Atoi(strings.TrimPrefix(arg, "#"))
			if err != nil || !validPRNumber(n) {
				return nil, errPRNumberRange
			}
			ref = stackRef{Number: n}
		} else if !branchName.MatchString(arg) || strings.HasSuffix(arg, "/") {
			return nil, fmt.Errorf("%q is neither a pull request number nor a branch name", arg)
		}
		if slices.Contains(refs, ref) {
			return nil, fmt.Errorf("%s is listed twice", arg)
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

func stackCommand(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, stackUsage)
		return nil
	}
	if len(args) < 3 || args[0] != "submit" {
		return errors.New(stackUsage)
	}
	refs, err := parseStackRefs(args[1:])
	if err != nil {
		return err
	}
	return submitStack(ctx, newGH(), refs, out)
}

// submitStack creates or extends a native stack from the pull requests or
// branches, listed bottom first, and opens a pull request for each branch that
// lacks one. It refuses before its first write, and each write is skipped when
// GitHub already shows its result, so running it again resumes.
func submitStack(ctx context.Context, g *gh, refs []stackRef, out io.Writer) error {
	snap, err := g.snapshot(ctx)
	if err != nil {
		return err
	}
	var prs []prResponse
	// bases holds the base branch each one gets in the stack.
	var bases []string
	base := snap.Branch
	for _, ref := range refs {
		pr, err := g.resolve(ctx, snap, ref)
		if err != nil {
			return err
		}
		switch {
		case pr.HeadRefOid == "" && ref.Number != 0:
			return refuseSubmit(out, fmt.Sprintf("%s is not an open pull request", ref))
		case pr.HeadRefOid == "":
			return refuseSubmit(out, fmt.Sprintf("%s is not on GitHub; push it first", ref))
		case pr.IsCrossRepository:
			return refuseSubmit(out, fmt.Sprintf("%s comes from a fork", memberName(pr)))
		case pr.IsDraft:
			return refuseSubmit(out, fmt.Sprintf("%s is a draft; mark it ready for review", memberName(pr)))
		}
		prs = append(prs, pr)
		bases = append(bases, base)
		base = pr.HeadRefName
	}
	for i := 1; i < len(prs); i++ {
		below, pr := prs[i-1], prs[i]
		common, err := g.mergeBase(ctx, below.HeadRefOid, pr.HeadRefOid)
		if err != nil {
			return err
		}
		if common != below.HeadRefOid {
			return refuseSubmit(out, fmt.Sprintf("%s does not build on %s; rebase it onto %s and push", memberName(pr), memberName(below), below.HeadRefName))
		}
	}
	// A branch without a pull request has number 0 until it is opened below.
	var numbers []int
	for _, pr := range prs {
		numbers = append(numbers, pr.Number)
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
	if refusal := tooDeep(limit, stack, open, prs); refusal != "" {
		return refuseSubmit(out, refusal)
	}
	for i, pr := range prs {
		if observe(pr).InQueue && (pr.BaseRefName != bases[i] || !slices.Contains(open, pr.Number)) {
			return refuseSubmit(out, fmt.Sprintf("#%d is in the merge queue, and GitHub does not add a queued pull request to a stack; dequeue it with: %s; then run stack submit again", pr.Number, dequeueCommand(pr.Number)))
		}
	}

	for i, pr := range prs {
		if pr.Number != 0 {
			continue
		}
		if numbers[i], err = g.openPull(ctx, pr, bases[i], out); err != nil {
			return err
		}
	}
	for i := range prs {
		if err := g.retarget(ctx, numbers[i], bases[i], out); err != nil {
			return err
		}
	}
	for _, n := range numbers {
		if err := g.stripFooter(ctx, n); err != nil {
			return err
		}
	}
	if err := g.joinStack(ctx, snap.Branch, numbers, out); err != nil {
		return err
	}
	return g.reportFailedChecks(ctx, numbers, out)
}

// resolve finds the open pull request a reference names. A branch with no pull
// request becomes a pull request that is not yet open, numbered 0 and carrying
// the branch tip; one that is not on GitHub has no head.
func (g *gh) resolve(ctx context.Context, snap queueSnapshot, ref stackRef) (prResponse, error) {
	i := slices.IndexFunc(snap.PRs, func(pr prResponse) bool {
		return pr.Number == ref.Number && ref.Number != 0 || pr.HeadRefName == ref.Branch && ref.Branch != ""
	})
	if i >= 0 {
		return snap.PRs[i], nil
	}
	if ref.Branch == "" {
		return prResponse{}, nil
	}
	tip, err := g.read(ctx, fmt.Sprintf("%s/branches/%s", g.repoPath(), ref.Branch), "--jq", ".commit.sha")
	if err != nil {
		if failed := (*ghError)(nil); errors.As(err, &failed) && strings.Contains(failed.stderr, "HTTP 404") {
			return prResponse{}, nil
		}
		return prResponse{}, err
	}
	return prResponse{HeadRefName: ref.Branch, HeadRefOid: strings.TrimSpace(string(tip))}, nil
}

func (r stackRef) String() string {
	if r.Number != 0 {
		return fmt.Sprintf("#%d", r.Number)
	}
	return "branch " + r.Branch
}

// memberName names a pull request, or the branch that has none yet.
func memberName(pr prResponse) string {
	return stackRef{Number: pr.Number, Branch: pr.HeadRefName}.String()
}

// typed is what to give stack submit to name the pull request or branch.
func typed(pr prResponse) string {
	if pr.Number != 0 {
		return strconv.Itoa(pr.Number)
	}
	return pr.HeadRefName
}

// openPull opens a ready-for-review pull request from the branch onto base,
// titled and described by the branch's head commit.
func (g *gh) openPull(ctx context.Context, pr prResponse, base string, out io.Writer) (int, error) {
	raw, err := g.read(ctx, fmt.Sprintf("%s/commits/%s", g.repoPath(), pr.HeadRefOid), "--jq", ".commit.message")
	if err != nil {
		return 0, err
	}
	title, body, _ := strings.Cut(strings.TrimSpace(string(raw)), "\n")
	payload, err := json.Marshal(map[string]any{"title": title, "body": strings.TrimSpace(body), "head": pr.HeadRefName, "base": base, "draft": false})
	if err != nil {
		return 0, err
	}
	var number int
	err = g.writeOnce(ctx, func(ctx context.Context) error {
		raw, err := g.apiWithInput(ctx, string(payload), "--method", "POST", g.repoPath()+"/pulls", "--input", "-")
		if err != nil {
			return err
		}
		var created struct {
			Number int `json:"number"`
		}
		if err := json.Unmarshal(raw, &created); err != nil || created.Number == 0 {
			return fmt.Errorf("read the pull request opened for %s: %v", pr.HeadRefName, err)
		}
		number = created.Number
		return nil
	}, func(ctx context.Context) (bool, error) {
		raw, err := g.read(ctx, fmt.Sprintf("%s/pulls?state=open&head=%s", g.repoPath(), url.QueryEscape(g.owner+":"+pr.HeadRefName)), "--jq", ".[0].number // 0")
		if err != nil {
			return false, err
		}
		number, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		return number != 0, err
	})
	if err != nil {
		return 0, err
	}
	fmt.Fprintf(out, "#%d opened for %s on %s\n", number, pr.HeadRefName, base)
	return number, nil
}

// reportFailedChecks says plainly which members already have a failed
// required check on their head, since those need a fix before the stack can
// be queued.
func (g *gh) reportFailedChecks(ctx context.Context, numbers []int, out io.Writer) error {
	prs, err := g.pullRequests(ctx, numbers)
	if err != nil {
		return err
	}
	var failing bool
	for _, n := range numbers {
		for _, check := range prs[n].failedRequiredChecks() {
			fmt.Fprintf(out, "needs attention: #%d: required check %s %s on its head: %s\n", n, check.Name, strings.ToLower(check.Conclusion), check.DetailsURL)
			failing = true
		}
	}
	if failing {
		return errConflict
	}
	return nil
}

// refuseSubmit reports why submit does not make the stack.
func refuseSubmit(out io.Writer, reason string) error {
	fmt.Fprintf(out, "refusing to submit the stack: %s\n", reason)
	return errConflict
}

// tooDeep says why the stack would hold more open pull requests than the merge
// queue builds at once, or returns "". The queue gives a member above that depth
// no merge group, and ejects it when the members below it merge.
func tooDeep(limit, stack int, open []int, members []prResponse) string {
	reason := func(depth int) string {
		return fmt.Sprintf("%d open pull requests are more than the merge queue builds at once (max_entries_to_build is %d)", depth, limit)
	}
	switch {
	case len(open) > limit:
		return fmt.Sprintf("stack #%d is too deep: %s; unstack it and submit the lowest %d", stack, reason(len(open)), limit)
	case len(members) > limit:
		var lowest []string
		for _, pr := range members[:limit] {
			lowest = append(lowest, typed(pr))
		}
		return fmt.Sprintf("%s; split the stack: run katl-queue stack submit %s now, and add %s once %s merges",
			reason(len(members)), strings.Join(lowest, " "), memberName(members[limit]), memberName(members[0]))
	}
	return ""
}

// submitMembers reads the native stack that holds any of the pull requests and
// lists its open members bottom first; stack is zero when none is in one. A
// non-empty refusal says why that membership cannot become the requested order
// on branch by adding to the top of a stack.
func (g *gh) submitMembers(ctx context.Context, branch string, numbers []int) (stack int, open []int, refusal string, err error) {
	for _, n := range numbers {
		if n == 0 || slices.Contains(open, n) {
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
