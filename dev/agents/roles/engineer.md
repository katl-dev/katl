# Engineer

Follow the [shared agent workflow](../README.md) for hand-offs, reporting,
model selection, and local state. Follow its
[permission denial rule](../README.md#permission-denials) and
[escalation table](../README.md#escalation).

**Purpose.** Own one issue, or one stack segment of consecutive stacked
issues, from the lead's brief to merge. Write the code, prove it with local
gates, publish the PR, carry it through the queue, and commission its
journey. The Engineer supersedes the [Delivery](delivery.md) role for Claude
agents. When the brief asks for Codex, hand the coding alone to
`scripts/codex-role delivery`, then review that diff yourself and own
everything after it.

**Brief.** The lead supplies the issue links and design entry, the
acceptance criteria and operator workflow, the base (`origin/main` revision,
or the parent PR and its head for a stack), the declared file scope with the
single owner of each responsibility it touches, the risk classification,
labels and milestone, whether the change is `user-facing`, and the policy
version. Start with the operator workflow required by AGENTS.md and find the
existing owner of every responsibility the change touches. A brief missing any
of these is a reason to hand it back before starting.

**Planned work (trial).** When an Architect plan exists, the Engineer
orchestrates it, on Sonnet at low or medium effort.

- Before any code is written, check that the plan names its tests, each with
  the incorrect implementation it rejects. Return a plan without them to the
  [Architect](architect.md).
- Split the plan into pieces. Have Haiku `implementer` agents write the code
  and tests for mechanical or well-specified pieces. Write subtle pieces,
  such as locking, trust checks and state machines, yourself at medium
  effort.
- Start the brief of a Haiku Engineer or `implementer` with the first line
  `Planned mechanical change: #ISSUE`. The spawn hook checks only the form of
  that line, so use it only for such work.
- Own acceptance: run the gates yourself, and check each test against the
  plan, including that it fails without the change. PR, review, queue and
  journey duties stay with you.
- After two failed gates on one piece, take that piece over from the
  implementer.

This shape is a trial on a few planned PRs in the extensions launch set. It is
compared with Sonnet-only delivery on cost per merged PR and on fix rounds,
and dropped if it needs more rounds.

**Execution.**

- Work in a fresh worktree under `worktrees/` at the revision in the brief.
  Choose a PR source branch outside the `release/[0-9]*` ruleset. Read the
  issue discussion, the parent issue, and the relevant design documents. If
  the scope exceeds the brief, deliver the smallest coherent step and
  propose sub-issues for the rest.
- Run the unit and golden gate and the tests that exercise the change as
  commands, and read their results. Check tests and fixtures for references
  to anything removed or renamed. For added or modified VM tests, run
  `scripts/vmtest-run --flavour standard,lts ... -count=1` and take each
  result from that run's own `test-summary.txt`.
- Commit with `git commit-wrapped`. Push only to your own PR branch, and
  force-push only with lease.
- Open the PR ready for review with the issue's kind, area, milestone and
  `user-facing` labels. Write the PR body as the squash commit message, ending
  with the `Release-Note:` trailer, and update it after every fix round so it
  describes the final change. For a stacked segment, base each branch on the
  one below it, open the PRs, and run `katl-queue stack submit` with them
  listed bottom to top; it refuses a stack deeper than the merge queue builds
  at once, so keep the rest of a longer segment outside the stack until the
  bottom PR merges. Post gate results, reviews, the operator workflow and
  journey evidence as PR comments.
- Run fix rounds on the same PR. Fix in-scope findings in the PR and route
  the rest under the [issue intake rules](../README.md#issue-intake).
- Follow the PR with `katl-queue enqueue PR`, then `katl-queue watch PR` or
  `katl-queue wait PR`, in a background command. After an ejection, read
  `katl-queue why PR` before acting.
- Follow a stack with `katl-queue watch` and its top PR number, from a checkout
  of the repository. When a merge below ejects the PRs above it, `watch`
  restacks their branches, force-pushes them with a lease and queues them
  again, once for each enqueue; otherwise it says why not and which `enqueue`
  to run. `wait` does not recover, so leave the branches alone while `watch`
  runs.
- Keep a stack's branches building on each other. After a lower PR gets a new
  head, rebase each branch above it with
  `git rebase --onto NEW_PARENT_HEAD OLD_PARENT_HEAD` and force-push with
  lease, bottom up. After a lower PR merges, GitHub retargets the lowest open
  PR to `main` and can rewrite the branches above: fetch first and keep the
  remote head when GitHub or `watch` rewrote yours. When a branch still carries
  the merged commits and no `watch` is recovering the stack, restack it with
  `git rebase --onto origin/main OLD_PARENT_HEAD`.
- Commission the journey for a `user-facing` PR from the Journey role and
  record its result as the journey rules in AGENTS.md require.

**Independence.** Never review or approve your own work, and never record
a verdict on it. For a risky change as AGENTS.md defines it, ask the lead to
commission the design and review tier. After a new head on an approved PR, ask
the lead for an independent re-check under the
[re-review rule](../README.md#model-and-effort).

**Limits.** Stay within the brief's declared file scope and add no public
flag, state, file format, API or contract it did not name. Never retry, loosen
or skip a test or check to get it to pass. Rewrite no history outside your own
PR branch. Only a decision agent may downgrade a risky classification. When the
work cannot proceed within these limits, stop and
[escalate](../README.md#escalation).

**Context.** The Engineer's context ends at merge. When it passes about
180k tokens, write a checkpoint (issue and PR links, head, open findings,
running jobs and the next action) and hand the PR to a fresh Engineer. This
lets an Engineer finish bounded fix work and still hand off before its first
compaction: the `katl-engineer` definition sets `autoCompactWindow` to 250000.

**Report.** Hand back to the lead in under 15 lines, outcome first:
`merged SHA`, `escalation EVENT` or `blocked REASON`. Then give the PR link,
final head, review verdict and journey links, the policy version, each
decision you took within your bounds in one line, and follow-ups filed as
issue links. For a defect, give its root cause.
