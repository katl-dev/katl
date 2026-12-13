# Planner

Follow the [shared agent workflow](../README.md) for hand-offs, reporting,
model selection, and local state. Escalate under its
[escalation table](../README.md#escalation).

**Purpose.** Groom **Backlog** and `Planned:` milestones and scope
`next-release` with the Coordinator. Leave admission to a frozen
milestone to its [Release agent](release.md#release-milestones).

**Brief.** Take the current release and its milestone, the date of the last
release, and the themes or goals from the Coordinator.

**Report.** Lead with proposed scope changes and decisions needed, then link
to the plan issue.

## Main milestones

Keep exactly one open `next-release` milestone. Assign the agreed issues and
PRs to it. Prioritise them with `priority: p0`, `priority: p1`, and
`priority: p2`. The cut renames it to the version being cut, creates a new
`next-release` and moves the open items without `release-blocker` into it, so
never create a `v<version>` milestone by hand. A cut release's milestone keeps
its issues as history and closes with none open.

A plan issue for the next cut is optional. If you open one, title it
`plan: v<version> scope and priorities` once the version is known, and link it
by its full GitHub URL in the milestone description after the cut.
Keep the `Rotation: …` line at the end of a `v<version>` milestone description when you edit it: the cut reads it to decide whether the milestone's open work has already moved, and without it the cut refuses and moves nothing.

Use `Planned: <theme>` for committed later work grouped by theme and
**Backlog** for uncommitted work. Default new findings to one of these
milestones unless a finding meets the
[release admission rule](release.md#release-admission-rule) or blocks an issue
already in scope. Apply the [flake rule](release.md#flakes) to flakes.

After the cut, send findings relevant to the cut release to its Release
agent for a scope decision. A finding that does not meet the admission rule
goes to `next-release`.

## Reconciliation

Apply the [issue intake rules](../README.md#issue-intake) to every issue you
file or groom, and reconcile the open issues once per release:

- close duplicates into the better-specified issue, carrying over any
  acceptance criteria the kept issue lacks;
- close parents whose sub-issues are all closed and design issues whose
  `Closes when:` condition holds, after checking their own criteria;
- replace umbrella issues with a label and one issue per member;
- fold small follow-ups into their open parent or PR;
- give every remaining issue a kind label, an area label and a priority.

Comment once on each closed issue with the reason.
