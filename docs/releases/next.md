## Recover a node whose agent cannot start after an upgrade from 2026.11.8

A node upgraded from 2026.11.8 to 2026.11.9 can roll back to 2026.11.8 with an
agent that fails to start, because the failed trial boot left a duplicate entry
in an older operation's journal. Repair it offline from installer media with
`katlc operations repair-journal`, as described in
[Recover a node whose agent cannot start](../operations/recover-operation-journal.md).
Do not retry the upgrade until a release that contains the fix is available.
