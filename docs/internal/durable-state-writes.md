# Durable State Writes

## Invariant

Katl does not publish a claim before the state the claim is about is durable.
A claim is a completed operation phase, an operation success, or a boot
target. A phase that records only a digest or receipt of an output is a
claim. The state includes files written by programs Katl starts, such as
kubeadm, kubelet and etcdctl.

## Owner

`internal/persistedrecord` owns durability. It has two mechanisms.

Files Katl writes use `WriteFileAtomic`, `WriteFileNoReplace`, `RemoveFile`,
`SyncFile`, `SyncTree` and `SyncDir`. A call returns only when the content and
its directory entry are on stable storage. Every ESP write uses these.

State written by other programs uses the barrier, `SyncFilesystem(path)`,
which calls `syncfs(2)` on the filesystem holding `path`.

## Supported layout

The barrier relies on the shipped layout: the state partition is mounted at
`/var`; `/etc/kubernetes` is a bind mount of
`/var/lib/katl/kubernetes/etc-kubernetes`; `/var/lib/kubelet`, `/var/lib/etcd`
and `/var/lib/containerd` are directories on the state partition. One call
makes durable every write, rename, removal and symlink update already issued
to those locations. A design that moves any of them to another filesystem
must extend the barrier.

## Who calls the barrier

Only the two claim owners call it:

- `operation.Store` calls it in `publish`, the one path that writes a journal
  event, before an event that completes a phase or records success. Creating
  a record is such an event only when the record succeeds outright or
  carries completed phases beyond `accepted`, as a continuation does. A
  failure is never a claim.
- `generation.BootMover` calls it before it records anything for a boot move.

Operation code states a completion with `OperationRecord.CompletePhase`. The
store refuses a change to recorded output evidence, such as a backup digest
or a snapshot receipt, that does not complete a phase, and it refuses a
failure that completes a phase. Join, bootstrap, live apply, kubeadm
configuration, Kubernetes upgrade and host upgrade do not call the barrier
themselves. `TestDurableWriteOwnership` refuses any other caller and any
other filesystem flush outside its listed exceptions.

## Failure

When the barrier fails, the claim is not written. The executor records a
terminal failure that needs repair and names the error; that record is not a
claim and does not need the barrier. The record's phase is the phase whose
completion could not be recorded, and that phase is not completed. Katl does
not run the external program again. An operation that failed after its
kubeadm phase was recorded resumes with the same command, which runs the
unrecorded phase again.

## Why this design

Katl cannot enumerate the files kubeadm and kubelet write: the set changes
with Kubernetes versions and includes removals and symlinks. kubeadm output
cannot be staged and published atomically, because kubelet and the static
pods use the files during the join. `sync(2)` reports no errors and waits on
unrelated data volumes.

## Limits

- The barrier does not cover the ESP, data volumes under `/var/mnt`, or any
  nested mount. ESP writes stay on per-file fsync, and a boot reference is
  written only after its target.
- `loader/loader.conf` is replaced in place, although vfat does not promise an
  atomic replace, because systemd-boot reads only that name. A power cut during
  the write can leave it unreadable. `LoaderEntryDefault` still selects the
  boot, and the next write replaces the file.
- A healthy boot replaces a loader entry that carries no boot order, under the
  same name, once. A power cut during that write can damage that one entry.
  The other generations' entries are not being written.
- The barrier covers writes already issued. A program that is still writing,
  or that writes later outside an operation, such as kubelet rotating its
  client certificate, is durable only after kernel writeback.
- The barrier reports an error its own `syncfs` call returns. It does not
  detect a device write error the kernel reported earlier to another file
  descriptor.
- A power loss during an operation can leave partial Kubernetes state.
  [#1124](https://github.com/katl-dev/katl/issues/1124) tracks the planned
  `damaged` status and recovery guidance in `katlctl node status` for joined
  nodes with missing or empty Kubernetes files.
- The barrier flushes all dirty data on the state partition, including
  workload data, so it can take seconds on a busy node.

## Implementation decisions

- Updates that record output evidence complete the phase that produced it.
  In a kubeadm configuration rollout, these include `preflight-complete`
  for the matching manifest digests in an upload-only rollout,
  `manifest-backup-complete`,
  `control-plane-manifests-complete`, `kubelet-config-backup-complete` and
  `kubelet-config-complete`. Kubernetes upgrades complete
  `snapshot-captured`, `etcd-snapshot-verified` and
  `etcd-preparation-referenced` when they record snapshot evidence. The same
  rule applies when copying evidence from a successful preparation.
- `recordedFields` in `internal/installer/operation` classifies every record
  field whose name names a digest, snapshot or backup as output evidence,
  input identity, or a diagnostic attachment, which no later step trusts and
  the evidence rule ignores. `TestRecordedFieldsClassified` keeps the list
  complete.
- Kubeadm configuration rollouts and Kubernetes upgrades have no
  continuation. A barrier failure in one ends it as a failure that needs
  repair, with the same recovery as any other failure after mutation in that
  operation.
