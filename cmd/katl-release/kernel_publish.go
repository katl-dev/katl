package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/katl-dev/katl/internal/kernelrelease"
	"github.com/katl-dev/katl/internal/releasestate"
	"github.com/katl-dev/katl/internal/releaseversion"
	"github.com/katl-dev/katl/internal/runstatus"
)

// A kernel patch is published without approval. The release environment cannot
// do that: a release branch's own workflow names the environment of its jobs,
// and whoever cuts a branch by hand writes that workflow. So a pass dispatches
// Release on main, which checks everything again from GitHub and publishes in
// releasestate.KernelReleaseEnvironment, which only main can use.

// publishDispatch is the Release run on main that publishes the final built at
// commit.
func publishDispatch(version releaseversion.Version, commit string) workflowDispatch {
	return workflowDispatch{name: "Release", file: releasestate.ReleaseWorkflow, ref: "main",
		title: fmt.Sprintf(releasestate.KernelPublicationTitle, version, commit)}
}

// qualifiedFinal returns the run whose qualified final of a patch of stable may
// be published without approval. A pass must have started it, and the branch
// head it built must hold the stable release with main's kernels and nothing
// else. Every other final keeps its approval.
func (p *kernelPass) qualifiedFinal(ctx context.Context, version releaseversion.Version, stable finalRelease, head string, decision releasestate.Decision) (restRun, bool, error) {
	var none restRun
	final := decision.FinalRecord
	if final == nil || final.Phase != releasestate.Qualified || final.Commit != head {
		return none, false, nil
	}
	run, err := p.r.newestDispatch(ctx, releaseDispatch(version, ""))
	if err != nil {
		return none, false, err
	}
	// A rejected or cancelled approval concludes the run, which withholds it.
	finished := run.Status == "waiting" || (run.Status == "completed" && run.Conclusion == "success")
	if run.ID == 0 || run.SHA != head || !startedByPass(run) || !finished {
		return none, false, nil
	}
	record, err := runstatus.ParseAttemptURL(final.URL)
	if err != nil || record.Attempt != (runstatus.Attempt{Run: run.ID, Number: run.Attempt}) {
		return none, false, err
	}

	pin, _, err := p.r.fileAt(ctx, upgradeBaselineFile, head)
	if err != nil || string(pin) != stable.version.Tag()+"\n" {
		return none, false, err
	}
	update, err := p.kernelUpdate(ctx, head)
	if err != nil || len(update.files) > 0 {
		return none, false, err
	}
	exact, err := p.locksCopied(ctx, stable.commit, head)
	return run, exact, err
}

// locksCopied reports whether every kernel lock that head changes in the stable
// release is, byte for byte, main's. A lock can name main's kernel and still
// differ from what main reviewed.
func (p *kernelPass) locksCopied(ctx context.Context, stable, head string) (bool, error) {
	paths, only, err := p.kernelChanges(ctx, stable, head)
	if err != nil || !only {
		return false, err
	}
	for _, path := range paths {
		if !kernelrelease.IsLockPath(path) {
			continue
		}
		have, _, err := p.r.fileAt(ctx, path, head)
		if err != nil {
			return false, err
		}
		want, exists, err := p.r.fileAt(ctx, path, p.main)
		if err != nil || !exists || !bytes.Equal(have, want) {
			return false, err
		}
	}
	return true, nil
}

// publishFinal dispatches the publication of the final built at head, once: a
// publication that already concluded is re-run, not dispatched again.
func (p *kernelPass) publishFinal(ctx context.Context, version releaseversion.Version, head string, concluded restRun) (kernelResult, error) {
	if concluded.ID != 0 {
		return blocked("The publication of %s concluded %s and %s is not published. Fix the cause and re-run its failed jobs: %s",
			version, concluded.Conclusion, version.Tag(), concluded.HTMLURL), nil
	}
	const recovery = "The next pass reads the Release runs on main before dispatching again."
	inputs := []string{"-f", "kernel-release=" + version.String(), "-f", "kernel-commit=" + head}
	run, err := dispatchWorkflow(ctx, p.r, p.call, publishDispatch(version, head), inputs, recovery, recovery)
	if err != nil {
		return kernelResult{}, err
	}
	return waiting("Publishing %s: %s", version, run.HTMLURL), nil
}

// withdraw cancels the approval requests of the runs that passes started on a
// release branch, once nobody needs to answer them.
func (p *kernelPass) withdraw(ctx context.Context, version releaseversion.Version) (bool, error) {
	runs, err := p.r.workflowRuns(ctx, releasestate.ReleaseWorkflow, releasestate.Branch(version), "status=waiting")
	if err != nil {
		return false, err
	}
	withdrawn := false
	for _, run := range runs {
		if !startedByPass(run) {
			continue
		}
		endpoint := p.r.repo(fmt.Sprintf("actions/runs/%d/cancel", run.ID))
		if _, err := p.r.runner()(ctx, nil, "api", "--method", "POST", endpoint); err != nil {
			return false, fmt.Errorf("cancel %s: %w", run.HTMLURL, err)
		}
		withdrawn = true
	}
	return withdrawn, nil
}

func confirmKernelRelease(ctx context.Context, args []string, stdout io.Writer, r *reader, call command) error {
	if len(args) != 2 {
		return errors.New("usage: scripts/katl-release confirm-kernel-release VERSION COMMIT")
	}
	version, err := publicationVersion(args[0])
	if err != nil {
		return err
	}
	run, err := r.newestDispatch(ctx, releaseDispatch(version, ""))
	if err != nil {
		return err
	}
	// The run being published must not count as one still working.
	readback := *r
	readback.self = run.ID
	final, err := newKernelPass(&readback, call).confirm(ctx, version, args[1])
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "DIGEST=%s\nBUILD_RUN=%d\n", final.Digest, final.Attempt.Run)
	return err
}

// confirm returns the record of the final that may be published without
// approval as version from commit. It takes nothing about the release from the
// dispatch that asked for it.
func (p *kernelPass) confirm(ctx context.Context, version releaseversion.Version, commit string) (releasestate.RecordSummary, error) {
	var none releasestate.RecordSummary
	if err := p.requireMainEnvironment(ctx); err != nil {
		return none, err
	}
	stableVersion, source, ok, err := p.r.stableRelease(ctx)
	if err != nil {
		return none, err
	}
	if !ok || version != patchOf(stableVersion) {
		return none, fmt.Errorf("%s is not the next patch of the stable release, so it needs approval", version)
	}
	if err := p.loadMain(ctx); err != nil {
		return none, err
	}
	head, err := p.r.refCommit(ctx, releasestate.Ref(version))
	if err != nil {
		return none, err
	}
	if head != commit {
		return none, fmt.Errorf("%s is at %s, not %s", releasestate.Branch(version), head, commit)
	}
	owned, err := p.ownsPatch(ctx, version, source, head)
	if err != nil {
		return none, err
	}
	if !owned {
		return none, fmt.Errorf("%s was not cut by Kernel Release or holds more than kernel updates, so it needs approval", releasestate.Branch(version))
	}

	decision, inputs, err := p.decide(ctx, version)
	if err != nil {
		return none, err
	}
	if decision.Action != releasestate.Final || decision.Version != version.String() || decision.Commit != head {
		return none, fmt.Errorf("the release decision is %s %s at %s, not the final of %s: %s", decision.Action, decision.Version, decision.Commit, version, decision.Message)
	}
	run, publish, err := p.qualifiedFinal(ctx, version, finalRelease{version: stableVersion, commit: source}, head, decision)
	if err != nil {
		return none, err
	}
	if !publish {
		return none, fmt.Errorf("no run that Kernel Release started qualified %s with main's kernels at %s, so it needs approval", version, head)
	}
	if err := requireFinalCommitGates(decision, inputs, runstatus.Attempt{Run: run.ID, Number: run.Attempt}); err != nil {
		return none, err
	}
	return *decision.FinalRecord, nil
}

// requireMainEnvironment refuses to publish while another branch could use the
// environment that publishes without approval.
func (p *kernelPass) requireMainEnvironment(ctx context.Context) error {
	var environment struct {
		Policy *struct {
			Custom bool `json:"custom_branch_policies"`
		} `json:"deployment_branch_policy"`
	}
	var policies struct {
		Branches []struct {
			Name, Type string
		} `json:"branch_policies"`
	}
	const name = releasestate.KernelReleaseEnvironment
	endpoint := p.r.repo("environments/" + name)
	if err := p.r.decode(ctx, endpoint, &environment); err != nil {
		return fmt.Errorf("read the %s environment: %w", name, err)
	}
	if environment.Policy != nil && environment.Policy.Custom {
		if err := p.r.decode(ctx, endpoint+"/deployment-branch-policies?per_page=100", &policies); err != nil {
			return fmt.Errorf("read the branches of the %s environment: %w", name, err)
		}
	}
	if len(policies.Branches) != 1 || policies.Branches[0].Name != "main" || policies.Branches[0].Type != "branch" {
		return fmt.Errorf("the %s environment must allow only the main branch. See docs/development/release-rulesets.md.", name)
	}
	return nil
}
