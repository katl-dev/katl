# Persistent Kubernetes and Node State Inventory

This decision records which node state must survive immutable root updates.
Katl keeps the runtime root read-only and versioned; persistent state belongs
under the writable state partition, normally mounted at `/var`. Paths outside
`/var` that must remain mutable are projected from state with explicit mount or
early-boot identity mechanisms.

## Decision

The writable state partition is the source of truth for persistent node state.
Native `/var` paths stay native. Mutable state under `/etc` is limited to
explicit projections for machine identity, Kubernetes PKI/kubeconfigs/static
pod manifests, and SSH host identity.

The initial on-disk `/var` layout is recorded in
`docs/internal/writable-state-layout.md`.

Generated confext owns steady-state configuration under `/etc`, but it must not
own kubeadm output, SSH host keys, or machine identity.

Katl-owned durable JSON records under `/var/lib/katl` use the self-describing
record envelope accepted in
`docs/internal/adrs/adr-008-persisted-katlos-state-records.md`:

```text
recordType
recordVersion
payload
writtenBy.katlVersion, optional diagnostic metadata
writtenBy.runtimeInterface, optional diagnostic metadata
writtenAt, optional diagnostic metadata
```

`recordType` is the Katl-owned discriminator. `recordVersion` is local to that
record type. `payload` is decoded only after the envelope has been decoded and
dispatched by type and version. The envelope is Katl-native node state, not a
Kubernetes-style API object; it does not imply `metadata`, universal
`spec`/`status`, namespaces, resource versions, managed fields, admission, or
watches.

The v0.1 persisted state format is JSON. Recovery-critical records must remain
inspectable with standard rescue tools. Binary protobuf may be used for a
future non-recovery-critical store only after a separate decision defines an
inspection tool and compatibility policy.

For the initial `recordVersion: 1` records, writer metadata is diagnostic. New
writers should populate `writtenBy.katlVersion`, `writtenBy.runtimeInterface`,
and `writtenAt` when that data is available, but readers must not require those
fields until a later record version explicitly makes them required.

`docs/internal/adrs/adr-023-state-and-data-volume-encryption.md` decides optional LUKS2 encryption of the state partition and data volumes; data volumes do not support it yet. Unlock enrolments live in the LUKS header, outside generations, and `katlctl` keeps recovery keys on the workstation.

## Host rollback compatibility contract

The KatlOS image `runtimeInterface` identifies both the immutable runtime ABI
and the writable-state contract used during host upgrade and rollback. A target
with the same runtime interface declares all of the following:

- The target can read and validate Katl-owned records written by every source
  release in the supported host-upgrade window.
- The previous known-good source can read every rollback-sensitive record that
  the target may write before or during its trial boot. New target-only data
  must use a separate versioned attachment that the source does not need.
- A target trial does not make containerd, kubelet, kubeadm, etcd, SSH, machine
  identity, or application state unreadable to the previous known-good runtime.
- The target does not change a shared filesystem, mount, EFI System Partition
  (ESP), or service-state format in a way that prevents the previous runtime
  from booting and reporting recovery.

Beginning with the first stable series, this declaration covers the current
stable series and the two preceding published stable series. Patch releases
cannot narrow it. Pre-releases do not advance the window and retain the beta
support limits in `docs/support.md`.

The source validates architecture and `runtimeInterface` before it runs target
preparation or writes the inactive root. A mismatch is not a routine A/B
upgrade: the node rejects it and directs the operator to a release-specific
migration or reinstall procedure. Release tooling and the frozen-version VM
matrix must prevent an image from retaining a runtime interface when its
packages or services no longer satisfy this contract.

## State access during a host upgrade

The following table identifies the state each phase can observe or mutate.
Target preparation receives a bounded private copy, not the live state tree.

| State | Target preparation | Trial activation and normal services | Rollback requirement |
| --- | --- | --- | --- |
| Generation spec, status, assets, and effective manifest for the source | Reads a private copy and writes only the private candidate | Publishes the validated candidate, updates candidate status, and derives `/run` activation links | The source must read its own records plus the target-written boot-selection fields needed to select and report rollback |
| Boot selection and upgrade handoff | Reads a private copy and a source-written handoff; writes a private result | Source arms the one-shot EFI entry; boot health updates selection and generation status | The source's loader entry and UKI remain intact until the candidate is healthy; both runtimes must understand every pre-promotion state |
| Operation journal and snapshot | Not copied into target preparation | Source appends upgrade phases; the booted runtime records health and recovery | Older code must replay journal events and report the operation without dropping unknown records it does not own |
| Cluster intent and installed kubeadm inputs | Reads a private copy for target-owned planning | Host upgrade must not mutate them | Both runtimes must preserve the same node and cluster identity |
| Machine ID and SSH host keys | Reads machine identity from the private view; does not receive private SSH keys | Identity and host-key services read and may repair their durable files | Values written by either runtime must remain valid to the other runtime |
| `/etc/kubernetes`, `/var/lib/kubelet`, `/var/lib/etcd`, and Kubernetes API state | Receives only bounded presence evidence and selected non-secret planning inputs, not a mutable clone | Kubernetes, kubelet, and etcd own normal runtime mutation | Host rollback reuses the live state; target package versions must not make it unreadable to the source |
| `/var/lib/containerd` and workload data | Not copied or mutated | containerd, shims, and workloads own normal runtime mutation | Host rollback does not rewind data; both runtime versions must support the resulting state |
| ESP loader entries, UKIs, and EFI variables | Uses private path metadata only | Source writes the candidate entry and one-shot selection; promotion can change the persistent default | The retained source entry and UKI must remain independently bootable; ESP failure is outside A/B root rollback |

Reading a private snapshot is not permission for the target planner to migrate
live state. A successful preparation result can publish only the candidate
generation tree described by the handoff.

## Record contract inventory

The following table is the release-stable inventory for Katl-owned persisted
record families. The payload owner names the Go package expected to own the
versioned payload decoder and semantic validation.

| Path pattern | recordType | recordVersion | Payload owner | Mutability | Digest rule | Migration policy | Rollback sensitivity | Test fixture path |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `/var/lib/katl/generations/<id>/spec.json` | `katl.generation.spec` | 1 | `internal/generation` | Immutable after creation | `katl.generation.status.payload.specDigest` is computed from canonical generation spec payload bytes for this version | New selection semantics require a new generation record version and explicit old/new fixture coverage | High: rollback selection depends on this record | `internal/installer/testdata/persisted/v1/katl.generation.spec.json` |
| `/var/lib/katl/generations/<id>/status.json` | `katl.generation.status` | 1 | `internal/generation` | Mutable health and commit state only | Must carry the canonical digest of the matching generation spec payload | New commit, boot, health, or digest semantics require a new record version and rollback fixture | High: known-good and rollback eligibility depend on this record | `internal/installer/testdata/persisted/v1/katl.generation.status.json` |
| `/var/lib/katl/generations/<id>/config-apply-status.json` | `katl.generation.config-apply-status` | 1 | `internal/generation` | Mutable operation-facing status for one config apply generation | No standalone content digest; validates generation IDs, phase, and referenced diagnostic artifacts | New phase semantics, rollback result shape, or kubeadm action semantics require a new record version | Medium: config apply repair and live/next-boot reconciliation depend on it, but generation rollback authority remains spec/status/boot selection | `internal/installer/testdata/persisted/v1/katl.generation.config-apply-status.json` |
| `/var/lib/katl/generations/<id>/extensions.json` | `katl.generation.extensions` | 1 | `internal/generation` (schema in `internal/extensionfacts`; `admissions` is the sorted list of `internal/extensionprovenance` records) | Immutable after creation, written before `spec.json` | Carries the generation id and the canonical spec digest it belongs to; the spec states `writtenBy.katlVersion` exactly when the attachment exists | Fields are additive and optional; `recordVersion` changes only for an incompatible change, and a reader refuses an unknown version as unsupported, not damaged. `format` is separate and states what the generation holds | Medium: a generation whose spec states a writer and lacks a matching attachment is refused for extension decisions; rollback does not depend on the attachment (boot activation merges every extension when it is damaged or from a newer release) | `internal/installer/testdata/persisted/v1/katl.generation.extensions.json` |
| `/var/lib/katl/boot/selection.json` | `katl.boot.selection` | 1 | `internal/generation` | Mutable boot transaction state | No standalone content digest; path, boot entry, and generation references must validate against generation records | New promotion, trial, boot-count, or recovery semantics require a new record version and VM rollback coverage | High: boot default, trial, previous known-good, and repair state depend on it | `internal/installer/testdata/persisted/v1/katl.boot.selection.json` |
| `/var/lib/katl/volume-bindings.json` | `katl.volume.retired-bindings` | 1 | `internal/generation` | Accumulates the volume bindings of removed generations; replaced atomically before a removal | No standalone content digest | A target-only attachment: a release that predates it ignores it and removes generations without adding to it | High: it authorises erasing volume storage | `internal/installer/testdata/persisted/v1/katl.volume.retired-bindings.json` |
| `/var/lib/katl/volume-bindings.d/*.json` | `katl.volume.retired-bindings` | 1 | `internal/generation` | One record per distinct set of bindings of generations removed while `volume-bindings.json` could not be read, and one per generation removed while its spec could not be read (`unreadGeneration`); atomic write, never rewritten with other content | File name is the SHA-256 of its content, not verified | A target-only attachment: a release that predates it ignores it, and refuses erasure while `volume-bindings.json` stays unreadable; it does not see an unread generation | High: it authorises erasing volume storage | Same payload as `volume-bindings.json` |
| `/var/lib/katl/install/status.json` | `katl.install.status` | 1 | `internal/installer/status` | Installer progress and archived install outcome | Contains request and image digests; no separate record digest | New installer state meanings require a new record version; historical handoff fields remain readable | Low: installation diagnostics use it; runtime readiness and generation rollback do not | `internal/installer/testdata/persisted/v1/katl.install.status.json` |
| `/var/lib/katl/operations/<id>/record.json` | `katl.operation.record` | 1 | `internal/installer/operation` | Mutable operation snapshot rebuilt from journal | Must agree with latest valid journal event, latest sequence, and journal digest | New operation recovery, mutation marker, or repair semantics require a new record version and journal fixture | High: interruption recovery and repair classification depend on it | `internal/installer/testdata/persisted/v1/katl.operation.record.json` |
| `/var/lib/katl/operations/<id>/journal/<seq>.json` | `katl.operation.journal-event` | 1 | `internal/installer/operation` | Append-only | Ordered canonical event bytes feed the operation journal digest recorded in `record.json` | New event shape or replay semantics require a new record version; old event fixtures must keep replaying | High: operation recovery source of truth | `internal/installer/testdata/persisted/v1/katl.operation.journal-event.json` |
| `/var/lib/katl/operations/<id>/attachments/encrypted-volumes.json` | `katl.operation.encrypted-volumes` | 1 | `internal/installer/operation` | Written once, when a config apply has created its encrypted volumes | Carries the operation id it belongs to; no separate digest | An advisory attachment: a release that predates it never opens it, and one that is missing, unreadable or for another operation lists no volume | Low: it lets `katlctl` record the recovery key as active; the LUKS header stays the authority on encryption | `internal/installer/testdata/persisted/v1/katl.operation.encrypted-volumes.json` |
| `/var/lib/katl/operations/<id>/attachments/volume-progress.json` | `katl.operation.volume-progress` | 1 | `internal/installer/operation` | Replaced before and after each step a live apply takes on a volume | Carries the operation id it belongs to; no separate digest | An attachment: a release that predates it never opens it, a missing one lists no volume, and an unreadable one is reported as unknown | Low: it names volumes in failure and interrupted-recovery guidance; the generation bindings and disks stay the authority on storage | `internal/installer/testdata/persisted/v1/katl.operation.volume-progress.json` |
| `/var/lib/katl/cluster/intent.json` | `katl.cluster.intent` | 1 | `internal/installer` | Immutable install-normalized cluster bootstrap intent until an explicit future reintent operation exists | Source request and KatlOS image digests tie the payload to install input; no separate record digest | New bootstrap intent semantics require a new record version and bootstrap compatibility fixture | Medium: bootstrap depends on it; host rollback must not mutate it | `internal/installer/testdata/persisted/v1/katl.cluster.intent.json` |
| `/var/lib/katl/config-requests/<source>/<version>.json` | `katl.config-request.decision` | 1 | `internal/installer/configapply` | Immutable decision for one source/version request | `payload.requestDigest` binds the decision to the submitted config | New decision, freshness, or apply-mode semantics require a new record version | Medium: idempotent config apply and repair diagnostics depend on it | `internal/installer/testdata/persisted/v1/katl.config-request.decision.json` |

The fixture paths above are the canonical locations for released compatibility
fixtures. The common persisted-record package owns envelope fixtures and
negative envelope tests. Payload owners own valid payload fixtures and
record-specific semantic failures.

Installer files under `/var/lib/katl/install/` other than `status.json` are
operation attachments, input copies, plans, or diagnostics until a future
decision promotes them into release-stable record contracts. Node app snapshots
under `/var/lib/katl/operations/<id>/apps/<appID>/status.json` are app-owned
operation evidence identified by each app bundle's status schema ID; they are
not Katl core record envelopes unless a later node app contract says so.

## Decoding and unknown fields

Readers must process Katl record files in this order:

```text
decode the envelope as JSON
reject missing recordType, missing recordVersion, missing payload, unsupported
  recordType, or unsupported recordVersion with a recovery-safe diagnostic
reject unknown top-level envelope fields unless a future envelope version
  explicitly defines an extension field
dispatch by recordType and recordVersion
decode payload with the selected versioned decoder
reject unknown payload fields unless that record version explicitly documents an
  extension or annotations map
validate path context, payload identity, digests, transitions, and semantic
  constraints
```

Readers must not silently rewrite records just because they were read. Writers
must write canonical JSON and use atomic replace for mutable records. Immutable
records use create-without-replace semantics after path validation.

## Migration policy

Changing a persisted record contract requires a concrete migration decision. A
record version changes when a payload field is added, removed, renamed, changes
meaning, changes type, or gains a new enum value whose reader behavior was not
already defined.

Every migration must:

```text
name the affected recordType and old/new recordVersion values
state whether old records remain readable and for how long
state whether rollback to the previous known-good runtime remains compatible
add valid fixtures for old and new record versions
add negative fixtures for unsupported versions and malformed payloads
define canonical digest bytes for each affected version
write records atomically and preserve unknown records it does not own
record migration outcome as an operation when node state is mutated
run the relevant VM gate when boot selection, rollback, operation recovery,
  install handoff, kubeadm state, or destructive reset behavior is affected
```

Rollback-sensitive migrations must prove that a failed trial runtime can still
select the previous known-good generation or reach a clear repair state. A
trial runtime must not write a record version that the previous known-good
runtime cannot read well enough to roll back or report repair unless the
operation explicitly declares rollback compatibility broken and has a tested
repair path.

Migration timing follows the rollback boundary:

1. Target preparation can transform only its private snapshot and candidate
   tree. It must not migrate live shared state.
2. Staging and trial boot can write only changes that remain readable by the
   retained source runtime. An additive record change is compatible only when
   old code can ignore it without changing selection, recovery, or ownership.
3. Promotion does not end rollback compatibility. The previous root and UKI
   remain a supported rollback target until another host upgrade overwrites
   that slot.
4. An incompatible Katl or service-state migration requires a new runtime
   interface and an explicit migration or reinstall procedure. It must not run
   from ordinary service startup or a same-interface A/B trial.

## Schema change checklist

Before adding or changing a Katl persisted record:

```text
update ADR-008 or this inventory with the recordType, path, owner, and version
add or update the versioned payload decoder
add valid fixtures under internal/installer/testdata/persisted/v1/
add negative fixtures for missing payload, unsupported version, unknown fields,
  malformed timestamps, and path/type mismatch where applicable
define canonical digest bytes and update any status or journal digest checks
define migration behavior from every released earlier version
run go test for the payload owner and the common persisted-record package
run VM gates when rollback-sensitive, boot-sensitive, disk-layout-sensitive,
  destructive-reset-sensitive, or kubeadm-state-sensitive behavior changes
```

## Separate contracts

These are not Katl persisted record-envelope contracts:

```text
user-authored Katl source config
Katl config bundle archives
compiled per-node install material
KatlOS image artifact metadata
Kubernetes and node extension bundle manifests
node app durable snapshots identified by app status schema IDs
the katlc protobuf agent API
kubeadm-owned PKI, kubeconfigs, static pod manifests, kubelet state, etcd data,
  and Kubernetes API objects
```

Each has its own compatibility policy. Persisted Katl node state may reference
those contracts by digest, path, schema ID, or bundle identity, but it does not
inherit their versioning rules.

## State layout inventory

| Path | Owner | Mutability | Placement |
| --- | --- | --- | --- |
| `/var/lib/katl` | Katl installer, `katlc`, KatlOS runtime services | Mutable generation status, operation records, staged artifacts, activation records, and repair status | Native `/var`; primary Katl state root |
| `/var/lib/katl/etcd-snapshots` | `katlc` | Pre-upgrade etcd snapshots, outside the etcd data directory so that kubeadm's backup of that directory does not copy them | Native `/var`; pruned after a healthy control-plane upgrade |
| `/var/lib/katl/operations` | Katl installer, `katlc`, KatlOS runtime services | Durable node-local operation records that distinguish host repair from kubeadm or etcd repair | Native `/var`; not generation artifacts and not activated through sysext/confext |
| `/var/lib/katl/operations/<id>/journal` | Katl installer, `katlc`, KatlOS runtime services | Append-only durable operation events used to rebuild `record.json` after interruption | Native `/var`; operation recovery source of truth |
| `/var/lib/katl/operations/<id>/apps/<appID>/status.json` | `katlc`, KatlOS runtime services | Redacted snapshot of selected node app sysext runtime status when an operation needs durable evidence | Native `/var`; copied from bounded live app status and owned by the operation record |
| `/var/lib/katl/recovery-backups/journal-fork-<operationID>-<hash>` | `katlc operations repair-journal --apply`, run from installer media | Written once per repair: `repair.json`, a copy of the operation's `record.json` and journal, and the removed entry under `removed/`. `<hash>` is the first 12 hex digits of the removed entry's SHA-256, so a journal that forks again with other content keeps both copies. Built beside its name as `.partial` and renamed into place | Native `/var`, beside `operations` so the store never enumerates it as an operation. No retention limit or automatic deletion; only the repair command writes it and the node's administrator may delete it, once the node has upgraded successfully to a release that reads the journal |
| `/var/lib/katl/recovery-backups/set-aside-<operationID>` | The node's administrator, from installer media, following the journal repair runbook on a node whose only root is KatlOS 2026.11.9 | The repaired operation directory, moved unchanged out of `operations` | Native `/var`; no automatic deletion, and it is not moved back while a 2026.11.9 root can boot |
| `/var/lib/katl/cluster/intent.json` | `katlos-install`, `katlc` | Normalized non-secret cluster intent from install input: desired node role, selected Kubernetes payload version, selected bootstrap profile reference, and endpoint intent | Native `/var`; generation 0 input for later bootstrap, not Kubernetes cluster state |
| `/var/lib/katl/config-requests` | `katlc`, KatlOS runtime services | Request decision index for accepted or rejected node configuration inputs | Native `/var`; links to canonical operation IDs when a request is accepted |
| `/var/lib/katl/boot/selection.json` | Katl installer, `katlc`, KatlOS runtime services | Durable default, trial, previous known-good, and booted generation pointers | Native `/var`; boot selection state outside generation directories |
| `/var/lib/katl/volume-bindings.json` | `katlc` | Volume bindings of removed generations, so that erasing their storage still needs rebind authority | Native `/var`; not selected by boot metadata, so a rollback does not change it |
| `/var/lib/katl/volume-bindings.d/` | `katlc` | Volume bindings of generations removed while the record above could not be read, and removed generations whose bindings are unknown | Native `/var`; not selected by boot metadata |
| `/var/lib/katl/generations/<id>/spec.json` | Katl installer, `katlc`, KatlOS runtime services | Immutable generation selection fields after creation | Native `/var`; selected by boot metadata |
| `/var/lib/katl/generations/<id>/status.json` | Katl installer, `katlc`, KatlOS runtime services | Mutable commitState, bootState, and healthState bound to spec by `specDigest` | Native `/var`; known-good eligibility after digest validation |
| `/var/lib/katl/generations/<id>/confext` | Katl installer, `katlc`, KatlOS runtime services | Immutable generated configuration for that generation | Native `/var`; exposed at boot through selected `/run/confexts` activation path |
| `/var/lib/katl/generations/<id>/sysext` | Katl installer, `katlc`, KatlOS runtime services | Immutable extension artifacts for that generation | Native `/var`; exposed at boot through selected `/run/extensions` activation path |
| `/var/lib/katl/identity/machine-id` | Katl installer, systemd | Random install-generated node identity; stable across boots and updates; write-protected after install | Native `/var`; generation 0 passes this value through the selected loader entry with `systemd.machine_id=` |
| `/etc/machine-id` | systemd and D-Bus consumers | Stable identity, read very early | Must resolve to the `/var/lib/katl/identity/machine-id` value at runtime; not user supplied or deterministic across reinstalls; a late service is not sufficient |
| `/var/lib/katl/ssh/host-keys` | sshd, `katl-ssh-host-keys` | Stable SSH host identity | Native `/var`; validated before sshd starts, with missing or invalid keys replaced atomically |
| `/etc/ssh/ssh_host_*` | distribution sshd packaging | Disabled distribution host-key paths | Katl configures sshd to read its persistent key directly from `/var/lib/katl/ssh/host-keys`; generated confext may own sshd config snippets but not host keys |
| `/etc/ssh/sshd_config.d/*.conf` | Katl renderer/confext | Katl-owned steady-state SSH policy | Generated by Katl; not user-supplied mutable node state |
| `/etc/passwd`, `/etc/shadow`, `/etc/group`, `/etc/sudoers*`, `/etc/pam.d/*`, `/etc/sysusers.d/*` | Katl/base packages | Katl-owned host identity and auth policy | Base root or Katl-generated policy; user-supplied confext input must not own these paths |
| `/etc/hostname` | Katl config/confext | Generated node config | Generated confext; change through a new configuration generation |
| `/etc/systemd/network/*.network` | Katl config/confext, systemd-networkd | Generated network config | Generated confext; change through a new configuration generation |
| `/etc/katl/*` | Katl config/confext | Generated Katl and kubeadm input config | Generated confext; kubeadm output stays elsewhere |
| `/etc/kubernetes` | kubeadm, kubelet | Mutable kubeadm output, PKI, kubeconfigs, and static pod manifests | Project from `/var/lib/katl/kubernetes/etc-kubernetes`; Katl owns the projection, not the contents |
| `/var/lib/katl/kubernetes/etc-kubernetes` | kubeadm, kubelet | Persistent backing store for kubeadm-owned `/etc/kubernetes` | Native `/var`; bind-mounted to `/etc/kubernetes` before kubelet/kubeadm automation |
| `/var/lib/kubelet` | kubelet, with kubeadm-written bootstrap/config files | Mutable pod state, plugin state, checkpoints, kubelet config, and `kubeadm-flags.env` | Native `/var`; persistent across root updates |
| `/var/lib/containerd` | containerd, kubelet | Mutable image/content/snapshot/container state | Native `/var`; persistent across root updates |
| `/var/lib/etcd` | etcd static pod, kubeadm | Mutable control-plane database | Native directory on `/var` |
| `/var/log/journal` | systemd-journald | Optional persistent logs | Native `/var`; may be absent when persistent journald is disabled |
| `/run` | systemd, Katl runtime selector, services | Ephemeral boot state only | Never persistent; `katl-generation-activate.service` regenerates selected extension links, app live status roots, locks, and operation gates each boot |
| `/tmp` | applications | Ephemeral | Never persistent |

Katl-rendered kubeadm/kubelet input under `/etc/katl` may drift from these live
paths after bootstrap, join, upgrade, or manual kubeadm repair. That drift is not
a Katl confext ownership conflict. Katl may report it, but only explicit
kubeadm-aware operations may mutate the live files or kube-system ConfigMaps.

Cluster intent and cluster state are separate. `/var/lib/katl/cluster/intent.json`
is Katl-owned desired input for a future bootstrap or join operation. Cluster
PKI, service account keys, kubeconfigs, bootstrap tokens, uploaded certificate
material, etcd identity, etcd data, and Kubernetes API objects are cluster state
created by kubeadm/Kubernetes/etcd. They are not generation artifacts, not stored
in generation 0, and not recovered from Katl operation records. Their ownership
and backup boundary is defined in
`docs/internal/cluster-bootstrap-state-model.md`.

`katlctl` does not own `/var/lib/katl` state. It may keep local client
configuration for connection profiles and known node details, but node lifecycle
state, operation records, generation records, health state, machine identity, and
boot-selection state live on the node and are owned by `katlc`, `katlos-install`,
or KatlOS runtime services.

## Rollback boundary for persistent Kubernetes state

Persistent Kubernetes state is mounted or native writable state, not selected by
generation spec. `/etc/kubernetes`, its backing path,
`/var/lib/kubelet`, `/var/lib/etcd`, and Kubernetes API objects survive host
generation rollback.

Generation rollback changes host artifacts around that state: root, UKI, kernel
command line, sysext activation set, and confext activation set. It does not
rewind kubeadm output, kubelet runtime files, etcd contents, etcd member records,
or cluster API objects.

The installed disk has two root slots. At most two generation records can refer
to distinct, intact runtime roots: the active slot and its peer. A later upgrade
overwrites the peer slot and makes any older generation that referred to it
unavailable, even if metadata for that generation was retained temporarily.
Generation retention is therefore an audit and configuration retention policy,
not an unbounded OS rollback history.

Both root slots share `/var`, the ESP, firmware variables, and usually the same
physical disk. A/B rollback can recover from an invalid target root or target
runtime failure when the shared state and source boot artifacts remain sound. It
cannot recover corruption, exhaustion, or loss of `/var`, the ESP, firmware boot
state, or the disk, and it does not restore service-owned data. Recovery from
those failures requires independent backups, rescue access, or reinstall.

## Service ordering implications

Katl must establish persistent identity and projected state before dependent
services read it:

```text
state partition mounted at /var
machine identity available to systemd
katl-generation-activate.service creates selected sysext/confext activation paths under /run
systemd-sysext.service
systemd-confext.service
katlc-agent.service startup audit
/etc/kubernetes bind mount active
/etc/ssh host key projection active
systemd-networkd.service
sshd.service
containerd.service
kubelet.service
kubeadm child processes launched by the katlc agent executor
```

The `/etc/kubernetes` bind must be validated after confext activation so a
confext overlay cannot hide the persistent Kubernetes subtree.

This ordering is dependency ordering for services that exist in a selected
generation, not a generation 0 boot-health checklist. `/etc/kubernetes`,
containerd, kubelet, and kubeadm automation become required only for
kubeadm-ready generations.

`/run` activation links are derived state. Every boot recreates them from the
generation selected by boot metadata and `/var/lib/katl/boot/selection.json`,
then validates the selected generation spec and status before systemd-sysext or
systemd-confext consumes the links.

The concrete first implementation rules are:

| Path | Mount behavior | Dependent services |
| --- | --- | --- |
| `/var` | `KATL_STATE` on the disk holding the running root, mounted by the generated `var.mount` | All persistent node services |
| `/var/lib/containerd` | Native directory on `/var`, no bind mount | `containerd.service` orders after `var.mount` and uses `RequiresMountsFor=/var/lib/containerd` |
| `/var/lib/kubelet` | Native directory on `/var`, no bind mount | `kubelet.service` orders after `var.mount`, `containerd.service`, and `etc-kubernetes.mount` |
| `/var/lib/etcd` | Native directory on `/var` | Kubelet, kubeadm automation, and `katl-kubeadm-ready.target` order after `var.mount` |
| `/etc/kubernetes` | Bind mount from `/var/lib/katl/kubernetes/etc-kubernetes` with `etc-kubernetes.mount` | Kubelet, kubeadm automation, and `katl-kubeadm-ready.target` order after the projection |

The detailed mount rules are recorded in
`docs/internal/writable-state-layout.md`. The focused `/etc/kubernetes`
projection decision is recorded in
`docs/internal/etc-kubernetes-projection.md`.

## Deferred details

The exact generated unit file contents belong in the follow-up mount unit
implementation tasks. VM validation must prove that `/etc/machine-id`,
`/etc/kubernetes`, SSH host keys, native `/var` service state, and selected
extension activation paths are present before their consumers start.
