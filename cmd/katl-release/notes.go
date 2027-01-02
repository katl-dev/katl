package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/automationpr"
	"github.com/katl-dev/katl/internal/releasestate"
	"github.com/katl-dev/katl/internal/releaseversion"
)

const (
	nextNotesFile = "docs/releases/next.md"
	// notesPRLabels is the kind and area that release notes changes carry.
	notesPRLabels = "documentation,area: release"
)

// ctxWrite runs one GitHub write, as writeGitHub expects.
type ctxWrite = func(context.Context, string, ...string) ([]byte, error)

func versionNotesFile(version releaseversion.Version) string {
	return "docs/releases/" + version.String() + ".md"
}

func notesCommitMessage(version releaseversion.Version) string {
	return "release: move the " + version.String() + " notes out of next.md"
}

func notesBranch(version releaseversion.Version) string { return "release-notes/" + version.String() }

func foldBranch(version releaseversion.Version) string {
	return "release-notes-fold/" + version.String()
}

// writeRetry runs a write that is safe to repeat, retrying transient
// failures.
func (r *reader) writeRetry(ctx context.Context, write ctxWrite, method, endpoint string, args ...string) ([]byte, error) {
	var out []byte
	err := r.retry(ctx, func(ctx context.Context) error {
		var err error
		out, err = writeGitHub(ctx, write, method, endpoint, args...)
		return err
	})
	return out, err
}

// fileAt reads a file at a commit. A missing file returns exists false.
func (r *reader) fileAt(ctx context.Context, path, commit string) ([]byte, bool, error) {
	body, err := r.get(ctx, r.repo("contents/"+path+"?ref="+commit), false, "application/vnd.github.raw")
	if notFound(err) {
		return nil, false, nil
	}
	return body, err == nil, err
}

// pendingNotes returns the guidance in next.md at commit, or nil when the
// release has none. Guidance beside an existing notes file for the version is
// ambiguous and refused.
func (r *reader) pendingNotes(ctx context.Context, version releaseversion.Version, commit string) ([]byte, error) {
	guidance, _, err := r.fileAt(ctx, nextNotesFile, commit)
	if err != nil || strings.TrimSpace(string(guidance)) == "" {
		return nil, err
	}
	_, exists, err := r.fileAt(ctx, versionNotesFile(version), commit)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, fmt.Errorf("%s holds guidance and %s exists at %s. Keep only the notes that belong to the release, then cut at a new commit", nextNotesFile, versionNotesFile(version), commit)
	}
	return guidance, nil
}

type gitCommit struct {
	Tree    struct{ SHA string }
	Parents []struct{ SHA string }
}

// firstCommitAfter returns the first commit that head has on top of base, or
// "" when head does not descend from base.
func (r *reader) firstCommitAfter(ctx context.Context, base, head string) (string, error) {
	var comparison struct {
		Status  string
		Commits []struct{ SHA string }
	}
	if err := r.decode(ctx, r.repo("compare/"+base+"..."+head+"?per_page=1"), &comparison); err != nil {
		return "", err
	}
	if comparison.Status != "ahead" || len(comparison.Commits) == 0 {
		return "", nil
	}
	return comparison.Commits[0].SHA, nil
}

// isNotesCommit reports whether sha is one commit on top of commit that holds
// next.md's guidance of commit as the version's notes and an empty next.md.
func (r *reader) isNotesCommit(ctx context.Context, version releaseversion.Version, commit, sha string) (bool, error) {
	var c gitCommit
	if err := r.decode(ctx, r.repo("git/commits/"+sha), &c); err != nil {
		return false, err
	}
	if len(c.Parents) != 1 || c.Parents[0].SHA != commit {
		return false, nil
	}
	notes, exists, err := r.fileAt(ctx, versionNotesFile(version), sha)
	if err != nil || !exists {
		return false, err
	}
	next, _, err := r.fileAt(ctx, nextNotesFile, sha)
	if err != nil || strings.TrimSpace(string(next)) != "" {
		return false, err
	}
	guidance, _, err := r.fileAt(ctx, nextNotesFile, commit)
	return string(notes) == string(guidance), err
}

// createNotesCommit makes the commit on top of commit that moves guidance
// into the version's notes file and empties next.md.
func createNotesCommit(ctx context.Context, r *reader, version releaseversion.Version, commit string, guidance []byte) (string, error) {
	return automationpr.Commit(ctx, automationpr.Proposal{
		Repository: r.repository, Run: r.runner(), Base: commit,
		Message: notesCommitMessage(version) + "\n\nRelease-Note: skip",
		Path:    versionNotesFile(version), Content: guidance,
		Also: []automationpr.File{{Path: nextNotesFile}},
	})
}

// createVersionCommit makes the commit on top of commit that records version in
// releaseVersionFile. It is separate from the notes commit, which main
// receives.
func createVersionCommit(ctx context.Context, r *reader, version releaseversion.Version, commit string) (string, error) {
	return automationpr.Commit(ctx, automationpr.Proposal{
		Repository: r.repository, Run: r.runner(), Base: commit,
		Message: "release: record " + version.String() + " as the release this branch builds\n\nRelease-Note: skip",
		Path:    releaseVersionFile, Content: releaseVersionContent(version),
	})
}

// isVersionCommit reports whether sha is one commit on top of commit that
// records version in releaseVersionFile.
func (r *reader) isVersionCommit(ctx context.Context, version releaseversion.Version, commit, sha string) (bool, error) {
	var c gitCommit
	if err := r.decode(ctx, r.repo("git/commits/"+sha), &c); err != nil {
		return false, err
	}
	if len(c.Parents) != 1 || c.Parents[0].SHA != commit {
		return false, nil
	}
	recorded, _, err := r.fileAt(ctx, releaseVersionFile, sha)
	return bytes.Equal(recorded, releaseVersionContent(version)), err
}

// runner returns the gh runner the shared automation code uses. It classifies
// a failure like every other GitHub failure and retries a call that is safe to
// repeat: reads, content-addressed objects and enabling auto-merge. Creating a
// commit, a ref or a pull request is never repeated blindly.
func (r *reader) runner() automationpr.Runner {
	run := r.gh
	if run == nil {
		run = automationpr.ExecGH
	}
	return func(ctx context.Context, input []byte, args ...string) ([]byte, error) {
		repeat := len(args) > 3 && args[0] == "api" && (args[2] == "GET" || strings.HasSuffix(args[3], "/git/trees") || strings.HasSuffix(args[3], "/git/blobs")) ||
			len(args) > 1 && args[0] == "pr" && args[1] == "merge"
		var out []byte
		call := func(ctx context.Context) error {
			var err error
			out, err = run(ctx, input, args...)
			if err != nil {
				err = ghFailure("gh "+strings.Join(args[:min(len(args), 4)], " "), err, stderrOf(err))
			}
			return err
		}
		if !repeat {
			err := call(ctx)
			return out, err
		}
		err := r.retry(ctx, call)
		return out, err
	}
}

type notesPR struct {
	Number    int
	State     string
	URL       string `json:"html_url"`
	MergedAt  string `json:"merged_at"`
	Milestone *struct{ Number int }
	Head      struct{ SHA string }
}

// branchPRs lists the pull requests to main, in any state, from a branch.
func (r *reader) branchPRs(ctx context.Context, branch string) ([]notesPR, error) {
	owner, _, _ := strings.Cut(r.repository, "/")
	var prs []notesPR
	err := pages(ctx, r, r.repo("pulls?head="+owner+":"+branch+"&base=main&state=all&per_page=100"), func(page []notesPR) {
		prs = append(prs, page...)
	})
	return prs, err
}

// notesPRs lists the pull requests from the version's notes branch.
func (r *reader) notesPRs(ctx context.Context, version releaseversion.Version) ([]notesPR, error) {
	return r.branchPRs(ctx, notesBranch(version))
}

// notesOnMain reports whether main holds the notes that the release branch
// carries for the version, judged from main's content and not from any pull
// request's state. A release branch without notes has nothing to reach main.
func (r *reader) notesOnMain(ctx context.Context, version releaseversion.Version, branchHead string) (bool, error) {
	notes, exists, err := r.fileAt(ctx, versionNotesFile(version), branchHead)
	if err != nil || !exists {
		return true, err
	}
	tip, err := r.refCommit(ctx, "refs/heads/main")
	if err != nil || tip == "" {
		return false, errors.Join(err, errors.New("could not read the main branch"))
	}
	onMain, exists, err := r.fileAt(ctx, versionNotesFile(version), tip)
	return exists && string(onMain) == string(notes), err
}

// releaseNotesOnMain checks the notes of a cut release. Earlier releases
// without a release branch have no branch notes to fold into main.
func (r *reader) releaseNotesOnMain(ctx context.Context, version releaseversion.Version) (bool, error) {
	head, err := r.refCommit(ctx, releasestate.Ref(version))
	if err != nil || head == "" {
		return head == "" && err == nil, err
	}
	return r.notesOnMain(ctx, version, head)
}

// prSpec is a pull request to main from a branch holding one commit.
type prSpec struct {
	branch, title, body string
	// publish makes sure the branch exists with the right commit, and
	// returns its head. It is repeated after a failure, so it must accept
	// what an earlier run left.
	publish func(context.Context) (string, error)
	// milestone is the open milestone the PR joins; "" joins none.
	milestone string
	// needsMilestone fails the run when no milestone has that title.
	needsMilestone bool
	labels         string
	autoMerge      bool
}

// ensureBranchPR makes sure an open or merged pull request from spec.branch
// to main exists, with its labels, milestone and requested auto-merge. A pull
// request closed without merging does not count: a new one
// is opened from the same branch. Each step reads the current state first, so
// a rerun resumes.
func ensureBranchPR(ctx context.Context, stdout io.Writer, r *reader, write ctxWrite, spec prSpec) error {
	prs, err := r.branchPRs(ctx, spec.branch)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(prs, func(pr notesPR) bool { return pr.State == "open" })
	if i < 0 {
		i = slices.IndexFunc(prs, func(pr notesPR) bool { return pr.MergedAt != "" })
	}

	var pr notesPR
	if i >= 0 {
		pr = prs[i]
	} else {
		head, err := spec.publish(ctx)
		if err != nil {
			return err
		}
		created, err := automationpr.OpenPull(ctx, r.runner(), r.repository, spec.branch, "main", spec.title, spec.body)
		if err != nil || created.Number <= 0 {
			return errors.Join(err, fmt.Errorf("open the pull request from %s", spec.branch))
		}
		pr = notesPR{Number: created.Number, State: "open", URL: created.URL}
		pr.Head.SHA = created.Head.SHA
		if pr.Head.SHA == "" {
			pr.Head.SHA = head
		}
		fmt.Fprintf(stdout, "Opened %s.\n", pr.URL)
	}
	if pr.State != "open" {
		fmt.Fprintf(stdout, "Pull request %s is merged.\n", pr.URL)
		return nil
	}

	if spec.labels != "" {
		var labels []string
		for _, label := range strings.Split(spec.labels, ",") {
			labels = append(labels, "-f", "labels[]="+label)
		}
		if _, err := r.writeRetry(ctx, write, "POST", r.repo(fmt.Sprintf("issues/%d/labels", pr.Number)), labels...); err != nil {
			return fmt.Errorf("label %s: %w", pr.URL, err)
		}
	}
	if spec.milestone != "" {
		// Keep release work visible on the milestone until its PR merges.
		all, err := r.milestones(ctx)
		if err != nil {
			return err
		}
		if m, found, err := findMilestone(all, spec.milestone); err != nil {
			return err
		} else if !found && spec.needsMilestone {
			return fmt.Errorf("GitHub lists no milestone %s, so %s was not added to it and auto-merge was not enabled", spec.milestone, pr.URL)
		} else if found && m.State == "open" && (pr.Milestone == nil || pr.Milestone.Number != m.Number) {
			if _, err := r.writeRetry(ctx, write, "PATCH", r.repo(fmt.Sprintf("issues/%d", pr.Number)), "-F", fmt.Sprintf("milestone=%d", m.Number)); err != nil {
				return fmt.Errorf("move %s to %s: %w", pr.URL, m.Title, err)
			}
			fmt.Fprintf(stdout, "Moved PR #%d to %s.\n", pr.Number, m.Title)
		}
	}
	if spec.autoMerge {
		if err := automationpr.EnableAutoMerge(ctx, r.runner(), r.repository, pr.Number, pr.Head.SHA); err != nil {
			return fmt.Errorf("enable auto-merge on %s: %w", pr.URL, err)
		}
		fmt.Fprintf(stdout, "Auto-merge is on for %s.\n", pr.URL)
	}
	return nil
}

// ensureNotesPR makes sure main receives the notes commit the release branch
// carries, unless main already holds its notes.
func ensureNotesPR(ctx context.Context, stdout io.Writer, r *reader, write ctxWrite, version releaseversion.Version, notes string) error {
	onMain, err := r.notesOnMain(ctx, version, notes)
	if err != nil {
		return err
	}
	if onMain {
		fmt.Fprintf(stdout, "Main already has %s.\n", versionNotesFile(version))
		return nil
	}
	return ensureBranchPR(ctx, stdout, r, write, prSpec{
		branch: notesBranch(version),
		title:  notesCommitMessage(version),
		body: "The release branch " + releasestate.Branch(version) + " carries this change, which moves the " + version.String() + " notes out of next.md.\n" +
			"\nMain must carry it too, so the next release starts from an empty next.md.\n" +
			"\nRelease-Note: skip",
		publish: func(ctx context.Context) (string, error) {
			ref := "refs/heads/" + notesBranch(version)
			head, err := r.refCommit(ctx, ref)
			switch {
			case err != nil:
				return "", err
			case head == "":
				if err := automationpr.CreateRef(ctx, r.runner(), r.repository, ref, notes); err != nil {
					return "", fmt.Errorf("create %s: %w", ref, err)
				}
				return notes, nil
			case head != notes:
				return "", fmt.Errorf("%s exists at %s, but it must hold %s. Delete or fix it", notesBranch(version), head, notes)
			}
			return head, nil
		},
		milestone:      version.Tag(),
		needsMilestone: true,
		labels:         notesPRLabels,
		autoMerge:      true,
	})
}

// foldNotesBack undoes the notes change of a version that will not ship:
// it closes an open notes PR, and when main already has the version's notes,
// opens a PR that restores them to next.md. With apply false it only says
// what it would do.
func foldNotesBack(ctx context.Context, stdout io.Writer, r *reader, write ctxWrite, version releaseversion.Version, apply bool) error {
	prs, err := r.notesPRs(ctx, version)
	if err != nil {
		return err
	}
	for _, pr := range prs {
		if pr.State != "open" {
			continue
		}
		if !apply {
			fmt.Fprintf(stdout, "Would close notes PR #%d.\n", pr.Number)
			continue
		}
		if err := closeNotesPR(ctx, stdout, r, write, version, pr); err != nil {
			return err
		}
	}

	tip, err := r.refCommit(ctx, "refs/heads/main")
	if err != nil || tip == "" {
		return errors.Join(err, errors.New("could not read the main branch"))
	}
	notes, exists, err := r.fileAt(ctx, versionNotesFile(version), tip)
	if err != nil || !exists {
		return err
	}
	if !apply {
		fmt.Fprintf(stdout, "Would open a PR that restores %s to %s.\n", versionNotesFile(version), nextNotesFile)
		return nil
	}
	next, _, err := r.fileAt(ctx, nextNotesFile, tip)
	if err != nil {
		return err
	}
	content := string(notes)
	if strings.TrimSpace(string(next)) != "" {
		content = strings.TrimRight(content, "\n") + "\n\n" + string(next)
	}
	message := "release: fold the " + version.String() + " notes back into next.md"
	return ensureBranchPR(ctx, stdout, r, write, prSpec{
		branch: foldBranch(version),
		title:  message,
		body: "The " + version.Tag() + " release will not ship, so its notes return to next.md for the next release.\n" +
			"\nRelease-Note: skip",
		// A branch left by an earlier run is reused only while it is one
		// commit on main's current tip with the same content.
		publish: func(ctx context.Context) (string, error) {
			return automationpr.Publish(ctx, automationpr.Proposal{
				Repository: r.repository, Run: r.runner(), Base: tip, Branch: foldBranch(version),
				Message: message + "\n\nRelease-Note: skip",
				Path:    nextNotesFile, Content: []byte(content),
				Also:      []automationpr.File{{Path: versionNotesFile(version), Delete: true}},
				ExactBase: true,
				Matches: func(existing []byte) error {
					if string(existing) != content {
						return fmt.Errorf("%s holds different notes; delete it and rerun", foldBranch(version))
					}
					return nil
				},
			})
		},
		labels:    notesPRLabels,
		autoMerge: true,
	})
}

// closeNotesPR closes a notes PR of a version that will not ship, with one
// comment that a rerun does not repeat.
func closeNotesPR(ctx context.Context, stdout io.Writer, r *reader, write ctxWrite, version releaseversion.Version, pr notesPR) error {
	comment := fmt.Sprintf("Closing: %s will not ship, so main does not need its notes moved out of next.md.", version.Tag())
	var commented bool
	if err := pages(ctx, r, r.repo(fmt.Sprintf("issues/%d/comments?per_page=100", pr.Number)), func(page []struct{ Body string }) {
		for _, c := range page {
			commented = commented || c.Body == comment
		}
	}); err != nil {
		return err
	}
	if !commented {
		if _, err := r.writeRetry(ctx, write, "POST", r.repo(fmt.Sprintf("issues/%d/comments", pr.Number)), "-f", "body="+comment); err != nil {
			return fmt.Errorf("comment on notes PR #%d: %w", pr.Number, err)
		}
	}
	if _, err := r.writeRetry(ctx, write, "PATCH", r.repo(fmt.Sprintf("pulls/%d", pr.Number)), "-f", "state=closed"); err != nil {
		return fmt.Errorf("close notes PR #%d: %w", pr.Number, err)
	}
	fmt.Fprintf(stdout, "Closed notes PR #%d.\n", pr.Number)
	return nil
}
