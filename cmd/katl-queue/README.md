# katl-queue

Use `katl-queue` to check whether a pull request fits the GitHub merge queue,
follow its progress, and diagnose removals. Run it from the Katl checkout in
the Nix development shell, or run `scripts/katl-queue` from the checkout.
Authenticate with `gh auth login` and use a login with permission for any
changes you intend to make. GitHub requests always target `katl-dev/katl`.
You can run commands like `ci-cost` and `status` with the packaged binary from
any directory. Run commands that simulate merges from the Katl checkout.

## Check and follow a pull request

### `status`

Run `katl-queue status` to see queued PRs in order and PRs with auto-merge
enabled that are waiting to enter. It also displays parent-to-child order
for native GitHub stacks and updates the `blocked/dependency` label for
children waiting on parents. It then lists the
[lifecycle state](../../docs/internal/pr-lifecycle.md#states) of each open PR.

The merge queue writes a PR's squash commit, from its title and description,
when it builds that commit: on entering the queue, or later for an entry waiting
beyond the queue's build limit. A change made after that does not reach the
commit. `status` and [`watch`](#watch) name each queued PR whose commit lacks
its current title or description, with the commands that dequeue it and enqueue
it again. For a PR in a stack, enqueue the top PR of the stack, because
dequeuing a PR also removes the ones above it. A change the commit already
holds, or one made while the entry has no commit yet, is not reported. `wait`
and `watches` do not report these changes.

### `check`

Run `katl-queue check 123` before queueing PR 123. The check fetches the
current base, queued heads, and PR head from GitHub, then simulates the
merges with `git merge-tree` in a temporary object store. It leaves the
checkout, branches, and refs untouched. It skips entries that already
conflict with the queue ahead of them and refuses closed or merged PRs.

A PR outside the queue whose paths require review is refused before the
simulation, with status 1, unless a [recorded approval](#review) applies to
it. The refusal says what is missing and names the command that records it.

A conflict exits with status 1 and names the conflicting paths. If the PR
conflicts with the base branch, rebase onto the reported `origin` branch.
If it conflicts with a PR ahead of it, wait for that PR to merge and check
again.

When the PR merges cleanly over the queue, the check also simulates it
against each PR that has auto-merge enabled but has not yet joined the queue.
Either may join first, depending on when its checks finish, so both orders
are simulated. A conflict in either order exits with status 1 and names the
waiting PR and the conflicting paths: the queue removes whichever of the two
joins second. A waiting PR that already conflicts with the queue is left to
the queue and not reported.

### `stack`

Run `katl-queue stack submit feature-a feature-b feature-c` to create a native
GitHub stack, or to add to the top of one. Name each member by its head branch
or, for a PR that exists, by number, and list two or more from bottom to top. Each
branch builds on the head of the one below it. The command does the whole
sequence, so nothing needs doing first or after:

1. It reads GitHub and refuses before its first write if the stack cannot be
   made, as listed below.
2. It opens a ready-for-review PR for each branch that has none, based on the
   branch below it (`main` for the bottom), titled and described by the
   branch's head commit. Edit the title, description and labels afterwards.
3. It sets the base of the bottom PR to `main` and of every other PR to the
   branch below it, removes the footer `gh stack` appends to a PR body, and
   creates or extends the stack.
4. It reads the head of every member and reports any required check that has
   already failed there.

```
#42 opened for feature-b on feature-a
#43 opened for feature-c on feature-b
stack #57: #41 <- #42 <- #43 (created)
```

The stack line ends in `created`, `extended` or `unchanged`. To extend a stack,
list its open members from the bottom, followed by the new ones. A branch and
its PR number name the same member, so run the command again after any failure:
it skips what already holds.

A member whose required check has failed on its head is reported as
`needs attention: #42: required check CI failure on its head: URL`, after the
stack line, and the command exits with status 1. The stack is made; fix the
member and push.

The command exits with status 1 and writes nothing, opening no PR, when:

- a PR is not open, is a draft or comes from a fork, or a branch is not pushed;
- the stack would hold more open PRs than the merge queue builds at once, which
  is the ruleset's `max_entries_to_build`: the queue gives a member above that
  depth no merge group and ejects it when the members below merge. Submit the
  lowest ones the refusal lists, and add the next once the bottom one merges;
- a head does not build on the head of the member below it; rebase it onto the
  branch the refusal names and push;
- a PR is in another stack, the listed order differs from the stack's, or the
  stack merges into a branch other than `main`;
- a PR it would retarget or add is in the merge queue, because GitHub does not
  add a queued PR to a stack. The refusal prints the command that dequeues it;
  `stack submit` never dequeues.

To restack by hand, which `watch` does for a stack it follows: after a lower
PR gets a new head, rebase each branch above it with
`git rebase --onto NEW_PARENT_HEAD OLD_PARENT_HEAD` and force-push with lease,
bottom up. After a lower PR merges, GitHub retargets the lowest open PR to
`main` and can rewrite the branches above it: fetch first and keep the remote
head when GitHub or `watch` rewrote yours. When a branch still carries the
merged commits and no `watch` is recovering the stack, restack it with
`git rebase --onto origin/main OLD_PARENT_HEAD`. Leave the branches alone while
`watch` runs; `wait` does not recover a stack.

When GitHub answers a write with a server error, the command reads GitHub to
learn whether the write took effect instead of sending it again. If the command
fails partway, run it again: it skips what already holds.

### `enqueue`

Run `katl-queue enqueue 123` when the PR is authorized to merge. The command
runs the same simulation and refuses on conflict, and refuses a PR whose
[lifecycle state](../../docs/internal/pr-lifecycle.md#states) does not allow
it. If the PR is already queued,
it reports its position. Otherwise it enables auto-merge. GitHub admits the
PR once its required checks pass. Use `status` or a watch to see whether
admission has happened.

A PR into a `release/<version>` branch, such as a batch with one commit per
backport, never joins the merge queue. `enqueue` enables rebase auto-merge
bound to the head it read, so each commit lands with its message. It refuses a
PR that is closed, a draft, held, gated, has changes requested or a failed
required check, contains a merge commit or a commit without a `Release-Note:`
trailer, is behind its base branch, or already has auto-merge with another
method (run `katl-queue dequeue 123` first). It does not check review approval,
because each backport is reviewed on its own PR.

A PR whose paths require review needs a [recorded approval](#review),
whether or not it is stacked. The automation PRs that update the kernel pins
or the mkosi builder lock need none. `autopilot` and a `watch` that queues a
stack again are held to the same rule. A PR's own approval is not checked
again once it is in the queue, and GitHub queues a PR whose auto-merge was
enabled without `katl-queue` without checking it.

A conflict with a PR waiting to join the queue also refuses. Rebase after
that PR merges, or run `katl-queue enqueue 123 --allow-pending-conflict` to
enable auto-merge anyway and accept that the queue removes whichever PR joins
second.

A PR in a native GitHub stack is queued together with the open PRs below it.
Create the stack with [`stack submit`](#stack). `katl-queue enqueue` on a
stacked PR queues that prefix with a single request and reports the positions,
such as
`stack #57: queued #41 #42 #43 at positions 3-5`, or reports them without a
request when the whole prefix is already queued. GitHub does not accept
auto-merge for a stacked PR, so the command first waits for the required checks
on the heads it adds, printing what it waits for.

The command exits with status 1 and queues nothing when a required check fails,
a PR it would add conflicts, a PR in the prefix has a `Hold:` line or is not
based on the branch of the PR below it, a PR below is a draft or was closed
without merging, a PR it would add or one queued below lacks a recorded
approval that its paths require, or GitHub refuses the request.
`--allow-pending-conflict` applies to every PR the request adds.
Before the request, the command removes the footer `gh stack` appends to a PR
body, which would otherwise reach the squash commit message.

Before the request, the command also records on each PR it adds the head and
base it queues, which `watch` uses to recognize the same change later.

The request binds only the head of the top PR. If a PR joins the queue at a head
other than the one the command admitted, the command removes the entries it
added, comments on each PR, and exits with status 1. Run it again once the new
head is ready. When a stacked PR conflicts with `main`, restack it and the PRs
below it onto `main`.

A branch that builds on another PR's branch without a native stack is not
treated as stacked.

### `dequeue`

Run `katl-queue dequeue 123` to keep a PR out of the merge queue, for example
before pushing to its branch. It turns off auto-merge, which stays off even
when GitHub refuses the rest, removes the queue entry, and confirms that both
are gone. In a stack, GitHub also removes the queued
PRs above it, so queue them again with `enqueue` on the highest. GitHub records
a manual removal, so `autopilot` and `watch` leave that head out until you push
or run `enqueue`.

The command exits with status 1 and reports GitHub's reason, with the PR's base
branch, when GitHub refuses, and when the PR is merged or closed. A PR that is
neither queued nor on auto-merge is reported and left alone.

### `review`

After reviewing a pull request, save the verdict in a JSON file. Use the
reviewed head and its base commit as full 40-character SHAs. The base must
be an ancestor of the reviewed head.

```json
{
  "version": 1,
  "pr": 123,
  "head": "0123456789abcdef0123456789abcdef01234567",
  "base": "123456789abcdef0123456789abcdef012345678",
  "verdict": "changes-requested",
  "summary": "Fix the recovery path before merging.",
  "findings": [
    {
      "severity": "blocker",
      "path": "internal/worker/worker.go",
      "line": 41,
      "title": "Preserve state when a write fails",
      "body": "Keep the previous state available so the operation can be retried."
    }
  ]
}
```

Use version `1` and a verdict of `approved` or `changes-requested`. The
summary and each finding's title and body are required. Finding severity
must be `blocker`, `major`, `minor`, or `note`. The `path` and `line` are
optional. A `changes-requested` verdict requires at least one finding, and
an `approved` verdict cannot include a blocker. Use `"findings": []` for an
approval without findings.

From the Katl checkout, run `katl-queue review post 123 verdict.json` with
GitHub comment access. The command verifies the open PR and its current
head, then posts one comment with the verdict, summary, and findings in
severity order. If the head has changed, review the current head and update
the file. Repeating a post for the same verdict file reports that the
review is already recorded if its comment is still the newest review for
that head. A subsequent verdict can supersede it.

Admission requires an applicable approval for each PR whose paths require
review, including each open parent of a stacked PR. The approval covers the
change that PR makes to its own base branch. `plan` and admission
accept an approval recorded over a base other than the PR's current one only if
the diff over the current base is the same, so a rewound or retargeted base can
make it stale under an unchanged head.
Record selection considers comments from repository members and owners.
A review can carry forward to another head
when the PR diff has the same `git patch-id --stable` as the reviewed diff.
That identity covers each change and its surrounding context lines but not
their line numbers, so a rebase that only shifts a change keeps the review,
while a change to nearby lines, or the same lines added elsewhere, needs a
new one.

### `watch`

Run `katl-queue watch --interval 30s 123 124` to follow two PRs in the
foreground. The default poll interval is one minute. With no PR numbers, the
command follows the PRs that are queued or have auto-merge enabled at startup.
It prints state changes and retries failed polls. An `UNMERGEABLE` entry
conflicts with a PR ahead of it and stays in the queue until GitHub reaches
it or it is dequeued. When a watched PR becomes `UNMERGEABLE`, the watch
simulates it over the entries ahead of it and names the entry it conflicts
with and the conflicting paths. A PR whose required checks failed on its head cannot
join the queue until the head is fixed, so it settles with the failing checks
and their links. When all watched PRs settle, the command exits with status 1
if any failed to merge. The watch also names a queued PR whose
[squash commit lacks its current text](#status), when it first sees that.

If a parent leaves the queue without merging, `watch` removes its queued
descendants and reports the parent that caused each removal. Once the parent
is fixed, run `katl-queue enqueue` on the highest of them to queue the stack
again.

Given the number of a PR in a native stack, `watch` also follows the open PRs
below it. A merge below can remove the PRs above it from the queue with
`merge_conflict` or `stack_invalidated`. The watch then waits for the queue to
settle and for GitHub to retarget the lowest open PR to `main`, restacks the
branches GitHub has not already rebased, force-pushing each with a lease, waits
for their required checks, and queues them again as `enqueue` does. Run it from
the Katl checkout, with permission to push those branches.

The watch queues a stack again once for each `enqueue`, and records that on the
PRs, so a restarted watch does not repeat it. It queues only the change each PR
had when `enqueue` added it. It stops, reports why along with the `why` output,
and leaves the stack to a new `enqueue` when:

- a PR was removed for any other reason, such as failed checks, a timeout or a
  manual dequeue;
- no PR below the removed one merged or is merging, or one was closed without
  merging;
- the stack is removed again after the watch queued it;
- a PR was not queued by `katl-queue enqueue`, or its change differs from the
  one queued;
- a restack conflicts, or `enqueue` refuses the stack;
- a PR is removed for `merge_conflict` and was queued deeper in its stack than
  the number of entries the queue builds at once. GitHub reports this limit as
  a conflict, so queue the PR after those below it have merged.

`watch` waits ten minutes for GitHub to retarget the lowest open PR. GitHub
sometimes does not, and can then refuse both to change that PR's base and to
unstack it. `watch` stops and prints the commands that replace it with a new PR
into `main` carrying only its own commits.

A watch started without PR numbers only reports.

### `why`

Run `katl-queue why 123` after a queue removal. It reports the latest removal
reason, failed merge-group checks and their links, and excerpts from failed
job logs or available VM diagnostics. If the logs cannot be retrieved, use
the reported check links to inspect the run in GitHub. For a PR outside the
queue, it also names any required checks that failed on the head. For an
`UNMERGEABLE` entry, it names the entry ahead that it conflicts with and the
conflicting paths; this simulation needs the Katl checkout, so run `why` there.

## Keep a background wait

### `watchd`

Enable the watcher through the [Home Manager module](../../dev/README.md#programskatl-dev)
to run the daemon with a systemd user socket, or run
`katl-queue watchd --interval 30s --notify` in a user session to run it in the
foreground. Use one daemon per state directory. The poll interval defaults
to one minute and must be positive. `--notify` uses `notify-send` when
available to report merges and outcomes that need action.

With Home Manager, set `programs.katl-dev.watcher.interval` to change the
default `"60s"`. Use a positive whole number followed by `ms`, `s`, `m`,
or `h`. Set `programs.katl-dev.watcher.notify = true` to enable desktop
notifications.

### `wait`

After enabling auto-merge, run `katl-queue wait 123 --timeout 2h`. The
daemon saves the wait and the client prints a resume command to stderr.
Omit `--timeout` to wait indefinitely. Use
`katl-queue wait --resume WATCH_ID --timeout 2h` to reattach after a timeout
or interruption, or replay the recorded verdict. Resume takes a watch ID
without a PR number. It preserves the original verdict, including the head
and time recorded with it. Start a fresh `katl-queue wait 123` after each push.

| Exit status | Meaning |
| --- | --- |
| 0 | The PR merged. |
| 1 | The PR needs action. Read the reported condition. |
| 2 | The invocation has no verdict. Read the error and resume when possible. |

The daemon reports a closed unmerged PR or a departure after it observed the
PR in the queue. Before admission, it also reports conflicts, requested
changes, failed head checks, or auto-merge still being off after two poll
intervals. If the head has no check runs or commit statuses after ten minutes,
close and reopen the PR or push to retrigger CI, then start a fresh wait.
A new observed head restarts that grace period.

### `watches`

Run `katl-queue watches` to list pending waits and recent results. Pending
waits survive daemon restarts and completed results are retained for seven
days.

## Plan and maintain the queue

### `plan`

Run `katl-queue plan --milestone 2026.12.0` to report enqueue order and holds.
Omit `--milestone` for a plan across milestones. The planner simulates eligible
PRs over the default branch, the queue, and the PRs it has already chosen. It
prioritizes `release-blocker`, then `dev-experience`, then other PRs, with
older PRs first within each group.

The planner holds PRs for a `Hold: REASON` line outside a code fence, unresolved
dependencies, conflicts, failed required checks, and queue removals that
require a new head. It also holds a PR that lacks a required review approval,
unless the PR is already on auto-merge. Dependencies come from GitHub
blocked-by links on the PR or the issue it closes, and from `Depends on #N`
in the PR body. Dependencies
in other repositories hold the PR because the planner cannot check them.
A dependency that resolves to a stack parent can be satisfied by that
parent's queue entry.
A failed optional check holds a PR in the plan when another PR depends on it.
Use the [delivery rules](../../AGENTS.md#task-and-delivery-workflow) to decide
when to add or remove a hold.

Use `katl-queue plan --milestone 2026.12.0 --next` to list open, unassigned
issues whose blockers are closed. Use
`katl-queue plan --milestone 2026.12.0 --apply` for one autopilot pass.
`--apply` requires a milestone and cannot be combined with `--next`.

### `autopilot`

Run `katl-queue autopilot --milestone 2026.12.0 --once` to preview one
pass. Add `--apply` to make the reported changes. Apply requires a milestone.
Without `--once`, the command repeats until interrupted. Set
`--interval 2m` to change the default one-minute interval between passes.

Autopilot enables auto-merge for clean PRs, disables auto-merge for blocking
holds other than a pending rebase, dequeues eligible entries marked
`UNMERGEABLE`, and comments on failed or timed-out queue checks. It queues a
clean stacked PR, as `enqueue` does, only on a pass that finds its required
checks passed. It leaves failed checks for you to fix and push. It excludes
drafts, forks, PRs with a `release/*` head or base, and PRs targeting a branch
other than the default branch, unless that branch belongs to the PR below in a
native stack on the default branch.

Autopilot attempts a rebase when a PR would otherwise be ready but conflicts
with the base. It pushes a clean result over HTTPS using `--force-with-lease`
and GitHub CLI credentials. A conflicting rebase gets a comment with the paths,
and autopilot does not rebase that head again. Resolve those conflicts and push.
If the push lease fails, review the new head before making another pass.
Autopilot leaves a stacked PR with open PRs below it for you to restack. It
reports optional failures once per head and leaves auto-merge unchanged for the
optional-failure hold. It also sets each PR's state label, as `labels`
describes.

### `labels`

Run `katl-queue labels` to report the state label each open PR should carry,
and add `--apply` to change the labels; `--milestone` limits the PRs.
`autopilot --apply` makes the same changes, and creates a label that does not
exist yet. Every open PR that katl-queue manages carries exactly one state
label, the rendering of its state in the
[pull request lifecycle](../../docs/internal/pr-lifecycle.md#states). The
command removes every other stale state label and the retired `needs-rebase`
label, adding `blocked/conflict` where the PR still conflicts. It manages the
same PRs as `autopilot`. When no open PR carries `needs-rebase`, the command
says the label is ready to delete.

The PR labels workflow reconciles all open PRs when CI is requested for a
PR, when CI completes, on PR state and review events and on a schedule.
The PR label events workflow signals changes that do not start CI. It has
no write permissions. The trusted job runs on main in the `pr-labels`
environment. It uses the shared `katl-bot` credentials
(`KATL_AUTOMATION_CLIENT_ID` and `KATL_AUTOMATION_PRIVATE_KEY`) to request a
token for this repository. The token reads queue and check state and can
write issues and pull requests. The default token cannot request queue reads.
It uses `--marker-author` with the repository
variable `KATL_QUEUE_MARKER_AUTHOR` to recognise queue markers from the
login that runs autopilot, stack and watch commands. Other logins’ markers are ignored.
Review records retain their own author checks. The labels App posts any
blocked/unknown explanations. Leave the local timer off while Actions owns labels.

For a local alternative with Home Manager, set
`programs.katl-dev.labels.enable = true` to run `katl-queue labels --apply` from
a systemd user timer one minute after login and then every
`programs.katl-dev.labels.interval` (default `"2m"`, counted from the end of
each pass). The timer runs as your GitHub login, as the watcher does, because
the markers katl-queue left in comments are read by author.

### `prune-runs`

Run `katl-queue prune-runs` to preview cancellations, then add `--apply` to
cancel. The command considers unfinished CI merge-group runs at least two minutes
old and selects those whose queue ref disappeared or points at a different
commit. If the ref listing is empty while the queue has entries, or the
required GitHub reads fail, it cancels nothing. The
[pruning workflow](../../.github/workflows/prune-merge-runs.yml) also runs this
command.

### `ci-cost`

Run `katl-queue ci-cost --limit 10` to report CI cost and queue time across
every workflow for the last seven days. Set `--since 2026-11-01` for an
inclusive start date at midnight UTC, or `--workflow ci.yml` to report one
workflow; `--workflow` accepts a filename, display name, or ID, and an
ambiguous display name needs the filename or ID. Add `--json` for structured
output. The report covers completed runs created in the window and has five
tables:

- Each workflow's runs, failed and cancelled runs, runner-minutes, and runner
  wait: the 50th and 90th percentiles and the maximum of the time from a job
  being queued to its start.
- Each workflow's merge-group runs by conclusion, with the 50th and 90th
  percentile wall time of successful ones, from creation to completion.
- Failed and cancelled merge-group runs counted by the first job of their last
  attempt to finish unsuccessfully. A job that hit its time limit shows as
  cancelled under its own name. A group cancelled from outside, for example
  when the queue replaced it, shows whichever job stopped first.
- Job names and job prefixes ranked by runner-minutes, per workflow. These
  include timed attempts from reruns and omit skipped jobs and jobs that never
  reached a runner.

Percentiles are nearest-rank, so each is a duration that occurred. A `--limit`
of zero shows all rows in each ranking; the limit applies to the
failing-job, job and prefix rankings. GitHub server errors and dropped
connections are retried with backoff, so one failed request does not abort a
long report; an error that persists, or any other error, ends the command and
names the request.

### `parents`

Run `katl-queue parents` from the checkout with GitHub read access. The report
lists open parents whose sub-issues are all closed, parents with no sub-issue
created, closed, or reopened in the last seven days, and open parents and
design issues missing a `Closes when:` line. A design issue can identify itself
with a `Design:` or `Design review:` line, or a Markdown heading named
**Design** or **Proposal**.

The report also lists open parents and design issues whose named
`Closes when:` references have all resolved. Issues satisfy a reference when
closed, and PRs satisfy one when merged. Use `#123`, `owner/repo#123`, or a
GitHub issue or PR link. Check any additional conditions in the issue body
before closing it.

The burndown covers 14 UTC dates including today. Use `--days N` to change the
window. Open counts reflect the end of each day and the report time for
today. Reopens add to the open count, and each closure counts on the date it
occurred. Milestone totals use each issue's milestone at the time of the
report. The daily CI health job includes both reports in its summary.

### `cache`

Run `katl-queue cache` from the checkout root to compare the repository's
Actions cache entries with [`.github/cache-policy.json`](../../.github/cache-policy.json).
It prints each family's usage against its budget and lists the entries outside
policy: those saved off the policy's save ref, those matching no family, and
keys beyond a family's `max_generations`, where the keys restored most recently
are kept. Add `--apply` to delete those entries, each reported on standard
error as it happens; it refuses unless the local policy file matches the
default branch's copy exactly. Add `--json` for
structured output. The command exits with status 1 when the entries that
remain exceed a family's budget or the policy's alert threshold. The
[CI health workflow](../../.github/workflows/ci-health.yml) runs it daily with
`--apply`.

### `issue`

Use `scripts/katl-issue new` to check a draft before filing it and
`scripts/katl-issue report` to review existing issues. Follow the
[issue intake command reference](../../dev/issue-intake.md).

### `help`

Run `katl-queue --help` or `katl-queue help` for the command list. Run
`katl-queue watch --help`, for example, for that command's flags.

## State, logs, and recovery

- The checkout wrapper builds `_build/katl-queue`. Simulations, automatic
  rebases, and downloads for diagnostic excerpts use temporary directories
  that the command removes when it finishes.
- Queue entries, check results, and CI logs live on GitHub. Autopilot stores
  head-specific markers in PR comments to distinguish its own dequeues from
  manual removals and avoid repeating reports.
- The daemon stores `watches.json`, `rate-limit.json`, and `watch.lock`
  in `${XDG_STATE_HOME:-$HOME/.local/state}/katl-queue`. Clients connect
  through `$XDG_RUNTIME_DIR/katl-queue/watch.sock`.
- Foreground commands report to the terminal. For the Home Manager watcher,
  read `journalctl --user -u katl-queue-watch.service`. If the socket is
  unavailable, use a user session and start it with
  `systemctl --user start katl-queue-watch.socket`. A lock error can indicate
  another running daemon, so check the service before starting a foreground
  instance.
- If GitHub requests fail, check `gh auth status` and repository access. For
  a background wait, restore access and resume the saved watch.
