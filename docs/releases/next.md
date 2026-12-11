## Recover a node whose agent cannot start after an upgrade from 2026.11.8

A node upgraded from 2026.11.8 to 2026.11.9 can roll back to 2026.11.8 with an
agent that fails to start, because the failed trial boot left a duplicate entry
in an older operation's journal. The installer media of this release carries
`katlc operations repair-journal`, which repairs the journal offline; boot the
node from this release's installer media and follow
[Recover a node whose agent cannot start](../operations/recover-operation-journal.md).
This release also reads such journals and refuses to write past a damaged one,
so a node that runs it does not repeat the failure. Do not retry the upgrade to
2026.11.9 on a node you have not repaired, and upgrade to this release instead.
