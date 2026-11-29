# Stacks API fixtures

Recorded in `katl-dev/queue-lab` with `gh api` and `GH_DEBUG=api`, with response bodies trimmed to the fields that identify stacks and their members. File names end in the HTTP status.

| Request | Files |
| --- | --- |
| `GET repos/O/R/stacks?pull_request=N` | `get-open.200`, `get-merged-parents.200`, `get-closed-parent.200`, `get-unstacked.200` |
| `POST repos/O/R/stacks` | `create.request` (201) |
| `POST repos/O/R/stacks/S/add` | `add.request` (200) |
| `PUT repos/O/R/pulls/N/merge-async` | `merge.request`, `merge-pending.202`, `merge-already-queued.200`, `merge-head-modified.400` |
| `GET repos/O/R/pulls/N/merge-async/UUID` | `status-pending.200`, `status-enqueued.200`, `status-failed-checks.200` |

GitHub binds `merge-async` to a head through `sha`. It ignores `expected_head_sha` in a request, although responses report the bound head under that name. A request made while required checks are unfinished is accepted and then fails, as in `status-failed-checks.200`. A member that left the stack's open set has `state` `closed`, and `merged_at` tells whether it merged. Once its parents merge, GitHub retargets the lowest open member to the stack's base (timeline event `automatic_base_change_succeeded`) and, within seconds, force-pushes it rebased onto that branch, so it has a new head (`head_ref_force_pushed`, as on queue-lab #29, #33 and #39). It can rebase the members above in the same way, as it did all three open ones on queue-lab #57 to #59. The rebase can follow the retarget closely enough that a client that has just read the old head loses a lease on it.

A merge queue that builds four entries at once landed four members of a five-member stack on an idle queue and removed the fifth (queue-lab #46 to #50) with the reason `merge_conflict`. The build limit, `mergeQueue.configuration.maximumEntriesToBuild`, is taken to be the cause.
