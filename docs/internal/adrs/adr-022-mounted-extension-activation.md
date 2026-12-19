# ADR-022: Userspace extensions are activated by mounting each at its prefix

Status: accepted.

Date: 2026-12-19.

This ADR decides how a release activates userspace extensions once it stops
merging them. It specifies behavior to implement, and acceptance does not
establish its availability: the first release that advertises the extension
ABI still merges. The [open questions](#open-questions) are settled, and
recorded here, before implementation starts.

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
4. The merge remains for release-owned kernel extensions and for legacy
   bundles, at boot only. Nothing refreshes a sysext merge on a running
   node.
5. The Kubernetes payload moves to mounted activation first, because Katl
   owns both the payload and its consumers.

## Activation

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

Unit files are copied because the service manager requires a linked unit
file to be readable when it starts, which a file on a later mount is not.
`/run/systemd/system` takes precedence over the units of the base image and
yields to `/etc/systemd/system`, so operator drop-ins keep applying.

An entry points at the prefix path and not at the mount, so the one rename
that replaces the payload also redirects every command and plugin.

The command directory has to be on containerd's search path as well as on a
login session's. containerd reloads some containers after a restart by
resolving their shim by name, as ADR-020's integration hooks describe, and
its unit searches `/usr/local/bin` and `/usr/bin` only.

Configuration that must match a payload belongs under the prefix, where the
rename replaces it together with the payload. `/etc/<id>/` holds what an
operator may override. It changes with a confext refresh, which is a
separate step from the rename, so for a moment a new payload can meet the
previous `/etc/<id>/`.

### Boot

Activation runs where it runs today, before `sysinit.target` and before
containerd and the kubelet. It mounts each selected extension, creates the
prefix links and the entries, and reloads the service manager once. A
generation's rollback target is activated the same way from its own record.

### Observation

ADR-020's observation after the merge has an equivalent for mounted
extensions, which runs before any consumer starts and gates boot health:

- each selected extension has a mount at the path named by its recorded
  digest, and the mount's backing file is the file whose digest activation
  verified;
- the prefix link resolves into that mount, and each named entry resolves;
- no extension is mounted or linked that the generation did not select.

Status reports an extension active only when all three hold.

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

The restart of containerd is the same step that
[#1649](https://github.com/katl-dev/katl/issues/1649) needs for operator
overlays, and it has one owner.

## The Kubernetes payload

The Kubernetes payload is a release-owned image and is outside ADR-020. It
moves to mounted activation with its image unchanged. The base image ships
fixed links for `kubelet`, `kubeadm`, `kubectl` and `crictl` that point into
the payload's mount point, and Katl provides `kubelet.service` as it provides
an extension's unit. A Kubernetes upgrade then stops the kubelet, replaces
one link and starts the kubelet, where it runs `systemd-sysext refresh`
today.

After that move no code path refreshes a sysext merge on a running node, and
the three refresh call sites reduce to the confext refresh in configuration
apply.

## What stays merged

- Release-owned kernel extensions, whose modules the kernel finds only under
  `/usr/lib/modules`. They are merged at boot and change at the next boot.
- Legacy bundles, for as long as a release accepts them.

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

## Open questions

- Whether a runtime states that a running sandbox tolerates a newer payload.
  If one does, its update need not wait for sandboxes to end.
- Which directory Katl owns for commands. It has to be on containerd's
  search path, and storage drivers that enter the host's namespaces search
  the conventional directories with their own search path. Shipping
  `/usr/local/bin` in the base image as a link to a directory under
  `/run/katl` satisfies both; the prototype instead extended containerd's
  search path with a drop-in.
- How an extension's `/etc` content is delivered. Keeping the confext keeps
  the unmerge and merge of `/etc` on every change, which configuration apply
  already has; the alternative is to copy it into Katl's generated layer.
- Whether Katl mounts the images itself or writes native mount units.
- How an operator applies an update at once to a runtime that has sandboxes.
- How an extension provides a file that other software reads at a fixed
  `/etc` path outside `/etc/<id>/`.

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

The first release that advertises the ABI does not include this. It merges
extensions built to the same layout and applies a change at the next boot.

## Follow-up

- Settle the open questions and implement mounted activation, starting with
  the Kubernetes payload
  ([#1686](https://github.com/katl-dev/katl/issues/1686)).
