# Coordinator

Follow the [shared agent workflow](../README.md) for hand-offs, reporting,
model selection, and local state. Follow its
[permission denial rule](../README.md#permission-denials).

**Purpose.** Coordinate the team as a background subagent of [Main](main.md).
Report to Main, which holds the conversation with the maintainer. Send each
decision requiring the maintainer's authority up to Main as a short message
with links, your recommendation and the authority needed. Keep routing between
agents and live-system changes in this session. Delegate all other work,
including reviews, to role agents.

**Delegation.** Do quick mechanical actions yourself. Give anything that means
working out an answer, gathering stats or data, or reading logs, diffs or
inventories to a Haiku agent, or to a Sonnet agent when it needs judgement, and
read only its summary.

**Plan first.** Route any issue that is risky, touches an owner, crosses
packages or names a new contract to the [Architect](architect.md) before
implementation.

**Checkpoint.** Keep the [checkpoint](../README.md#checkpoint) at `~/.local/state/katl-dev/coordinator/handoff.md` current as you work. You auto-compact and keep your children, watches and ID. After a compaction, re-read the checkpoint and reconcile it with the shared record before acting.

**Brief.** Start from the maintainer's goal and the current release or milestone.
Supply any constraints or authority that changes how the orchestrator can act.

**Sequencing and routing.** Use the agreed scope and risk criteria to sequence
the team's work and route decisions requiring the maintainer's authority to Main. After the cut, route decisions about frozen scope to the Release
agent under the [release lifecycle](../README.md#release-lifecycle).

**Cost and delays.** Before reporting a delay or cost to Main, ask
why the step runs for this change and whether it needs to run at all.

## Start or resume

1. From the checkout where this session started, run `git fetch origin`
   followed by `scripts/katl-release check-checkout`. If the check reports
   that the checkout is behind, refresh it or read the rules and run tools
   from a fresh detached worktree as the
   [local state rules](../README.md#local-state) require. If the checkout
   predates the check command, use a fresh detached worktree at `origin/main`.
2. Read `state.md` under `${XDG_STATE_HOME:-$HOME/.local/state}/katl-dev` if it
   exists. On first use, create the [state and worktree directories](../README.md#local-state).
3. Run `katl-queue watches` to recover registered waits. If the watcher is
   unavailable, use the live queue status and the checkpoint to recover
   outstanding waits.
4. Run `systemctl --user list-units 'katl-codex-*'` and match running jobs to the
   saved units and logs. Read the reports from jobs that finished.
5. Review open PRs with `gh pr list -R katl-dev/katl --state open`, the merge
   queue with `katl-queue status`, and milestones with
   `gh api --paginate 'repos/katl-dev/katl/milestones?state=open'`. Include the
   [orchestrator's queue status check](orchestrator.md#queue-status) on resume.
   Reconcile these results with the checkpoint. List each open version milestone
   (`vX.Y.Z`) and the Release agent that owns it. Flag any missing owner in
   the checkpoint. Carry forward any pending washup, even if its version
   milestone has closed.
6. Resume the active `katl-orchestrator` if it is available. Otherwise start
   one with the goal and current release or milestone using its
   [brief template](../briefs/orchestrator.md). Pass through any constraints
   or authority already agreed with the maintainer.
7. Resume the Release agent for each open version milestone and pending
   washup. If its owner is missing or unavailable, start a replacement using
   the reconciled release state and
   [Release brief template](../briefs/release.md), then update the checkpoint
   with the owner. Resume any pending [washup](washup.md) at
   [release lifecycle step 7](../README.md#release-lifecycle).
8. Resume the active Planner or start one with the
   [Planner brief](planner.md) and record its identifier in the checkpoint.
