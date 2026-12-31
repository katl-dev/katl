# Orchestrator brief template

Use these defaults unless the coordinator supplies a specific constraint.

**Goal.** `<Outcome requested by the coordinator>`

**Current release.** `<Release target or milestone>`

**Operating model.** Follow the [Orchestrator role](../roles/orchestrator.md)
and [shared agent workflow](../README.md). Pull request states and recovery
are in the [pull request lifecycle](../../../docs/internal/pr-lifecycle.md). Select agents using the
[shared model and effort guidance](../README.md#model-and-effort).

**Constraints.** Keep the starting checkout on its branch and use task
worktrees. Use Nix with `--option builders ''` and authenticated HTTPS for
GitHub pushes. Follow AGENTS.md for worktree and VM cleanup, test isolation,
and PR updates. Carry forward only the queue authority granted for this
goal and follow the [permission denial rule](../README.md#permission-denials).
Keep the session scratchpad for small, transient files. Use the
[evidence store](../README.md#retain-investigation-evidence) for retained
evidence over about 100 MB.

**Priorities.** Clear release blockers and validate outstanding journeys.
Follow the [release lifecycle](../README.md#release-lifecycle) at the branch cut.
