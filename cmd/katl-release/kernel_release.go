package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/automationpr"
	"github.com/katl-dev/katl/internal/flavour"
	"github.com/katl-dev/katl/internal/kernelrelease"
	"github.com/katl-dev/katl/internal/releasestate"
	"github.com/katl-dev/katl/internal/releaseversion"
	"github.com/katl-dev/katl/internal/runstatus"
)

const (
	kernelBackportPrefix = "automation/backport-kernels-"
	// releaseCheck is the check the release branch ruleset requires.
	releaseCheck = "CI (release)"
	// backportDeadline is how long a backport may stay unmerged before it
	// counts as stuck: well past one CI run of a release branch.
	backportDeadline = 24 * time.Hour
	// compareFileLimit is the most files GitHub's comparison lists.
	compareFileLimit = 300

	kernelIssuePrefix = "release: "
	kernelIssueSuffix = " kernel release is blocked"
	kernelFailing     = "release: kernel release automation is failing"
	kernelIssueLabel  = "area: dev-tooling"
)

type kernelState string

const (
	// kernelDone needs nothing more for the version.
	kernelDone kernelState = "done"
	// kernelWaiting is moving without help.
	kernelWaiting kernelState = "waiting"
	// kernelBlocked cannot finish without help, and is reported.
	kernelBlocked kernelState = "blocked"
)

type kernelResult struct {
	version releaseversion.Version
	state   kernelState
	message string
}

// with combines the results of two steps for one version: what needs the most
// help decides the state.
func (r kernelResult) with(other kernelResult) kernelResult {
	states := []kernelState{kernelDone, kernelWaiting, kernelBlocked}
	if slices.Index(states, other.state) > slices.Index(states, r.state) {
		r.state = other.state
	}
	r.message += "\n\n" + other.message
	return r
}

func waiting(format string, args ...any) kernelResult {
	return kernelResult{state: kernelWaiting, message: fmt.Sprintf(format, args...)}
}

func blocked(format string, args ...any) kernelResult {
	return kernelResult{state: kernelBlocked, message: fmt.Sprintf(format, args...)}
}

func done(format string, args ...any) kernelResult {
	return kernelResult{state: kernelDone, message: fmt.Sprintf(format, args...)}
}

// kernelPass brings the release branches to main's kernels. It keeps no state:
// every pass reads GitHub and takes at most one step per version, so a repeated
// or interrupted pass is safe.
type kernelPass struct {
	// r reads, dispatches workflows and writes report issues.
	r *reader
	// proposals writes branches and pull requests as the automation App,
	// whose pull requests start CI.
	proposals *reader
	call      command
	decide    func(context.Context, releaseversion.Version) (releasestate.Decision, releasestate.Inputs, error)
	now       func() time.Time

	main, fedora string
}

func kernelReleaseCommand(ctx context.Context, args []string, stdout io.Writer, r *reader, call command) error {
	if len(args) != 0 {
		return errors.New("usage: scripts/katl-release kernel-release")
	}
	token := os.Getenv("KATL_AUTOMATION_TOKEN")
	if token == "" || os.Getenv("GH_TOKEN") == "" {
		return errors.New("kernel-release requires the Kernel Release workflow")
	}
	proposals := *r
	proposals.gh = automationpr.ExecGHAs(token)
	pass := newKernelPass(r, call)
	pass.proposals = &proposals
	return pass.run(ctx, stdout)
}

func newKernelPass(r *reader, call command) *kernelPass {
	return &kernelPass{r: r, call: call, now: time.Now,
		decide: func(ctx context.Context, version releaseversion.Version) (releasestate.Decision, releasestate.Inputs, error) {
			return readDecision(ctx, r, releasestate.RefForVersion(version.String()), "", "")
		}}
}

// loadMain reads the commit and Fedora release that releases are brought to.
func (p *kernelPass) loadMain(ctx context.Context) error {
	var err error
	if p.main, err = p.r.refCommit(ctx, "refs/heads/main"); err != nil {
		return err
	}
	p.fedora, err = p.fedoraRelease(ctx, p.main)
	return err
}

func (p *kernelPass) run(ctx context.Context, stdout io.Writer) error {
	stable, results, passErr := p.advanceAll(ctx)
	for _, result := range results {
		fmt.Fprintf(stdout, "%s: %s: %s\n", result.version.Tag(), result.state, result.message)
	}
	return errors.Join(passErr, p.report(ctx, stable, results, passErr))
}

// advanceAll takes the next step for every version that a kernel on main has to
// reach: the newest unreleased release branch, and a patch of the stable
// release.
func (p *kernelPass) advanceAll(ctx context.Context) (releaseversion.Version, []kernelResult, error) {
	var none releaseversion.Version
	if err := p.r.requireReleaseWorkflow(ctx); err != nil {
		return none, nil, err
	}
	stable, source, ok, err := p.r.stableRelease(ctx)
	if err != nil {
		return none, nil, err
	}
	if !ok {
		return none, nil, errors.New("GitHub lists no published final release to patch")
	}
	if err := p.loadMain(ctx); err != nil {
		return stable, nil, err
	}

	refs, err := p.r.refs(ctx, "heads/release/")
	if err != nil {
		return stable, nil, err
	}
	patch := patchOf(stable)
	// train is the newest unreleased branch that somebody else releases. Passes
	// release a patch branch only if one cut it and it holds only what they
	// write.
	var train releaseversion.Version
	var trainHead, patchHead string
	// taken is a release branch of the patch version that passes do not own.
	taken := false
	for _, ref := range refs {
		version, ok := releasestate.ParseRef(ref.Ref)
		if !ok || compareFinal(version, stable) <= 0 {
			continue
		}
		head, err := p.r.peel(ctx, ref)
		if err != nil {
			return stable, nil, err
		}
		if version == patch {
			owned, err := p.ownsPatch(ctx, version, source, head)
			if err != nil {
				return stable, nil, err
			}
			if owned {
				patchHead = head
				continue
			}
			taken = true
		}
		if trainHead == "" || compareFinal(version, train) > 0 {
			train, trainHead = version, head
		}
	}

	var results []kernelResult
	add := func(version releaseversion.Version, result kernelResult, err error) {
		if err != nil {
			result = blocked("%v", err)
		}
		result.version = version
		if i := slices.IndexFunc(results, func(r kernelResult) bool { return r.version == version }); i >= 0 {
			results[i] = results[i].with(result)
			return
		}
		results = append(results, result)
	}
	result, err := p.patch(ctx, stable, source, patchHead, taken)
	add(patch, result, err)
	if trainHead != "" {
		result, err := p.advance(ctx, train, trainHead, nil)
		add(train, result, err)
	}
	// A run on the branch of a published release has nothing left to ask.
	_, err = p.withdraw(ctx, stable)
	return stable, results, err
}

// patch releases the stable release with main's kernels as its next patch.
func (p *kernelPass) patch(ctx context.Context, stable releaseversion.Version, source, head string, taken bool) (kernelResult, error) {
	version := patchOf(stable)
	update, err := p.kernelUpdate(ctx, source)
	if err != nil {
		return kernelResult{}, fmt.Errorf("%s cannot be patched: %w", stable.Tag(), err)
	}
	needed := len(update.files) > 0
	// main can return to the stable kernels after the patch branch took
	// others; the branch then has to follow it back.
	if !needed && head != "" {
		behind, err := p.kernelUpdate(ctx, head)
		if err != nil {
			return kernelResult{}, err
		}
		needed = len(behind.files) > 0
	}
	if !needed {
		if head != "" {
			pulls, err := p.backports(ctx, version)
			if err != nil {
				return kernelResult{}, err
			}
			if err := p.closeBackports(ctx, pulls, 0); err != nil {
				return kernelResult{}, err
			}
		}
		return done("%s has main's kernels", stable.Tag()), nil
	}
	if head != "" {
		return p.advance(ctx, version, head, &finalRelease{version: stable, commit: source})
	}
	// A later number instead would sort the patch above release/<version>,
	// whose changes it lacks.
	if taken {
		return blocked("%s cannot be patched while %s is unreleased: Kernel Release finishes only a branch that it cut and that holds nothing but kernel updates. The kernels reach users when %s is released.",
			stable.Tag(), releasestate.Branch(version), version), nil
	}
	return p.cutPatch(ctx, version, source)
}

// ownsPatch reports whether passes may release a patch branch. A branch that
// somebody else cut may still be waiting for their changes while it holds none,
// so its content alone does not give it to a pass.
func (p *kernelPass) ownsPatch(ctx context.Context, version releaseversion.Version, source, head string) (bool, error) {
	runs, err := p.r.dispatchedRuns(ctx, cutDispatch(version, source))
	if err != nil {
		return false, err
	}
	cut := slices.ContainsFunc(runs, func(run restRun) bool {
		return run.Conclusion == "success" && startedByPass(run)
	})
	if !cut {
		return false, nil
	}
	return p.kernelOnly(ctx, source, head)
}

// startedByPass reports whether the workflow token dispatched a run, which of
// the release dispatchers only Kernel Release does.
func startedByPass(run restRun) bool {
	return runstatus.RESTCreator(run.Actor.Login, run.Actor.Type, run.Actor.ID).IsActionsBot()
}

// cutPatch creates the patch branch through Cut release, which refuses a
// version that disagrees with what the source can do.
func (p *kernelPass) cutPatch(ctx context.Context, version releaseversion.Version, source string) (kernelResult, error) {
	target := cutDispatch(version, source)
	run, err := p.r.newestDispatch(ctx, target)
	if err != nil {
		return kernelResult{}, err
	}
	if run.ID != 0 {
		if run.Status != "completed" {
			return waiting("Cut release is running: %s", run.HTMLURL), nil
		}
		return blocked("Cut release concluded %s and %s does not exist. Fix the cause and re-run that run: %s",
			run.Conclusion, releasestate.Branch(version), run.HTMLURL), nil
	}
	const recovery = "The next pass reads the Cut release runs before dispatching again."
	run, err = dispatchWorkflow(ctx, p.r, p.call, target, cutInputs(version, source), recovery, recovery)
	if err != nil {
		return kernelResult{}, err
	}
	return waiting("Dispatched Cut release: %s", run.HTMLURL), nil
}

// finalRelease is a published final release and the commit it was built from.
type finalRelease struct {
	version releaseversion.Version
	commit  string
}

// advance takes the next step on a release branch. A patch of the stable
// release, named by patched, is released through its final. Any other branch
// gets the kernels and, once it has a candidate, a new candidate; its final
// stays a release decision.
func (p *kernelPass) advance(ctx context.Context, version releaseversion.Version, head string, patched *finalRelease) (kernelResult, error) {
	decision, inputs, err := p.decide(ctx, version)
	if err != nil {
		return kernelResult{}, err
	}
	update, err := p.kernelUpdate(ctx, head)
	if err != nil {
		return kernelResult{}, err
	}
	// The patch is upgraded to, and described from, the release it patches.
	if patched != nil {
		pin := []byte(patched.version.Tag() + "\n")
		current, _, err := p.r.fileAt(ctx, upgradeBaselineFile, head)
		if err != nil {
			return kernelResult{}, err
		}
		if !bytes.Equal(current, pin) {
			update.files = append(update.files, automationpr.File{Path: upgradeBaselineFile, Content: pin})
		}
	}
	pulls, err := p.backports(ctx, version)
	if err != nil {
		return kernelResult{}, err
	}
	// main can return to what the branch holds while a backport is open.
	if len(update.files) == 0 {
		if err := p.closeBackports(ctx, pulls, 0); err != nil {
			return kernelResult{}, err
		}
	}

	var candidate, candidateCommit string
	if patched == nil && len(update.files) == 0 {
		candidate, candidateCommit = latestCandidate(inputs.Tags)
		if candidateCommit == "" {
			return done("%s has main's kernels for its first candidate", releasestate.Branch(version)), nil
		}
		since, err := p.kernelUpdate(ctx, candidateCommit)
		if err != nil {
			return kernelResult{}, err
		}
		if len(since.files) == 0 {
			// A candidate at the head that a pass started is followed until it
			// is published; one that somebody else started is theirs.
			follow := false
			if head == candidateCommit {
				run, err := p.r.newestDispatch(ctx, releaseDispatch(version, ""))
				if err != nil {
					return kernelResult{}, err
				}
				follow = run.SHA == head && startedByPass(run)
			}
			if !follow {
				return done("%s has main's kernels", candidate), nil
			}
		}
	}

	if patched != nil {
		publication, err := p.r.newestDispatch(ctx, publishDispatch(version, head))
		if err != nil {
			return kernelResult{}, err
		}
		// Moving the branch under a publication would add commits to a
		// version that is being released.
		if publication.ID != 0 && publication.Status != "completed" {
			return waiting("Publishing %s: %s", version, publication.HTMLURL), nil
		}
		if len(update.files) == 0 {
			_, publish, err := p.qualifiedFinal(ctx, version, *patched, head, decision)
			if err != nil {
				return kernelResult{}, err
			}
			if publish {
				return p.publishFinal(ctx, version, head, publication)
			}
		}
	}

	// Moving the branch under a running Release would discard its work.
	if active := inputs.Active; active != nil {
		if active.ApprovalPending {
			// A final of kernels that main has replaced is not worth approving.
			if patched != nil && len(update.files) > 0 {
				withdrawn, err := p.withdraw(ctx, version)
				if err != nil {
					return kernelResult{}, err
				}
				if withdrawn {
					return waiting("Cancelled the approval request of a final that lacks main's kernels: %s", active.URL), nil
				}
			}
			return blocked("Release of %s is waiting for approval: %s", version, active.URL), nil
		}
		return waiting("Release is running: %s", active.URL), nil
	}
	if len(update.files) > 0 {
		return p.backport(ctx, version, head, update, pulls)
	}
	if patched == nil {
		owned, err := p.kernelOnly(ctx, candidateCommit, head)
		if err != nil {
			return kernelResult{}, err
		}
		if !owned {
			return blocked("%s has main's kernels and other changes since %s, so its next candidate is not cut automatically. Run scripts/katl-release release %s.",
				releasestate.Branch(version), candidate, version), nil
		}
	}

	var final *releasestate.RecordSummary
	switch decision.Action {
	case releasestate.Candidate:
		var gate strings.Builder
		if err := journeys(ctx, []string{version.String()}, &gate, p.r); err != nil {
			return blocked("The journey gate does not allow a candidate of %s: %v\n\n%s", version, err, gate.String()), nil
		}
	case releasestate.ResumeCandidate:
	case releasestate.Final:
		if patched == nil {
			return done("The candidate of %s is published; promoting it is a release decision", version), nil
		}
		final = decision.FinalRecord
	default:
		// A failed build is refused until somebody gives a retry reason.
		return blocked("Release of %s cannot continue: %s", version, decision.Message), nil
	}
	return p.dispatchRelease(ctx, version, head, final)
}

// dispatchRelease starts the next Release run at head. final is the record of
// a final that the release action would build again.
func (p *kernelPass) dispatchRelease(ctx context.Context, version releaseversion.Version, head string, final *releasestate.RecordSummary) (kernelResult, error) {
	run, err := p.r.newestDispatch(ctx, releaseDispatch(version, ""))
	if err != nil {
		return kernelResult{}, err
	}
	if run.ID != 0 && run.Status != "completed" {
		return waiting("Release is running: %s", run.HTMLURL), nil
	}
	// A run that failed before recording anything leaves the decision as it
	// was, and dispatching it again would repeat the failure every pass.
	if run.SHA == head && run.Conclusion != "success" {
		return blocked("Release concluded %s at %s and is not dispatched again automatically. Fix the cause and re-run it: %s",
			run.Conclusion, head, run.HTMLURL), nil
	}
	// It qualified and was not published above, so building it again would
	// only repeat that.
	if final != nil && final.Phase == releasestate.Qualified && final.Commit == head {
		return blocked("The final of %s qualified and is not published automatically: %s. Run scripts/katl-release release %s to publish it with approval.",
			version, final.URL, version), nil
	}
	recovery := fmt.Sprintf("Run scripts/katl-release status %s before dispatching again.", version)
	run, err = dispatchWorkflow(ctx, p.r, p.call, releaseDispatch(version, head), nil, recovery, recovery)
	if err != nil {
		return kernelResult{}, err
	}
	return waiting("Dispatched Release: %s", run.HTMLURL), nil
}

func latestCandidate(tags []releasestate.Tag) (name, commit string) {
	var newest releaseversion.Version
	for _, tag := range tags {
		version, err := releaseversion.ParseTag(tag.Name)
		if err != nil || version.Stage != releaseversion.Candidate || (commit != "" && version.Number <= newest.Number) {
			continue
		}
		newest, name, commit = version, tag.Name, tag.Commit
	}
	return name, commit
}

// kernelUpdate is what a commit needs to build main's kernels.
type kernelUpdate struct {
	files []automationpr.File
	// kernels describes each changed flavour, such as "LTS to 6.18.9".
	kernels []string
	// noteKeys holds the Release-Note-Key of each changed flavour.
	noteKeys []string
}

func (p *kernelPass) kernelUpdate(ctx context.Context, commit string) (kernelUpdate, error) {
	var update kernelUpdate
	fedora, err := p.fedoraRelease(ctx, commit)
	if err != nil {
		return update, err
	}
	if fedora != p.fedora {
		return update, fmt.Errorf("%s builds Fedora %s, but main builds Fedora %s and Kernel Updates only updates that, so its kernels cannot be backported", commit, fedora, p.fedora)
	}
	for _, name := range flavour.Supported() {
		path := kernelrelease.LockPath(fedora, "x86_64", name)
		wanted, content, err := p.lockedKernel(ctx, path, p.main)
		if err != nil {
			return update, err
		}
		if wanted == "" {
			return update, fmt.Errorf("main has no %s", path)
		}
		have, _, err := p.lockedKernel(ctx, path, commit)
		if err != nil {
			return update, err
		}
		if have == wanted {
			continue
		}
		label := name
		if name == flavour.LTS {
			label = "LTS"
		}
		update.files = append(update.files, automationpr.File{Path: path, Content: content})
		update.kernels = append(update.kernels, label+" to "+wanted)
		update.noteKeys = append(update.noteKeys, "kernel-"+name)
	}
	return update, nil
}

// lockedKernel reads the kernel release a lock holds at commit; a missing lock
// holds none.
func (p *kernelPass) lockedKernel(ctx context.Context, path, commit string) (string, []byte, error) {
	data, exists, err := p.r.fileAt(ctx, path, commit)
	if err != nil || !exists {
		return "", nil, err
	}
	lock, err := kernelrelease.Decode(data)
	if err != nil {
		return "", nil, fmt.Errorf("%s at %s: %w", path, commit, err)
	}
	return lock.KernelRelease, data, nil
}

// fedoraRelease asks the builder's selector which Fedora release a commit
// builds.
func (p *kernelPass) fedoraRelease(ctx context.Context, commit string) (string, error) {
	config, exists, err := p.r.fileAt(ctx, "mkosi.conf", commit)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("%s has no mkosi.conf", commit)
	}
	dir, err := os.MkdirTemp("", "katl-release-fedora-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "mkosi.conf"), config, 0o600); err != nil {
		return "", err
	}
	out, err := p.call("env", "KATL_REPO_ROOT="+dir, "scripts/fedora-release")
	if err != nil {
		return "", fmt.Errorf("select the Fedora release of %s: %w", commit, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// kernelOnly reports whether head is base plus nothing but what a pass writes.
func (p *kernelPass) kernelOnly(ctx context.Context, base, head string) (bool, error) {
	_, only, err := p.kernelChanges(ctx, base, head)
	return only, err
}

// kernelChanges returns the paths in which head differs from base, when head is
// base plus nothing but what a pass writes.
func (p *kernelPass) kernelChanges(ctx context.Context, base, head string) ([]string, bool, error) {
	var comparison struct {
		Status string
		Files  []struct {
			Filename string
			Previous string `json:"previous_filename"`
		}
	}
	if err := p.r.decode(ctx, p.r.repo("compare/"+base+"..."+head+"?per_page=1"), &comparison); err != nil {
		return nil, false, err
	}
	if (comparison.Status != "ahead" && comparison.Status != "identical") || len(comparison.Files) >= compareFileLimit {
		return nil, false, nil
	}
	written := func(name string) bool {
		return name == "" || name == upgradeBaselineFile || name == releaseVersionFile || kernelrelease.IsLockPath(name)
	}
	var paths []string
	for _, file := range comparison.Files {
		if !written(file.Filename) || !written(file.Previous) {
			return nil, false, nil
		}
		paths = append(paths, file.Filename)
	}
	return paths, true, nil
}

type backportPull struct {
	Number    int        `json:"number"`
	URL       string     `json:"html_url"`
	State     string     `json:"state"`
	CreatedAt time.Time  `json:"created_at"`
	MergedAt  *time.Time `json:"merged_at"`
	Head      struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
}

// backports lists the pull requests that passes opened for a version, newest
// first.
func (p *kernelPass) backports(ctx context.Context, version releaseversion.Version) ([]backportPull, error) {
	prefix := kernelBackportPrefix + version.String() + "-"
	var pulls []backportPull
	endpoint := p.r.repo("pulls?state=all&base=" + releasestate.Branch(version) + "&per_page=100")
	err := pages(ctx, p.r, endpoint, func(page []backportPull) {
		for _, pull := range page {
			if pull.Head.Repo.FullName == p.r.repository && strings.HasPrefix(pull.Head.Ref, prefix) {
				pulls = append(pulls, pull)
			}
		}
	})
	slices.SortFunc(pulls, func(a, b backportPull) int { return b.Number - a.Number })
	return pulls, err
}

// closeBackports closes the open backports other than the one numbered keep.
func (p *kernelPass) closeBackports(ctx context.Context, pulls []backportPull, keep int) error {
	for _, pull := range pulls {
		if pull.State != "open" || pull.Number == keep {
			continue
		}
		if err := automationpr.Close(ctx, p.proposals.runner(), p.r.repository, pull.Number, pull.Head.Ref); err != nil {
			return fmt.Errorf("close the superseded backport %s: %w", pull.URL, err)
		}
	}
	return nil
}

// backport proposes the update to the release branch and lets it merge once
// the branch's required check passes.
func (p *kernelPass) backport(ctx context.Context, version releaseversion.Version, head string, update kernelUpdate, pulls []backportPull) (kernelResult, error) {
	release := releasestate.Branch(version)
	summary := strings.Join(update.kernels, " and ")
	if summary == "" {
		summary = "the upgrade baseline"
	}
	// The branch name carries what it changes and the head it changes: a
	// release branch requires an up to date pull request, so a moved head needs
	// a new one.
	hash := sha256.New()
	for _, file := range update.files {
		fmt.Fprintf(hash, "%s\x00%s\x00", file.Path, file.Content)
	}
	content := kernelBackportPrefix + version.String() + "-" + fmt.Sprintf("%x", hash.Sum(nil))[:16] + "-"
	branch := content + head[:min(len(head), 12)]

	// Only the newest one speaks for what somebody decided: a pass closes the
	// older ones itself.
	if len(pulls) > 0 && pulls[0].State == "closed" && pulls[0].MergedAt == nil && strings.HasPrefix(pulls[0].Head.Ref, content) {
		return blocked("The backport of %s was closed without merging. Reopen it to ship these kernels: %s", summary, pulls[0].URL), nil
	}
	var open *backportPull
	for i := range pulls {
		if pulls[i].State == "open" && pulls[i].Head.Ref == branch {
			open = &pulls[i]
		}
	}

	run := p.proposals.runner()
	title := "kernel: update " + summary
	note := "Release-Note: " + title
	for _, key := range update.noteKeys {
		note += "\nRelease-Note-Key: " + key
	}
	first := update.files[0]
	commit, err := automationpr.Publish(ctx, automationpr.Proposal{
		Repository: p.r.repository, Base: head, Branch: branch, ExactBase: true,
		Message: title + "\n\nBackport main's kernel inputs to " + release + ".\n\n" + note + "\n",
		Path:    first.Path, Content: first.Content, Also: update.files[1:], Run: run,
		Matches: func(existing []byte) error {
			if !bytes.Equal(existing, first.Content) {
				return fmt.Errorf("branch %s holds other content at %s; delete it", branch, first.Path)
			}
			return nil
		},
	})
	if err != nil {
		return kernelResult{}, fmt.Errorf("backport %s to %s: %w", summary, release, err)
	}
	if open == nil {
		body := "Backport main's kernel inputs to `" + release + "` so they reach a release. " + p.runNote() + "\n\n" + note + "\n"
		pull, err := automationpr.OpenPull(ctx, run, p.r.repository, branch, release, title, body)
		if err != nil {
			return kernelResult{}, fmt.Errorf("open the backport of %s to %s: %w", summary, release, err)
		}
		open = &backportPull{Number: pull.Number, URL: pull.URL, CreatedAt: p.now()}
	}
	// Superseded backports close only once their replacement exists, so an
	// interrupted pass never leaves the newest one closed.
	if err := p.closeBackports(ctx, pulls, open.Number); err != nil {
		return kernelResult{}, err
	}
	if err := automationpr.EnableAutoMerge(ctx, run, p.r.repository, open.Number, commit); err != nil {
		return kernelResult{}, fmt.Errorf("enable auto-merge of %s: %w", open.URL, err)
	}

	var checks struct {
		Runs []struct {
			Conclusion string
		} `json:"check_runs"`
	}
	if err := p.r.decode(ctx, p.r.repo("commits/"+commit+"/check-runs?check_name="+url.QueryEscape(releaseCheck)+"&per_page=100"), &checks); err != nil {
		return kernelResult{}, err
	}
	for _, check := range checks.Runs {
		if slices.Contains([]string{"failure", "timed_out", "cancelled"}, check.Conclusion) {
			return blocked("%s concluded %s on the backport of %s, so nothing is released: %s", releaseCheck, check.Conclusion, summary, open.URL), nil
		}
	}
	if p.now().Sub(open.CreatedAt) > backportDeadline {
		return blocked("The backport of %s has not merged in %s: %s", summary, backportDeadline, open.URL), nil
	}
	return waiting("The backport of %s is waiting to merge: %s", summary, open.URL), nil
}

func (p *kernelPass) runNote() string {
	return fmt.Sprintf("Written by [Kernel Release](%s/%s/actions/runs/%d).", p.r.server, p.r.repository, p.r.self)
}

// report keeps one open issue for each version that cannot finish, and one
// while passes themselves fail. A version that is moving again keeps its issue
// until it is released.
func (p *kernelPass) report(ctx context.Context, stable releaseversion.Version, results []kernelResult, passErr error) error {
	issues, err := p.r.journeyIssues(ctx, "open", kernelIssueLabel)
	if err != nil {
		return fmt.Errorf("read the report issues: %w", err)
	}
	open := map[string]journeyIssue{}
	for _, issue := range issues {
		if issue.PullRequest == nil {
			open[issue.Title] = issue
		}
	}

	raise := func(title, message string) error {
		body := message + "\n"
		issue, exists := open[title]
		if !exists {
			return p.writeIssue(ctx, "POST", p.r.repo("issues"), map[string]any{
				"title": title, "body": body + "\n" + p.runNote() + "\n",
				"labels": []string{"bug", kernelIssueLabel, "priority: p1"}})
		}
		if strings.HasPrefix(issue.Body, body) {
			return nil
		}
		return p.writeIssue(ctx, "PATCH", p.r.repo(fmt.Sprintf("issues/%d", issue.Number)),
			map[string]any{"body": body + "\n" + p.runNote() + "\n"})
	}
	resolve := func(title string) error {
		issue, exists := open[title]
		if !exists {
			return nil
		}
		delete(open, title)
		return p.writeIssue(ctx, "PATCH", p.r.repo(fmt.Sprintf("issues/%d", issue.Number)),
			map[string]any{"state": "closed", "state_reason": "completed"})
	}

	if passErr != nil {
		return raise(kernelFailing, "A pass failed, so kernel updates may not be released: "+passErr.Error())
	}
	if err := resolve(kernelFailing); err != nil {
		return err
	}
	title := func(version releaseversion.Version) string {
		return kernelIssuePrefix + version.Tag() + kernelIssueSuffix
	}
	for _, result := range results {
		switch result.state {
		case kernelBlocked:
			err = raise(title(result.version), result.message)
		case kernelDone:
			err = resolve(title(result.version))
		}
		if err != nil {
			return err
		}
	}
	// Publishing a version ends its report, whichever way it got there.
	for name := range open {
		tag, ok := strings.CutPrefix(name, kernelIssuePrefix)
		tag, suffixed := strings.CutSuffix(tag, kernelIssueSuffix)
		version, err := releaseversion.ParseTag(tag)
		if ok && suffixed && err == nil && compareFinal(version, stable) <= 0 {
			if err := resolve(name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *kernelPass) writeIssue(ctx context.Context, method, endpoint string, payload map[string]any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = p.r.runner()(ctx, body, "api", "--method", method, endpoint, "--input", "-")
	if err != nil {
		return fmt.Errorf("report on GitHub: %w", err)
	}
	return nil
}
