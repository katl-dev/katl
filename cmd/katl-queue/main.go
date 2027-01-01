// Command katl-queue manages pull requests in the GitHub merge queue: it shows
// the queue, checks that a pull request merges cleanly over everything queued
// ahead of it, enqueues it, watches the queue, and explains removals.
//
// It is a development tool and is not part of KatlOS.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/katl-dev/katl/internal/checkoutcheck"
	"github.com/katl-dev/katl/internal/retry"
)

const usage = `usage: katl-queue <command> [arguments]

Commands:
  status            list merge-queue entries, PRs waiting to join and the
                    lifecycle state of each open PR, and name queued PRs whose
                    squash commit lacks their current title or description
  check PR          simulate merging PR over main and the queue ahead of it,
                    and against each PR waiting to join the queue, in either order
  enqueue PR [--allow-pending-conflict]
                    check PR, then enable auto-merge so it joins the queue; a
                    PR in a native stack is queued with the open PRs below it
                    in one request, after their required checks pass;
                    --allow-pending-conflict enqueues it despite a conflict with
                    a PR waiting to join, accepting that the queue removes
                    whichever of the two joins second. A PR into a
                    release/<version> branch gets rebase auto-merge instead, so
                    its commits land as they are; each needs a Release-Note
                    trailer, and review approval is not checked
  dequeue PR        remove PR from the merge queue and turn off its auto-merge,
                    or say why GitHub refuses
  stack submit PR|BRANCH PR|BRANCH [PR|BRANCH...]
                    open a PR for each branch that has none, then create or
                    extend a native stack from them listed bottom to top, and
                    report any member whose required check has failed
  watch [PR...]     report queue state changes until the PRs merge or leave
                    (default: everything queued or with auto-merge enabled);
                    a PR given by number that is in a native stack is followed
                    with the open PRs below it, which watch restacks and queues
                    again, once per enqueue, when a merge below removes them;
                    it names, as status does, a queued PR whose squash commit
                    lacks its current title or description
  watchd [--interval 60s] [--notify]
                    poll GitHub for registered watches and save their results
  wait PR [--timeout D]
                    wait for a merge through watchd
  wait --resume ID [--timeout D]
                    reattach to one wait or replay its recorded verdict (kept 7 days)
                    without re-evaluating it. After every push, run a fresh
                    katl-queue wait PR.
  watches           list registered watches and recent results from watchd
  why PR            explain why a Katl PR was removed from the queue
  review post PR FILE
                    record a review verdict on the pull request
  plan [--milestone M] [--apply | --next]
                    order ready PRs for the queue, holding conflicting ones;
                    --apply makes an autopilot pass, --next lists startable issues
  autopilot [--milestone M] [--apply] [--once] [--interval D]
                    rebase held PRs, enqueue what merges cleanly, dequeue
                    unmergeable entries and explain ejections
  labels [--marker-author LOGIN] [--milestone M] [--apply]
                    set each open PR's state label (automerge or blocked/<reason>)
                    from its state and remove stale ones; autopilot --apply does
                    the same
  prune-runs [--apply]
                    cancel CI runs of merge groups the queue no longer holds
  ci-cost [--since DATE] [--workflow NAME] [--limit N] [--json]
                    report runner-minutes, runner wait, merge-group wall time
                    and failing jobs across completed workflow runs
  parents [--days N]
                    report parent issue reconciliation and the issue burndown
  cache [--apply] [--json]
                    report Actions cache usage against .github/cache-policy.json;
                    --apply deletes the entries outside policy
  issue             check and file issues through scripts/katl-issue

plan and autopilot only report unless given --apply, which needs --milestone.
labels and prune-runs only report unless given --apply.

A PR in the merge queue, or on auto-merge with no failed required check on its
head, carries automerge. Any other open PR carries one blocked/<reason>, the
first that applies:
  blocked/dependency  it waits for a stack parent, or its Hold: line reads "after #N"
  blocked/maintainer  its Hold: line names a maintainer
  blocked/fix-round   a review of its head requests changes
  blocked/checks      a required check failed on its head
  blocked/conflict    it conflicts with main or a queued PR
  blocked/review      a review is requested, or its paths require one that is
                      not recorded for its head
  blocked/ejected     the merge queue removed it, or someone dequeued it, and the
                      head has not changed since
  blocked/enqueue     a stacked PR with nothing else in its way waits for its
                      checks or for enqueue
  blocked/unknown     nothing above explains it; katl-queue comments on what to check
A Hold: line that names neither dependency nor maintainer gives no reason of
its own. blocked/gate set by hand stays until someone removes it, and no reason
above replaces it. blocked/maintainer set by hand stays while no reason is
derived.
cache exits 1 when usage that remains exceeds a family budget or the alert
threshold.

A "Hold: <reason>" line in a PR body holds the PR out of the queue. The
orchestrator adds it while a PR awaits VM gates or a journey, and deletes it
when they pass.

Exit status is 1 when check finds a conflict, enqueue, dequeue or stack submit
refuses,
stack submit finds a failed required check, or a watched PR leaves the queue
without merging, and 2 on any other error.
wait exits 0 when the PR merges, 1 when it needs action, and 2 when there
is no verdict. A timeout only ends the client invocation.
`

// errConflict marks an outcome that has already been reported to the
// operator and only needs a failing exit status.
var errConflict = errors.New("conflict")

const checkoutChecked = "KATL_QUEUE_CHECKOUT_CHECKED"

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "--run-from-checkout" {
		args = args[1:]
		if err := runFromCheckout(args); err != nil {
			os.Exit(commandStatus(err, os.Stderr))
		}
	}

	signals := []os.Signal{os.Interrupt}
	if len(args) > 0 && (args[0] == "watchd" || args[0] == "wait") {
		signals = append(signals, syscall.SIGTERM)
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	if os.Getenv(checkoutChecked) != "1" {
		checkoutcheck.Warn(ctx, os.Stderr, checkoutcheck.Queue)
	}
	code := commandStatus(run(ctx, args, os.Stdout, os.Stderr), os.Stderr)
	stop()
	os.Exit(code)
}

// Home Manager uses this entry point for interactive invocations. If the
// checkout has a launcher, replace the process to preserve signals and status.
func runFromCheckout(args []string) error {
	root := checkoutcheck.Root(context.Background())
	if root == "" {
		return nil
	}
	script := filepath.Join(root, "scripts", string(checkoutcheck.Queue))
	if _, err := os.Stat(script); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	// Warn before launching because the checkout may predate this check.
	checkoutcheck.Warn(context.Background(), os.Stderr, checkoutcheck.Queue)
	return syscall.Exec(script, append([]string{script}, args...), append(os.Environ(), checkoutChecked+"=1"))
}

func commandStatus(err error, stderr io.Writer) int {
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errConflict):
		return 1
	default:
		fmt.Fprintln(stderr, "katl-queue:", err)
		return 2
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errors.New("missing command")
	}
	command, args := args[0], args[1:]
	if command == "-h" || command == "--help" || command == "help" {
		fmt.Fprint(stdout, usage)
		return nil
	}

	if command == "issue" {
		return issueCommand(ctx, args, stdout, stderr)
	}
	flags := flag.NewFlagSet("katl-queue "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	if command == "ci-cost" {
		return ciCostCommand(ctx, flags, args, stdout)
	}
	if command == "review" {
		return reviewCommand(ctx, args, stdout)
	}
	if command == "stack" {
		return stackCommand(ctx, args, stdout)
	}
	if command == "parents" {
		return parentsCommand(ctx, flags, args, stdout)
	}
	if command == "cache" {
		return cacheCommand(ctx, flags, args, stdout, stderr)
	}
	interval := time.Minute
	var (
		milestone, markerAuthor  string
		applyChanges, next, once bool
		notify, allowPending     bool
		resume                   string
		timeout                  time.Duration
	)
	switch command {
	case "watch", "watchd":
		flags.DurationVar(&interval, "interval", interval, "time between polls")
		if command == "watchd" {
			flags.BoolVar(&notify, "notify", false, "send desktop notifications for merges and failures")
		}
	case "enqueue":
		flags.BoolVar(&allowPending, allowPendingFlag, false, "enqueue despite a conflict with a PR waiting to join the queue")
		// flag stops at the first positional argument. Accept PR before flags.
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			args = append(slices.Clone(args[1:]), args[0])
		}
	case "wait":
		flags.StringVar(&resume, "resume", "", "reattach to one attempt without re-evaluating its verdict; after every push, start a fresh katl-queue wait PR")
		flags.DurationVar(&timeout, "timeout", 0, "maximum wait time (0 waits indefinitely)")
		// flag stops at the first positional argument. Accept PR before flags.
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			args = append(slices.Clone(args[1:]), args[0])
		}
	case "plan":
		flags.StringVar(&milestone, "milestone", "", "limit to this milestone")
		flags.BoolVar(&applyChanges, "apply", false, "make the changes an autopilot pass would")
		flags.BoolVar(&next, "next", false, "list issues that can be started")
	case "prune-runs":
		flags.BoolVar(&applyChanges, "apply", false, "cancel the runs instead of reporting them")
	case "labels":
		flags.StringVar(&markerAuthor, "marker-author", "", "read queue markers from this login (default: authenticated user)")
		flags.StringVar(&milestone, "milestone", "", "limit to this milestone")
		flags.BoolVar(&applyChanges, "apply", false, "change the labels instead of reporting the changes")
	case "autopilot":
		flags.StringVar(&milestone, "milestone", "", "limit to this milestone")
		flags.BoolVar(&applyChanges, "apply", false, "make the changes instead of reporting them")
		flags.BoolVar(&once, "once", false, "run one pass and exit")
		flags.DurationVar(&interval, "interval", interval, "time between passes")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	numbers, err := parseNumbers(flags.Args())
	if err != nil {
		return err
	}

	needOne := func() error {
		if len(numbers) != 1 {
			return fmt.Errorf("%s takes exactly one pull request number", command)
		}
		return nil
	}
	switch command {
	case "status", "watch":
		if command == "status" && len(numbers) > 0 {
			return errors.New("status takes no arguments")
		}
	case "prune-runs":
		if len(numbers) > 0 {
			return errors.New("prune-runs takes no arguments")
		}
	case "labels":
		if len(numbers) > 0 {
			return errors.New("labels takes no arguments")
		}
	case "plan", "autopilot":
		if len(numbers) > 0 {
			return fmt.Errorf("%s takes no arguments", command)
		}
		if next && applyChanges {
			return errors.New("--next only lists issues; it cannot be combined with --apply")
		}
		if err := applyScope(command, milestone, applyChanges); err != nil {
			return err
		}
	case "check", "enqueue", "dequeue":
		if err := needOne(); err != nil {
			return err
		}
	case "why":
		if err := needOne(); err != nil {
			return err
		}
	case "watchd":
		if len(numbers) > 0 {
			return errors.New("watchd takes no arguments")
		}
		if interval <= 0 {
			return errors.New("--interval must be positive")
		}
		return watchd(ctx, interval, notify, stdout)
	case "wait":
		if timeout < 0 {
			return errors.New("--timeout cannot be negative")
		}
		if flagWasSet(flags, "resume") {
			if resume == "" || len(numbers) != 0 {
				return errors.New("--resume takes a watch ID and cannot be combined with a PR")
			}
			return waitForWatch(ctx, dialWatch, watchRequest{Resume: resume}, timeout, stdout, stderr)
		}
		if err := needOne(); err != nil {
			return err
		}
		if !validPRNumber(numbers[0]) {
			return errPRNumberRange
		}
		return waitForWatch(ctx, dialWatch, watchRequest{PR: numbers[0]}, timeout, stdout, stderr)
	case "watches":
		if len(numbers) > 0 {
			return errors.New("watches takes no arguments")
		}
		return listWatches(ctx, stdout)
	default:
		fmt.Fprint(stderr, usage)
		return fmt.Errorf("unknown command %q", command)
	}

	g := newGH()
	switch command {
	case "why":
		return why(ctx, g, numbers[0], stdout)
	case "status":
		return status(ctx, g, stdout)
	case "check":
		_, pending, err := check(ctx, g, numbers[0], true, stdout)
		if err == nil && len(pending) > 0 {
			return errConflict
		}
		return err
	case "enqueue":
		return enqueue(ctx, g, numbers[0], allowPending, stdout)
	case "dequeue":
		return dequeue(ctx, g, numbers[0], stdout)
	case "watch":
		return watch(ctx, g, numbers, interval, stdout, stderr)
	case "plan":
		if next {
			return nextCommand(ctx, g, milestone, stdout)
		}
		return planCommand(ctx, g, milestone, applyChanges, stdout)
	case "labels":
		g.markerAuthor = markerAuthor
		return labelsPass(ctx, g, milestone, !applyChanges, stdout)
	case "prune-runs":
		return pruneRuns(ctx, g, time.Now(), applyChanges, stdout)
	default:
		return autopilot(ctx, g, milestone, !applyChanges, once, interval, stdout)
	}
}

func flagWasSet(flags *flag.FlagSet, name string) bool {
	set := false
	flags.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

func validPRNumber(n int) bool { return n >= 1 && n <= math.MaxInt32 }

var errPRNumberRange = errors.New("pull request number must be between 1 and 2147483647")

func parseNumbers(args []string) ([]int, error) {
	return parseGitHubNumbers(args, "pull request")
}

func parseGitHubNumbers(args []string, kind string) ([]int, error) {
	var numbers []int
	for _, arg := range args {
		n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(arg), "#"))
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("%q is not a %s number", arg, kind)
		}
		numbers = append(numbers, n)
	}
	return numbers, nil
}

func status(ctx context.Context, g *gh, out io.Writer) error {
	snap, err := g.snapshot(ctx)
	if err != nil {
		return err
	}

	now := time.Now()
	fmt.Fprintf(out, "%s at %s, %d queued\n", snap.Branch, short(snap.BaseOid), len(snap.Entries))
	if len(snap.Entries) > 0 {
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "POS\tSTATE\tPR\tHEAD\tENQUEUED\tTITLE")
		for _, e := range snap.Entries {
			fmt.Fprintf(w, "%d\t%s\t#%d\t%s\t%s\t%s\n", e.Position, e.State, e.PullRequest.Number,
				short(e.PullRequest.HeadRefOid), since(e.EnqueuedAt, now), e.PullRequest.Title)
		}
		w.Flush()
		for _, e := range snap.Entries {
			if pr := e.PullRequest; e.HeadCommit.lacks(pr.Number, pr.Title, pr.Body) {
				fmt.Fprintln(out, staleTextLine(pr.Number))
			}
		}
	}

	if len(snap.Pending) > 0 {
		fmt.Fprintf(out, "\nauto-merge enabled, waiting for checks to join the queue:\n")
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "PR\tHEAD\tENABLED\tTITLE")
		for _, pr := range snap.Pending {
			fmt.Fprintf(w, "#%d\t%s\t%s\t%s\n", pr.Number, short(pr.HeadRefOid), since(pr.AutoMergeRequest.EnabledAt, now), pr.Title)
		}
		w.Flush()
	}
	if len(snap.PRs) == 0 {
		return nil
	}
	w, d, err := readDecision(ctx, g, "")
	if err != nil {
		return err
	}
	reportStacks(out, w.Snapshot, w.Stacks)
	reportStates(out, w, d.Conflicts)
	return apply(ctx, ghEffects{g: g}, dependencyEdits(w), out)
}

// reportStates lists the state of every open pull request katl-queue manages,
// and of drafts.
func reportStates(out io.Writer, w world, conflicts map[int]bool) {
	fmt.Fprintf(out, "\nopen pull requests:\n")
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "PR\tSTATE\tTITLE")
	for _, pr := range w.PRs {
		if pr.Draft || w.eligible(pr) {
			fmt.Fprintf(table, "#%d\t%s\t%s\n", pr.Number, pr.state(conflicts[pr.Number]), pr.Title)
		}
	}
	table.Flush()
}

func since(t, now time.Time) string {
	age := now.Sub(t).Truncate(time.Minute)
	text := strings.TrimSuffix(age.String(), "0s")
	if age < time.Minute {
		text = "<1m"
	}
	return fmt.Sprintf("%s (%s ago)", t.UTC().Format("2006-01-02 15:04Z"), text)
}

// queueRead is one reading of the merge queue, with what judging a pull
// request against it needs.
type queueRead struct {
	snap    queueSnapshot
	objects *scratchObjects
	graph   stacks
}

// readQueue fetches the heads of snap's queue and open pull requests, and
// reads their stacks, taking any in known as read. The caller closes the
// result's objects.
func (g *gh) readQueue(ctx context.Context, snap queueSnapshot, known ...nativeStack) (queueRead, error) {
	objects, err := g.queueObjects(ctx, snap, snap.openHeads()...)
	if err != nil {
		return queueRead{}, err
	}
	graph, err := g.stacks(ctx, snap, known...)
	if err != nil {
		objects.Close()
		return queueRead{}, err
	}
	return queueRead{snap: snap, objects: objects, graph: graph}, nil
}

// admit judges whether the pull request can join the queue behind ahead, the
// pull requests that are about to join before it, and reports the outcome. A
// non-empty refusal says why it cannot. Otherwise, if comparePending, admit
// also reports the conflicts with pull requests waiting to join.
func (r queueRead) admit(ctx context.Context, g *gh, pr prResponse, ahead []queuedPR, comparePending bool, out io.Writer) (refusal string, pending []pendingConflict, err error) {
	// A pull request already in the queue is not being admitted.
	if pr.MergeQueueEntry == nil {
		owed, err := g.reviewOwed(ctx, r.objects, r.snap, pr.Number, pr.HeadRefOid)
		if err != nil {
			return "", nil, err
		}
		if owed != "" {
			fmt.Fprintf(out, "#%d %s\n", pr.Number, owed)
			return owed, nil, nil
		}
	}

	queue := stackQueue(append(queueOf(r.snap), ahead...), r.graph)
	approved, err := g.stackApprovals(ctx, r.objects, r.snap, queue, r.graph, []int{pr.Number})
	if err != nil {
		return "", nil, err
	}
	if wait := stackWait(r.graph[pr.Number], queue, pr.Number, approved); wait.Blocker != 0 {
		fmt.Fprintf(out, "#%d %s\n", pr.Number, wait.Reason)
		return wait.Reason, nil, nil
	}
	candidate := queuedPR{Number: pr.Number, Head: pr.HeadRefOid, Parents: parentNumbers(r.graph[pr.Number].open)}
	sim, err := simulate(ctx, r.objects, r.snap.BaseOid, queue, candidate)
	if err != nil {
		return "", nil, err
	}
	reportSimulation(out, r.snap, candidate, sim)
	switch {
	case sim.MissingParent != 0:
		return fmt.Sprintf("waits for parent #%d to merge or queue ahead without conflicts", sim.MissingParent), nil, nil
	case !sim.clean() && sim.ConflictWith == 0:
		return "conflicts with " + r.snap.Branch, nil, nil
	case !sim.clean():
		return fmt.Sprintf("conflicts with #%d", sim.ConflictWith), nil, nil
	case !comparePending:
		return "", nil, nil
	}

	pending, err = pendingConflicts(ctx, r.objects, r.snap, queue, candidate, r.graph)
	if err != nil {
		return "", nil, err
	}
	reportPendingConflicts(out, pr.Number, pending)
	return "", pending, nil
}

// check simulates merging the pull request over the queue and against each
// pull request waiting to join it, and reports the outcome. It returns
// errConflict, after reporting it, when the pull request conflicts with the
// base or the queue, and otherwise the conflicts with waiting pull requests.
func check(ctx context.Context, g *gh, number int, comparePending bool, out io.Writer) (prResponse, []pendingConflict, error) {
	return checkFor(ctx, g, number, comparePending, false, out)
}

// checkFor is check, and when enqueuing also refuses a pull request that is
// not yet queued and whose state does not allow it.
func checkFor(ctx context.Context, g *gh, number int, comparePending, enqueuing bool, out io.Writer) (prResponse, []pendingConflict, error) {
	snap, err := g.snapshot(ctx)
	if err != nil {
		return prResponse{}, nil, err
	}
	pr, err := g.pullRequest(ctx, number)
	if err != nil {
		return pr, nil, err
	}
	if pr.Merged || pr.State != "OPEN" {
		return pr, nil, fmt.Errorf("#%d is %s", number, strings.ToLower(pr.State))
	}
	listed := slices.IndexFunc(snap.PRs, func(p prResponse) bool { return p.Number == number && p.HeadRefOid == pr.HeadRefOid })
	if listed < 0 {
		return pr, nil, fmt.Errorf("#%d changed while reading the queue; try again", number)
	}
	read, err := g.readQueue(ctx, snap)
	if err != nil {
		return pr, nil, err
	}
	defer read.objects.Close()
	refusal, pending, err := read.admit(ctx, g, pr, nil, comparePending, out)
	if err == nil && refusal == "" && enqueuing && pr.MergeQueueEntry == nil {
		if refusal, err = g.handRefusal(ctx, read.objects, snap, snap.PRs[listed]); refusal != "" {
			fmt.Fprintf(out, "#%d %s\n", number, refusal)
		}
	}
	if err == nil && refusal != "" {
		err = errConflict
	}
	return pr, pending, err
}

func reportSimulation(out io.Writer, snap queueSnapshot, candidate queuedPR, sim simulation) {
	number := candidate.Number
	over := snap.Branch + " " + short(snap.BaseOid)
	for _, n := range sim.Applied {
		over += fmt.Sprintf(" + #%d", n)
	}
	fmt.Fprintf(out, "simulated #%d (%s) over %s\n", number, short(candidate.Head), over)
	for _, n := range sim.Evicted {
		fmt.Fprintf(out, "note: #%d cannot build over the queue ahead of it, so it was left out\n", n)
	}

	switch {
	case sim.MissingParent != 0:
		fmt.Fprintf(out, "#%d waits for parent #%d to merge or queue ahead without conflicts\n", number, sim.MissingParent)
		return
	case sim.clean():
		fmt.Fprintf(out, "#%d merges cleanly\n", number)
		return
	case sim.ConflictWith == 0:
		fix := "rebase it"
		if len(candidate.Parents) > 0 {
			fix = "restack it and the pull requests below it"
		}
		fmt.Fprintf(out, "#%d conflicts with %s; %s onto origin/%s:\n", number, snap.Branch, fix, snap.Branch)
	default:
		// A conflict with a pull request about to join has no position yet.
		position := ""
		for _, e := range snap.Entries {
			if e.PullRequest.Number == sim.ConflictWith {
				position = fmt.Sprintf(" (queue position %d)", e.Position)
			}
		}
		fmt.Fprintf(out, "#%d conflicts with #%d%s:\n", number, sim.ConflictWith, position)
	}
	for _, path := range sim.Conflicts {
		fmt.Fprintf(out, "  %s\n", path)
	}
}

func enqueue(ctx context.Context, g *gh, number int, allowPending bool, out io.Writer) error {
	return enqueueAtHead(ctx, g, number, "", allowPending, out)
}

// enqueueAtHead queues the pull request, and for a stacked one every unmerged
// pull request below it. A pull request into a release branch gets rebase
// auto-merge instead, and only when asked for by hand. A non-empty head is the
// one the pull request must still have, and marks a caller that has already
// decided to enqueue it and does not wait for checks.
func enqueueAtHead(ctx context.Context, g *gh, number int, head string, allowPending bool, out io.Writer) error {
	// GitHub refuses auto-merge for a stacked pull request.
	_, stacked, err := g.stackOf(ctx, number)
	if err != nil {
		return err
	}
	if stacked {
		return enqueueStack(ctx, g, number, head, allowPending, g.recordAdmissions, out)
	}

	target, err := g.pullRequest(ctx, number)
	if err != nil {
		return err
	}
	if releaseBranch(target.BaseRefName) {
		// Only autopilot passes a head, and it leaves release branches alone.
		if head != "" {
			return fmt.Errorf("#%d targets %s, which only an enqueue by hand manages", number, target.BaseRefName)
		}
		return enqueueRelease(ctx, g, target, out)
	}

	pr, pending, err := checkFor(ctx, g, number, head == "", true, out)
	if errors.Is(err, errConflict) {
		fmt.Fprintf(out, "refusing to enqueue #%d\n", number)
	}
	if err != nil {
		return err
	}
	if head != "" && pr.HeadRefOid != head {
		return fmt.Errorf("#%d changed before enqueue; run the plan again", number)
	}
	if e := pr.MergeQueueEntry; e != nil {
		fmt.Fprintf(out, "#%d is already queued at position %d (%s)\n", number, e.Position, e.State)
		return nil
	}
	if head == "" {
		if err := admitPending(out, number, pending, allowPending); err != nil {
			return err
		}
	}

	if err := g.enableAutoMerge(ctx, number, pr.HeadRefOid); err != nil {
		return err
	}

	if !waitQueued(ctx, g, number, out) && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// awaitEntry gives GitHub a moment to show the pull request's queue entry,
// which it adds asynchronously.
func (g *gh) awaitEntry(ctx context.Context, number int) (prResponse, error) {
	wait, cancel := context.WithTimeout(ctx, queueJoinWait)
	defer cancel()
	backoff := retry.NewBackoff(cmp.Or(g.readDelay, defaultReadDelay), cmp.Or(g.readDelay, defaultReadDelay))
	// A failed read is retried like a missing entry; neither is an error.
	return retry.Await(wait, &backoff, func(ctx context.Context) (prResponse, bool, error) {
		pr, err := g.pullRequest(ctx, number)
		return pr, err == nil && pr.MergeQueueEntry != nil, err
	}, func(error) bool { return true })
}

// waitQueued reports where the pull request joined the queue. It does not join
// at all until its own required checks pass.
func waitQueued(ctx context.Context, g *gh, number int, out io.Writer) bool {
	pr, err := g.awaitEntry(ctx, number)
	if err == nil {
		fmt.Fprintf(out, "#%d queued at position %d (%s)\n", number, pr.MergeQueueEntry.Position, pr.MergeQueueEntry.State)
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	fmt.Fprintf(out, "#%d auto-merge enabled; it joins the queue once its required checks pass\n", number)
	return false
}

// queueJoinWait bounds the look for a merge-queue entry after enqueueing.
const queueJoinWait = 10 * time.Second

func watch(ctx context.Context, g *gh, numbers []int, interval time.Duration, out, errOut io.Writer) error {
	// Only pull requests asked for by number are queued again.
	var stacks *stackWatch
	if len(numbers) > 0 {
		stacks = &stackWatch{
			g:       g,
			rebaser: rebaser{local: ".", remote: g.remoteURL(), auth: httpsCredential, env: os.Environ()},
			out:     out,
			errOut:  errOut,
		}
	} else {
		snap, err := g.snapshot(ctx)
		if err != nil {
			return err
		}
		for _, e := range snap.Entries {
			numbers = append(numbers, e.PullRequest.Number)
		}
		for _, pr := range snap.Pending {
			numbers = append(numbers, pr.Number)
		}
		if len(numbers) == 0 {
			fmt.Fprintln(out, "nothing is queued or waiting to join the queue")
			return nil
		}
	}

	explain := func(ctx context.Context, number int) ([]string, error) {
		var report strings.Builder
		if err := reportUnmergeable(ctx, g, number, &report); err != nil {
			return nil, err
		}
		return strings.Split(strings.TrimSuffix(report.String(), "\n"), "\n"), nil
	}
	// The first poll covers every pull request watch follows.
	var watched []int
	poll := func(ctx context.Context, active []int) (map[int]prResponse, error) {
		if watched == nil {
			watched = slices.Clone(active)
		}
		prs, err := g.pullRequests(ctx, active)
		if err != nil {
			return nil, err
		}
		if err := g.watchStacks(ctx, watched, prs, out); err != nil {
			return nil, err
		}
		return prs, nil
	}
	return follow(ctx, numbers, poll, explain, stacks, interval, out, errOut)
}

func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func why(ctx context.Context, g *gh, number int, out io.Writer) error {
	pr, err := g.pullRequest(ctx, number)
	if err != nil {
		return err
	}
	obs := observe(pr)
	if obs.Merged || obs.Removal == nil {
		for _, line := range describe(obs) {
			fmt.Fprintln(out, line)
		}
		whyUnmergeable(ctx, g, obs, out)
		if !obs.Merged {
			fmt.Fprintf(out, "#%d has not been removed from the merge queue\n", number)
		}
		return nil
	}

	removal := *obs.Removal
	fmt.Fprintf(out, "#%d removed from the queue at %s: %s\n", number, removal.CreatedAt.Format(time.RFC3339), removal.Reason)
	if obs.InQueue || obs.blocked() {
		for _, line := range describe(obs) {
			fmt.Fprintf(out, "since then: %s\n", line)
		}
		whyUnmergeable(ctx, g, obs, out)
	}
	checks := removal.failedChecks()
	if len(checks) == 0 {
		if removal.BeforeCommit != nil {
			fmt.Fprintf(out, "no failed checks on merge-group commit %s\n", short(removal.BeforeCommit.Oid))
		}
		return nil
	}

	var runs []int64
	byRun := map[int64][]failedCheck{}
	for _, c := range checks {
		if _, ok := byRun[c.RunID]; !ok {
			runs = append(runs, c.RunID)
		}
		byRun[c.RunID] = append(byRun[c.RunID], c)
	}
	for _, run := range runs {
		var excerpts map[string][]string
		if run != 0 {
			log, err := g.failedRunLog(ctx, run)
			if err != nil {
				fmt.Fprintf(out, "could not read the failed log of run %d: %v\n", run, err)
			}
			excerpts = errorExcerpts(log, 8)
		}
		needArtifacts := run != 0 && !slices.ContainsFunc(slices.Collect(maps.Values(excerpts)), explainsTestFailure)
		for _, c := range byRun[run] {
			fmt.Fprintf(out, "\n%s %s\n  %s\n", strings.ToLower(c.Conclusion), c.Name, c.DetailsURL)
			for _, line := range excerpts[c.Name] {
				fmt.Fprintf(out, "  | %s\n", line)
			}
			delete(excerpts, c.Name)
		}
		// Jobs whose log name differs from their check name.
		var rest []string
		for job := range excerpts {
			rest = append(rest, job)
		}
		sort.Strings(rest)
		for _, job := range rest {
			fmt.Fprintf(out, "\n%s\n", job)
			for _, line := range excerpts[job] {
				fmt.Fprintf(out, "  | %s\n", line)
			}
		}
		if needArtifacts {
			reportArtifactFailures(ctx, g, run, out)
		}
	}
	return nil
}

// whyUnmergeable names the entry ahead that an unmergeable entry conflicts
// with. Naming it needs a checkout to simulate in, so a failure is reported
// rather than ending the explanation.
func whyUnmergeable(ctx context.Context, g *gh, obs observation, out io.Writer) {
	if !obs.unmergeable() {
		return
	}
	if err := reportUnmergeable(ctx, g, obs.Number, out); err != nil {
		fmt.Fprintf(out, "could not name the entry #%d conflicts with; run why from the Katl checkout: %v\n", obs.Number, err)
	}
}

// reportArtifactFailures prints go test failures from the diagnostics
// artifacts of a run, which hold the test log that the job log lacks.
func reportArtifactFailures(ctx context.Context, g *gh, run int64, out io.Writer) {
	logs, err := g.runArtifactLogs(ctx, run)
	if err != nil {
		fmt.Fprintf(out, "could not read the diagnostics artifacts of run %d: %v\n", run, err)
	}
	for _, name := range slices.Sorted(maps.Keys(logs)) {
		lines := testLogExcerpt(logs[name], 8)
		if len(lines) == 0 {
			continue
		}
		fmt.Fprintf(out, "\ngo test failures in artifact %s\n", name)
		for _, line := range lines {
			fmt.Fprintf(out, "  | %s\n", line)
		}
	}
}

// applyScope refuses an --apply that would change pull requests without a
// milestone to confine it: a pass pushes to branches and dequeues entries, which
// should never reach every open pull request by default.
func applyScope(command, milestone string, apply bool) error {
	if apply && milestone == "" {
		return fmt.Errorf("%s --apply changes pull requests, so it needs --milestone to say which; run it without --apply to see what it would do", command)
	}
	return nil
}
