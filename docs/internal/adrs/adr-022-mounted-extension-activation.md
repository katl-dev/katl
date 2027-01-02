# ADR-022: Userspace extensions are activated by mounting each at its prefix

Status: accepted.

Date: 2026-12-19.

This ADR decides how a release activates userspace extensions once it stops
merging them. It specifies behavior to implement, and acceptance does not
establish its availability: a release that advertises the extension ABI
without mounting merges. The questions this ADR first left open are [settled
below](#settled-questions).

Nothing here changes what an extension image may contain. The design depends
on the private prefix and the named entries of
[ADR-020](adr-020-external-extension-abi.md).

## Context

A userspace extension is activated today by merging its sysext image into
`/usr` and `/opt` with systemd-sysext and its confext image into `/etc` with
systemd-confext. `generation.ApplyActivation` verifies each image's digest
and rebuilds the links in `/run/extensions` and `/run/confexts`, and the
stock systemd units merge them before `sysinit.target`.

A change to an extension's payload is staged and takes effect at the next
boot. The reason is the merge. Every extension is a lower layer of one
overlay per hierarchy, and systemd-sysext replaces a merged set by unmerging
each hierarchy before it builds the new overlay. Between the two steps the
content of every extension is absent, including the Kubernetes payload, and
a merge that fails after the unmerge leaves every extension unmerged. No
option makes the replacement atomic.

Three code paths already refresh a merge on a running node, each on its own:
configuration apply refreshes the confext, the Kubernetes upgrade swaps the
Kubernetes sysext and refreshes the sysext merge, and bootstrap readiness
refreshes both. Once an operator selects an external extension, each
Kubernetes upgrade also unmerges that extension for a moment.

The requirement is that an operator installs, updates or removes one
userspace extension on a running node without a reboot, and that the change
stops or restarts only what that extension owns. The generation stays the
only statement of what is active, rollback stays a selection of a recorded
generation, and nothing runs from bytes that were not verified.

The programs that matter most run in the host's mount namespace: containerd
starts a runtime's shim for each sandbox, runs a CNI plugin for each pod
network, and an operator runs commands from a shell. A mechanism that makes
an extension visible only to its own units cannot serve them.

## Decision

1. A release mounts each userspace extension's image read-only at a
   location Katl owns, exposes the extension's private prefix as a symbolic
   link into that mount, and provides the extension's named entries itself.
   Nothing from an external extension is merged into `/usr` or `/opt`.
2. A change to one extension mounts the new image beside the old one,
   replaces the prefix link with one atomic rename, and restarts that
   extension's units. No other extension is touched.
3. Boot activation and a change on a running node call one owner with one
   set of rules. They differ in their inputs.
4. The merge remains for release-owned extensions that change only with the
   release and for legacy bundles, at boot only. Nothing refreshes a sysext
   merge on a running node.
5. The Kubernetes payload moves to mounted activation first, because Katl
   owns both the payload and its consumers. A [spike](#spike-v3-extensions-mount-first)
   reorders this for early validation.

## Spike: v3 extensions mount first

This is an explicit spike decision, made to validate an external extension
early: v3 extensions mounted at boot before the Kubernetes payload moved, and
the payload is [mounted](#the-kubernetes-payload) now
([#1948](https://github.com/katl-dev/katl/issues/1948)).

The spike covers boot activation of commands and units, and the active state
in status, and replacement of a base service at boot. A [change on a running
node](#changes-on-a-running-node) covers daemon and command extensions; a change
to an extension with a handler or a shim takes effect at the next boot. The
spike does not cover the boot-health observation
described under [Observation](#observation), or the CNI plugin entry. Boot
activation refuses an image that holds an entry it does not provide.

## Activation

### What is mounted

The running release decides from an image's class whether it mounts or merges
it. It does not decide from a recorded `ActivationPath`, a link path or a file
name, so a generation written by a release that merges is mounted by one that
mounts, and merged again after a rollback, with no change to its record. One
exported function in `generation`, beside `KatlLayer`, makes the decision.
Activation planning, the mount owner, observation and status call it.

The function reads facts that the generation records:

- For a selected bundle, the class is the artifact kind, `record.artifactKind`
  in the bundle's entry of the generation's
  [extension records attachment](adr-020-external-extension-abi.md#persisted-inputs).
  A `katl.system-extension.v3` image is mounted. A v1 or v2 image is merged.
- Katl's own sysexts have no such entry, and their class follows from the name
  the generation records for the sysext. `kubernetes` is mounted. The endpoint
  advertiser and the module index layer are merged.
- A selection without a record is classified as ADR-020's
  [retained selections](adr-020-external-extension-abi.md#classifying-retained-selections)
  are, so a generation from before the attachment holds only merged bundles. A
  v3 selection without a matching record is damaged.

The release that first advertises `katl-extension-1` writes the artifact kind.
ADR-020 has a release that writes the attachment always record it, and a
release advertises the ABI only with format 2 attachments.

### Image, mount and prefix

The image file stays where the generation holds it, and its digest is
verified before it is mounted, as it is before a merge today.

```text
/var/lib/katl/generations/<generation>/sysext/<id>.raw   verified image
/run/katl/extensions/<id>/<digest>/                      read-only mount
/opt/katl/<id> -> the mount's opt/katl/<id>              prefix link
```

The mount is read-only with `nodev` and `nosuid`. ADR-020 already rejects
set-user-ID and set-group-ID modes in an image.

The root file system is read-only, so Katl cannot create `/opt/katl/<id>`
there. The base image ships `/opt/katl` as a symbolic link to a directory
under `/run/katl`, and Katl creates one link per extension in that
directory. A release that mounts therefore needs no mount over `/opt`.

Replacing a payload creates the new link under a temporary name and renames
it over the old one. A lookup made before the rename resolves to the old
mount and a lookup made after it resolves to the new one. The old mount is
detached lazily, so a process that still runs from it keeps its files until
it exits.

Several payloads of one extension can be mounted at once, and exactly one is
selected by the link. That is the difference from a store that puts a
version in the path: the path an extension's files name is stable, so units,
handler files and operator overrides do not change with the version.

### Named entries

| Entry | How Katl provides it | Effect of a change |
| --- | --- | --- |
| Unit | Copies the unit file and its drop-ins into `/run/systemd/system` and reloads the service manager | The extension's units restart |
| Command | A link in a directory Katl owns on the default search path, pointing at the prefix path | None; the link follows the prefix |
| Runtime shim | A command, in a directory that containerd's own search path includes | None; the link follows the prefix |
| Runtime handler | The extension's `containerd.runtime` file, as today | containerd restarts when a handler table is added, changed or removed |
| CNI plugin | A link in a directory Katl owns that containerd's `bin_dirs` lists | None; containerd looks a plugin up for each invocation |
| Configuration | `/etc/<id>/` from the confext, with operator files above it, as today | The extension's units restart |
| Mask of a replaced base unit | Masks the unit under `/run/systemd/system`, for an extension with a [`replaces-unit` claim](adr-020-external-extension-abi.md#replacing-a-base-service) | Set and removed in the same journaled step as the extension's other entries |

Removing an extension deletes its mask, and the existing owner of configured
units then starts the base unit if the generation enables it, as at boot. The
unit that replaces it is enabled only while its extension is mounted.

Unit files are copied because the service manager requires a linked unit
file to be readable when it starts, which a file on a later mount is not.
`/run/systemd/system` takes precedence over the units of the base image and
yields to `/etc/systemd/system`, so operator drop-ins keep applying.

An entry points at the prefix path and not at the mount, so the one rename
that replaces the payload also redirects every command and plugin.

The command directory has to be on containerd's search path as well as on a
login session's. containerd reloads some containers after a restart by
resolving their shim by name, as ADR-020's integration hooks describe.
`containerd.service` sets no `PATH`, so it searches the service manager's
default. The base image ships `/usr/local/bin` as a symbolic link to a
directory under `/run/katl`, which also serves storage drivers that enter the
host's namespaces with their own search path.

`/usr/local/bin` precedes `/usr/bin` on that path. ADR-020's
[path conflicts](adr-020-external-extension-abi.md#path-conflicts) already
refuse a command entry named like a base program in `/usr/bin`, so no name
rule is added. The release's root check asserts what that relies on:
`/usr/local/bin` is the expected link, and no other directory on the default
search path holds a base program.

Configuration that must match a payload belongs under the prefix, where the
rename replaces it together with the payload. `/etc/<id>/` holds what an
operator may override. It changes with a confext refresh, which is a
separate step from the rename, so for a moment a new payload can meet the
previous `/etc/<id>/`.

### Boot

Activation runs before `sysinit.target` and before containerd and the kubelet.
Katl mounts each image with `systemd-dissect`, in a oneshot unit of its own
after `katl-generation-activate.service`, whose private mount namespace would
keep the mounts from the host. The management agent calls the same function in
its own process for a change on a running node. A generation's rollback target
is activated the same way from its own record.

- Verification moves with the mount. The process that mounts an image verifies
  its digest, and `ApplyActivation` no longer verifies or links images of a
  mounted class, so an image is hashed once and never mounted on another
  process's check.
- The mount unit orders before `katl-system-extensions-reload.service`, which
  remains the owner of the boot reload, and does not reload the service manager
  itself. The existing owner of configured units starts an extension's units,
  at boot and on a running node.
- The unit keeps the sandbox settings that imply no mount namespace: a
  capability bound, a system call filter that allows mounts and an address
  family restriction.
- The mount owner checks that each mount is `ro,nodev,nosuid`. That
  `systemd-dissect` sets these flags is not yet established.

### Observation

ADR-020's observation after the merge has an equivalent for mounted
extensions, which runs before any consumer starts and gates boot health:

- each selected extension has a mount at the path named by its recorded
  digest, and the mount's backing file is the file whose digest activation
  verified;
- the prefix link resolves into that mount, and each named entry resolves;
- no extension is mounted or linked that the generation did not select;
- a replaced base unit is masked exactly when a selected extension claims it.

The boot check requires the backing file to be the file that the generation
records. A live change leaves an unchanged extension mounted from an earlier
generation's copy, which retention can remove, so on a running system an image
with the recorded digest counts, read through the block device. A live change
that could not release a mount leaves it until the next boot, so on a running
system a mount that nothing links to does not count against the selection.
Another payload of a selected extension never does, since its links select one.

Status reports an extension active only when all of these hold. Mounted
activation extends the observation that ADR-020 defines, so status, boot
health and the live operation ask one function.

## Changes on a running node

A change is a typed, journaled operation under the management agent's
operation lock, with the steps: stage and verify, mount, stop the
extension's units, replace the link and the entries, start the units, check
health, then commit the generation or reverse the steps.

| Change | Steps beyond the common ones | Rule |
| --- | --- | --- |
| Install an extension | containerd restarts if it adds a handler | None |
| Update a payload, same handler tables | None | Deferred to the next boot while a sandbox of one of its handlers exists |
| Update that changes a handler table | containerd restarts | As above |
| Remove an extension | containerd restarts if it removes a handler | Refused while a sandbox of one of its handlers exists |
| Change of a daemon or command extension | None | None |

The plan states, for each extension, whether the change applies now or at
the next boot, which units restart, and whether containerd restarts.

One apply has one mode. An apply that changes an extension which could change
now, together with something that must wait for a boot, is staged whole, and
the plan names the change that causes it.

The rules for runtimes follow from how containerd behaves.

- containerd reads handler tables only when it starts, so adding, changing
  or removing one needs a restart. The restart stops only the daemon: its
  unit kills the main process alone, the shims keep running, and containerd
  reconnects to them from their state directories. On the prototype node the
  CRI socket was unavailable for about 0.2 seconds, the node stayed ready,
  and no container restarted under crun, Kata Containers or gVisor.
- That holds for gVisor only while its shim is found by name. With the shim
  reachable only by its prefix path, every gVisor container exited when
  containerd restarted, which is why ADR-020 makes the shim a command entry.
- When containerd restarts and a sandbox's shim cannot be resolved, it
  deletes the sandbox's state and leaves its processes running unmanaged. On
  the prototype node the pods then reported unknown, and restoring the
  runtime started the workloads a second time beside the orphans, which had
  to be killed by hand. Removing a runtime while one of its sandboxes exists
  is therefore refused.
- A sandbox can outlive the payload it started from, and a runtime may read
  its payload again later. gVisor's shim reads the path of `runsc` each time
  a container is created. On the prototype node a sandbox started by one
  gVisor release created and ran containers with the next release's `runsc`.
  One pair of releases is not a promise by the runtime, so an update waits
  by default while a sandbox of that handler exists.

An update that waits for sandboxes to end has no override: the operator drains
or deletes the pods the plan names and applies again. No runtime states that a
running sandbox tolerates a newer payload, so every runtime update waits.

The restart of containerd is the same step that
[#1649](https://github.com/katl-dev/katl/issues/1649) needs for operator
overlays, and it has one owner.

## The Kubernetes payload

The Kubernetes payload is a release-owned image and is outside ADR-020. It
moves to mounted activation with its image unchanged. The base image ships
fixed links for `kubelet`, `kubeadm`, `kubectl`, `crictl`, `ethtool` and
`socat` that point into the payload through a stable path under `/run/katl`,
which is not an extension's prefix. One list names the six, and the image
build and its checks read it or are checked against it. Katl provides
`kubelet.service` and its `10-kubeadm.conf` drop-in as it provides an
extension's unit, and nothing else from the image: its `ssh.socket` and
`ssh@.service` do not become units. `ethtool` and `socat` take their
libraries from the base, which the change that adds the links has to check.
The stable path is a mount of the selected payload and not a link to it. A
process with a private copy of the host's mounts, such as a pod holding the
host root, never sees a mount made after its copy, so a link would lead it to
an empty directory. A mount keeps it on the payload it copied, as a merged
payload does, and one that receives the host's mounts sees the new payload.

A Kubernetes upgrade then stops the kubelet, replaces the mount at the stable
path and starts the kubelet, where it runs `systemd-sysext refresh` today.

After that move no code path refreshes a sysext merge on a running node, and
the three refresh call sites reduce to the confext refresh in configuration
apply.

### Transition from the merged form

The Kubernetes bundle does not change. The running release decides whether to
merge or mount its image, so one published build serves releases of both kinds
and a node changes over when it boots a release that mounts. There is no
conversion step, no second kind of bundle and no change to `cluster.yaml`.

A release that mounts writes the same generation record for the Kubernetes
image as a release that merges, including `ActivationPath`. A failed trial,
`generations select` and an upgrade to an older KatlOS image each hand a
merging root a record that the newer agent may have written, after a
Kubernetes upgrade or a configuration change, and that root has to read it.
Rollback keeps the limits it already has.

Published bundles therefore keep the merged form, with the programs as regular
files at their `/usr/bin` paths, including bundles built over a base that has
links there. Each bundle is checked against the current release and `main`
before it is published
([#1967](https://github.com/katl-dev/katl/issues/1967)). Once a release that
mounts is current, the last release that merges is pinned as a further target
of that check, and stays one until a recorded decision removes it. Older
releases resolve the same builds without a check.

These changes to the payload need a new runtime interface, `katl-runtime-2`,
and none of them may be made under `katl-runtime-1`:

- a different image form or location, such as the payload under `/opt/katl` or
  the ADR-020 bundle format;
- removing what a merging release reads: the programs as files at their
  `/usr/bin` paths, `kubelet.service` with its drop-in, or the release record;
- anything that the reader on a released node refuses, such as a fifth layer,
  a new role, or a signature in place of the `unsigned-fixture` marker;
- `kubeadm`, `kubelet`, `kubectl` or `crictl` being unable to run on both the
  current release and `main`.

A library that only a helper needs does not. `socat` and `ethtool` are
helpers that no Kubernetes program calls, so the remedy is a payload that
carries the library, does not need it, or leaves the helper out. Before a
`katl-runtime-2` bundle is published, the upgrade path has to ask each node
for its interface, and the bundle is published under its own pointer only.

A release takes the base links
([#1947](https://github.com/katl-dev/katl/issues/1947)) and mounting
([#1948](https://github.com/katl-dev/katl/issues/1948)) together, or the links
alone. With the links alone it still merges: the payload's files cover the
links, and without a bundle the links lead nowhere and the kubelet stays off,
as today. Mounting without the links is not a valid state.

## What stays merged

- Release-owned extensions that change only with the release. These include
  kernel extensions, whose modules the kernel finds only under
  `/usr/lib/modules`, and the endpoint advertiser, whose content is under
  `/usr/lib/katl/endpoint-advertiser`. They are merged at boot and change at
  the next boot.
- Legacy bundles, for as long as a release accepts them.

All v3 extensions move to mounted activation in one change. A merged sysext
that carries a directory at a path the base ships as a link would hide that
link, and everything mounted behind it. A merged image may therefore provide
no path that the base ships as a link into `/run/katl`, which covers
`/opt/katl`, `/usr/local/bin` and the Kubernetes links. The one exception is
the Kubernetes payload, which may provide exactly its six linked names, merged
or mounted. ADR-020's path conflict check owns the refusal and the exception.
For a legacy bundle the severity follows ADR-020's legacy rule, so the conflict
is shown until the first `accept-and-warn` target and refused from it.

A root that merges v3 extensions keeps doing so from its own code, and a root
that mounts them never merges them. The change that starts mounting v3
extensions therefore removes their merge path, whether or not a release was
cut that merges them.

Userspace that must match a kernel module, such as a GPU driver's libraries,
needs to activate at boot with its kernel extension. That is a later class
and is not designed here.

## Security

Extension programs run only from read-only mounts of images whose digests
were verified at activation, and from no writable location. Integrity is
checked at activation and not continuously, as it is for a merged image
today. Which other locations on a node may hold executables is decided under
[#1485](https://github.com/katl-dev/katl/issues/1485).

## Alternatives considered

### Keep the merge and orchestrate the refresh

The Kubernetes upgrade already stops its consumer, refreshes and starts it
again, and the same sequence could serve any extension. It is the least
work. The absence lasts milliseconds and exposes the base tree. It keeps
the shared failure, though: one extension's change can leave every extension
unmerged, the Kubernetes payload included, and an unchanged extension is
remounted on every change.

### Replace the merge atomically

The kernel can mount beneath an existing mount, and the service manager uses
that elsewhere, but systemd-sysext does not. Closing the gap is upstream
work or a merge of Katl's own, and every extension would still share one
overlay.

### Replace the mount instead of a link

The prefix could be a mount point whose mount is replaced by mounting
beneath it and detaching the old mount. It needs a mount point on the
read-only root for each extension and Katl's own use of the system call. A
rename of a symbolic link is atomic and needs neither.

### Run each extension in a private root

`RootImage=`, `ExtensionImages=` and portable services give a unit its own
view of the file system, so software built for `/usr` runs without a
rebuild. Those mounts are private to the unit and are not visible on the
host, and a unit with its own mount namespace no longer propagates mounts to
the host. They cannot serve a runtime shim, a CNI plugin or an operator
command. They suit a self-contained daemon, and a later class could offer
one beside mounted activation.

### Put the version in the path

A prefix that names the payload's version lets several versions be active at
once and removes the mismatch between a running sandbox and a newer payload.
Every unit, handler file and operator override would then name a different
path for each version, and a payload cannot contain a path derived from its
own digest.

## Settled questions

| Question | Decision |
| --- | --- |
| Whether a runtime states that a running sandbox tolerates a newer payload | No statement. Every runtime update [waits](#changes-on-a-running-node). One can be added later without breaking an image |
| Which directory holds commands | [`/usr/local/bin` as a link under `/run/katl`](#named-entries), with no new name rule |
| How `/etc` content is delivered | The confext is kept, with the refresh and rollback that configuration apply already owns. `/etc` keeps its momentary gap on a change |
| Who mounts | Katl, with `systemd-dissect`, in [a separate boot unit](#boot), and no native mount units |
| How an operator applies an update at once to a runtime with sandboxes | By draining or deleting the pods and applying again |
| How an extension provides a file at a fixed `/etc` path outside `/etc/<id>/` | Not provided. An operator file set can write the path, and a later ADR-020 path class can add it |
| What decides whether an image is mounted or merged | [The image's class](#what-is-mounted), decided by the running release |

## Evidence

Read from source, not observed on a node:

- systemd 262.2: systemd-sysext unmerges before it merges and has no atomic
  mode; a refresh with an unchanged set is skipped; a linked unit file must
  be readable when the service manager starts; `ExtensionImages=` mounts are
  private to the unit.
- containerd 2.3.7, the version KatlOS ships: handler tables are read at
  start only; an absolute `runtime_path` is checked on each use, and a shim
  found by name is cached until restart; a sandbox keeps the shim path it
  started with; a missing shim path at restart deletes the sandbox's state;
  a CNI plugin is looked up on each invocation.
- gVisor's shim reads its configuration on each container create. Kata
  Containers' release compiles the prefix `/opt/kata` in and names every
  path in its configuration.

Observed on one node, in a prototype recorded on
[#1683](https://github.com/katl-dev/katl/issues/1683): KatlOS v2026.12.1 on
the standard kernel, with gVisor 20261123.2 and 20261214.0 and Kata
Containers 4.5.0 and 4.4.0, each built to the `/opt/katl/<id>` layout by
hand.

- Both runtimes ran pods from the prefix under today's merge, and the same
  images ran them unchanged from a mount with a prefix link once the merge
  was removed.
- Replacing the prefix link under running pods left those pods running and
  reachable. A new pod used the new payload. The old mount was busy while
  the old pods ran and unmounted after they were deleted.
- The results for a containerd restart, a removal and gVisor's version
  mismatch are stated with the rules above.
- Kata Containers' QEMU has its data path compiled in and did not find its
  firmware from the new prefix. It ran when started through a wrapper that
  passes the path.
- The base image had to provide `/opt/katl`. The prototype mounted a
  temporary file system over `/opt` to stand in for the link this ADR
  specifies.

Not observed: the LTS kernel, a containerd restart with the images merged,
and an update of Kata Containers to a newer release under a running pod.

A survey of 59 userspace extensions published for another node operating
system found 21 that fit this model as built and 7 that need a build for the
prefix. Most of the others lack an entry kind and not a path under `/usr`:
udev rules, kubelet credential providers, static users, containerd snapshot
plugins and a declared dependency between extensions. Each is an addition to
ADR-020's path classes and none changes this design.

## Consequences

An operator changes one extension without a reboot, and a Kubernetes upgrade
no longer disturbs other extensions.

Katl owns more of activation: the mounts, the links, the copied units and
their observation. systemd no longer reports which userspace extensions are
active, so status and boot health rely on Katl's own observation.

A release that advertises the ABI without mounting merges extensions built to
the same layout and applies a change at the next boot.

## Follow-up

- Implement mounted activation
  ([#1686](https://github.com/katl-dev/katl/issues/1686)), in the order given
  under [Decision](#decision).
