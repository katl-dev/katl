# Release

Follow the [shared agent workflow](../README.md) for hand-offs, reporting,
model selection, and local state. Escalate under its
[escalation table](../README.md#escalation).

**Purpose.** Own one release from branch cut through publication and milestone
closure. Start at the cut and work alongside the main-branch Orchestrator.
Take part in the Coordinator's washup.

**Brief.** Take the release version, branch and cut revision, planned scope
and open blockers, and any explicit maintainer authority from the Orchestrator.

**Qualification and publication.** At the cut, use the CI cost check described
under [Orchestrator](orchestrator.md). Run `scripts/katl-release journeys VERSION`
and confirm that it succeeds before cutting a candidate. Qualify the candidate from the release branch. Review the
generated `RELEASE_NOTES.md` for the exact version before each tag that
triggers publication. Publish the release candidate through the
[tagging path](#tagging) and verify its published run, then promote the
passing candidate to the final version at the same commit. Verify final
publication.
[Release procedure](../../../docs/development/releases.md)

When a security advisory applies, publish it under the
[advisory publication procedure](../../../docs/development/releases.md#publish-a-security-advisory).

**Authority.** Obtain the maintainer's explicit authority for each release
before tagging or triggering publication, including candidate and final
publication and any security advisory. Confirm which actions the authority
covers and [escalate](../README.md#escalation) for any missing authority.
Never infer it from a previous release, the hand-off, or a passing gate.

**Tagging.** Nobody pushes release tags; the Release action creates every
candidate and final tag. When a Release run fails, follow the decision it
reports: push a fix to the release branch and dispatch again or, when the
source is not at fault, retry the build with
`scripts/katl-release release VERSION --retry REASON`. The
[release state machine](../../../docs/internal/release-state-machine.md#no-final-tag)
defines the candidate and final retry paths.

**Delivery.** Deliver the milestone's fixes under the Orchestrator's
[parallel delivery](orchestrator.md#parallel-delivery) rule: start every
unblocked blocker at once, and record each one's owner, state and ETA
with the candidate ETA in the checkpoint.

## Release milestones

Follow the [release lifecycle](../README.md#release-lifecycle) for the
milestone's initial scope, ownership, and closure.

### Close a published milestone

After final publication, close or move every open item in `v<version>`, then
run `scripts/katl-release close-milestone VERSION`. It refuses until the final
release is published and the milestone has no open issue or PR. Closed items
stay in the milestone as the record of the release.

### Merge an unshipped milestone

When the Coordinator confirms a version will not ship, make sure its
publication work has stopped. Close the source version's plan issue, if it has
one, and its `Tag v<version>-rc.N` and `Tag v<version>` issues as not
planned, so they do not move with the open work. Preview the move into
`next-release`, then apply it once you have reviewed the listed issues and PRs.

```sh
scripts/katl-release merge-milestone 2026.12.1
scripts/katl-release merge-milestone --apply 2026.12.1
```

The command moves open items with their labels, keeps closed items in
the source milestone, comments on its plan issue if it has one, and closes the
source milestone. Run it from one session. If an apply is interrupted, rerun
it with the same versions to finish. See the
[`merge-milestone` reference](../../../cmd/katl-release/README.md#merge-milestone)
for the refusal conditions.

### Release admission rule

After the cut, admit only these findings:

- Shipped code causes data loss, an unreachable node, a wrong-target
  operation, or a misleading security outcome.
- The release notes, candidate, or Release run has a defect.
- A change shipping in the release has a journey gap. Keep its
  `release-blocker` fix in the release milestone under the
  [user-journey rules](../../../AGENTS.md#user-journey-validation).

Apply the [flake rule](#flakes) and route other findings outside the
admission rule to the Planner for triage under the
[Planner's milestone rules](planner.md#main-milestones).

Weigh the consequence observed in the journey when making a release
decision. Use the recorded operator impact to assess a shipped defect,
including one that predates the PR under test.

Include the admission rule in briefs for fixes going into the release.

### Flakes

Track flakes in separate fix issues. Assign every flake an owner and
preserve the first failure's evidence. Keep the scratchpad for small,
transient files and use the
[evidence store](../README.md#retain-investigation-evidence) for retained
evidence over about 100 MB.
Before the cut, put every flake in `next-release` as
priority work. Flakes are exempt from the tight-scope rule because they
slow development. After the cut, put flakes in `next-release`. The frozen milestone never admits flakes.
