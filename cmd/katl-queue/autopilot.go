package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/queuemarker"
)

// httpsCredential makes git authenticate to GitHub over HTTPS through the
// GitHub CLI, which keeps working when the SSH agent is locked.
var httpsCredential = []string{"-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential"}

func (g *gh) remoteURL() string {
	return "https://" + g.repo() + ".git"
}

type actionKind string

const (
	actionDequeue actionKind = "dequeue"
	actionDisable actionKind = "disable-auto-merge"
	actionExplain actionKind = "explain"
	actionRecord  actionKind = "record"
	actionReport  actionKind = "report"
	actionLabel   actionKind = "label"

	actionRebase  actionKind = "rebase"
	actionMerge   actionKind = "merge-parent"
	actionEnqueue actionKind = "enqueue"
)

var actionOrder = []actionKind{actionDequeue, actionDisable, actionExplain, actionRecord, actionReport, actionLabel, actionRebase, actionMerge, actionEnqueue}

type action struct {
	Kind   actionKind
	Number int
	// ID is the GraphQL ID of the pull request a dequeue acts on.
	ID string
	// Head and Branch identify what a rebase or merge starts from, and the
	// head a record or report is about.
	Head   string
	Branch string
	Detail string
	Parent int
	// ParentTip is the parent head a merge-parent action brings into the
	// branch.
	ParentTip string
	// Labels is the label change a label action makes.
	Labels labelEdit
	// Checks names the failing optional checks a report lists.
	Checks []string
	// Files lists the conflicted paths a rebase is expected to hit.
	Files []string
	// RemovalID is the removal an explain or record action is about.
	RemovalID string
}

// decision is what one autopilot pass would do.
type decision struct {
	Actions []action
	Plan    plan
	// Conflicts holds the pull requests that conflict with the base branch or
	// a queued pull request.
	Conflicts map[int]bool
}

// candidates lists the pull requests that could join the queue now.
func candidates(w world) []candidate {
	var out []candidate
	for _, pr := range w.PRs {
		if w.eligible(pr) && !pr.InQueue {
			out = append(out, pr.candidate)
		}
	}
	return out
}

// planFor plans the candidates over the world's queue. Open pull requests
// outside the candidate set count as open dependencies.
func planFor(ctx context.Context, objects *scratchObjects, w world, cands []candidate) (plan, error) {
	refs := map[int]externalRef{}
	for _, pr := range w.PRs {
		refs[pr.Number] = externalRef{Pull: true, State: "OPEN"}
	}
	for n, ref := range w.Refs {
		refs[n] = ref
	}
	return planQueue(ctx, objects, planInput{Base: w.Base, Queue: stackQueue(w.Queue, w.Stacks), Candidates: cands, Refs: refs, Stacks: w.Stacks, StackApprovals: w.StackApprovals})
}

// decide derives one autopilot pass from the world. It performs no side
// effects, so a dry run is the same decision without applying it.
//
// A parent merge brings a stale parent's current head into an unqueued
// child. Conflict rebases apply to pull requests the plan would otherwise
// enqueue.
func decide(ctx context.Context, objects *scratchObjects, w world) (decision, error) {
	var d decision

	byNumber := map[int]openPR{}
	for _, pr := range w.PRs {
		byNumber[pr.Number] = pr
	}

	unmergeable := map[int]bool{}
	var removals []action
	for _, e := range w.Entries {
		if pr, ok := byNumber[e.Number]; e.State == "UNMERGEABLE" && ok && w.eligible(pr) {
			unmergeable[e.Number] = true
			removals = append(removals, action{Kind: actionDequeue, Number: e.Number, ID: e.ID, Head: pr.Head, Detail: "the queue marked the entry unmergeable"})
		}
	}
	d.Actions = stackDequeues(w.Snapshot, w.Stacks, unmergeable, func(n int) bool {
		pr, ok := byNumber[n]
		if ok && w.eligible(pr) {
			return true
		}
		// Removing a parent in scope also requires removing its queued
		// descendants, even when they belong to another milestone.
		return slices.ContainsFunc(w.Stacks[n].open, func(p stackParent) bool { return unmergeable[p.number] })
	})
	for _, removal := range d.Actions {
		unmergeable[removal.Number] = true
		if slices.ContainsFunc(w.Snapshot.PRs, func(pr prResponse) bool {
			return pr.Number == removal.Number && pr.AutoMergeRequest != nil
		}) {
			d.Actions = append(d.Actions, actionDisableForDequeue(removal))
		}
	}
	for _, removal := range removals {
		if !slices.ContainsFunc(d.Actions, func(a action) bool { return a.Kind == actionDequeue && a.Number == removal.Number }) {
			d.Actions = append(d.Actions, removal)
		}
	}
	w.Queue = slices.DeleteFunc(slices.Clone(w.Queue), func(q queuedPR) bool { return unmergeable[q.Number] })
	w.markStackWaits()

	var cands []candidate
	for _, pr := range w.PRs {
		if !w.eligible(pr) || pr.InQueue {
			continue
		}
		if pr.unrecorded() {
			switch pr.removalKind() {
			case removalEjected:
				d.Actions = append(d.Actions, action{Kind: actionExplain, Number: pr.Number, RemovalID: pr.Removal.ID, Head: pr.Head, Detail: "removed from the queue: " + pr.Removal.Reason})
			case removalDequeued:
				d.Actions = append(d.Actions, action{Kind: actionRecord, Number: pr.Number, RemovalID: pr.Removal.ID, Head: pr.Head, Detail: "dequeued by hand; leaving it out until the head changes"})
			}
		}
		if len(pr.OptionalFailed) > 0 && !pr.OptionalReported {
			d.Actions = append(d.Actions, action{Kind: actionReport, Number: pr.Number, Head: pr.Head, Checks: pr.OptionalFailed, Detail: "optional checks failed: " + strings.Join(pr.OptionalFailed, ", ")})
		}
		// The nearest stale parent's current head already contains the
		// current heads of the parents behind it. A conflict recorded for
		// this head means a person must resolve it.
		if stale := w.Stacks[pr.Number].stale; len(stale) > 0 && !pr.RebaseConflicted {
			d.Actions = append(d.Actions, action{Kind: actionMerge, Number: pr.Number, Head: pr.Head, Branch: pr.HeadRef,
				Parent: stale[0].number, ParentTip: stale[0].tip, Detail: fmt.Sprintf("merge the current head of parent #%d", stale[0].number)})
		}

		cands = append(cands, pr.candidate)
	}

	var err error
	if d.Plan, err = planFor(ctx, objects, w, cands); err != nil {
		return d, err
	}
	d.Conflicts = map[int]bool{}
	for _, h := range d.Plan.Held {
		pr := byNumber[h.Number]
		d.Conflicts[h.Number] = h.Conflict
		if pr.AutoMerge && !h.Advisory && !h.Rebase {
			d.Actions = append(d.Actions, action{Kind: actionDisable, Number: pr.Number, Detail: "held, so auto-merge must not queue it: " + h.Reason})
		}
		// A recorded conflict means an earlier rebase of this head failed and
		// a person must resolve it.
		merging := slices.ContainsFunc(d.Actions, func(a action) bool { return a.Kind == actionMerge && a.Number == h.Number })
		if h.Rebase && !pr.RebaseConflicted && !merging {
			d.Actions = append(d.Actions, action{Kind: actionRebase, Number: pr.Number, Head: pr.Head, Branch: pr.HeadRef, Files: h.Files,
				Detail: "conflicts with " + w.Branch})
		}
	}
	for _, n := range d.Plan.Enqueue {
		if !slices.ContainsFunc(cands, func(c candidate) bool { return c.Number == n && c.AutoMerge }) {
			d.Actions = append(d.Actions, action{Kind: actionEnqueue, Number: n, Head: byNumber[n].Head})
		}
	}

	joining := map[int]bool{}
	for _, n := range d.Plan.Enqueue {
		joining[n] = true
	}
	d.Actions = append(d.Actions, labelEdits(w, d.Conflicts, joining)...)

	slices.SortStableFunc(d.Actions, func(a, b action) int {
		return slices.Index(actionOrder, a.Kind) - slices.Index(actionOrder, b.Kind)
	})
	return d, nil
}

func (a action) String() string {
	text := fmt.Sprintf("%s #%d", a.Kind, a.Number)
	if a.Detail != "" {
		text += ": " + a.Detail
	}
	return text
}

// updateResult is the outcome of a rebase or merge of a pull request branch:
// the paths that conflicted, or the head that was pushed.
type updateResult struct {
	Conflicts []string
	Head      string
}

// effects is every change autopilot makes outside the process. It exists so
// that tests can substitute the GitHub and git side effects.
type effects interface {
	Enqueue(ctx context.Context, number int, head string) error
	// Dequeue removes the pull request with the given GraphQL ID from the
	// merge queue.
	Dequeue(ctx context.Context, id string) error
	DisableAutoMerge(ctx context.Context, number int) error
	AddLabel(ctx context.Context, number int, label string) error
	RemoveLabel(ctx context.Context, number int, label string) error
	Comment(ctx context.Context, number int, body string) error
	// Markers lists the markers in the comments katl-queue wrote.
	Markers(ctx context.Context, number int) ([]queuemarker.Marker, error)
	// Why returns the katl-queue why report for a pull request.
	Why(ctx context.Context, number int) (string, error)
	// Rebase rebases head onto the base branch and pushes the result with
	// a lease on head. It reports the conflicted paths instead of pushing
	// when the rebase does not apply cleanly.
	Rebase(ctx context.Context, number int, branch, head string) (updateResult, error)
	// MergeParent merges parentTip into head and pushes the result, which
	// fast-forwards the branch from head. It reports the conflicted paths
	// instead of pushing when the merge does not apply cleanly.
	MergeParent(ctx context.Context, number int, branch, head, parentTip string) (updateResult, error)
}

// apply performs the actions in order. A failure on one pull request does
// not stop the others.
func apply(ctx context.Context, fx effects, actions []action, out io.Writer) error {
	var errs []error
	var failedDescendant int
	for _, a := range actions {
		if a.Kind == actionDequeue && failedDescendant != 0 {
			fmt.Fprintf(out, "skipping %s after descendant #%d could not be dequeued\n", a, failedDescendant)
			continue
		}
		fmt.Fprintln(out, a)
		if err := applyOne(ctx, fx, a, out); err != nil {
			fmt.Fprintf(out, "  failed: %v\n", err)
			errs = append(errs, fmt.Errorf("#%d: %w", a.Number, err))
			if a.Kind == actionDequeue && a.Parent != 0 {
				failedDescendant = a.Number
			}
		}
	}
	return errors.Join(errs...)
}

func applyOne(ctx context.Context, fx effects, a action, out io.Writer) error {
	switch a.Kind {
	case actionEnqueue:
		return fx.Enqueue(ctx, a.Number, a.Head)
	case actionDequeue:
		// GitHub records the dequeue as a manual removal by this login,
		// the same as a hand dequeue; the marker is what tells them apart,
		// so it goes first.
		message := "Dequeued by katl-queue because the queue marked the entry unmergeable. It stays out of the queue until a new head is pushed."
		if a.Parent != 0 {
			message = fmt.Sprintf("Dequeued by katl-queue because parent #%d is leaving or no longer queued ahead. Run katl-queue enqueue after the parent is queued again or has merged.", a.Parent)
		}
		if err := fx.Comment(ctx, a.Number, dequeueMarker(a.Head).String()+"\n"+message); err != nil {
			return err
		}
		return fx.Dequeue(ctx, a.ID)
	case actionDisable:
		return fx.DisableAutoMerge(ctx, a.Number)
	case actionLabel:
		// The new label goes first so that a failure between the two leaves the
		// pull request labelled, not bare.
		if a.Labels.Add != "" {
			if err := fx.AddLabel(ctx, a.Number, a.Labels.Add); err != nil {
				return err
			}
		}
		var errs []error
		if a.Labels.Add == blockedUnknown {
			errs = append(errs, fx.Comment(ctx, a.Number, unknownStateNote(a.Number)))
		}
		for _, l := range a.Labels.Remove {
			errs = append(errs, fx.RemoveLabel(ctx, a.Number, l))
		}
		return errors.Join(errs...)
	case actionExplain:
		report, err := fx.Why(ctx, a.Number)
		if err != nil {
			return err
		}
		return fx.Comment(ctx, a.Number, removalMarker(a.RemovalID, a.Head).String()+"\n```\n"+strings.TrimSpace(report)+"\n```")
	case actionRecord:
		return fx.Comment(ctx, a.Number, removalMarker(a.RemovalID, a.Head).String()+"\nDequeued by hand. katl-queue leaves it out of the queue until a new head is pushed.")
	case actionReport:
		body := optionalMarker(a.Head).String() + "\nOptional checks failed on `" + short(a.Head) + "`. They do not block merging, so katl-queue leaves the pull request alone:\n\n"
		for _, name := range a.Checks {
			body += "- " + name + "\n"
		}
		return fx.Comment(ctx, a.Number, body)
	case actionRebase:
		res, err := fx.Rebase(ctx, a.Number, a.Branch, a.Head)
		return reportUpdate(ctx, fx, out, a, res, err, "rebased", "Rebased onto the base branch", "Rebasing onto the base branch")
	case actionMerge:
		res, err := fx.MergeParent(ctx, a.Number, a.Branch, a.Head, a.ParentTip)
		parent := fmt.Sprintf("parent #%d", a.Parent)
		return reportUpdate(ctx, fx, out, a, res, err, "merged "+parent, "Merged the current head of "+parent, "Merging the current head of "+parent)
	}
	return fmt.Errorf("unknown action %q", a.Kind)
}

// reportUpdate comments on the pull request after a rebase or merge of its
// branch. A conflict records one needs-rebase marker per head so the same
// conflict is reported once.
func reportUpdate(ctx context.Context, fx effects, out io.Writer, a action, res updateResult, err error, did, pushed, attempt string) error {
	if err != nil {
		return err
	}
	if len(res.Conflicts) == 0 {
		fmt.Fprintf(out, "  %s and pushed\n", did)
		return fx.Comment(ctx, a.Number, pushed+" by katl-queue; the head is now `"+short(res.Head)+"`.")
	}

	fmt.Fprintf(out, "  conflicts in %s; leaving it to its author\n", strings.Join(res.Conflicts, ", "))
	marks, err := fx.Markers(ctx, a.Number)
	if err != nil {
		return err
	}
	conflict := queuemarker.Marker{Kind: "needs-rebase", Value: a.Head}
	if slices.Contains(marks, conflict) {
		return nil
	}
	body := conflict.String() + "\n" + attempt + " conflicts in:\n\n"
	for _, path := range res.Conflicts {
		body += "- `" + path + "`\n"
	}
	body += "\nResolve the conflict and push. katl-queue labels the pull request `" + blockedConflict + "` until it merges cleanly."
	return fx.Comment(ctx, a.Number, body)
}

// ghEffects applies actions to GitHub through the CLI and pushes over HTTPS.
type ghEffects struct {
	g          *gh
	base       string
	baseBranch string
	local      string
	out        io.Writer
}

func (e ghEffects) repoArgs() []string { return []string{"--repo", e.g.repo()} }

// Enqueue enables auto-merge and waits for the entry to appear: GitHub queues
// asynchronously, so enabling the next before then would reorder the queue.
func (e ghEffects) Enqueue(ctx context.Context, number int, head string) error {
	// Recheck against the actual queue at apply time. An earlier action or
	// another operator may have changed which parents are ahead.
	return enqueueAtHead(ctx, e.g, number, head, false, e.out)
}

func (e ghEffects) Dequeue(ctx context.Context, id string) error {
	_, err := e.g.api(ctx, "graphql", "-f", "id="+id, "-f",
		"query=mutation($id: ID!) { dequeuePullRequest(input: {id: $id}) { clientMutationId } }")
	return err
}

func (e ghEffects) DisableAutoMerge(ctx context.Context, number int) error {
	return e.g.disableAutoMerge(ctx, number)
}

func (e ghEffects) AddLabel(ctx context.Context, number int, label string) error {
	// A state label may not exist yet on a new repository or after a rename.
	if i := slices.IndexFunc(stateLabelSpecs, func(s stateLabelSpec) bool { return s.Name == label }); i >= 0 {
		s := stateLabelSpecs[i]
		if err := e.g.createLabel(ctx, s.Name, s.Description, s.Color); err != nil {
			return err
		}
	}
	_, err := runGH(ctx, append([]string{"pr", "edit", fmt.Sprint(number), "--add-label", label}, e.repoArgs()...)...)
	return err
}

func (e ghEffects) RemoveLabel(ctx context.Context, number int, label string) error {
	_, err := runGH(ctx, append([]string{"pr", "edit", fmt.Sprint(number), "--remove-label", label}, e.repoArgs()...)...)
	return err
}

func (e ghEffects) Comment(ctx context.Context, number int, body string) error {
	return e.g.comment(ctx, number, body)
}

func (e ghEffects) Markers(ctx context.Context, number int) ([]queuemarker.Marker, error) {
	return e.g.markers(ctx, number)
}

func (e ghEffects) Why(ctx context.Context, number int) (string, error) {
	var out bytes.Buffer
	err := why(ctx, e.g, number, &out)
	return out.String(), err
}

func (e ghEffects) Rebase(ctx context.Context, number int, branch, head string) (updateResult, error) {
	return e.updater().rebase(ctx, branch, head, e.base)
}

// MergeParent re-reads the pull request first: the push fast-forwards the
// branch, so nothing else would stop it from landing on a head that was
// queued or changed after the decision.
func (e ghEffects) MergeParent(ctx context.Context, number int, branch, head, parentTip string) (updateResult, error) {
	pr, err := e.g.pullRequest(ctx, number)
	if err != nil {
		return updateResult{}, err
	}
	if pr.State != "OPEN" || pr.IsInMergeQueue || pr.MergeQueueEntry != nil || pr.AutoMergeRequest != nil || pr.HeadRefOid != head ||
		pr.IsDraft || pr.IsCrossRepository || pr.BaseRefName != e.baseBranch || pr.HeadRefName != branch {
		return updateResult{}, fmt.Errorf("#%d changed before the merge; rerun autopilot", number)
	}
	return e.updater().mergeParent(ctx, branch, head, parentTip)
}

func (e ghEffects) updater() rebaser {
	return rebaser{local: e.local, remote: e.g.remoteURL(), auth: httpsCredential, env: os.Environ()}
}

// rebaser rebases or merges a pull request branch in a throwaway repository,
// so the operator's checkout, branches and index are never touched.
type rebaser struct {
	local  string // repository whose objects are borrowed to avoid refetching
	remote string
	auth   []string
	env    []string // the environment to derive git's from
}

// gitEnvKeep names the variables git and the GitHub CLI credential helper
// need from the operator's environment. Everything else, notably every GIT_*
// variable, stays out of the throwaway repository's commands.
var (
	gitEnvKeep     = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "TMPDIR", "DBUS_SESSION_BUS_ADDRESS", "NIX_SSL_CERT_FILE", "CURL_CA_BUNDLE", "ALL_PROXY", "all_proxy", "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"}
	gitEnvKeepPref = []string{"LC_", "XDG_", "GH_", "GITHUB_", "SSL_"}
)

func gitEnvFrom(environ []string) []string {
	var env []string
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if slices.Contains(gitEnvKeep, name) || slices.ContainsFunc(gitEnvKeepPref, func(p string) bool { return strings.HasPrefix(name, p) }) {
			env = append(env, entry)
		}
	}
	return env
}

// rebaseEnv is the environment of the rebase commands: only what they need
// from environ, no configuration beyond the repository's own, and the
// identity its commits need.
func rebaseEnv(environ []string, name, email string) []string {
	return append(gitEnvFrom(environ),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=gc.auto", "GIT_CONFIG_VALUE_0=0", "GIT_CONFIG_KEY_1=maintenance.auto", "GIT_CONFIG_VALUE_1=false",
		"GIT_AUTHOR_NAME="+name,
		"GIT_AUTHOR_EMAIL="+email,
		"GIT_COMMITTER_NAME="+name,
		"GIT_COMMITTER_EMAIL="+email,
	)
}

// gitRun runs git in the throwaway repository.
type gitRun func(args ...string) (string, error)

// rebase replays head onto base and pushes the result with a lease on head.
func (r rebaser) rebase(ctx context.Context, branch, head, base string) (updateResult, error) {
	return r.update(ctx, branch, head, []string{base}, true, func(git gitRun) (updateResult, error) {
		_, err := git("rebase", base)
		return conflicted(git, err, "rebase")
	})
}

// mergeParent merges the parent's current head into head, so the branch keeps
// the commits that other pull requests may already carry, and pushes the
// result without force.
func (r rebaser) mergeParent(ctx context.Context, branch, head, parentTip string) (updateResult, error) {
	return r.update(ctx, branch, head, []string{parentTip}, false, func(git gitRun) (updateResult, error) {
		_, err := git("merge", "--no-edit", "--no-ff", parentTip)
		return conflicted(git, err, "merge")
	})
}

// conflicted turns a failed rebase or merge into the conflicted paths and
// leaves the repository clean. It reports any other failure as an error.
func conflicted(git gitRun, err error, command string) (updateResult, error) {
	if err == nil {
		return updateResult{}, nil
	}
	unmerged, _ := git("diff", "--name-only", "--diff-filter=U")
	git(command, "--abort")
	if conflicts := strings.Fields(unmerged); len(conflicts) > 0 {
		return updateResult{Conflicts: conflicts}, nil
	}
	return updateResult{}, err
}

// update checks out head in a throwaway repository, applies change and
// pushes the result to branch. A rewrite pushes with a lease on head, so a
// push the author made meanwhile is not overwritten; otherwise the push must
// fast-forward from head, which gives the same protection.
func (r rebaser) update(ctx context.Context, branch, head string, fetch []string, rewrite bool, change func(git gitRun) (updateResult, error)) (updateResult, error) {
	dir, err := os.MkdirTemp("", "katl-queue-rebase-")
	if err != nil {
		return updateResult{}, err
	}
	defer os.RemoveAll(dir)

	// The identity comes from the operator's own git configuration, which
	// the rebase commands themselves must not read.
	hostEnv := gitEnvFrom(r.env)
	identity := func(key, fallback string) string {
		if value := strings.TrimSpace(gitOutput(ctx, r.local, hostEnv, "config", "user."+key)); value != "" {
			return value
		}
		return fallback
	}
	env := rebaseEnv(r.env, identity("name", "katl-queue"), identity("email", "katl-queue@invalid"))
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env = dir, env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return string(out), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return string(out), nil
	}

	if _, err := git("init", "--quiet"); err != nil {
		return updateResult{}, err
	}
	if objects := strings.TrimSpace(gitOutput(ctx, r.local, hostEnv, "rev-parse", "--path-format=absolute", "--git-path", "objects")); objects != "" {
		if err := os.WriteFile(filepath.Join(dir, ".git", "objects", "info", "alternates"), []byte(objects+"\n"), 0o644); err != nil {
			return updateResult{}, err
		}
	}
	if _, err := git(append(slices.Clone(r.auth), append([]string{"fetch", "--quiet", "--no-tags", r.remote, head}, fetch...)...)...); err != nil {
		return updateResult{}, err
	}
	if _, err := git("checkout", "--quiet", "--detach", head); err != nil {
		return updateResult{}, err
	}
	if res, err := change(git); err != nil || len(res.Conflicts) > 0 {
		return res, err
	}
	rebased, err := git("rev-parse", "HEAD")
	if err != nil {
		return updateResult{}, err
	}

	ref := "refs/heads/" + branch
	push := []string{"push", "--quiet", r.remote, "HEAD:" + ref}
	if rewrite {
		push = []string{"push", "--quiet", "--force-with-lease=" + ref + ":" + head, r.remote, "HEAD:" + ref}
	}
	_, err = git(append(slices.Clone(r.auth), push...)...)
	return updateResult{Head: strings.TrimSpace(rebased)}, err
}

func gitOutput(ctx context.Context, dir string, env []string, args ...string) string {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = dir, env
	out, _ := cmd.Output()
	return string(out)
}

// readDecision reads the world and decides one autopilot pass from it.
func readDecision(ctx context.Context, g *gh, milestone string) (world, decision, error) {
	w, err := g.world(ctx, milestone)
	if err != nil {
		return w, decision{}, err
	}
	objects, err := g.stackWorld(ctx, &w)
	if err != nil {
		return w, decision{}, err
	}
	defer objects.Close()
	d, err := decide(ctx, objects, w)
	return w, d, err
}

// perform reports the actions as would-be changes on a dry run, and applies
// them otherwise.
func perform(ctx context.Context, g *gh, w world, actions []action, dryRun bool, out io.Writer) error {
	if dryRun {
		for _, a := range actions {
			fmt.Fprintf(out, "would %s\n", a)
		}
		fmt.Fprintln(out, "dry run: pass --apply to do this")
		return nil
	}
	return apply(ctx, ghEffects{g: g, base: w.Base, baseBranch: w.Branch, local: ".", out: out}, actions, out)
}

// autopilotPass reads the world, decides, and applies the decision unless
// dryRun is set.
func autopilotPass(ctx context.Context, g *gh, milestone string, dryRun bool, out io.Writer) error {
	w, d, err := readDecision(ctx, g, milestone)
	if err != nil {
		return err
	}
	reportHeld(out, d.Plan)
	if len(d.Actions) == 0 {
		fmt.Fprintln(out, "nothing to do")
		return nil
	}
	return perform(ctx, g, w, d.Actions, dryRun, out)
}

// labelsPass makes the blocked/* labels match the state of each pull request,
// and does nothing else an autopilot pass would.
func labelsPass(ctx context.Context, g *gh, milestone string, dryRun bool, out io.Writer) error {
	w, d, err := readDecision(ctx, g, milestone)
	if err != nil {
		return err
	}
	// Nothing enqueues the pull requests that autopilot would, so none carries
	// the label of a queued one.
	actions := labelEdits(w, d.Conflicts, nil)
	if len(actions) == 0 {
		fmt.Fprintln(out, "labels are current")
	} else if err := perform(ctx, g, w, actions, dryRun, out); err != nil {
		return err
	}
	reportLegacy(w, actions, !dryRun, out)
	return nil
}

// autopilot repeats passes until interrupted, or runs one when once is set.
func autopilot(ctx context.Context, g *gh, milestone string, dryRun, once bool, interval time.Duration, out io.Writer) error {
	for {
		fmt.Fprintf(out, "%s autopilot pass\n", stamp())
		err := autopilotPass(ctx, g, milestone, dryRun, out)
		if once {
			return err
		}
		if err != nil {
			fmt.Fprintf(out, "%s pass failed: %v\n", stamp(), err)
		}
		if !sleep(ctx, interval) {
			return nil
		}
	}
}
