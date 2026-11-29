# Stacks API fixtures

Recorded in `katl-dev/queue-lab` with `gh api` and `GH_DEBUG=api`, with response bodies trimmed to the fields that identify stacks and their members. File names end in the HTTP status.

| Request | Files |
| --- | --- |
| `GET repos/O/R/stacks?pull_request=N` | `get-open.200`, `get-merged-parents.200`, `get-closed-parent.200`, `get-unstacked.200` |
| `POST repos/O/R/stacks` | `create.request` (201) |
| `POST repos/O/R/stacks/S/add` | `add.request` (200) |
| `PUT repos/O/R/pulls/N/merge-async` | `merge.request`, `merge-pending.202`, `merge-already-queued.200`, `merge-head-modified.400` |
| `GET repos/O/R/pulls/N/merge-async/UUID` | `status-pending.200`, `status-enqueued.200`, `status-failed-checks.200` |

GitHub binds `merge-async` to a head through `sha`. It ignores `expected_head_sha` in a request, although responses report the bound head under that name. A request made while required checks are unfinished is accepted and then fails, as in `status-failed-checks.200`. A member that left the stack's open set has `state` `closed`, and `merged_at` tells whether it merged. Once its parents merge, GitHub retargets the lowest open member to the stack's base.
