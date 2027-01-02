package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/katl-dev/katl/internal/automationpr"
	"github.com/katl-dev/katl/internal/releasestate"
	"github.com/katl-dev/katl/internal/releaseversion"
)

const cutWorkflow = ".github/workflows/cut-release.yml"

func cut(ctx context.Context, args []string, stdout, stderr io.Writer, r *reader, call command) error {
	if len(args) != 3 || args[2] == "" {
		return fmt.Errorf("usage: scripts/katl-release %s VERSION REVISION", args[0])
	}
	version, err := releaseversion.Parse(args[1])
	if err != nil || !version.IsFinal() {
		return fmt.Errorf("version %q must be a complete final version in YYYY.M.PATCH form, such as 2026.12.1", args[1])
	}

	commit := args[2]
	inWorkflow := args[0] == "cut-branch"
	if !fullSHA.MatchString(commit) {
		if inWorkflow {
			return errors.New("REVISION must be the full source commit SHA")
		}
		commit, err = resolveCommit(commit, func(endpoint string, value any) error {
			return r.decode(ctx, r.repo(endpoint), value)
		})
		if err != nil {
			return fmt.Errorf("resolve %q on GitHub. Choose a commit from main: %w", args[2], err)
		}
	}
	fmt.Fprintf(stdout, "Source: %s\n", commit)
	head, patch, err := checkCut(ctx, r, version, commit)
	if err != nil {
		return err
	}
	branch := releasestate.Branch(version)
	fresh := head.SHA == ""
	if !fresh {
		fmt.Fprintf(stdout, "%s is already cut at %s.\n", branch, head.SHA)
	} else {
		if inWorkflow {
			head, err = createReleaseBranch(ctx, r, version, commit)
		} else {
			head, err = dispatchCut(ctx, r, call, version, commit, stdout, stderr)
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s exists at %s.\n", branch, head.SHA)
	}
	if inWorkflow {
		return nil
	}
	// A patch of the stable release takes no work from main, so it has no
	// milestone to rotate or notes to move there.
	if patch {
		if fresh {
			fmt.Fprintf(stdout, "Next: scripts/katl-release release %s\n", version)
		}
		return nil
	}

	// The workflow's App token cannot edit milestones or open pull
	// requests, so the local cut does both, on a repeat cut too.
	write := func(ctx context.Context, name string, args ...string) ([]byte, error) { return call(name, args...) }
	if err := rotateMilestones(ctx, stdout, r, write, version); err != nil {
		return fmt.Errorf("%w\nRun scripts/katl-release cut %s %s to resume", err, version, commit)
	}
	if head.Notes != "" {
		if err := ensureNotesPR(ctx, stdout, r, write, version, head.Notes); err != nil {
			return fmt.Errorf("%w\nRun scripts/katl-release cut %s %s to resume", err, version, commit)
		}
	}
	if fresh {
		fmt.Fprintf(stdout, "Next: scripts/katl-release release %s\n", version)
	}
	return nil
}

// cutHead is the release branch of a cut: its head, and the notes commit
// that is one of its ancestors, if the cut made one.
type cutHead struct{ SHA, Notes string }

// checkCut returns the release branch when it is already cut from the
// selected commit, with an empty SHA when it does not exist, and whether the
// commit is the stable release that version patches rather than one of main.
// It returns an error when this version and commit cannot be used for a cut.
func checkCut(ctx context.Context, r *reader, version releaseversion.Version, commit string) (cutHead, bool, error) {
	landed, err := r.isAncestor(ctx, commit, "main")
	if notFound(err) {
		return cutHead{}, false, fmt.Errorf("commit %s could not be found on GitHub. Choose a commit from main: %w", commit, err)
	}
	if err != nil {
		return cutHead{}, false, err
	}
	// A patch release starts from the release it patches, which holds notes
	// commits that main does not.
	patch := false
	if !landed {
		stable, source, ok, err := r.stableRelease(ctx)
		if err != nil {
			return cutHead{}, false, err
		}
		patch = ok && commit == source && version == patchOf(stable)
		if !patch {
			return cutHead{}, false, fmt.Errorf("%s is not reachable from main. Choose a commit from main, or cut the next patch version from the stable release's tag", commit)
		}
	}

	// A repeat cut at the branch's commit stays complete after tagging.
	head, err := cutBranchHead(ctx, r, version, commit)
	if head.SHA != "" || err != nil {
		return head, patch, err
	}

	tags, err := r.refs(ctx, "tags/"+version.Tag())
	if err != nil {
		return cutHead{}, false, err
	}
	for _, ref := range tags {
		tag := strings.TrimPrefix(ref.Ref, "refs/tags/")
		if releasestate.IsVersionTag(version, tag) {
			return cutHead{}, false, fmt.Errorf("tag %s already exists for %s. Choose the next version", tag, version)
		}
	}
	return cutHead{}, patch, nil
}

// cutBranchHead reads the release branch. The branch is a cut of commit when
// the commits directly above commit are the notes commit, if commit holds
// guidance, and then the version commit. Later commits may follow. It returns
// an empty SHA when the branch does not exist.
func cutBranchHead(ctx context.Context, r *reader, version releaseversion.Version, commit string) (cutHead, error) {
	head, err := r.refCommit(ctx, releasestate.Ref(version))
	if err != nil || head == "" {
		return cutHead{}, err
	}
	guidance, _, err := r.fileAt(ctx, nextNotesFile, commit)
	if err != nil {
		return cutHead{}, err
	}

	cut := cutHead{SHA: head}
	parent := commit
	refused := fmt.Errorf("%s exists at %s, but the requested commit is %s. Choose the next version",
		releasestate.Branch(version), head, commit)
	if head == commit {
		return cutHead{}, fmt.Errorf("%s exists at %s without the commits that a cut adds above it. Delete the branch and cut again",
			releasestate.Branch(version), commit)
	}
	if strings.TrimSpace(string(guidance)) != "" {
		first, err := r.firstCommitAfter(ctx, parent, head)
		if err != nil || first == "" {
			return cutHead{}, cmp.Or(err, refused)
		}
		notes, err := r.isNotesCommit(ctx, version, parent, first)
		if err != nil || !notes {
			return cutHead{}, cmp.Or(err, refused)
		}
		cut.Notes, parent = first, first
	}

	first, err := r.firstCommitAfter(ctx, parent, head)
	if err != nil || first == "" {
		return cutHead{}, cmp.Or(err, refused)
	}
	recorded, err := r.isVersionCommit(ctx, version, parent, first)
	if err != nil || !recorded {
		return cutHead{}, cmp.Or(err, refused)
	}
	return cut, nil
}

// awaitCutBranch reads the release branch after a write that creates it until
// the branch shows or readbackWait passes. It returns an empty SHA if the
// branch did not show. A branch at another commit is refused at once.
func awaitCutBranch(ctx context.Context, r *reader, version releaseversion.Version, commit string) (cutHead, error) {
	head, err := awaitReadback(ctx, r, func(ctx context.Context) (cutHead, bool, error) {
		head, err := cutBranchHead(ctx, r, version, commit)
		return head, head.SHA != "", err
	}, nil)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return cutHead{}, nil
	}
	return head, err
}

// createReleaseBranch creates the release branch for the workflow and returns
// its head. The branch starts at the version commit, which sits on commit, or
// on a notes commit over it when next.md holds the guidance for this release.
func createReleaseBranch(ctx context.Context, r *reader, version releaseversion.Version, commit string) (cutHead, error) {
	target := commit
	notes, err := r.pendingNotes(ctx, version, commit)
	if err != nil {
		return cutHead{}, err
	}
	if notes != nil {
		if target, err = createNotesCommit(ctx, r, version, commit, notes); err != nil {
			return cutHead{}, err
		}
	}
	if target, err = createVersionCommit(ctx, r, version, target); err != nil {
		return cutHead{}, err
	}

	writeErr := automationpr.CreateRef(ctx, r.runner(), r.repository, releasestate.Ref(version), target)
	// A concurrent cut or a lost response can leave the ref in place. Check
	// the actual ref after the single create request, including on error. A
	// refused request is checked once; an accepted one waits for the ref.
	read := cutBranchHead
	if writeErr == nil {
		read = awaitCutBranch
	}
	head, err := read(ctx, r, version, commit)
	if head.SHA == "" && writeErr != nil {
		return cutHead{}, errors.Join(fmt.Errorf("create %s: %w", releasestate.Ref(version), writeErr), err)
	}
	if err == nil && head.SHA == "" {
		return cutHead{}, fmt.Errorf("GitHub did not return %s after creating it. Inspect the run before retrying", releasestate.Ref(version))
	}
	return head, err
}

// cutDispatch names the workflow as GitHub does, which is the title of a run
// until GitHub evaluates its run-name.
func cutDispatch(version releaseversion.Version, commit string) workflowDispatch {
	return workflowDispatch{name: "Cut release", file: cutWorkflow, ref: "main",
		title: fmt.Sprintf("Cut release %s at %s", version, commit)}
}

func cutInputs(version releaseversion.Version, commit string) []string {
	return []string{"-f", "version=" + version.String(), "-f", "revision=" + commit}
}

func dispatchCut(ctx context.Context, r *reader, call command, version releaseversion.Version, commit string, stdout, stderr io.Writer) (cutHead, error) {
	target := cutDispatch(version, commit)
	inputs := cutInputs(version, commit)
	const recovery = "Check the Cut release runs in GitHub Actions before dispatching again."
	selected, err := dispatchWorkflow(ctx, r, call, target, inputs, recovery, recovery)
	if err != nil {
		return cutHead{}, err
	}
	run, jobs, err := followWorkflow(ctx, r, target.name, "", selected, stdout, stderr)
	if err != nil {
		return cutHead{}, fmt.Errorf("follow Cut release run %s: %w", selected.HTMLURL, err)
	}
	if run.Conclusion != "success" {
		return cutHead{}, workflowFailure(target.name, run, jobs)
	}

	head, err := awaitCutBranch(ctx, r, version, commit)
	if err != nil {
		return cutHead{}, fmt.Errorf("Cut release run %s succeeded, but %w", run.HTMLURL, err)
	}
	if head.SHA == "" {
		return cutHead{}, fmt.Errorf("Cut release run %s succeeded, but %s is missing. Inspect the run before retrying",
			run.HTMLURL, releasestate.Branch(version))
	}
	return head, nil
}
