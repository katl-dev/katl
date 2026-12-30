package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/releasestate"
	"github.com/katl-dev/katl/internal/releaseversion"
)

// A milestone description records the rotation, because nothing else on the
// milestone survives being edited less. Without either line, the tool cannot
// tell whether the open work already moved, so it moves nothing.
const (
	rotationStarted = "Rotation: moving open work to " + nextMilestone + "."
	rotationDone    = "Rotation: open work moved to " + nextMilestone + "."
)

// rotateMilestones makes the rolling next-release milestone the milestone of
// the version being cut and starts a fresh next-release. Each step reads the
// current state first, so a rerun after a partial failure resumes.
func rotateMilestones(ctx context.Context, stdout io.Writer, r *reader, call ctxWrite, version releaseversion.Version) error {
	all, err := r.milestones(ctx)
	if err != nil {
		return err
	}
	cut, hasCut, err := findMilestone(all, version.Tag())
	if err != nil {
		return err
	}
	if hasCut && cut.State == "closed" {
		fmt.Fprintf(stdout, "%s is closed; no milestone to rotate.\n", cut.Title)
		return nil
	}

	// Work added to the release after the rotation belongs to it, so a
	// rotated milestone is not rotated again.
	if hasCut && strings.Contains(cut.Description, rotationDone) {
		fmt.Fprintf(stdout, "%s is already rotated.\n", cut.Title)
		return nil
	}

	next := openNextMilestones(all)
	if len(next) > 1 {
		return fmt.Errorf("expected one open milestone named %s", nextMilestone)
	}
	started := hasCut && strings.Contains(cut.Description, rotationStarted)
	if hasCut && !started && len(next) == 1 {
		return fmt.Errorf("%s and %s both exist, but %s has no %q or %q line in its description, so the open work may already have moved. Move any open items that belong in %s by hand, add the line %q to the end of the %s description, and rerun",
			cut.Title, nextMilestone, cut.Title, rotationStarted, rotationDone, nextMilestone, rotationDone, cut.Title)
	}
	// Items listed before the rename, which must all end up moved. A listing
	// right after a rename can lack them while the count agrees with it.
	var listed []milestoneItem
	if !hasCut {
		if len(next) == 0 {
			return fmt.Errorf("neither %s nor %s exists; create the milestone %s, then rerun", version.Tag(), nextMilestone, nextMilestone)
		}
		cut = next[0]
		// The rename keeps the milestone number, so these are the release's
		// items.
		if listed, err = r.openMilestoneItems(ctx, cut.Number); err != nil {
			return fmt.Errorf("%s was not renamed: %w", nextMilestone, err)
		}
		// One write renames the milestone and records the rotation, so a
		// crash cannot leave a renamed milestone without its record.
		cut.Description = strings.TrimSpace(cut.Description + "\n\n" + rotationStarted)
		if _, err := r.writeRetry(ctx, call, "PATCH", r.repo(fmt.Sprintf("milestones/%d", cut.Number)), "-f", "title="+version.Tag(), "-f", "description="+cut.Description); err != nil {
			return fmt.Errorf("rename %s to %s: %w", nextMilestone, version.Tag(), err)
		}
		fmt.Fprintf(stdout, "Renamed %s to %s.\n", nextMilestone, version.Tag())
		cut.Title = version.Tag()
		next = nil
		started = true
	}

	var target versionMilestone
	if len(next) == 1 {
		target = next[0]
	} else {
		out, err := writeGitHub(ctx, call, "POST", r.repo("milestones"), "-f", "title="+nextMilestone, "-f", "description=Work for the next release.")
		if err != nil {
			return fmt.Errorf("create %s: %w", nextMilestone, err)
		}
		if err := json.Unmarshal(out, &target); err != nil || target.Number <= 0 {
			return fmt.Errorf("GitHub did not return the %s it created", nextMilestone)
		}
		target.Title = nextMilestone
		fmt.Fprintf(stdout, "Created %s.\n", nextMilestone)
	}

	if !started {
		cut.Description = strings.TrimSpace(cut.Description + "\n\n" + rotationStarted)
		if _, err := r.writeRetry(ctx, call, "PATCH", r.repo(fmt.Sprintf("milestones/%d", cut.Number)), "-f", "description="+cut.Description); err != nil {
			return fmt.Errorf("record the rotation on %s: %w", cut.Title, err)
		}
	}

	// The notes PR keeps the milestone open until main has the notes.
	prs, err := r.notesPRs(ctx, version)
	if err != nil {
		return err
	}
	items, err := r.openMilestoneItems(ctx, cut.Number)
	if err != nil {
		return fmt.Errorf("no open work was moved from %s to %s: %w", cut.Title, nextMilestone, err)
	}
	// The read above adds work that joined since the first listing.
	for _, item := range listed {
		if !slices.ContainsFunc(items, func(i milestoneItem) bool { return i.Number == item.Number }) {
			items = append(items, item)
		}
	}
	stays := func(item milestoneItem) bool {
		return item.blocksRelease() || item.PullRequest != nil && slices.ContainsFunc(prs, func(pr notesPR) bool { return pr.Number == item.Number })
	}
	if err := moveMilestoneItems(ctx, stdout, r, call, cut, target, items, stays, stays); err != nil {
		return fmt.Errorf("the rotation of %s is not recorded as done: %w", cut.Title, err)
	}
	description := strings.Replace(cut.Description, rotationStarted, rotationDone, 1)
	if _, err := r.writeRetry(ctx, call, "PATCH", r.repo(fmt.Sprintf("milestones/%d", cut.Number)), "-f", "description="+description); err != nil {
		return fmt.Errorf("record the rotation on %s: %w", cut.Title, err)
	}
	return nil
}

// closeMilestone closes the milestone of a published release once it has no
// open work. A follow-up event may arrive while work remains, so --if-ready
// reports the pending condition and waits for a later event.
func closeMilestone(ctx context.Context, args []string, stdout io.Writer, r *reader, call func(context.Context, string, ...string) ([]byte, error)) error {
	ifReady := len(args) > 0 && args[0] == "--if-ready"
	if ifReady {
		args = args[1:]
	}
	if len(args) != 1 {
		return errors.New("usage: scripts/katl-release close-milestone [--if-ready] VERSION")
	}
	pending := func(err error) error {
		if ifReady {
			fmt.Fprintln(stdout, err)
			return nil
		}
		return err
	}
	version, err := validateVersion(args[0])
	if err != nil {
		return pending(err)
	}
	if !version.IsFinal() {
		return pending(fmt.Errorf("%s must be a final version", args[0]))
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	published, _, err := r.releasesForTag(ctx, version.Tag())
	if err != nil {
		return err
	}
	if published == nil || published.Prerelease {
		return pending(fmt.Errorf("%s is not published as a final release. Close its milestone after final publication", version.Tag()))
	}
	all, err := r.milestones(ctx)
	if err != nil {
		return err
	}
	milestone, found, err := findMilestone(all, version.Tag())
	if err != nil {
		return err
	}
	if !found {
		return pending(fmt.Errorf("expected one milestone named %s", version.Tag()))
	}
	if milestone.State == "closed" {
		fmt.Fprintf(stdout, "%s is already closed.\n", milestone.Title)
		return nil
	}
	items, err := r.openMilestoneItems(ctx, milestone.Number)
	if err != nil {
		return fmt.Errorf("%s was not closed: %w", milestone.Title, err)
	}
	if len(items) > 0 {
		var lines []string
		for _, item := range items {
			lines = append(lines, fmt.Sprintf("%s %q", item, item.Title))
		}
		return pending(fmt.Errorf("%s still has open work: %s. Close it or move it to %s, then rerun", milestone.Title, strings.Join(lines, ", "), nextMilestone))
	}
	if ifReady {
		_, pin, err := r.mainUpgradeBaseline(ctx)
		if err != nil {
			return err
		}
		if compareFinal(pin, version) < 0 {
			return pending(fmt.Errorf("Main's production upgrade baseline is %s. Wait for it to reach %s", pin.Tag(), version.Tag()))
		}
	}
	onMain, err := r.releaseNotesOnMain(ctx, version)
	if err != nil {
		return err
	}
	if !onMain {
		return pending(fmt.Errorf("main does not have %s from %s. Run scripts/katl-release cut %s REVISION to open or restore the notes pull request, merge it, then rerun",
			versionNotesFile(version), releasestate.Branch(version), version))
	}
	if _, err := r.writeRetry(ctx, call, "PATCH", r.repo(fmt.Sprintf("milestones/%d", milestone.Number)), "-f", "state=closed"); err != nil {
		return fmt.Errorf("close %s: %w", milestone.Title, err)
	}
	fmt.Fprintf(stdout, "Closed %s.\n", milestone.Title)
	return nil
}
