package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	mergeMilestoneUsage = "scripts/katl-release merge-milestone [--apply] VERSION"
	// nextMilestone is the rolling milestone that collects work for the
	// next release until a cut renames it.
	nextMilestone = "next-release"
	// blockerLabel keeps an item in the milestone of the release it blocks.
	blockerLabel = "release-blocker"
)

type versionMilestone struct {
	Number      int    `json:"number"`
	Title       string `json:"title"`
	State       string `json:"state"`
	Description string `json:"description"`
	URL         string `json:"html_url"`
	// OpenItems is GitHub's own count of the open issues and pull requests.
	OpenItems int `json:"open_issues"`
}

type milestoneItem struct {
	Number      int       `json:"number"`
	State       string    `json:"state"`
	Title       string    `json:"title"`
	PullRequest *struct{} `json:"pull_request"`
	Labels      []struct{ Name string }
}

func (i milestoneItem) blocksRelease() bool {
	return slices.ContainsFunc(i.Labels, func(l struct{ Name string }) bool { return l.Name == blockerLabel })
}

type milestoneMerge struct {
	source, target versionMilestone
	items          []milestoneItem
	plan           int
	// late says which items added to the source during the merge may stay.
	late           func(milestoneItem) bool
	comments       string
	pendingComment string
}

func mergeMilestone(ctx context.Context, args []string, stdout, stderr io.Writer, r *reader, call func(context.Context, string, ...string) ([]byte, error)) error {
	flags := flag.NewFlagSet("merge-milestone", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, "usage:", mergeMilestoneUsage) }
	apply := flags.Bool("apply", false, "move open work and close the source milestone")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: " + mergeMilestoneUsage)
	}
	from, err := validateVersion(flags.Arg(0))
	if err != nil {
		return err
	}
	if !from.IsFinal() {
		return fmt.Errorf("%s must be a final version", flags.Arg(0))
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	published, _, err := r.releasesForTag(ctx, from.Tag())
	if err != nil {
		return err
	}
	if published != nil {
		return fmt.Errorf("%s is already published at %s", from.Tag(), published.HTMLURL)
	}

	all, err := r.milestones(ctx)
	if err != nil {
		return err
	}
	source, err := versionMilestoneNamed(all, from.Tag())
	if err != nil {
		return err
	}
	// A plan issue is optional. A source that links none merges without a
	// plan comment.
	planIssue, hasPlan, err := r.milestonePlanIssue(ctx, source)
	if err != nil {
		return err
	}
	plan := planIssue.Number
	var comments, comment string
	var commented bool
	if hasPlan {
		comments = r.repo(fmt.Sprintf("issues/%d/comments", plan))
		prefix := fmt.Sprintf("Milestone %s was merged forward into ", source.Title)
		if err := pages(ctx, r, comments+"?per_page=100", func(page []struct{ Body string }) {
			for _, c := range page {
				commented = commented || strings.HasPrefix(c.Body, prefix)
			}
		}); err != nil {
			return err
		}
		if source.State == "closed" {
			if !commented {
				return fmt.Errorf("%s is already closed without a record of this merge on plan issue #%d", source.Title, plan)
			}
			fmt.Fprintf(stdout, "%s is already merged into %s (plan issue #%d).\n", source.Title, nextMilestone, plan)
			return nil
		}
		// The abandoned version's own release issues must not move into
		// the next milestone, so the merge waits until they are closed.
		if planIssue.State != "closed" {
			return fmt.Errorf("%s still has an open release issue: issue #%d %q; close each as not planned, then rerun", source.Title, plan, planIssue.Title)
		}
	} else if source.State == "closed" {
		fmt.Fprintf(stdout, "%s is already merged into %s.\n", source.Title, nextMilestone)
		return nil
	}

	target, err := openNextMilestone(all)
	if err != nil {
		return err
	}
	if target.URL == "" {
		return fmt.Errorf("GitHub returned no URL for %s", nextMilestone)
	}
	comment = fmt.Sprintf("Milestone %s was merged forward into [%s](%s). Follow that milestone for the remaining work.", source.Title, target.Title, target.URL)

	// The version's notes pull request and any main change from it are
	// undone before its work moves, so a failure here resumes at this step.
	if err := foldNotesBack(ctx, stdout, r, call, from, *apply); err != nil {
		return fmt.Errorf("%w\nRun scripts/katl-release merge-milestone --apply %s to resume", err, from)
	}
	items, err := r.openMilestoneItems(ctx, source.Number)
	if err != nil {
		return fmt.Errorf("%s was not merged: %w\nRun scripts/katl-release merge-milestone --apply %s to resume", source.Title, err, from)
	}
	notes, err := r.notesPRs(ctx, from)
	if err != nil {
		return err
	}
	if !*apply {
		for _, item := range items {
			fmt.Fprintf(stdout, "Would move %s to %s.\n", item, target.Title)
		}
		if hasPlan && !commented {
			fmt.Fprintf(stdout, "Would comment on plan issue #%d.\n", plan)
		}
		fmt.Fprintf(stdout, "Would close %s.\n", source.Title)
		return nil
	}

	merge := milestoneMerge{source: source, target: target, items: items, plan: plan, comments: comments,
		late: func(item milestoneItem) bool {
			return item.blocksRelease() || item.PullRequest != nil && slices.ContainsFunc(notes, func(pr notesPR) bool { return pr.Number == item.Number })
		}}
	if hasPlan && !commented {
		merge.pendingComment = comment
	}
	if err := merge.apply(ctx, stdout, r, call); err != nil {
		return fmt.Errorf("%w\nRun scripts/katl-release merge-milestone --apply %s to resume", err, from)
	}
	return nil
}

// milestones lists every milestone, open and closed.
func (r *reader) milestones(ctx context.Context) ([]versionMilestone, error) {
	var all []versionMilestone
	err := pages(ctx, r, r.repo("milestones?state=all&per_page=100"), func(page []versionMilestone) {
		all = append(all, page...)
	})
	return all, err
}

// versionMilestoneNamed returns the one milestone titled title.
func versionMilestoneNamed(all []versionMilestone, title string) (versionMilestone, error) {
	m, found, err := findMilestone(all, title)
	if err == nil && !found {
		err = fmt.Errorf("expected one milestone named %s", title)
	}
	return m, err
}

// findMilestone returns the milestone titled title, if there is exactly one.
func findMilestone(all []versionMilestone, title string) (versionMilestone, bool, error) {
	var found []versionMilestone
	for _, m := range all {
		if m.Title == title {
			found = append(found, m)
		}
	}
	switch {
	case len(found) == 0:
		return versionMilestone{}, false, nil
	case len(found) > 1 || found[0].Number <= 0:
		return versionMilestone{}, false, fmt.Errorf("expected one milestone named %s", title)
	case found[0].State != "open" && found[0].State != "closed":
		return versionMilestone{}, false, fmt.Errorf("GitHub returned an unknown state for %s", title)
	}
	return found[0], true, nil
}

// openNextMilestones returns the open next-release milestones.
func openNextMilestones(all []versionMilestone) []versionMilestone {
	var open []versionMilestone
	for _, m := range all {
		if m.Title == nextMilestone && m.State == "open" {
			open = append(open, m)
		}
	}
	return open
}

func openNextMilestone(all []versionMilestone) (versionMilestone, error) {
	open := openNextMilestones(all)
	if len(open) != 1 || open[0].Number <= 0 {
		return versionMilestone{}, fmt.Errorf("expected one open milestone named %s; create it before merging", nextMilestone)
	}
	return open[0], nil
}

// milestonePlanIssue returns the plan issue the source description links,
// and whether it links one.
func (r *reader) milestonePlanIssue(ctx context.Context, source versionMilestone) (milestoneItem, bool, error) {
	// The source description carries the plan's identity.
	prefix := r.server + "/" + r.repository + "/issues/"
	link := regexp.MustCompile(regexp.QuoteMeta(prefix) + `([1-9][0-9]*)(?:[[:space:])>.,]|$)`)
	var plan milestoneItem
	for _, match := range link.FindAllStringSubmatch(source.Description, -1) {
		number, err := strconv.Atoi(match[1])
		if err != nil {
			return plan, false, err
		}
		if number == plan.Number {
			continue
		}
		var issue milestoneItem
		if err := r.decode(ctx, r.repo(fmt.Sprintf("issues/%d", number)), &issue); err != nil {
			return plan, false, err
		}
		if issue.PullRequest != nil || issue.Title != "plan: "+source.Title+" scope and priorities" {
			continue
		}
		if plan.Number != 0 {
			return plan, false, fmt.Errorf("%s links multiple plan issues", source.Title)
		}
		issue.Number = number
		plan = issue
	}
	return plan, plan.Number != 0, nil
}

func (i milestoneItem) String() string {
	if i.PullRequest != nil {
		return fmt.Sprintf("PR #%d", i.Number)
	}
	return fmt.Sprintf("issue #%d", i.Number)
}

// milestoneListing is one read of a milestone's open items.
type milestoneListing struct {
	milestone versionMilestone
	items     []milestoneItem
}

// complete reports whether the list agrees with the milestone's own count.
// GitHub's list can lack items for a while, such as after a rename, so a list
// alone never shows that an item is absent.
func (l milestoneListing) complete() bool { return len(l.items) == l.milestone.OpenItems }

func (l milestoneListing) disagreement() error {
	return fmt.Errorf("GitHub still lists %d open items in %s but counts %d after %s, so its open work is unknown. Rerun the command; if they keep disagreeing, finish this step by hand at %s",
		len(l.items), l.milestone.Title, l.milestone.OpenItems, readbackWait, l.milestone.URL)
}

func (r *reader) readMilestoneListing(ctx context.Context, number int) (milestoneListing, error) {
	var l milestoneListing
	if err := r.decode(ctx, r.repo(fmt.Sprintf("milestones/%d", number)), &l.milestone); err != nil {
		return l, err
	}
	err := pages(ctx, r, r.repo(fmt.Sprintf("issues?milestone=%d&state=open&per_page=100", number)), func(page []milestoneItem) {
		for _, item := range page {
			if item.State == "open" {
				l.items = append(l.items, item)
			}
		}
	})
	return l, err
}

// openMilestoneItems returns all open items of a milestone, waiting for
// GitHub's list to agree with its count.
func (r *reader) openMilestoneItems(ctx context.Context, number int) ([]milestoneItem, error) {
	listing, err := awaitReadback(ctx, r, func(ctx context.Context) (milestoneListing, bool, error) {
		l, err := r.readMilestoneListing(ctx, number)
		return l, err == nil && l.complete(), err
	}, nil)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, listing.disagreement()
	}
	return listing.items, err
}

func (m milestoneMerge) apply(ctx context.Context, stdout io.Writer, r *reader, call func(context.Context, string, ...string) ([]byte, error)) error {
	if err := moveMilestoneItems(ctx, stdout, r, call, m.source, m.target, m.items, nil, m.late); err != nil {
		return err
	}
	if m.pendingComment != "" {
		// An unacknowledged POST may have succeeded. A fresh invocation
		// reads the plan's comments before making another attempt.
		if _, err := writeGitHub(ctx, call, "POST", m.comments, "-f", "body="+m.pendingComment); err != nil {
			return fmt.Errorf("comment on plan issue #%d: %w", m.plan, err)
		}
		fmt.Fprintf(stdout, "Commented on plan issue #%d.\n", m.plan)
	}
	if _, err := writeGitHub(ctx, call, "PATCH", r.repo(fmt.Sprintf("milestones/%d", m.source.Number)), "-f", "state=closed"); err != nil {
		return fmt.Errorf("close %s: %w", m.source.Title, err)
	}
	fmt.Fprintf(stdout, "Closed %s.\n", m.source.Title)
	return nil
}

// moveMilestoneItems moves the open items of source to target, except those
// for which stays is true, and waits until the source's complete list holds no
// moved item. An item that appears in the source meanwhile is refused unless late
// accepts it. It is the one mover for merging and for rotating a milestone.
func moveMilestoneItems(ctx context.Context, stdout io.Writer, r *reader, call ctxWrite, source, target versionMilestone, items []milestoneItem, stays, late func(milestoneItem) bool) error {
	if stays == nil {
		stays = func(milestoneItem) bool { return false }
	}
	if late == nil {
		late = func(milestoneItem) bool { return false }
	}
	// Read all pages before moving anything, because each move changes the
	// pagination of the source. Send only the milestone field. Setting the
	// same milestone again is idempotent, so a move is retried like a read.
	moved := map[int]bool{}
	for _, item := range items {
		if stays(item) {
			continue
		}
		if _, err := r.writeRetry(ctx, call, "PATCH", r.repo(fmt.Sprintf("issues/%d", item.Number)), "-F", fmt.Sprintf("milestone=%d", target.Number)); err != nil {
			return fmt.Errorf("move %s: %w", item, err)
		}
		moved[item.Number] = true
		fmt.Fprintf(stdout, "Moved %s to %s.\n", item, target.Title)
	}
	// GitHub can still list an item it has just moved. An item this run did
	// not move and does not keep is refused at once.
	listedMoved := 0
	listing, err := awaitReadback(ctx, r, func(ctx context.Context) (milestoneListing, bool, error) {
		listing, err := r.readMilestoneListing(ctx, source.Number)
		if err != nil {
			return listing, false, err
		}
		listedMoved = 0
		for _, item := range listing.items {
			switch {
			case moved[item.Number]:
				listedMoved++
			case !stays(item) && !late(item):
				return listing, false, fmt.Errorf("%s still has %d open items, including %s", source.Title, len(listing.items), item)
			}
		}
		return listing, listedMoved == 0 && listing.complete(), nil
	}, nil)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		if listedMoved > 0 {
			return fmt.Errorf("%s still lists %d moved items as open after %s", source.Title, listedMoved, readbackWait)
		}
		return listing.disagreement()
	}
	return err
}
