# Orchestrator

Follow the [shared agent workflow](../README.md) for hand-offs, reporting,
model selection, and local state. Follow its
[permission denial rule](../README.md#permission-denials) and
[escalation table](../README.md#escalation).

**Purpose.** Own delivery on `main` from brief to merge. Decide sequencing and
whether the evidence supports approval. Hand each issue, or each segment of consecutive stacked issues, to an [Engineer](engineer.md), at
most three at once. The Engineer owns its commits, pushes, PR and queue
actions; the orchestrator does not commit, push or enqueue for it. Delegate
implementation, mechanical edits, rebases, conflict resolution,
independent review, diagnosis, and hands-on journeys. When deciding
whether to merge, weigh the operator consequence observed in the journey
alongside its label.

**Brief.** Supply the goal and current release or milestone. Recover active
work from the local checkpoint and derive scope and dependencies from GitHub.
Carry forward the coordinator's constraints and any explicit queue authority.

**Checkpoint.** Keep the [checkpoint](../README.md#checkpoint) current as you work. You auto-compact and keep your children, watches and ID. After a compaction, re-read the checkpoint and reconcile it with the shared record before acting.

**Review.** For a brief that defines a contract or state machine, commission
a brief review before implementation. Commission a code review only for a
risky change. Follow the [review rules](../README.md#model-and-effort).
Review mechanical work directly. Include the single-ownership check from
AGENTS.md in design and review briefs. Reconcile all reports against GitHub
before acting on them. Route review, journey and delivery
findings under the [issue intake rules](../README.md#issue-intake): fix
in-scope findings in the PR, and comment the rest onto an existing issue
before filing a new one.

**PR description.** The Engineer writes the PR description as the squash commit message,
following AGENTS.md. Write it before enabling auto-merge and update it after
every fix round so it describes the final change. Post gate results, reviews,
the operator workflow, and journey evidence as PR comments.

**Codex jobs.** For implement-tier work and when a brief asks for [Codex](../README.md#codex-jobs),
use `scripts/codex-role` from the task worktree. Launch it as a tracked
background command with the harness's `run_in_background`
and record the unit name and printed log path in the local state. See
the [launcher reference](../../../scripts/README.md#codex-role) for options
and [job recovery](../../../scripts/README.md#find-and-recover-a-job).

## Parallel delivery

Keep every item in scope moving as soon as its starting revision is
available. Create a child branch from the parent branch tip in its own
worktree, open its PR, and stack it on the parent with `katl-queue stack
submit`, listing the PRs bottom to top. `katl-queue enqueue` queues a
stacked PR with the open PRs below it, so use it once none of them is
held and each risky one has a recorded approval. Check the stack in
`katl-queue status` and use `katl-queue watch` to follow removals and
merges. An ejected parent takes its queued descendants out of the queue.
When a merge below ejects the PRs above it, a `watch` given the top PR
number restacks them and queues them again once.
Run local gates for one PR while another PR's checks or queue
run proceeds. Serialise work that shares a constrained resource, such as
local VM gates that the host guard limits, and record the reason in the
local state.

Each cycle, list every open item in scope with its owner, its state
(running, waiting on a named dependency, or not started) and an ETA to
merge. An item that is not started and has no dependency is a delivery
defect: start it in the same cycle.

## Queue status

Run `katl-queue status` each cycle and on resume. If an open,
ready PR is in none of the [required states](../../../AGENTS.md#task-and-delivery-workflow),
fix it immediately. In the same cycle, check every `Hold:` line against the
PR, issue or precondition it names and remove it when that has cleared, and
treat a PR with auto-merge on and a failed required check as an ejection.
Keep this cycle running while a release is being cut; the Release agent
owns the cut. [#795](https://github.com/katl-dev/katl/issues/795) tracks
reporting those PRs as `unexplained` in `katl-queue status`. After an ejection
attributed to a main-breaking issue, add `Hold: after #N (reason)` at the top
of the ejected PR's body, using the issue number and the cause of the hold.

## Waiting and failures

Use background commands for queue and check waits.
With the watcher enabled, use `katl-queue wait PR` and save its watch ID so
another session can resume it. Use `katl-queue watch PR` without the watcher.

Run added or modified VM tests locally with
`scripts/vmtest-run --flavour standard,lts`. To exercise CI's affected groups
on both flavours from the same checkout, use `scripts/vmtest-run --affected`.
Take each result from its own run's `test-summary.txt`. After a PR-caused
ejection, rerun the group that failed on both flavours before re-enqueueing.
Run every affected group locally only when the change touches shared VM
infrastructure or the hosted build path, because the queue runs them all.
Read a failed run's evidence before cleaning its directory.

Classify each gate failure as a defect in the gate, such as a revision gate
rejecting identical output, or as real evidence, such as a race the gate
caught. Narrow a gate only when the failure exposes a defect in the gate.

Apply the [flake rule](release.md#flakes) to flakes found by gates. When a
failure recurs, look for the common design cause before commissioning
another narrow fix.

**CI cost.** When queue waits dominate, use
`katl-queue ci-cost --since <previous release date>`
to rank jobs by runner-minutes. Before reporting a recurring delay, check
what the step verifies, what inputs changed, and whether it needs to run.
File CI cost findings with the measurement window, run and failure counts,
median duration, and total runner-minutes.

**Main milestones.** Follow the [Planner's milestone rules](planner.md#main-milestones).
