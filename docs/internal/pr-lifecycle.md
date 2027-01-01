# Pull request lifecycle

`cmd/katl-queue/lifecycle.go` owns where an open pull request stands. The
state labels, `katl-queue status`, `plan`, `autopilot` and enqueue admission
read it. Change a rule there, then update this page.

The merge queue squashes each pull request, so no commits are rewritten before
a pull request lands. The pull request title and body become the commit.

## States

A pull request can be blocked by several things at once. Its state is the
first row below that applies. A pull request that is queued, or that has
auto-merge on and no failed required check, is `queued` or `landing` whatever
else is true, unless it is `gated`. A draft is always `draft`. Enqueue admission looks at
everything that applies, not only the state: auto-merge being on does not hide
a hold or a request for changes, and `autopilot` turns auto-merge off for
them.

`Hand` is `katl-queue enqueue`, including the enqueue that `watch` repeats for
a stack. `Auto` is `autopilot` and `plan`.

| State | What makes it | Label | Hand | Auto |
| --- | --- | --- | --- | --- |
| `draft` | marked draft | none | refused | skipped |
| `gated` | someone set `blocked/gate` | `blocked/gate` | refused | held |
| `queued` | in the merge queue | `automerge` | reports the position | skipped |
| `landing` | auto-merge on, no failed required check | `automerge` | allowed | allowed |
| `waiting-on-parent` | a stack parent has neither merged nor queued ahead | `blocked/dependency` | allowed, queuing the parents below with it | held |
| `waiting-on-dependency` | `Hold: after #N` | `blocked/dependency` | refused | held |
| `waiting-on-maintainer` | a `Hold:` line naming a maintainer | `blocked/maintainer` | refused | held |
| `held` | any other `Hold:` line | `blocked/maintainer` if set by hand, else `blocked/unknown` | refused | held |
| `changes-requested` | a review record for this change, or a GitHub review, requests changes | `blocked/fix-round` | refused | held |
| `checks-failed` | a required check failed on the head | `blocked/checks` | allowed, except in a stack | held |
| `conflicted` | does not merge over the base branch and the queue | `blocked/conflict` | refused | held, and rebased if the conflict is with the base |
| `review-owed` | the changed paths require a review record that the head lacks | `blocked/review` | refused | held |
| `review-requested` | GitHub has a review request open | `blocked/review` | allowed | allowed |
| `ejected` | the queue removed it for failed or timed-out checks, and the head is unchanged | `blocked/ejected` | allowed | held |
| `dequeued` | someone dequeued it, and the head is unchanged | `blocked/ejected` | allowed | held |
| `dequeued-unmergeable` | `autopilot` dequeued it, and the head is unchanged | `blocked/ejected` | allowed | held |
| `removed-for-conflict` | the queue removed it for a conflict or a changed stack | `blocked/conflict` | allowed if it merges cleanly | allowed if it merges cleanly |
| `removed` | the queue removed it for another reason | `blocked/ejected` | allowed | allowed |
| `maintainer-labelled` | someone set `blocked/maintainer` | `blocked/maintainer` | allowed | allowed |
| `ready` | nothing above | `blocked/enqueue` in a stack, else `blocked/unknown` | allowed | allowed |

A pull request that has merged or closed has no state and is no longer listed.

`blocked/gate` cannot be derived: set it by hand while a local gate is owed and
remove it when the gate passes. `katl-queue` never removes it, and it replaces
every other state label while it is set. Declare every other wait with a `Hold:` line.
`blocked/maintainer` also stays after it was set by hand, but it cannot be told
apart from one left by a removed hold, so it does not refuse an enqueue.

`autopilot` also holds a pull request for an unmet `Depends on #N` or
blocked-by link, and for a failed optional check when another pull request
depends on it.

## Transitions

| Transition | Actor | Guard | Evidence |
| --- | --- | --- | --- |
| open or update the head | implementer | none | the head commit |
| request changes, or approve | reviewer | the record names the current head | a review record comment from `katl-queue review post` |
| hold, or release a hold | implementer or lead | a hold names what clears it | the `Hold:` line in the body |
| set or clear a gate | implementer or lead | a local gate is owed, or has passed | the `blocked/gate` label |
| enqueue (to `landing` or `queued`) | implementer or lead by hand, or `autopilot` | the table above, stack order, review approval and a clean simulation | auto-merge enabled, or a queue entry |
| join the queue (`landing` to `queued`) | GitHub | required checks pass | a queue entry |
| merge | merge queue | the merge group passes | the squash commit on `main` |
| eject | merge queue | the group fails, times out or conflicts | a removal event with its reason |
| dequeue by hand, with `katl-queue dequeue` | implementer or lead | none | a manual removal event |
| dequeue an unmergeable entry | `autopilot` | the queue marked it `UNMERGEABLE` | a `dequeue` marker comment and the removal |
| turn auto-merge off | `autopilot` | `Auto` holds it for a reason GitHub would not enforce | auto-merge disabled |
| rebase | `autopilot` | it conflicts with the base branch and has no open stack parent | the pushed head, or a `needs-rebase` marker listing the conflicts |
| close | implementer or lead | none | the closed pull request |

A refused enqueue changes nothing and prints the reason.

## Review approval

A review record approves the change its pull request makes to its own base
branch. It applies to the reviewed head, and to a later head only when
`git patch-id --stable` of that change is the same. A new head with any other
change, including changed context lines or a rewound or retargeted base, needs
a new record. The newest record that applies decides. See
[`review`](../../cmd/katl-queue/README.md#review) for the record and who may
post it.

Approval is checked when `katl-queue` enqueues. It is not checked again in the
queue, and GitHub does not check it when auto-merge is enabled without
`katl-queue`. A head pushed while auto-merge is on stays `landing`.
A pull request into a release branch has no merge queue: `enqueue` gives it
[rebase auto-merge](../../cmd/katl-queue/README.md#enqueue) without this check.

## Stacks

A stack is a native GitHub stack, made with
[`katl-queue stack submit`](../../cmd/katl-queue/README.md#stack). That is the
only way a parent is identified: a `Stacked on #N` line or shared commits do
not make one. A stacked pull request is enqueued with the open pull requests
below it, and the state of any of them can refuse the request.

## Recovery

| State | What to do |
| --- | --- |
| `ejected` | read `katl-queue why PR`. Push a fix, or enqueue the same head again by hand when the cause is elsewhere and fixed. |
| `dequeued`, `dequeued-unmergeable` | push a new head, or enqueue by hand. |
| `conflicted`, `removed-for-conflict` | rebase onto the base branch and push with a lease; for a stack, [restack](../../cmd/katl-queue/README.md#stack) bottom up. |
| a push refused by its lease | the branch moved: fetch, review the new head and retry. |
| `checks-failed` | push a fix, or re-run a check that was cancelled. |
| `changes-requested`, `review-owed` | push the fix, then get a record for the new head. |
