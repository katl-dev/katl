# Katl agent workflow

Every role follows the delivery, testing, and user-journey rules in
[AGENTS.md](../../AGENTS.md). GitHub is the shared record for scope, release
milestones, holds, dependencies, review, and journey results. The local
checkpoint lets a new session recover the work.

Find tool usage and setup in the [development tool index](../README.md).

File GitHub issues only through `scripts/katl-issue new`. Review its matches
before confirming a distinct issue, recording a recurrence, or adding detail to
an existing issue. Planners can run `scripts/katl-issue report` or read the
daily Issue intake workflow summary. See the [issue command reference](../issue-intake.md).

## Model and effort

[`policy.toml`](policy.toml) is the source of truth for the model and effort
of each tier, the Codex defaults of each role, and the host cap on concurrent
implementation jobs. The table below describes the tiers; when the two
disagree, the file is right. `scripts/katl-policy show` prints the effective
policy and its version.

| Tier | Model | Work |
| --- | --- | --- |
| `main` | Claude Sonnet, low effort | Front desk for the maintainer: status, decisions, running the Coordinator |
| `orchestrator` | Claude Sonnet, high effort | Team lead: delivery on `main`, queue cycle and routing |
| `coordinator` | Claude Opus, medium effort | Release ownership, scope and approval decisions |
| `architect` | Claude Opus, medium effort | Implementation plan for one non-trivial change |
| `implement` | Claude Sonnet, high effort; Codex `gpt-6.2-sol` through [`scripts/codex-role`](../../scripts/README.md#codex-role), medium effort, on request | Delivery, fix rounds and debugging |
| `implement-planned` | Claude Sonnet, medium effort | Delivery with an Architect plan |
| `implement-mechanical` | Claude Haiku | Planned mechanical change: renames, moves, wording, config edits |
| `design-review` | Claude Fable, medium effort | Design-heavy briefs, brief reviews, contract reviews and independent code review |
| `mechanical` | Claude Sonnet, low effort | Rebases, gates, watching, journeys, re-checks, planning and washup evidence |
| `search` | Claude Haiku | Explore and log-reader |
| `verifier` | Claude Haiku | Builds, tests and linters |

Plan first. Output tokens are the most expensive part of delivery, and
implementers produce most of them. A plan from the [Architect](roles/architect.md)
removes the unknowns, so a cheaper implementer suffices. A change needs a plan
when it is risky, touches an owner, crosses packages or names a new contract;
the Coordinator routes it to the Architect before implementation. An
implementer that meets a design question the plan does not answer stops and
returns it to the Architect.

On a few planned PRs in the extensions launch set, the [Engineer](roles/engineer.md)
is trialling a split of the plan between itself and Haiku implementers.

A local override, `${XDG_STATE_HOME:-$HOME/.local/state}/katl-dev/policy.local.toml`,
applies a same-day change without a PR. It has the policy's schema plus its
own `version`, a required `reason` and an optional `expires` (an RFC 3339
date-time such as `2026-12-01T00:00:00Z`). Each field it names replaces the
repository value and the others are kept. Naming a tier or role the
repository does not define is an error. An override past its `expires` is
ignored with a warning. The effective version joins both, for example `r1+l2`.
Make a change durable with a PR that edits `policy.toml` and raises its
`version`.

| Role | Tier |
| --- | --- |
| [Main](roles/main.md) | `main` |
| [Coordinator](roles/coordinator.md) | `coordinator` |
| [Architect](roles/architect.md) | `architect` |
| [Orchestrator](roles/orchestrator.md) | `orchestrator` |
| [Release](roles/release.md) | `coordinator` |
| [Planner](roles/planner.md) | `mechanical` |
| [Engineer](roles/engineer.md) | `implement-planned` when an Architect plan exists, `implement-mechanical` for planned mechanical work, else `implement` |
| [Delivery](roles/delivery.md), the Codex implementer prompt used only when a brief asks for Codex | Codex `delivery` |
| [Reviewer](roles/reviewer.md) | `design-review`, or `mechanical` for a [re-check](#declare-a-second-tier) |
| [Debugger](roles/debugger.md) | `implement` |
| [Rebase](roles/rebase.md) | `mechanical` |
| [Journey](roles/journey.md) | `mechanical` |
| [Washup](roles/washup.md) | `mechanical` |

### How a policy change reaches agents

Edit `policy.toml` and merge it, or edit the local override. Send no
message. `scripts/codex-role` reads the effective policy at every launch, and
a `PreToolUse` hook on the `Agent` tool in
[`.claude/settings.json`](../../.claude/settings.json) runs
`scripts/katl-policy check-spawn`, which denies a spawn whose model differs
from its tier's and names the expected model and policy version. The hook
allows the spawn, with a warning, when the policy tool cannot run. Running
jobs finish under the policy they started with. The `model:` line of an agent
definition under [`.claude/agents/`](../../.claude/agents/) must match its
tier, since the hook also judges a spawn that names no model by that line.

### Declare a second tier

Some agent types may run on a second tier. The spawn names that tier's model,
and the first line of its prompt is exactly the declaration below.

| Agent type | Second tier | First line of the prompt |
| --- | --- | --- |
| `katl-engineer`, `implementer` | `implement-mechanical` | `Planned mechanical change: #ISSUE`, with the number of the issue that holds the plan |
| `katl-reviewer` | `mechanical` | `Re-check of approved head: SHA`, with the approved head as 7 to 40 lowercase hex digits, only for a [re-check](#model-and-effort) |

The hook checks the form of the line and cannot verify what it declares.
Never put the re-check line on a first review: a risky change gets that review
from the `design-review` tier. A re-check that finds new behavior beyond the
findings ends there, and a new `design-review` spawn reviews it.

The `autoCompactWindow` frontmatter of the Coordinator, orchestrator, Main and Engineer definitions needs Claude Code v2.1.296 or later.

Commission an independent code review, from the design and review tier, only
for a risky change as AGENTS.md defines it; that review gates auto-merge. Do
not add a second review from another model. A brief that defines a contract or
state machine gets one brief review before implementation, and no code review
unless the change is risky.

Reviews report blockers for the PR to fix. Record other findings under the
[issue intake rules](#issue-intake) as follow-ups, without a fix round.

When an approved PR gets a new head, an identical patch (`git patch-id
--stable`) needs no review. Otherwise a mechanical-tier check compares the new
head with the findings and the approved head, and decides whether the approval
still holds. Ask the design and review tier again only when the new head adds
behavior beyond the findings.

Send fix rounds on one PR to the same implementer job or session while its
context is modest. Start a fresh agent for a new PR, or when the context has
grown large.

## Codex jobs

The implement tier runs through `scripts/codex-role`. Use `scripts/codex-role`
from the task worktree; the repository's Claude permissions deny direct Codex
launches. See the [launcher reference](../../scripts/README.md#codex-role) for
job arguments, report recovery, and
[GitHub credential setup](../../scripts/README.md#provision-github-read-access).

## Local state

Use `${XDG_STATE_HOME:-$HOME/.local/state}/katl-dev` for coordination state.
Create the directory and its worktree root on first use. The coordinator reads
the state on startup. The orchestrator and Release agent update it as their
jobs start, finish, or change hands.

| Path | Contents |
| --- | --- |
| `state.md` | Active orchestrator, Planner, and other agent identifiers, open version milestones and their Release agent identifiers, pending washups and their Release agent identifiers, issue and PR links, worktree paths, running unit names and log paths, queue watch IDs, and the next action and owner. |
| `logs/` | Codex job reports, retained across session and worktree cleanup. |
| `worktrees/` | Linked worktrees for scoped tasks and a trusted `origin/main` checkout for cleanup. |
| `evidence/` | Retained investigation evidence, managed by the [evidence tool](../../scripts/README.md#katl-dev-evidence) under `~/.local/state/katl-dev` in the passwd home. |

Reconcile the checkpoint with running jobs and GitHub before acting on it.

- Call `gh` plainly. Never set, prefix or override `GH_CONFIG_DIR` or
  `GH_TOKEN`, even to their current value; the permission system blocks it so
  that agents cannot use other GitHub credentials.
- Never write `GH_CONFIG_DIR=` or `GH_TOKEN=` in a command, even in an
  `echo`, nor `gh auth token`.
- Never `cd` to a glob or a variable. List the matches first with
  `ls -d GLOB`, then read by literal full path.
- Keep reads, removals and GitHub calls in separate plain commands.
- Remove only literal paths.
- Put scripts and patterns that quote blocked commands in files written with
  the Write tool.

Read `AGENTS.md` and `dev/agents`, and run `katl-queue`, `katl-release`,
`katl-dev-evidence` and the cleanup scripts, from a worktree at the current
`origin/main`. A checkout that a session happens to start in may be many
commits behind; refresh it or use a fresh detached worktree under
`worktrees/` before acting.

Start or resume a session by fetching `origin/main` and running
`scripts/katl-release check-checkout`. The check compares the checkout with
the fetched ref and reports the commit gap and any differences in the rules
or tool sources. The three tools also check their own sources when invoked.

Create every worktree under `worktrees/`. Never keep a worktree, or anything
else needed for more than a day, under `/tmp`, including the session
scratchpad. Hosts age out files under `/tmp`: a typical systemd-tmpfiles rule
deletes every entry not modified for two days. A long-lived worktree there loses
its untouched tracked files and then its `.git` link, while recently edited
files survive, so the damage is easy to miss.

### Retain investigation evidence

Keep only small, same-day files in the session scratchpad. Store retained
evidence larger than about 100 MB, such as harness state or downloaded CI
logs, in an entry allocated by `katl-dev-evidence new <owner>/<name>`.
Use the issue number as the owner for issue-scoped work and include the
entry path in the hand-off.

Keep VM runs in the run directories managed by `scripts/vmtest-run` and
`scripts/vmtest-clean`. A run writes its evidence record to its own entry,
`vmtest/<run-id>`; if working data must outlive its run directory, copy it
into that entry and pin the entry with `katl-dev-evidence keep` before
cleaning the run. Use the [evidence tool](../../scripts/README.md#katl-dev-evidence)
to list, retain, and release stored entries.

## Hand-offs

### Checkpoint

The checkpoint is current state, rewritten in place and kept under 120 lines. It holds the running agents with their IDs and tasks, open items one row each, decisions waiting on someone, and next actions. Update it on every spawn, stop, merge, ejection or decision, and delete a row when its item closes. History goes to GitHub, which the checkpoint links; never append narrative.

The coordinator routes related delivery follow-ups to the active orchestrator
as one scoped item. When starting an orchestrator, use the
[Orchestrator brief template](briefs/orchestrator.md).

The orchestrator hands each Engineer one issue, or one stack segment of
consecutive stacked issues, and runs at most three Engineers at once. It does
not commit, push or enqueue for them. It reviews their reports, decides
sequencing, and commissions the reviews and re-checks an Engineer asks for.

The orchestrator gives each agent one task with a self-contained brief, a
worktree, the exact revision or starting state, and relevant GitHub links.
Scope each delivery task to one PR and its focused gates. Start independent
work from the merged base while the queue runs. For dependent work, use
the parent branch as the starting revision and stack the child PR on the
parent with `katl-queue stack submit`. Check the report and GitHub state
before ending the agent's task. Use a fresh brief and agent for follow-up
work.

- **Engineer** owns its issue or stack segment from brief to merge: it
  commits, pushes its own PR branch, opens the PR, follows the queue and
  commissions the journey. It hands back to the orchestrator as its
  [role](roles/engineer.md) describes.
- **Delivery** is the Codex implementer prompt. A Codex job returns the scoped
  work in its worktree with proposed PR text to the Engineer that launched it,
  who reviews, commits and publishes.
- **Reviewer** reports to the orchestrator when ready or blocked. Give a
  verdict for the reviewed brief or revision when available. The orchestrator
  routes fixes and obtains approval for the updated change.
- **Debugger** reports to the orchestrator when ready or blocked. Give the
  proposed fix scope, the behavior a regression test should verify, and any
  evidence or capability still needed.
- **Journey** records exact commands and observed outcomes on the PR, applies
  the journey labels, and files gaps under the rules in AGENTS.md. Return the
  record and any capability gap to the orchestrator, who schedules the fix
  and rerun.

### Release lifecycle

The coordinator confirms the planned cut with the orchestrator. At freeze,
start one Release agent to own the release from the branch cut. The
orchestrator passes the version, branch and cut revision, scope and open
blockers, and any explicit maintainer authority with the
[Release brief template](briefs/release.md). The orchestrator does not take
the Release role; it keeps delivery and its queue cycle running on `main`.

Work for the next release lives in the open `next-release` milestone. The cut
renames it to `v<version>`, creates a new `next-release` and moves the open
non-blockers into it, so delivery after the cut starts in the new milestone.
Follow the [Planner's milestone rules](roles/planner.md#main-milestones).

1. Record the planned version and its Release agent in the checkpoint. Merge
   every release blocker into `main`. While the last blockers are in
   the queue, dispatch a non-publishing candidate from `main` and fix what
   it finds, so that the release-only jobs have run on current inputs before
   the cut.
2. Fetch `origin/main` at the cut and run
   `scripts/katl-release cut VERSION REVISION` with that exact SHA. The
   release branch gets a notes commit that moves `docs/releases/next.md` to
   `<version>.md`, and the command opens a PR with auto-merge that makes the
   same move on `main`. It then rotates the milestones. After it
   confirms the branch head,
   [check the release credential](../../cmd/katl-release/README.md#check-the-release-credential)
   before dispatching a candidate or final release. Start candidate
   qualification from the release branch, never from `main`.
3. Open two issues in the `v<version>` milestone, `Tag v<version>-rc.1` and
   `Tag v<version>`.
4. From then on, the Release agent owns admission to the milestone as release
   coordinator and admits almost nothing under the
   [release admission rule](roles/release.md#release-admission-rule).
5. When the final release is published, record the pending washup and its
   Release agent in the checkpoint, then run
   `scripts/katl-release close-milestone VERSION`. It refuses while the
   milestone has open issues or PRs, so close the tag issues and move or
   close anything left first.
6. The Coordinator runs the [washup](roles/washup.md) with the Release agent
   and decides how its findings change the plans and the next release before
   the usual hand-off. Keep the washup in the checkpoint until the hand-off
   is complete.

If a version will not ship, follow the
[milestone merge procedure](roles/release.md#merge-an-unshipped-milestone).

Creating the tag issues is manual.

Existing series branches such as `release/2026.11.x` remain in use only for
releases already cut on them.

After the cut, delivery continues on `main`. The coordinator routes release
decisions and any explicit maintainer authority to the Release agent. The
Release agent keeps the milestone and checkpoint current and routes admitted
fixes through the orchestrator on `main` first. The orchestrator hands back
merged revisions for the Release agent to cherry-pick through a PR targeting
`release/<version>`. A backport of a `user-facing` change carries the labels
the [journey gate](../../AGENTS.md#user-journey-validation) requires. Keep a PR's source branch outside the
`release/[0-9]*` ruleset, for example `backport/2026.12.1-fix`. Cut the next
version from the then-current `origin/main` SHA because reusing a branch
with cherry-picks would require a force-push or a merge from `main`, both
of which are forbidden.

After the cut, only process changes that block the release land on its
critical path. Route other process changes to the tooling stream.

## Issue intake

GitHub issues are the record of scope, so each one must be distinct, owned
and closable. Every role that files or triages issues follows these rules.

- Search the open issues before filing. When an existing issue covers the
  finding, comment on it instead of opening a near-duplicate.
  [#979](https://github.com/katl-dev/katl/issues/979) tracks a tool that
  enforces this check.
- File a follow-up as its own issue only when it has acceptance criteria and
  a priority and lies outside the current PR's scope. Otherwise fix it in the
  PR, or comment it onto the parent issue.
- Give a small design one issue with a short plan, not a parent with
  sub-issues.
- State the closing condition of every design or parent issue in its body,
  as a `Closes when:` line, and close the issue when the condition holds.
- Group a category, such as recurring flakes, with a label rather than an
  umbrella issue. File each member as its own issue.
- Version milestones hold only the work a release needs. Plan every
  `priority: p1` issue into `next-release`, except theme work: an issue with a `theme:` label carries no milestone,
  its theme team does it as soon as it can, and it ships in the next release
  after it merges. `Planned:` milestones and Backlog hold p2 and below, so
  lower a p1 that neither version will take.

## Escalation

This table decides who settles an event and who hears of it, for every role.
The lead is the agent that commissioned the work, such as the orchestrator or
Release agent for an Engineer.

| Event | Who decides | Who is told |
| --- | --- | --- |
| A gate or check fails, or a review asks for fixes | Engineer | Nobody; recorded on the PR |
| Every merge-queue ejection, with `katl-queue why PR` output | Engineer if `katl-queue why` blames the PR, otherwise the lead, who assigns a root-cause fix | Coordinator, who reports it to Main |
| A third fix round, or the reviewer and Engineer still disagree | Lead, with a one-off Architect decision | Coordinator |
| An unnamed contract or design question, or two changes colliding on one owner | Architect | Lead; recorded on the issue |
| A check failing on an unrelated change | Lead, who assigns a root-cause fix | Coordinator |
| A redesign-worthy finding: related issues that point to a design change | Coordinator | Coordinator, who reports it to Main |
| A scope, milestone or release-blocker change | Coordinator | The maintainer, via Main |
| A permission denial other than a [refusal of form](#permission-denials) | The maintainer | Passed up unchanged; nobody retries |
| An admin change, new authority, or a security issue | The maintainer | The maintainer, via Main; a phone page for security |
| A release published or blocked | Coordinator | The maintainer, via Main, with a phone page |
| A merge or routine progress | Nobody | Nobody; GitHub and the checkpoint record it |

Anything not listed goes one level up: from an agent to its lead, from a lead
to the Coordinator, and from the Coordinator to the maintainer via Main. Add
its row to this table afterwards.

Standing authority is unchanged, including release approval and the Release
agent's [admission to a frozen milestone](roles/release.md#release-admission-rule).

## Reporting

Lead with the finding or decision and link to the evidence. For a queue
ejection, give the PR and the reason from `katl-queue why PR`, the cause if
known, and the fix issue when one is needed. If the cause remains unresolved,
give the current evidence and next action. For a release that is published or
blocked, include the affected revision, evidence, and next action.

- **Engineer** hands back to its lead in under 15 lines, outcome first: `merged
  SHA`, `escalation EVENT` or `blocked REASON`. Then give the PR link, final
  head, review and journey links, the policy version, and a defect's root
  cause.
- **Delivery**, as a Codex job, leads with the outcome, a defect's root cause,
  and any gap.
  Give the worktree and base revision, any existing PR link, the design and
  single owner, material alternatives considered, tests and the incorrect
  behavior each distinguishes, the `go test` exit status, the applicable VM
  gate command, and the public journey commands with their starting state
  and expected results.
- **Reviewer** leads with findings in severity order. Give the file and line,
  trigger, and consequence for each finding, followed by the approve or
  request-changes verdict when available, reviewed brief or SHA, and any
  evidence gaps.
- **Debugger** leads with the root cause or best-supported hypothesis and its
  uncertainty. Give the evidence and run IDs, the violated invariant and its
  owner, explanations the evidence rules out, and the narrowest command or
  observation that would distinguish the remaining hypotheses.
- **Journey** leads with passed, gap, or blocked and the reason. Give the
  tested revision, VM starting state, exact commands and observed outcomes,
  independent state evidence, and links to any gap issue or outstanding check.

### Permission denials

A refusal of form is one whose message faults how the command is written: an unresolved `cd` target; worktree isolation 'too complex' or 'names git in a form'; a hook or spawn check naming the replacement. Rewrite once as it directs, with the same effect and no wider access, and note it in your report. For the built-in removal check, follow its message: use only a safe rewrite it suggests, otherwise drop the removal, finish the rest and report it. Everything else is a refusal of the action or target, including a bare 'has been denied', auto mode, a user rejection, any refusal of the rewrite, and anything unclear: stop and pass it up; nobody retries or does it for you. A form refusal does not make the files it named off limits. Never reword to get a protected path or credential past a rule.

Never perform a denied action for another agent, which is permission
laundering. Pass a refusal of an action or target up under the
[escalation table](#escalation) and take further action on it only on the
maintainer's explicit instruction.
