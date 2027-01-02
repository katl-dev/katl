# ADR-020: External extension ABI, compatibility and admission

Status: accepted.

Date: 2026-11-28.

This ADR specifies interfaces and behavior to implement, including the
`katl.system-extension.v3` bundle kind, the `systemExtensionPolicy` field and
the `katl-extension` author commands. Acceptance does not establish
their availability. A release provides the ABI only when its target facts
advertise it, under the conditions in
[Advertising the ABI](#advertising-the-abi).

It amends [ADR-012](adr-012-user-owned-system-extension-bundles.md) and
[ADR-015](adr-015-release-owned-kernel-extensions-and-external-userspace-builds.md);
[Amendments](#amendments) lists what changes in each.

## Decision

KatlOS defines one contract for userspace system extensions built outside the
Katl repository: extension ABI `katl-extension-1`. The contract is closed. An
extension image may contain only paths that belong to a named path class,
every dependency on the runtime is a typed requirement, and a node rejects a
bundle whose requirements it cannot evaluate or its target does not provide.

An extension's content lives under one private prefix, and it reaches the
host through named entries: commands, units, runtime handlers and plugins.
The contract promises the prefix and those names. It does not promise how a
release activates an extension or when a change takes effect, so a release
can change its activation without a new ABI version.

The ABI is carried by Katl metadata. The native systemd token
`SYSEXT_LEVEL=katl-runtime-1` does not change. It is the native merge token of
the glibc x86-64 runtime family and carries no other promise.

One pure decision determines whether a candidate set of extensions is
admissible on a target runtime. Its inputs are facts and inventories shipped
with the target image, the effective operator configuration, and requirements
verified once from each bundle and persisted with the generation. Install,
every configuration apply, both host upgrade paths and status call the same
decision.

Build provenance is admitted once, on the workstation. `katlctl` verifies the
evidence and produces an admission record bound to the selected repository,
the bundle, the policy and the verdict. The node enforces the record and
verifies no signatures.

Bundles built before this contract are legacy. Each release states, in its
own target facts, whether it accepts them. The first release that advertises
`katl-extension-1` accepts them and warns; the second release series after it
refuses new legacy selections. Katl stops building its in-tree userspace
extension, BIRD, and does not migrate it.

Kernel-module extensions remain release-owned in this repository, as ADR-015
decided.

## Context

ADR-012 made user-owned system extensions opaque generation inputs, and
ADR-015 moved userspace builds out of the repository behind a shared builder.
Neither defined what the runtime promises an extension.
`SYSEXT_LEVEL=katl-runtime-1` has no stated content. The base distribution
changed underneath it once without the token changing, while the in-tree BIRD
extension links libraries from the host.

Extension compatibility is also enforced unevenly. A userspace bundle's
manifest is checked when it is fetched, but its image is not inspected, a
pinned selection that is reused is not checked again, and a host upgrade
keeps an explicit bundle after comparing only its architecture and token.
systemd continues past an image it considers incompatible, so a selected
extension can be absent after boot while status reports it active.

A host declares exactly one `SYSEXT_LEVEL`. The Kubernetes sysext, the
endpoint-advertiser sysext and the kernel extensions match on it, and a host
upgrade refuses a target that declares a different one. Changing the token to
introduce a contract would therefore need a transition through the boot,
update and rollback paths for every node.

## The ABI

### Baselines

| Baseline | Contract |
| --- | --- |
| Identity | `ID=katlos`, matched exactly. `ID=_any` and an `ID_LIKE` match are not accepted. Nothing about the distribution the runtime is assembled from is part of the contract |
| Architecture and CPU | `x86-64` at the psABI baseline, x86-64-v1. Newer instructions are allowed only behind run-time detection. Another architecture is a separate row with its own baseline |
| Interpreter | A dynamic executable's `PT_INTERP` is `/lib64/ld-linux-x86-64.so.2` |
| libc | The glibc baseline manifest, below |
| Other host libraries | None. Every other soname is bundled by the extension or absent |

The CPU baseline is checked where it can be. An object that carries an
x86 ISA-level property note above the baseline is rejected. An object
without the note is covered by its author's guarantee, not by inspection, and
the author documentation says so.

### glibc baseline manifest

The libc contract is a manifest, per architecture, with one entry for each
public symbol an extension may bind to: the SONAME that exports it, the
symbol name, its version, whether it is a function or a data object, and for
a data object its size. The manifest also names the interpreter. Symbols
versioned `GLIBC_PRIVATE` are excluded and may not be used.

The manifest is measured from the runtime roots of the first release that
advertises the ABI, for every kernel flavour that release ships, reviewed,
and committed as an immutable artifact. Its contents, not a digest of them,
are distributed in the SDK and compiled into every inspector.

- An extension may bind only to entries in the manifest. There is no opt-in
  for a newer symbol.
- A later release may advertise the ABI only if its roots export every entry
  in the manifest. A release check compares the root with the manifest entry
  by entry, so a root that keeps a version label but drops a symbol fails,
  and a root that only adds symbols passes.
- An extension that needs a symbol added after the baseline waits for a later
  ABI version.

### Library closure

Bundled libraries live flat in `/opt/katl/<id>/lib`. Every dynamic executable
and every bundled shared object carries a `RUNPATH` to that directory
relative to `$ORIGIN`, because `RUNPATH` applies only to the object that
carries it. A static executable carries none. `DT_RPATH` is rejected. A
bundled shared object may not use a SONAME that the baseline manifest names.

Inspection resolves each object's dependencies transitively as the dynamic
loader would, through its `RUNPATH` and then the baseline objects, without
executing anything. A dependency that resolves nowhere, or to a host soname
outside the baseline, makes the image invalid, as does an undefined symbol
bound to the baseline that the manifest does not list. Every bundled shared
object is inspected, including one that no other object names in `DT_NEEDED`.

A strong undefined symbol that carries no version must be defined by a bundled
library in the object's own transitive `DT_NEEDED` closure, or be listed in the
baseline manifest for a baseline library that the object or one of those
bundled libraries names in `DT_NEEDED`. A baseline library's own dependencies
do not count. Nor does a definition in an executable, or in a library that only
the loading program needs, although the dynamic loader might find it: an object
must be valid whichever program loads it. Inspection does not check weak
references. Accepting a host program's definitions needs a declaration in the
bundle that an earlier reader rejects, as a reader that predates the
[`replaces-unit`](#replacing-a-base-service) claim rejects that kind. An
earlier release then does not report such a bundle as missing a symbol. The
declaration needs no new ABI version.

A bundle carries an inventory of its bundled libraries by package, version
and digest. A fix to a bundled library reaches nodes only through a new
immutable revision of the extension, and the extension's publisher owns that
rebuild.

### Extension ids

`<id>` names an extension. It consists of lowercase letters, digits and
hyphens, and begins with a letter. The sysext image is named `<id>` and the
confext image `<id>-conf`.

An id is invalid when:

- it begins with `katl` or `zzzz`, or ends with `-conf`;
- it is in the ABI's reserved-name list, which contains the first path
  component of every integration path, provided or deferred, such as
  `containerd`, `systemd`, `udev`, `dbus-1`, `cni`, `cdi`, `firmware`,
  `sysctl.d`, `modules-load.d` and `extension-release.d`;
- the target's base path inventory contains `/etc/<id>` or `/opt/katl/<id>`.

The third rule is evaluated against each target, so an id that a later
release's base comes to use is rejected on that release, at plan, with the
conflicting path named.

### Layout

An extension's private prefix is `/opt/katl/<id>`. Its programs, bundled
libraries, data and license texts live under the prefix, and its files refer
to its own content only by paths under it. Outside the prefix an image holds
configuration, named entries and its release record.

The prefix is under `/opt` so that more than one activation can deliver it.
systemd-sysext merges `/usr` and `/opt`, so a release that merges provides
it, and a release that mounts each extension can provide it as an entry of
`/opt/katl`. Private content under `/usr` could reach a node only by being
merged.

An image may contain only paths in these classes. Each path is validated in
its own image class: a sysext carries paths under `/usr` and `/opt`, a
confext paths under `/etc`.

| Class | Paths | In the first ABI version |
| --- | --- | --- |
| `core` | sysext: `/opt/katl/<id>/**`, command entries at `/usr/bin/*`, and the image's own release record. confext: `/etc/<id>/**` and the image's own release record | Provided |
| `systemd.units` | Unit files under `/usr/lib/systemd/system` and drop-ins for the extension's own units | Provided |
| `containerd.runtime` | `/etc/containerd/conf.d/50-<id>.toml` | Provided |
| `cni.plugin` | Plugin entries at `/usr/libexec/cni/*` | Provided |
| `dbus.system` | D-Bus system policy and activation files | Not provided |
| `udev.rules` | `/usr/lib/udev/rules.d/*` | Not provided |
| `firmware` | `/usr/lib/firmware/**` | Not provided |
| `sysctl`, `modules-load` | Fragment files | Not provided |
| `cdi` | CDI specification files | Not provided |

Classes are disjoint. A path is classified by the integration class that
matches it before `core` is considered, and the reserved-name rule keeps
`/etc/<id>` from covering an integration path. A path with hook semantics
always passes its scoped validator; it can never be admitted as private
content.

A class that is not provided is a requirement no target satisfies, so an
image that uses it is rejected. Inspection also refuses an image that uses a
class it has no validator for, whatever the files say, so no such bundle is
built. A release provides a class together with its validator, by adding the
class to its target facts once the behavior is established: a boot
observation for `dbus.system` and `udev.rules`, the existing activation owner
taking the files as input for `sysctl` and `modules-load`, and a decision under
[ADR-013](adr-013-firmware-and-cpu-microcode-support.md) for `firmware`.

No ABI version allows `/usr/lib/modules`, `/usr/lib/katl`,
`/usr/lib/os-release`, another image's release record,
`/usr/lib/sysusers.d`, `/usr/lib/tmpfiles.d`, or a protected `/etc` path. The
existing protection of `/etc/extension-release.d` gains one exception: a
confext's own release record, as a regular file.

Entry types are restricted. An image contains directories, regular files and
symbolic links. A symbolic link inside the private prefix must be relative
and must resolve inside that prefix. A command entry and a plugin entry are
the only symbolic links outside it, and [Named entries](#named-entries)
defines them. Devices, sockets, FIFOs, set-user-ID and set-group-ID modes, overlay
whiteouts, and overlay extended attributes in either the `trusted.` or the
`user.` namespace are rejected.

### Named entries

A named entry is how an extension offers something to the host. The contract
is the name. The directory in which the host finds an entry is not part of
the contract, and a release may change it.

| Entry | In the image | Contract |
| --- | --- | --- |
| Command | `/usr/bin/<name>`, a relative symbolic link that resolves to an executable regular file under the private prefix | `<name>` is found on the default executable search path of the service manager and of a login session |
| Unit | A unit file in the `systemd.units` class | The unit is loaded under its name |
| Runtime handler | A handler table in the `containerd.runtime` file | containerd offers the handler under its name |
| Runtime shim | A command entry with the name containerd derives from the handler's runtime type, such as `containerd-shim-runsc-v1` | containerd finds the shim under that name on its own search path |
| CNI plugin | `/usr/libexec/cni/<name>`, a relative symbolic link that resolves to an executable regular file under the private prefix | containerd finds the plugin under `<name>` |

A regular file at a command or plugin path is rejected.

An extension refers to its own programs by their paths under the prefix and
never through an entry, because an entry's location can change and the
prefix cannot.

- A unit's `Exec*=` settings name the extension's programs by their paths
  under the prefix. A unit that names one of its image's own command entries
  is rejected.
- A handler's options name the extension's programs and files by their
  paths under the prefix, and so does a `runtime_path`.
- Configuration under `/etc/<id>/` names the extension's helper programs and
  data by their paths under the prefix.

An extension does not refer to another extension's prefix or entries. A
dependency on another extension is the `extension` requirement, which no
target evaluates yet.

### Path conflicts

Conflicts are evaluated over canonical, typed paths: each path is resolved
through the target root's own directory symbolic links, and every entry has a
type. An image entry that equals one of the target root's directory symbolic
links in type and target is that link and is not a conflict; any other entry
at such a path is compared with its own type.

- Two owners that provide the same leaf conflict.
- A non-directory at a path that is an ancestor of another owner's path
  conflicts. So does a directory where another owner provides a file.
- Two owners that both provide the same directory do not conflict.
- A path the target's base provides conflicts with any extension that
  provides it, by the same rules.
- A v3 image's instance of a template unit that the base or a Katl image
  provides, such as `serial-getty@ttyS0.service`, conflicts with that template,
  because systemd loads the instance's file instead of it. A
  [`replaces-unit` claim](#replacing-a-base-service) on the instance that the
  target permits removes the conflict.

On a target that states no legacy rule, a conflict in which a legacy bundle is
an owner is shown in the plan, naming both owners and the path, and does not
reject the selection. From the first target whose rule is `accept-and-warn`, it
rejects the selection like any other conflict, and a host upgrade to that target
fails preflight with it.

Three exceptions are deliberate.

- An operator file that replaces a path from a bundled confext is allowed
  and shown in the plan, as ADR-012 defines.
- Katl's own images are checked as owners, so an extension cannot shadow
  them, but their content is not subject to the layout rules. A conflict
  between two of them is not a conflict of the selection.
- The kernel module owner authorizes replacements. For a candidate that
  includes a release-owned kernel extension, that owner already composes the
  module dependency indexes that overlay the base's and validates each
  declared replacement of a base module. It supplies the decision with the
  set of paths it authorized and the image that provides each. Such a path
  is not a conflict between that image and the base. Any other provider of
  the same path conflicts. The decision does not compute or validate module
  content; the kernel module owner remains the only one that does.

### Images and release records

A v3 bundle has exactly one sysext image and at most one confext image.
Legacy bundles keep ADR-012's cardinality.

Each image is an EROFS file system in a restricted profile: a bare file
system with no partition table, 4096-byte blocks, one device, and
uncompressed flat data, with no chunk-based files, external or shared blobs,
fragments, long extended-attribute prefixes, metabox or 48-bit layout.

The superblock is constrained as follows.

| Field | Rule |
| --- | --- |
| Placement | The EROFS superblock at byte 1024 of the file. A partition table is rejected |
| Block size | 4096 bytes |
| Compatible flags | Only `sb_csum`, `mtime` and `xattr_filter`. Any other bit is rejected by name |
| Incompatible flags | None. Any bit is rejected by name, or by value when unknown |
| Zero fields | Extension slots, available compression algorithms, extra devices, directory block bits, extended-attribute prefix count and the packed inode |
| Checksum | Verified when `sb_csum` is set |
| Size | The block count fits the file; the inode count fits the inode limit |

Some encodings carry no superblock flag, so an inspector also requires:

- an inode's format to set only its version and a flat data layout, plain or
  inline. Compressed and chunk-based inodes, and the bit that marks a
  directory without `.` or a file with one link, are rejected by name even
  when the superblock flags are clear;
- every extent to lie inside the file system, and an inline tail within one
  block, which may be the block after the one where the inode starts;
- directory entries to be unique and in strictly increasing byte order
  across the whole directory, `.` to name the directory and `..` its parent,
  and each entry's type to equal its inode's type. The kernel finds names by
  binary search, so an unsorted or duplicated listing would let an inspector
  and the kernel see different trees;
- each directory to be reached once. A second path to a directory is
  corrupt, which also excludes cycles;
- extended-attribute names to use `user.`, `trusted.` or `security.`, or be
  `system.posix_acl_access` or `system.posix_acl_default`;
- a symbolic link's target to be 1 to 4095 bytes with no NUL.

Inspection bounds its own work and not the payload. Inode count and directory
depth are bounded, one inventory-wide budget covers bytes read for extended
attributes and the names retained for the inventory, and the bytes read from
ELF objects are budgeted. Image size and file data size have no limit: the
reader addresses the image by offset, so its work does not grow with either.
[Payload size](#payload-size) gives the rule.

The extension builder ([#1158](https://github.com/katl-dev/katl/issues/1158))
and the conformance fixtures build images from a normalised entry stream
with explicit ownership, modes and extended attributes. They pass the stream
through standard input so mkfs cannot import metadata from a live host
directory. Given the same stream, epoch and mkfs version, builds produce
byte-identical images across hosts.

```sh
SOURCE_DATE_EPOCH=$EPOCH mkfs.erofs --quiet -b4096 -T"$EPOCH" --all-time \
  -Uclear --all-root --tar=f IMAGE < ENTRIES.tar
```

The explicit block size avoids using the build host's page size. The fixed
epoch applies to every inode, the UUID is cleared and ownership is root. Tar
full mode writes file data and the declared extended attributes. The producer
keeps the default xattr tolerance and uses no additional feature options.

Conformance testing covered unprivileged Linux inspection and native sysext
and confext merges on the standard (7.3) and LTS (6.18) kernels of KatlOS
2026.11.8 with systemd 262. The image reader's delivery still requires both
macOS runs below.

```sh
nix shell nixpkgs#go nixpkgs#erofs-utils -c go test -count=1 ./internal/extensionimage
```

run on a Mac, and again with `KATL_EXTENSIONIMAGE_FIXTURES` pointing at the
fixtures built on Linux so that the same bytes are read.

```text
# sysext <id>.raw: /usr/lib/extension-release.d/extension-release.<id>
ID=katlos
SYSEXT_LEVEL=katl-runtime-1
SYSEXT_SCOPE=system
ARCHITECTURE=x86-64
KATL_EXTENSION_ABI=katl-extension-1

# confext <id>-conf.raw: /etc/extension-release.d/extension-release.<id>-conf
ID=katlos
CONFEXT_LEVEL=1
CONFEXT_SCOPE=system
ARCHITECTURE=x86-64
KATL_EXTENSION_ABI=katl-extension-1
```

The two images have distinct file names, so the bundle's unique-file-name
rule and the generation's payload identity, which is the repository and file
name, apply unchanged.

### Confext ordering

systemd layers confext images in the order of its own version comparison of
their names, in which a name that begins with a digit sorts after one that
begins with a letter. The operator's configuration is in Katl's generated
layer, `zzzz-katl-node`, and must be the top layer.

The id rule gives that order by construction. An id begins with a letter and
not with `zzzz`, so its first alphabetic run compares below `zzzz`, and
`<id>-conf` orders before the generated layer under systemd's comparison.
The order is not left to the rule alone:

- The id grammar applies to v3 bundles only. A legacy confext keeps the
  requirement it always had, that it orders before the generated layer, but
  the order is evaluated with systemd's comparison instead of byte-wise
  string comparison. A legacy name that systemd orders before the generated
  layer, such as `zzzz-a`, stays admissible. One that systemd orders after
  it, such as `9tools`, is rejected, where byte-wise comparison admitted it.
- A conformance test compares a corpus of valid names with the generated
  layer's name using systemd's own comparison.
- A VM test merges a bundled confext and an operator file that set different
  contents for one path and reads the effective file.

Both records are compared with the bundle manifest at admission. systemd
ignores `KATL_EXTENSION_ABI`.

### Users, state, configuration and units

- **Users.** `DynamicUser=`, and membership of the base groups that the
  target facts list. Static users and groups are not part of the contract.
- **State.** `StateDirectory=`, `CacheDirectory=`, `LogsDirectory=` and
  `RuntimeDirectory=`. State under `/var/lib` survives reboot, host upgrade
  and generation rollback, and is never rolled back. Directory names are
  derived into claims, and the names the target facts reserve for the base
  are rejected.
- **Configuration.** Fixed configuration ships in the confext under
  `/etc/<id>/`. Configuration files from the selection entry may write under
  `/etc/<id>/` and layer above the confext, as ADR-012 defines.
- **Units.** Unit names do not begin with `katl` and are not protected base
  units. Directives that cannot work on an immutable `/etc` are rejected.
- **Unit relations.** An extension's unit never causes a protected unit to
  start, stop, restart, reload or be renamed. It may order itself around one
  and follow its lifecycle, so `After=`, `Before=`, `PartOf=` and `Requisite=`
  may name it. Every other directive that systemd reads as a unit reference
  refuses the name, in units and drop-ins and in any section. `BindsTo=` is
  among them because it starts the unit it names. The refusing directives also
  reject a word that holds a specifier or a quote, and `Sockets=` one that
  holds a backslash, because the name systemd would read cannot be judged.
  Neither a udev rule nor a D-Bus service file may cause a protected unit to
  start either.
- **Unit names.** A socket, timer or path unit cannot be named after a
  protected service, nor an automount unit after a protected mount, because it
  activates the unit of its own name. No unit name has `-` directly before its
  suffix or before `@`, because its drop-in directory would apply to every unit
  with that prefix.
- **Enablement.** The selection decides which units are enabled, and a unit has
  one name. A release may ignore `[Install]`. `Alias=`, `Also=`,
  `RequiredBy=` and `UpheldBy=` are rejected whatever they name, and
  `WantedBy=` may name only an unprotected unit.
- **Root.** A service with neither `User=` nor `DynamicUser=yes` runs as root,
  and `User=root` says the same.
- **Health.** A unit that the selection marks `requiredForBootHealth` gates
  promotion of the generation. The bundle carries no activation defaults.

Because state is not rolled back, a newer extension version that migrates
its state can leave an older version unable to read it. A plan flags a
version decrease. Recovery is the extension's to document; Katl restores the
recorded payload and configuration and nothing else.

The unit relation rule catches mistakes and is not a sandbox: a program that
runs as root can still call `systemctl`. It judges direct references in unit
files, and it does not judge:

- effects through an unprotected base unit that a protected unit depends on,
  such as `Conflicts=sysinit.target`, or `Conflicts=` on a socket that a
  protected service requires;
- an ordering cycle built from `After=` and `Before=`, which systemd breaks by
  dropping a job;
- aliases of base units, `RequiresMountsFor=`, `WantsMountsFor=`, or
  `FailureAction=` and similar settings.

The protected names belong to the release, as the other unit name rules do, and
a release can protect further names.

### Activation ordering

The sysext and confext of a bundle activate and roll back in one generation.

At boot an extension is active before `sysinit.target`, and therefore before
containerd, networkd, sshd, the management agent and the kubelet. Nothing
that runs before activation is part of the contract. That excludes the
initrd, local file system mounts, udev coldplug, and the early sysctl,
module-load and sysusers passes. No reload or restart hook is added to a
base service.

How a release activates an extension, and when a change to a selected
extension takes effect, are properties of the release and not of the ABI. A
release that merges both images with systemd-sysext and systemd-confext
applies a payload change at the next boot, as a release that advertises the
ABI without mounting does. A later release may provide each extension's
prefix and entries by another means and apply a change on a running node;
[ADR-022](adr-022-mounted-extension-activation.md) decides how.

Under any activation an extension may rely on the following and on nothing
else about activation:

- While the extension is selected and active, its content is at its private
  prefix and its named entries resolve.
- One payload of an extension is active at a time. After a change, every new
  lookup of a path under the prefix resolves to the new payload.
- Its units may be stopped before a payload change and started after it.
- A process started from an earlier payload may keep running after a change.
  It keeps the files it already has open, and a path it opens afterwards
  resolves to the new payload.

### Integration hooks

A path class that lets an extension add to a Katl-owned configuration has a
scoped validator for the file's bytes, and the extension's claim is derived
from the validated bytes.

The first ABI version has one hook. A `containerd.runtime` file must declare
the target's containerd configuration version and may contain only the CRI
runtime handler tables, `plugins.'<plugin>'.containerd.runtimes.<name>`, and
their options. `<plugin>` is the plugin that the target's base configuration
defines its handlers under, `io.containerd.cri.v1.runtime` for configuration
version 4, and the target facts record it. A top-level `[runtimes.<name>]`
table is refused because containerd does not read it. Each handler name
becomes a `containerd.runtime/<name>` claim.

A handler that uses a shim its extension ships provides that shim as a
command entry, under the name containerd derives from the handler's
`runtime_type`: `containerd-shim-runsc-v1` for `io.containerd.runsc.v1`.
When containerd restarts, it reloads a container whose state records no shim
path by resolving that name on its search path. A runtime that serves
several containers from one shim leaves such state, and without the entry
its containers are lost at every restart of containerd. The derived name
must be a command entry of the image or a program in the target's base path
inventory, and a handler that satisfies neither is rejected.

A handler may also set `runtime_path`. The path must name an executable
regular file under the image's private prefix, and any other value is
rejected.

containerd reads its imports in file-name order and merges them field by
field: when two files set fields of the same handler table, every field
survives and a later file wins only for a field both set. There is no
winning file. Ownership is therefore per handler table:

1. Among the base configuration and all extension-authored files, exactly
   one may define a given `plugins.'<plugin>'.containerd.runtimes.<name>`
   table. A handler compiled into the shipped containerd counts as a base
   definition. A handler name that the target facts reserve for the base is
   rejected, and so is a handler that two extensions define.
2. The extension-only restrictions apply to extension-authored files. An
   operator-supplied overlay may set any field containerd accepts, including
   fields of an extension's handler.
3. For each extension handler, the plan reports the effective merged table:
   each field's value and the file it comes from, computed in file-name
   order from the base, the extension's file and the operator's overlays.
   An operator field that an extension's file overrides, because the
   operator's file sorts before `50-<id>.toml`, is shown as overridden.
4. Path precedence is applied before the merge. An operator file at the same
   path as an extension's file replaces it, so only the operator's file
   contributes for that path.

The extension's validated handler fields are persisted with the generation,
so a plan that fetches nothing reports the same merge from retained inputs.

The merged result is validated against containerd itself. A test dumps the
effective configuration with the runtime's own containerd and compares it
with what a no-fetch plan reports, for an operator file that overrides one
field of an extension's handler and for an operator file that replaces the
extension's file at the same path.

The base configuration file is not edited and nothing renders containerd
configuration on the node.

Sysctl settings, module loading, kernel arguments, network files and kubelet
configuration remain with their existing owners in host configuration. An
extension documents the entries it needs.

### Target facts

Target facts describe what a runtime provides. They ship in the image, and in
one release asset, `katlos-target-facts-<version>.json`, that holds the facts of
every published flavour. A reader of the asset binds each entry to that
flavour's upgrade metadata by runtime digest, architecture, flavour and kernel
release before it relies on it. Each entry records its facts digest, the
SHA-256 of the facts as compact JSON, which identifies the facts without the
image. The facts have three parts with different sources.

| Part | Contents | Source |
| --- | --- | --- |
| Measured properties | Architecture; interface values; base groups; the kernel flavour with its module inventory, distinguishing built-in from loadable, and its configuration; the base path inventory with entry types | Generated by reading the built root. A release check fails when a value disagrees with the root |
| Policy | Reserved ids, reserved handler names, reserved state-directory names; the [base units an extension may replace](#replacing-a-base-service); the legacy acceptance rule | Declared by the release, except the reserved handler names, which are the handlers that the base containerd configuration defines, read from the built root |
| Capabilities | Names grouped by kind: `node`, what a node's state and configuration can need of the runtime it boots, and the ABI versions and path classes the release advertises | Declared. ABI versions and path classes are permitted only under [Advertising the ABI](#advertising-the-abi) and the per-class conditions above |

Inventories ship as contents. Where a digest of an inventory is recorded, it
binds the contents and is never a substitute for them: membership of a
module, a configuration option or a path is answered from the contents.

The facts carry a `schemaVersion`, and every change to their fields bumps it,
including a change within an inventory. A program reads every version up to
its own, and the fields a later version added are absent from an older one. It
refuses a higher version without reading anything else, as facts newer than
the program rather than as malformed facts. Ignoring an unknown field is not an
option, because an ignored policy field, such as a new list of reserved names,
would admit what the target reserves. A program that reads the facts of
another release's image says what to do next: `katl-extension test` directs
the author to the `katl-extension` and extension SDK of that release.

`schemaVersion` and `capabilities` are the exception. They form a stable envelope whose types never change, and a program reads them from the facts of any release, ignoring the kinds and names it does not know, so adding a kind or a name does not bump the version. The check that refuses an upgrade or a boot selection runs on the running release and reads the target's declaration, and an older target cannot check for a capability it does not know. Without the envelope, the first later schema version would stop a node that needs any capability from upgrading. Ignoring an unknown name is safe because only a name that is present satisfies a need.

A runtime whose facts predate capabilities is judged by `usr/lib/katl/configuration-capabilities-v1`. Released installers read that file and reject names such as `systemd.units`, so it keeps `shared-kubelet-base-v1` and gains nothing.

### Interfaces

An interface is a named measured property with a fixed comparison. A target
ships one value for a floor or exact interface, and a set of values for an
any-of interface.

| Interface | Comparison | A requirement states |
| --- | --- | --- |
| `systemd` | Floor | A minimum major version |
| `containerd.config` | Exact | The configuration versions its files declare |
| `containerd.shim` | Any of | The shim API versions its shim serves |

Exact is satisfied when the target's value is in the requirement's list.
Any of is satisfied when the requirement's list and the target's set share
a value. `containerd.shim` is the task API version containerd speaks to a
shim, independent of the shim binary name.

- Adding a path class or an interface does not change the ABI version.
- Removing one, or changing a baseline, is a new ABI version. A release may
  advertise more than one ABI version.
- `SYSEXT_LEVEL` changes only if the runtime's libc family or architecture
  changes.

A change to the containerd configuration version or shim API therefore
changes one interface value and affects only bundles that require it.

### Kernel boundary

A userspace extension contains nothing under `/usr/lib/modules` and builds
against no kernel input. It may require:

- a module that KatlOS ships, evaluated against the target's module
  inventory for the node's kernel flavour;
- a kernel configuration option, evaluated against the target's retained
  configuration ([ADR-017](adr-017-retained-kernel-inputs.md));
- a release-owned kernel extension, evaluated as presence of that repository
  in the same candidate selection.

These establish that the target ships something. They do not establish that
hardware is present, that a loadable module is not blocked by host
configuration, or that a driver and a userspace version are compatible.

## Bundle contract

Bundles for this ABI use the `SystemExtensionBundle` envelope with artifact
kind `katl.system-extension.v3`.

1. A v3 manifest is decoded strictly. An unknown field rejects the bundle.
   An `annotations` map holds non-semantic additions; readers ignore it and
   it never carries a constraint.
2. `requires` is a list of typed entries, and contains exactly one `abi`
   entry.
3. Each requirement kind has a fixed set of comparisons:

   | Kind | Comparison | Operand |
   | --- | --- | --- |
   | `abi` | equals | An ABI version |
   | `path-class` | provided | A class name |
   | `interface` | the comparison fixed for that interface | A minimum, or a list of values |
   | `kernel-module` | present | A module name |
   | `kernel-config` | equals | An option and its value |
   | `extension` | selected | A release-owned repository |

4. A reader rejects a bundle that contains a kind it does not know, a
   comparison that is not the one fixed for the kind, a missing or malformed
   operand, or a kind it recognizes but has no evaluator for. A release that
   can decode `kernel-module` but cannot yet evaluate it rejects the bundle.
5. A requirement on an ABI version, path class or interface that the target
   facts do not list is unsatisfied.
6. `claims` is a list of typed entries under the same rules.
7. The requirements that follow from the image, including its path classes,
   interpreter and baseline symbols, are recomputed by inspection. A manifest
   that understates them is rejected.
8. Kinds do not mix. `katl.system-extension.v2` remains the release-owned
   kernel contract and carries no v3 requirements. A v3 bundle carries no
   kernel contract. `katl.system-extension.v1` is the legacy userspace
   contract, and none of the layout, closure or image-profile rules above
   apply to it.

### Manifest vocabulary

The following v3 config blob uses illustrative interface values and payload
digests. The OCI manifest carries exactly the declared layers, with matching
media types, digests, and sizes.

```json
{
  "apiVersion": "payload.katl.dev/v1alpha1",
  "kind": "SystemExtensionBundle",
  "name": "gvisor",
  "artifactKind": "katl.system-extension.v3",
  "artifactVersion": "20261102.0-katl.1",
  "payloadVersion": "20261102.0",
  "architecture": "x86_64",
  "supportedRuntimeInterfaces": ["katl-runtime-1"],
  "createdAt": "2026-11-28T00:00:00Z",
  "requires": [
    {"kind": "abi", "comparison": "equals", "operand": "katl-extension-1"},
    {"kind": "path-class", "comparison": "provided", "operand": "core"},
    {"kind": "path-class", "comparison": "provided", "operand": "containerd.runtime"},
    {"kind": "interface", "name": "systemd", "comparison": "floor", "operand": "262"},
    {"kind": "interface", "name": "containerd.config", "comparison": "exact", "operand": ["4"]},
    {"kind": "interface", "name": "containerd.shim", "comparison": "any-of", "operand": ["3"]}
  ],
  "claims": [
    {"kind": "containerd.runtime", "name": "runsc"},
    {"kind": "state-directory", "name": "gvisor"}
  ],
  "payloads": [
    {"role": "systemd-sysext", "mediaType": "application/vnd.katl.sysext.raw.v1",
     "digest": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
     "sizeBytes": 8388608, "fileName": "gvisor.raw"},
    {"role": "systemd-confext", "mediaType": "application/vnd.katl.confext.raw.v1",
     "digest": "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
     "sizeBytes": 4096, "fileName": "gvisor-conf.raw"}
  ],
  "annotations": {"org.opencontainers.image.source": "https://github.com/katl-dev/extensions"}
}
```

| Envelope key | Rule |
| --- | --- |
| `apiVersion`, `kind`, `artifactVersion`, `payloadVersion`, `createdAt` | Use the v1 envelope rules |
| `artifactKind` | `katl.system-extension.v3` |
| `name` | An [extension id](#extension-ids) matching `^[a-z][a-z0-9-]*$`, with the reserved affixes excluded |
| `architecture` | Katl architecture spelling, convertible to release-record spelling (`x86_64` to `x86-64`, `aarch64` to `arm64`) |
| `supportedRuntimeInterfaces` | Exactly one entry, which provides the sysext record's `SYSEXT_LEVEL` |
| `requires` | 1 to 64 requirement entries |
| `claims` | Optional, with 1 to 256 entries when present |
| `payloads` | Exactly one `systemd-sysext` descriptor named `<id>.raw` and at most one `systemd-confext` descriptor named `<id>-conf.raw`, each with its role's media type |
| `annotations` | Optional non-empty string map. Payload descriptors also allow this field |

The key set is closed, and duplicate or differently cased keys are rejected.
Omit `claims` and `annotations` when empty. Legacy manifests reject `requires`
and `claims`.

A requirement has `kind`, `comparison`, and `operand`. Only `interface`
requires `name`. The token grammar is `^[a-z][a-z0-9]*([.-][a-z0-9]+)*$`,
and a version string matches `^[1-9][0-9]*$`.

| `kind` | `name` | `comparison` | `operand` | Evaluation |
| --- | --- | --- | --- | --- |
| `abi` | Omitted | `equals` | Token | The target advertises the ABI |
| `path-class` | Omitted | `provided` | Token | The target provides the path class |
| `interface` | `systemd` | `floor` | Version string | The target's version meets the floor |
| `interface` | `containerd.config` | `exact` | Array of 1 to 16 unique version strings | The array includes the target's value |
| `interface` | `containerd.shim` | `any-of` | Array of 1 to 16 unique version strings | The array and the target's values share an entry |
| `kernel-module` | Omitted | `present` | String matching `^[a-z0-9][a-z0-9_-]*$` | Rejected during decoding until there is an evaluator |
| `kernel-config` | Omitted | `equals` | Object with a `CONFIG_…` string `option` and a non-empty string `value` | Rejected during decoding until there is an evaluator |
| `extension` | Omitted | `selected` | Fully qualified OCI repository without a tag or digest | Rejected during decoding until there is an evaluator |

The manifest contains exactly one `abi` requirement. Path classes and
interface names each appear at most once in their respective requirements.
An unlisted ABI or path class and a missing interface fact are unsatisfied.

A claim has `kind` and `name`. Each pair appears at most once.

| `kind` | `name` |
| --- | --- |
| `containerd.runtime` | DNS label matching `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$` |
| `state-directory`, `cache-directory`, `logs-directory`, `runtime-directory` | Single path component matching `^[A-Za-z0-9][A-Za-z0-9._-]*$` |
| `replaces-unit` | Name of a base unit the extension [replaces](#replacing-a-base-service), such as `systemd-timesyncd.service` |

The target's reserved state-directory names apply to all four directory claim kinds.

The kinds that are derived from content the first version admits are closed:
`containerd.runtime` and the four directory kinds. A kind may be added later
when it comes with new content, or when it is declared and only verified, as
`replaces-unit` is, so that an image without it stays admissible.

### Replacing a base service

An extension can take over from a base service, and it says so with a claim:

```json
{"kind": "replaces-unit", "name": "systemd-timesyncd.service"}
```

- A release lists the base units an extension may replace in the policy part of
  its target facts, as `replaceableUnits`. The first is
  `systemd-timesyncd.service`. The decision refuses a claim for a unit the
  target does not list, and no unit is both protected and replaceable.
- Inspection accepts the claim only when a unit of the image carries
  `Conflicts=` on the claimed name, so systemd's own exclusion is always
  present. A unit with `Conflicts=` and no claim replaces nothing.
- Two selected extensions that claim one unit conflict. The claim is persisted
  with the generation like any other.
- Exactly one unit of the image replaces a claimed unit: a service with a
  concrete name. Inspection records its name beside the claim.
- The decision admits a `replaces-unit` claim only when configuration names the
  replacing unit, so selecting an extension never stops a base service on its
  own. For `systemd-timesyncd.service` the setting is `timeSync.provider`, and a
  named provider that no selected extension provides is refused. Configuration
  enables the named unit while its extension is mounted; the base service stays
  in the activation list and the mask decides which of the two runs, so no
  transition leaves the node without the daemon.
- A selection is refused when the candidate configuration lists the replaced
  unit in `enabledUnits`, naming the unit and the line to remove. Operator
  files that configure the replaced service produce a plan warning.
- Katl masks the replaced unit while the extension is selected, under
  [ADR-022](adr-022-mounted-extension-activation.md#named-entries). Only a
  release that mounts extensions lists any replaceable unit, so a release that
  merges refuses the claim.

The claim kind needs no new ABI version and can be added after the first
release that advertises the ABI: an earlier reader rejects the unknown kind,
and an image without the claim is unaffected.

## Compatibility decision

### Persisted inputs

When a bundle is first admitted to a node, the node inspects its images and
records, for the generation and in the install handoff:

- the artifact kind;
- the verified requirement and claim lists;
- the release record of each image;
- the typed path inventory and the summary of its ELF objects;
- for each hooked file, its path, its digest and its validated contents: for
  a containerd runtime file, every handler table with its fields and values;
- the admission record.

At install, the installer inspects the payload bytes it already verified and
writes these records as generation 0's attachment; the compiled bundle carries
only the digests and the admission record.

The record is bound to the OCI manifest digest, the bundle manifest digest
and the payload digests together. Declared requirements are a property of
the manifest, so two manifests that share payload bytes have separate
records, and a record is reused only for the same manifest.

These records are stored as a versioned attachment to the generation. The
generation core that an older release reads to select and roll back its own
boot keeps its meaning, as ADR-016 requires.

The attachment states its format, and the format says what a generation is
expected to hold:

| Format | Written by | Holds |
| --- | --- | --- |
| None | A release that predates the attachment | Nothing |
| 1 | A release that persists records but has no workstation admission | Kinds, requirements, claims, release records, inventories, hooked files (their contents from attachment `recordVersion` 2) |
| 2 | A release that advertises the ABI | Everything in format 1, and an admission record for every explicit selection |

Format 2 begins with the first release that advertises the ABI, which is
also the first whose legacy rule is `accept-and-warn`. A release that
contains the admission and enforcement code but does not yet advertise the
ABI writes format 1. No release therefore expects admissions before the rule
that permits `inherited` exists.

The attachment's schema is versioned by its own envelope `recordVersion`,
separately from every other record. A writer states the lowest version that
holds what it writes, so that an older release still reads an attachment
that uses nothing newer. Version 1 is the schema above without hooked-file
contents. Version 2 adds an image without an inventory, with the reason it
has none, and the contents of a hooked containerd runtime file. A reader
treats a version it does not know as unsupported, not damaged, and names the
release in `writtenBy`; an unknown field at a version it knows is damage. A
runtime that reads version 2 declares the node capability
`extension-records-v2`. A writer writes the attachment at a `recordVersion`
that the generation's runtime declares it reads, and otherwise writes
admissions only. Version 1 needs no declaration: complete records that fit
it are written for any runtime, and only a version 2 attachment needs
`extension-records-v2`.

The format a generation must have is derived from who wrote it, recorded
outside the attachment. The generation's runtime version cannot serve: the
installer can write the first generation for a separately selected runtime
image, and a source agent writes the candidate for the `host-upgrade` and
`host-upgrade-v2` operations, so an older program can legitimately write a
generation for a newer runtime.

The persisted-record envelope of the generation spec already has a
`writtenBy` field naming the Katl version of the program that wrote the
record. It is part of the generation core that ADR-016 keeps readable, it is
outside the strictly decoded spec payload, so setting it does not change what
an older release reads, and it is in the spec file, so removing the
attachment leaves it in place.

From the first release that writes attachments, the one function that
encodes a generation spec sets `writtenBy` to the version of the running
program. Every writer goes through it:

| Writer | Program whose version is recorded |
| --- | --- |
| Installation, including an explicitly selected runtime image | The installer |
| Configuration apply, bootstrap preparation, Kubernetes upgrade | The running agent |
| `host-upgrade` and `host-upgrade-v2` | The source agent, which writes the candidate |
| Host upgrade through the ADR-016 handoff | The target's preparation program. The source publishes its output by rename without decoding or re-encoding it |

Rollback selects an existing generation, and recovery and repair update only
the status record, so none of them writes a spec or changes the field.

| `writtenBy` on the spec | Expected attachment |
| --- | --- |
| Absent | None. The writer predates attachments |
| From the first release that writes attachments, before the first advertising release | Format 1 |
| From the first advertising release | Format 2 |

A generation whose attachment is missing, or is of a lower format than its
writer requires, is damaged. It is refused before staging and is never
completed or inherited. The same holds for a format 2 generation with an
explicit selection that lacks an admission record. A generation written by
an older program for a newer runtime is not damaged: its writer's format is
what is expected of it.

Two rules follow for an older writer and a newer runtime:

- A v3 bundle is admitted only by a program that writes format 2. An older
  installer or source agent that is asked to create a generation for an
  advertising runtime with a v3 bundle selected refuses, and says to install
  with that release's installer or to upgrade through the handoff.
- A generation an older writer created is completed later, not in place.
  Its spec is immutable. When the running release next writes a generation,
  it completes the retained selections for that candidate, under
  [Retained selections without a record](#retained-selections-without-a-record),
  and the candidate carries the running program's `writtenBy`. Until then,
  status derives what it reports from the retained bytes without persisting
  it.

### Classifying retained selections

A writer that records a generation's extensions always records the artifact
kind.

- A selection with a recorded kind is classified by it. A v3 selection whose
  attachment is absent, incomplete or does not match its digests is damaged
  and is rejected; it is never treated as legacy.
- A selection in a generation that holds no records, with or without
  `writtenBy`, has no recorded kind. A selection with a kernel contract is v2,
  and one without is v1. Only the bundle manifest identifies v3, by declaring
  `artifactKind: katl.system-extension.v3`; the image form does not, because a
  v1 or v2 bundle may carry a bare file system. No published release admits v3.
- A generation whose own integrity check fails is damaged, not legacy.

### Retained selections without a record

A generation whose writer predates attachments carries selections that have
payload bytes and digests but no record and no admission. One from a format
1 writer carries records and no admission. The program that writes the next
generation completes whatever the source format does not hold, from the
retained bytes, for the candidate generation only. In a host upgrade through
the handoff that program is the target's preparation program; after a
`host-upgrade` or `host-upgrade-v2` operation, or an installation by an
older installer, it is the running agent at its next apply or upgrade:

- the kind, by the rule above;
- the release records and the typed path inventory, by inspecting the
  retained images. For a legacy image this uses the reader described under
  [Inventories for images outside the v3 profile](#inventories-for-images-outside-the-v3-profile).
  A completed legacy record carries the kind and these inventories only, with
  no requirements or claims;
- an admission record with the verdict `inherited`, described under
  [Inherited selections](#inherited-selections).

An attachment with no extension entries, as a writer that holds only
admissions writes it, holds no records: its selections are completed in the
same way and the candidate keeps its admissions. A selection whose v3 bundle
manifest the operation carries is inspected again instead, and the target's
facts decide admission. Without the manifest the node cannot tell it from a
legacy selection and completes it as one. Only a development build can have
admitted such a selection as v3, and the case ends when every writer of a
generation writes records.

What a legacy image contains never refuses a selection, whether the selection
is new or retained. An image whose record cannot be built, because the reader
rejects it or because it holds no usable release record at the path for its
name, is recorded as not inventoried with the cause, and it is judged under
[Inventories for images outside the v3 profile](#inventories-for-images-outside-the-v3-profile).
Missing payload bytes and an unknown payload role stop the operation before
staging and name the selection.

A payload name that is not a safe `.raw` name is refused before any record is
built, for sysext and confext alike. systemd discovers an image file only by
that suffix, so an image under another name has never been merged, and removing
its selection changes nothing on the node.

### The decision

The decision takes:

- the complete candidate selection: every image the generation would
  activate, in both image classes, including Katl's own sysexts and its
  generated configuration layer, each with its record;
- the target facts and the inventory contents they bind;
- the effective operator configuration for the candidate: the paths the
  operator's files provide. Operator files derive no claims
  ([Integration hooks](#integration-hooks), rule 2).

The operator's files are those whose paths the operator names: an extension
entry's configuration files and drop-ins, host-configuration file sets, and
`arbitrary-etc` files. They are checked against the extension layers and not
against the base.

It returns admission or the reasons for rejection. It evaluates requirements
against facts, typed path conflicts across all owners with the base, the
extension layers and the operator layer in that precedence, and claims
against each other and against the reserved names.

| Operation | Target facts | Selection inputs |
| --- | --- | --- |
| Install | The install image's | Freshly verified |
| Apply that selects a new bundle | The node's current runtime's | Freshly verified |
| Apply that fetches nothing | The node's current runtime's | Persisted |
| Host upgrade | The upgrade image's, evaluated by the target's preparation program under [ADR-016](adr-016-opaque-host-upgrade-handoff.md) | Persisted for retained explicit bundles; fresh for release-relative selections |
| Combined host upgrade and configuration apply | The upgrade image's | The selection that would result, persisted and fresh as it requires |
| Status | The booted runtime's | The booted generation's, compared with the observed merge |
| Rollback | None | The recorded generation is restored without evaluation |

A rejection happens before anything is staged, or before the inactive slot
is changed during an upgrade. It names the extension, the requirement and
both values. Katl never drops or substitutes an extension to make an
operation succeed.

### Inventories for images outside the v3 profile

The decision needs a typed path inventory for every owner.

- The node inventories the Kubernetes sysext and the endpoint advertiser
  sysext from the staged image, after verifying its digest, and persists the
  inventory in the generation's attachment. Both are partitioned images, so it
  uses the legacy reader described below, with that reader's limits. A
  digest-verified image is the inventory's source of truth, so one owner
  measures it and no build metadata or bundle field carries a copy that could
  disagree.
- The generated configuration layer's inventory comes from its generator.
- The generated module-index layer's inventory comes from `kernelmodule`, its
  generator: from the composed tree before packing, or, for an inherited layer
  without a recorded entry, from the digest-verified image through the same
  read-only mount it composes from.
- A bundle payload's inventory is recorded only in its bundle record.
- A legacy bundle's image is not in the v3 profile; published BIRD images are
  EROFS inside a partitioned image. While a release accepts legacy bundles,
  the node inventories such an image with the same userspace reader as a v3
  image, applied to the one root partition that the existing partition
  locator in `internal/sysextimage` selects. There is one reader and no
  mount. The layout and entry-type rules are not applied to a legacy image,
  which may carry the overlay attributes that Katl's own image builder
  writes. A legacy image whose partition table or root file system the
  reader rejects, such as a bare file system, or that holds no usable release
  record at the path for its name, is not inventoried. It cannot be selected
  together with a v3 bundle, and the plan says so. For bundles, this path ends
  with legacy acceptance.

  A legacy image is read under the same limits as a v3 image. The reader
  opens only the image's own release record under the metadata size limit,
  and the limits on inodes, paths, extended attributes and depth bound the
  rest of its work. An inspection step that reads additional file contents
  requires revisiting these limits.

  Of the published BIRD tags, only `v3.4.0-katl.9` has been checked: its
  root file system meets the profile's superblock rule, and the reader's
  inventory of it equals the inventory of the mounted image entry for
  entry. Whether other published tags do is not established.

### Observation after the merge

After both merges and before any service consumes the generation, Katl
compares what is mounted with what the generation selected.

- Membership comes from systemd's own report of the images merged into each
  hierarchy, separately for the sysext and confext classes. It does not come
  from Katl's activation links.
- The observed set must equal the selected set. A selected image that is
  missing and an image that is present but not selected are both failures.
- For each merged image, the release record in the merged tree must equal
  the record the generation holds for it. For a v3 image that is the record
  above; for a legacy, release-owned or Katl-generated image it is the record
  stored when the image was admitted or built.
- Each merged image must be the generation's payload: its activation source
  is the file whose digest activation verified, and no other source directory
  contributes an image.

Membership and source are checked for every generation. An image for which the
generation holds no record is not compared with one: a legacy image recorded as
uninventoried, a bundle image of a writer without extension records, and a Katl
layer of a writer that recorded neither extensions nor layers. The check names
those images in its success line. Generated confexts are compared on every
generation. On a host upgrade the release being upgraded from renders the
candidate's generated confext and the target release checks it, so the field set
of that release record cannot change without accepting the previous one.

A live Kubernetes upgrade writes a generation with its own copy of each
unchanged image and leaves the merged link in the previous generation. On the
running system, Katl's copy of the selected payload in another generation, with
the selected digest, therefore counts as that payload's source. The boot check
accepts only the file that activation verified.

A failure names the image, its class and the reason. The step is required by
containerd and by the units a generation enables, so a failure stops
consumers from starting as well as failing boot health. Status reports an
extension active only when every image of its bundle passed.

### Acquisition

A read-only plan bounds its work on unvetted bytes. Katl fetches the OCI
manifest and configuration object under size limits, validates the custom
manifest, enforces the layer count from the descriptors, checks admission,
and only then streams the layers. Inspection of a v3 image reads names,
links, modes and ELF headers under limits on inode count and directory depth
and under its read budgets, and reads each directory once. The numeric values
of these limits are not set here; the image reader's delivery sets them. It
executes no payload code and needs no mount, on a workstation or a node.

Path conflicts with the base use the target's path inventory, so a node with
extensions already merged and an upgrade whose target is not booted are
evaluated in the same way.

### Payload size

As a general principle, Katl does not bound what its users do with it. A
limit is an exception, and it names the resource it protects. A fixed limit
on payload size protects nothing that a check against the space available
does not protect better, so no constant bounds the size of an extension
image, of a file in it, of a bundle's payload layers or of a source archive.

- **Declared size.** Each layer's descriptor states its size. The plan
  reports the total for each bundle, and a fetch reads no more than the
  declared bytes and verifies their digest.
- **Space.** Before it streams a layer, Katl compares the declared total with
  the space available where the bytes will be stored, on the workstation or
  the node. A bundle that does not fit is refused before anything is
  fetched, and the refusal names the bundle, its size and the space
  available.
- **Transport.** Install, apply and host upgrade admit the same sizes. A path
  that carries payload bytes streams them to storage and holds no payload in
  memory. At install, the workstation fetches a bundle once, keeps it, and
  transfers its layers to the installer, which writes them to the target
  disk. The installer can instead fetch a layer by digest from the registry.

The limits that remain bound work that grows with unvetted metadata and not
with the payload: the manifest and configuration objects, the layer count,
inodes, directory depth, path and extended-attribute bytes, the metadata
files that are read whole, and the bytes read from ELF objects.

## Build and provenance

The builder, the bundle producer, the validator and the reusable build
workflow live in this repository. The builder is distributed as an SDK image
that the release workflow builds and attests. The reusable workflow is
released under its own tags.

The author commands are those of `katl-extension`, a program released with
`katlctl` from the same commit and under the same version: `new`, `pin`,
`fetch`, `build`, `test` and `publish`. It and the workflow start the SDK and
contain no build logic. `katlctl` keeps what an operator needs: selection,
planning, admission, and `system-extension status`, `inspect` and `validate`.
The `katlctl system-extension` author commands `new`, `pin`, `build`, `test`
and `publish` were removed outright, without stubs or delegating paths.

Every release that advertises `katl-extension-1` can publish from a
workstation with `katl-extension publish`, and a bundle published that way is
admitted as [`unsigned`](#workstation-publication). A release provides the
reusable workflow and its attestation only when it cuts the tag
`extension-workflow/v<version>`. Until a workflow tag exists, every extension,
including those in `katl-dev/extensions`, is published from a workstation.

The SDK image is published to `ghcr.io/katl-dev/katl/extension-sdk`, tagged
with the release or candidate version, and `release-artifacts.yml` attests
each tag; the publish jobs push a candidate or final version under their
existing gates, and a superseded candidate's SDK stays published. The image
holds a pinned Fedora base with the compile toolchain and `erofs-utils`, the
statically linked builder `cmd/katl-extension-builder` as its entrypoint, and a byte copy of
`internal/glibcabi/x86-64.tsv` at
`/usr/share/katl/extension-sdk/baseline/x86-64.tsv`. The entrypoint takes
`new|pin|fetch|stage|compile|build|test NAME [VERSION] [--reset-revision] [--output text|json] [--sdk IMAGE]`
with the workspace mounted at `/workspace` and, for `test` only, a KatlOS
install or upgrade image mounted read-only at `/target`. The label
`dev.katl.extension-sdk.contract=5` names that contract; a committed argv
fixture tests it, and the launcher refuses an image whose label differs.
`katl-extension` runs the SDK rootless with podman or docker. In a workspace it
runs the SDK that `katl-extensions.yaml` names as `sdk: VERSION[@sha256:DIGEST]`,
by that digest, or by a digest resolved from the version's tag while the file
holds none. Its own version never replaces the workspace's. Outside a workspace
that names one, it runs the SDK of its own version, and `new` writes the file
with that version and digest. `--sdk` with a digest overrides both for one
command and is never written. It refuses an SDK whose contract label differs
from the one it speaks before any container starts, and names the
`katl-extension` version to install. It passes the builder the
reference of the image that runs it, as `build`'s `--sdk`, and the bundle
records it.
The release inventory owner names the SDK's artifact beside the extension
bundles.

Katl-published userspace extensions live in one `katl-dev/extensions`
repository and use the same workflow as any other repository. A template
repository gives users a workspace, an example recipe and the caller
workflow.

### Compiled content

A recipe may compile its content from one pinned tar source:

```yaml
build:
  script: build.sh
  sources: [source]
```

The script installs under `DESTDIR` from the source unpacked at `SOURCE_DIR`,
with `SOURCE_DATE_EPOCH` set. What it installs passes through the same assembly
and inspection as `rootfs/` and `install` entries. A recipe without `build` has
none of its code executed.

One `build` is three runs of the SDK, each in its own container and none with
network:

1. `stage` checks that `pin` or `fetch` has cached the entry's sources and runs
   no recipe code.
2. `compile` runs the script. Of the workspace it mounts only
   the extension's directory and the entry's staged sources, both read-only,
   and the directory that receives `DESTDIR`, so that what the script can read
   is what the fingerprint covers. It refuses to run the script while a network
   interface other than loopback is up.
3. `build` packs and inspects without network, after the script's container and
   every process in it are gone.

`SOURCE_DIR` is at a fixed path, so that a compiler that records it produces the
same bytes again. Reproducibility otherwise depends on the source and script.

`Containerfile.extension-sdk` alone names the Fedora release of the toolchain.
It is independent of the runtime's release, because what a node needs from a
compiled program is that it binds only glibc baseline symbols, and inspection
checks that. Each SDK build compiles a probe program and fails when inspection
refuses it. When that Fedora release is end-of-life, the toolchain is no longer
maintained; building against a sysroot of the baseline is the planned
replacement, so that the toolchain can move to newer releases.

### Author contract

- `katl-extensions.yaml` at the workspace root states intent and holds each
  version with its digest; there is no lock. `sdk` is one KatlOS release or
  candidate version, which names the SDK image, the `katl-extension` release and
  the reusable workflow tag, with the digest of the SDK image. `targets` maps
  `oldest` and `newest` to `v`-prefixed KatlOS versions, each with the digest of
  that release's target facts asset. People and Renovate edit the file.
  `katl-extension fetch` writes a digest only where one is missing and changes
  no other byte, and refuses one that does not match what the version names.
- `fetch` fills the cache with the SDK, the facts of each target and the sources
  of every recipe version. `pin` caches what it downloads.
- `targets` names releases that advertise the ABI: the oldest that the workspace
  supports and the newest. A bundle is built once and tested against each; it is
  not rebuilt for a release. A release that does not advertise the ABI is
  refused as a target. A published build is guaranteed only on the targets its
  attestation names.
- `build` and `test` are the same locally and in the workflow, and make no
  request.
- `build` inspects content against the facts of every flavour of the newest
  target, so that content which needs a target's facts, such as a containerd
  drop-in, can be built. The facts never change the bundle's bytes. Without
  `targets`, `build` refuses such content and names the missing facts.
- With the inputs present, they succeed with external networking denied. With a
  digest or an input missing, they fail and name `katl-extension fetch`.
- The result states the target, the architecture and the tiers that ran. A
  tier that could not run is reported as not run, never as passed.

### Recipe format

An extension's `recipe.yaml` holds its content and its versions. Its `versions:`
list has one entry for each supported line of the extension, and no file per
version exists.

```yaml
versions:
  # renovate: datasource=github-tags packageName=google/gvisor depName=gvisor extractVersion=^release-(?<version>.+)$
  - version: "20261123.2"
    revision: 1
    sources:
      tarball:
        url: https://storage.googleapis.com/gvisor/releases/release/${version}/${arch}/gvisor.tar.zstd
        sha256: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

An entry holds a `version`, a `revision` and its `sources`. A source is a
`url`, a `sha256` and an optional [`license`](#sbom), and `${version}` and
`${arch}` are the only substitutions in a URL. The recipe entry is
authoritative for a source digest. Each entry publishes under its own
tag, `<version>-katl.<revision>`. A `version` is up to three numeric parts and
an optional prerelease, without a leading `v`, so that the extension versioning
of the Renovate preset orders the tags.

A published tag stays immutable, and a node selects exactly one version. A tag
is compared on a payload fingerprint of the extension's directory: the
recipe's content other than the `versions:` list, the selected entry (its
version, revision and sources), and every other file under `extensions/NAME/`,
with modes and link targets. Comments in the recipe, other entries and the SDK
are not inputs. The bundle manifest records the fingerprint as
`dev.katl.extension.fingerprint`, `v1:sha256:HEX`, and the SDK image as
`dev.katl.extension.sdk`, so the manifest digest covers both.

`version` is upstream's. `revision` is the build number of that version: 1 for a
new version, and raised by one for any other change to what the entry publishes,
including a rebuild with a newer SDK. The tag is written once and names one
digest for ever. No tag without a build number and no moving tag such as
`latest` is published, and a selection pins the tag and its digest. Kubernetes
bundles follow the same rules
([Kubernetes sysext delivery](../kubernetes-sysext-delivery.md)) with the build
tag `vX.Y.Z-N`, and add one pointer tag for each release interface because the
operator selects a Kubernetes version and Katl selects its build.

A published tag with an unchanged fingerprint is left as it is when the
workspace moves to another SDK. A toolchain or SDK package fix reaches a
published version only when its revision is raised, and `publish` says which SDK
the published tag was built with when it differs from that of the new build.

Several entries are several supported lines, for example two major versions,
and each line is updated separately. The `# renovate:` annotation on the line
above an entry lets Renovate update that entry. A distinct `depName` for each
line, with `packageRules` that set `allowedVersions`, keeps each line on its own
versions. Renovate never adds a line, so starting a new line or keeping an old
one is a manual edit.

### SBOM

Every build writes an SPDX 2.3 JSON document into the bundle's OCI layout
as a referrer of the bundle manifest: an OCI manifest with `artifactType:
application/spdx+json` whose `subject` is the bundle manifest and whose one
layer is the document. A consumer therefore finds it from the bundle digest
alone, and the bundle manifest does not depend on it. A built layout holds
exactly one bundle and one SBOM that names that bundle, and a reader
refuses any other layout.

The document is generated from the build's inputs, not by scanning for what
the files contain. It describes the extension as a package; each source of
the built entry as a package with its name, the entry's version, its URL,
its SHA-256 and its declared license; and each regular file of the images
with its path, SHA-1, SHA-256 and the source it was installed from. A file
that no source supplied, from `rootfs/` or written by the builder, states
that origin instead. Equal inputs give a byte-identical document and
referrer manifest, because both record the Unix epoch in place of a build
time.

A source's `license` is the author's declaration, an SPDX license
expression of identifiers on the SPDX lists, deprecated ones included. The
document records it as written. A source without one is not refused and is
recorded as `NOASSERTION`. An unlisted identifier is refused, and so is a
`LicenseRef-` or `DocumentRef-` reference, because a recipe holds no
license text for it to name. Katl concludes nothing about licensing.

Admission reports a bundle's SBOM, and the default policy does not require
one.

### What the workflow certifies

The workflow certifies only steps Katl controls:

1. It resolves the workspace's SDK version to a digest and verifies that
   image against Katl's release workflow identity before running it. It runs
   the `katl-extension` release of that version, after verifying its
   attestation against the same identity.
2. Recipe code runs without credentials, in a build sandbox without network
   access.
3. A separate job that runs no recipe code validates the bundle and records
   the evidence.
4. A fresh job recomputes the digest of the bytes it publishes, refuses
   unless the evidence names that digest and every tier the recipe requires
   has passed, and attests the OCI manifest digest.

The attestation binds the source repository, commit and ref, the workflow
revision, the SDK digest, the ABI version, each test target, the tiers that
ran with their results, and the digest of the test report. Publication runs
only from the repository's default branch or a tag. A published tag is
immutable: a rerun that finds the same digest without an attestation
completes the attestation, and one that would publish a different digest
under an existing tag is refused.

### Test tiers

The default build and check are unprivileged and execute no payload code. A
recipe's build script is the one part of an extension that a build runs, as
described under [Compiled content](#compiled-content); it runs nothing that it
installs on the author's behalf. An
extension's units, commands and self-test run only in a disposable guest with
no host credentials, container socket, writable checkout or route off the
host.

Until a guest runner exists, the workflow publishes only recipes that
require no guest tier, and the attestation records static checks only. Katl
may still qualify an extension it publishes: the first, gVisor, is published
as a static-only recipe, and its sandbox proof runs in Katl's own VM tests
against the published digest, with a pod on the default runtime as the
control. That proof is the platform's requirement of its pilot. The gVisor
extension's own acceptance, including its failure and lifecycle coverage, is
defined by its design and is not settled here.

## Admission

`katlctl` is the one verifier and the one admission point. When it resolves
an explicit bundle reference, it:

1. resolves the reference to an OCI manifest digest;
2. collects the attestations of that digest and classifies each one:

   | Class | An attestation that |
   | --- | --- |
   | Out of scope | Is not evidence about this selection, so it contributes nothing: its referrer cannot hold a Katl bundle attestation, because the referrer is not an OCI image manifest or is over the manifest cap, or its manifest, verified against its digest, does not parse, has another artifact type, names another subject or none, or does not have exactly one layer with the bundle media type and a SHA-256 digest, or that layer is empty or over the bundle cap; or it does not have Katl's predicate type; or it has the type and is well formed, but its certificate chain leads to a Sigstore root other than the public-good instance (an attestation from a private repository falls here); or it is signed by an identity other than the Katl extension workflow at a released ref, including the workflow pinned to a branch or to a SHA that is not the commit of a released tag; or it attests a source repository for a selection that has no allowed source. Anyone can sign a statement of any type as themselves |
   | Valid | Has Katl's predicate type, verifies against the public-good trust root, is signed by the Katl extension workflow at a released ref, and attests a source repository allowed for the selected OCI repository |
   | Failed | Has Katl's predicate type and is proven not to hold: its signature, certificate chain, signed certificate timestamp or transparency-log proof fails against the trusted root, or it is signed by the Katl workflow for a source that does not match an allowed source, whether configured or the default |
   | Indeterminate | Its referrer manifest or bundle cannot be fetched; or it has Katl's predicate type, but its chain, timestamp or transparency-log check fails while the trust root is not current, so the failure cannot be distinguished from a root that is too old to establish validity |

   Indeterminate is the only class a retry can change.

   A released ref is the tag `extension-workflow/v<version>`, for a final
   release or a release candidate, or a SHA equal to the commit of such a
   tag. The admission record keeps both the SHA and the matched tag. A SHA
   that does not equal the commit of a released tag is never treated as
   released.

   The allowed source for a selected OCI repository comes from the effective
   policy. When any `sources` entry matches the repository, the allowed
   sources are exactly those entries' `github` values and the default does
   not apply. Otherwise, for `ghcr.io/OWNER/REPO/...`, the allowed source is
   `github.com/OWNER/REPO`. For any other repository without a matching
   entry, no source is allowed, so the attestation is out of scope and the
   selection is `unsigned`, not `invalid`. The plan then shows the
   `systemExtensionPolicy.sources` entry to add: the repository pattern for
   the selection and the source repository the attestation certifies.

3. reaches exactly one verdict, by the first row that applies. A proven
   failure takes precedence over uncertainty, so an indeterminate attestation
   never masks a failed one:

   | Verdict | Condition |
   | --- | --- |
   | `verified` | At least one attestation is valid |
   | `invalid` | At least one attestation failed |
   | `unavailable` | The attestations could not be fetched, or at least one is indeterminate |
   | `unsigned` | Every attestation is out of scope, or there are none |

4. writes an admission record.

Collection is bounded, because the registry and anyone who can push to the
selected repository control what is listed and how fast it arrives. `katlctl`
caps the referrers it lists for a manifest, the bundle bytes it holds and the
size of each referrer manifest and bundle, and gives the whole collection five
minutes: one deadline spans the referrer listing and every referrer manifest
and bundle read. The trust root and released tag lookups have their own
deadlines. A referrer manifest or bundle over its own cap is not fetched and is
out of scope, because no released Katl workflow produces one; the record's
reason names the cap.

Exceeding the referrer cap, the bundle byte total or the collection deadline
leaves the listing incomplete: the attestations collected before that limit are
classified and the same table applies. The verdict is `verified` if one of them
is valid, otherwise `invalid` if one of them failed, otherwise `unavailable`,
and never `unsigned`. A read the deadline interrupts is indeterminate, and the
record's reason names the deadline and says a retry may help. A failed
attestation in a truncated listing therefore yields `invalid` even when a valid
one lies beyond the limit, where the complete listing would have yielded
`verified`. This is intended: the collected failure is proven, and the
attestations that were not collected cannot be relied on to outweigh it. The
registry chooses the listing order and its own speed, so it decides which
attestations fall inside the limits.

A bundle whose only attestation carries Katl's predicate type under an
unrelated signer, under a Sigstore root other than the public-good instance,
or for a source with no allowed source is therefore `unsigned`. A valid
attestation admits regardless of what else is attached. `invalid` is
reserved for proven failures.

### Workstation publication

`katl-extension publish` attaches no attestation, so a bundle published from a
workstation is `unsigned` until the reusable workflow attests the same digest.
It is admitted like any other `unsigned` selection: the default policy admits
it and the plan shows the verdict, and `provenance: required` refuses it.

A publication writes the build tag last: the bundle under its digest-derived
tag, then the SBOM referrer, then `<version>-katl.<revision>`. A tag that
exists is compared by its recorded fingerprint. An equal one is left alone
without an attestation query, and a different or missing one is refused. The
OCI API has no conditional tag write, so two publishers of one tag can still
race between that read and the write.

One repository serves one extension ABI, and a v3 bundle never joins legacy
bundles. Under `ghcr.io/katl-dev/`, v3 bundles are published only to
`ghcr.io/katl-dev/extensions/*`, which holds the extensions Katl publishes for
use, and to `ghcr.io/katl-dev/extensions-test/katl-journey`, which holds the
publication journey's test packages and nothing else.

### The admission record

The record binds, together:

- the canonical selected OCI repository;
- the OCI manifest digest;
- the digest of the canonical effective extension policy;
- the verdict, which is one of the four above or `inherited`;
- the verified identities, each with the workflow revision and the released
  workflow tag it matched, and the evidence itself.

It travels with the request over the authenticated management channel and
inside compiled install material, and the node persists it with the
generation. A record is valid for a selection only when all of the first
three match that selection. The same manifest selected from another
repository needs its own record, because the allowed source depends on the
repository.

The request carries the admitted manifest digest as the selection's pin, in the
form `REPOSITORY:TAG@DIGEST`, and a reference that already carries a digest is
sent as written. A node that advertises `extension-admission/v1` and already
records the written tag for the admitted digest is sent the tag instead:
released agents treat a rewritten reference as a changed extension and stage it
for the next boot. This relies on the node resolving an unpinned tag on every
apply and refusing a record for another digest. Under the default policy, an
agent that does not advertise `extension-admission/v1` receives no records and
the plan shows that the verdict was not recorded, while any other policy is
refused for that node.

A workstation that did not perform the original admission can read the
records and their evidence back from the node over the authenticated channel
and re-verify them. While a selection's repository, manifest digest and policy
digest are unchanged, the workstation reuses the node's workstation-written
record if it re-verifies, except an `unavailable` record, whose attestations are
collected again.

Verification uses the trust root embedded in `katlctl`, refreshed when the
workstation is online; only the public-good Sigstore instance is trusted.
Validity is established at signing time from the transparency log, so
evidence remains verifiable after its certificate expires. A root too old to
establish validity yields `unavailable`, not `invalid`.

### Inherited selections

A selection that a node carried before admission records existed has never
been admitted. The node gives it a record with the verdict `inherited` when
all of these hold:

- the selection is in a generation whose writer expects no attachment or
  format 1, and whose attachment matches that expectation, so it was never
  expected to hold an admission;
- its kind is legacy;
- its repository and digests are unchanged in the candidate;
- the target's legacy rule is `accept-and-warn`;
- the effective policy reports.

`inherited` states that the selection predates admission. It is not a claim
about who built the bundle, and the plan shows it as such. It is written by
the node, during a host upgrade or the first apply on the new release, and
needs no workstation.

Under `provenance: required`, `inherited` is refused like every verdict
other than `verified`. An operator who wants that policy admits the existing
pin from the workstation: `katlctl` reads the pinned digest from the node,
admits it, and sends the record with the apply or the combined upgrade that
introduces the policy. The tightening resolves a tag as every apply does, so
an operator who wants to keep the bundle the node runs writes the pin into the
reference.

### Policy

The default policy reports. A plan states the verdict for each bundle, and
the verdicts are shown distinctly. `invalid` is refused under every policy.

A stricter policy is optional:

```yaml
spec:
  systemExtensionPolicy:
    provenance: required
    sources:
      - repository: ghcr.io/example/extensions/*
        github: example/extensions
```

A `sources` pattern is either one repository or a subtree below a repository
that ends in `/*`. It never covers a whole registry; a pattern that does is
refused with the form to write instead.

Under `provenance: required`, the node refuses any selection, new or
retained, on apply, on install from compiled material and on host upgrade,
unless it has a record for that selection whose verdict is `verified`.
`unsigned` and `unavailable` are refused. Tightening the policy changes the
policy digest, so every selection must be admitted again at the next apply,
which `katlctl` can do from the retained evidence without a registry.

Release-owned extensions are exempt only when the selection's repository and
digest are the ones the target release manifest binds. Katl-published
userspace extensions receive no trust that another repository does not.

### Operations without a workstation admission

A host upgrade does not admit anything.

- For an unchanged explicit selection, the upgrade reuses the recorded pin
  and its admission record. It does not resolve the tag again.
- For an unchanged selection in a source generation that was never expected
  to hold admissions, the upgrade writes an `inherited` record under the
  conditions above. A source generation that already holds an admission for
  the selection has it reused instead.
- If the upgrade would need a digest that has no valid record, or under a
  required policy the record is missing or bound to a different policy, the
  upgrade stops before staging and names the workstation command that admits
  the selection.
- Background acquisition never advances a tag and never selects a boot.

Rollback to an admitted generation uses its recorded admission and contacts
nothing.

## Legacy transition

A bundle of kind `katl.system-extension.v1` is a legacy userspace bundle.

### The acceptance rule

Each release's target facts state its rule for legacy userspace bundles:
`accept-and-warn`, with the release series that will refuse them, or
`refuse`. The rule is the target's, so install, plan, the target's upgrade
preparation and status all read the same value, and two releases that
advertise the same ABI and token are distinguishable by it.

| Release | Rule | Behavior |
| --- | --- | --- |
| Before the first release that advertises `katl-extension-1` | None | Legacy only. A release without the v3 reader rejects a v3 bundle by kind. A release with the reader decodes it and rejects it because its `abi` requirement is unsatisfied |
| The first release that advertises it, and the series after | `accept-and-warn` | Admits v3 and legacy bundles. Every plan and status that includes a legacy bundle names the series that will refuse it |
| The second series after the first | `refuse` | Refuses a legacy userspace bundle in any selection it is asked to create |

A release with the `refuse` rule must not ship before a BIRD extension built
for `katl-extension-1` is published from `katl-dev/extensions`, and its
release checklist records that extension's digest. That extension is a new
recipe, not a migration of the in-tree definition.

### What refusal covers

Refusal applies to selections a release creates: install, apply, and the
candidate of a host upgrade. A combined upgrade is judged on the selection
that would result, so one that replaces a legacy extension is admitted.

Refusal does not apply to rollback. A release with the `refuse` rule still
restores a retained generation that holds a legacy bundle, with its recorded
payload, configuration and admission, without a registry.

An upgrade to a refusing release with a legacy extension selected fails
preflight and names each legacy entry. The operator replaces or removes the
extension beforehand with an ordinary apply, or stages the change with the
upgrade through `katlctl node upgrade --apply-config`. Because the OCI
repository identifies a selection entry, a replacement changes every entry
keyed to the old repository, including per-node overrides and entries with
`state: absent`. A node that would select both the old and the new extension
is rejected as a path conflict.

### The in-tree BIRD extension

Katl stops building and publishing BIRD from this repository once the tests
that depend on it use a published bundle, and before the first release that
advertises the ABI. Tags already published under
`ghcr.io/katl-dev/katl/extensions/bird` remain available and unchanged.

Continued operation of a published BIRD tag on a release with the
`accept-and-warn` rule is claimed only for digests that the release
qualifies: its library dependencies are checked against that release's root.
The release notes name the digests that passed and make the claim for no
others. A release announces the ABI in its notes only when its target facts
advertise it; the removal of the in-tree BIRD build is announced as that and
nothing more.

### Required journeys

Before a release with the `refuse` rule ships, these are exercised through
the public interface, with frozen source agents where ADR-016 requires them:

- upgrade from the last legacy-only release to the first advertising
  release with BIRD selected. This one is exercised before the first
  advertising release ships, with the default policy, once for each source
  format that has shipped: a frozen source agent that writes no attachment,
  and one that writes format 1 if any release did. In each, the upgrade
  succeeds, the candidate holds completed records and an `inherited`
  admission for the unchanged pin, the plan warns, and routing and API
  reachability hold after the reboot;
- upgrade from the first advertising release to the next series with BIRD
  selected, in which the source's admission record is reused and none is
  inherited;
- a format 2 source generation with an explicit selection whose admission
  record is missing, which is refused;
- a generation whose writer requires an attachment and whose attachment has
  been removed entirely, which is refused before staging, beside a genuine
  generation with no `writtenBy`, which is completed and inherited;
- with an unchanged BIRD pin, across a format boundary: an installation by
  an older installer of a newer runtime image, and a `host-upgrade-v2`
  operation in which the source agent writes the candidate. In both, the
  generation boots, is not treated as damaged, and is completed and
  inherited at the next apply;
- a v3 bundle selected through either of those older writers, which is
  refused;
- repeat apply on an `accept-and-warn` release, which warns and changes
  nothing;
- a fresh legacy selection on a refusing release, which is refused;
- a direct upgrade from the first advertising release to the refusing
  release with BIRD selected, which fails preflight;
- the same upgrade combined with a replacement by the new BIRD, which is
  admitted;
- from that combined upgrade, a failed trial and a manual rollback to the
  generation holding the legacy BIRD, offline, followed by a reboot, a check
  of route advertisement and Kubernetes API reachability made independently
  of Katl's status, and a roll forward.

## Advertising the ABI

A release's target facts may list `katl-extension-1` only when that release
contains all of:

- the v3 reader with its rejection rules, the image reader and inspection;
- the decision at install, at apply including an apply that fetches nothing,
  and at both host upgrade paths;
- the observation after the merge, gating consumers and status;
- each path class it lists, with its validator where it has one;
- the legacy acceptance rule and its warnings, and completion of retained
  selections without a record;
- the frozen glibc baseline manifest, measured from that release;
- admission on the workstation and enforcement of the admission record on
  the node, with a required policy refusing an unadmitted selection through
  compiled install and through host upgrade on the release candidate;
- no in-tree producer of a legacy userspace extension: the BIRD definition
  and its publication workflow are removed.

Until a release advertises the ABI, every v3 bundle is rejected on it because
its `abi` requirement is unsatisfied. Decoding a v3 manifest is not provision
of the ABI.

## Amendments

### ADR-012

- The `SystemExtensionBundle` family gains `katl.system-extension.v3`, with
  the strict decoding and typed requirements above. The mechanical v1
  manifest becomes the legacy contract and keeps its own rules.
- Sysext and confext contents are constrained to path classes for v3
  bundles, and a v3 bundle has exactly one sysext and at most one confext.
  The general `/usr` and `/opt` allowance and ADR-012's cardinality apply
  only to legacy bundles.
- A path conflict between two selected extensions is rejected, for sysext
  and for bundled confext content. ADR-012's rule that a collision between
  bundled confexts is reported with its winner applies only between legacy
  bundles. An operator file that replaces a bundled confext path is still
  allowed and shown.
- The protection of `/etc/extension-release.d` excepts a confext's own
  release record.
- The SBOM of an external extension is the SPDX [referrer](#sbom) of its
  bundle manifest, which supersedes the `sbom` metadata role of the
  [bundle format](../node-extension-bundle-format.md) for external
  extensions.
- Signature and provenance verification is defined by
  [Admission](#admission). It remains optional policy.
- Resolution of an explicit bundle reference and its admission happen on the
  workstation, as ADR-012 first specified.
- `katlctl system-extension publish` moves to `katl-extension publish` with its
  inputs and output unchanged. `inspect`, `validate` and `status` stay in
  `katlctl`.
- The Katl-provided extension producer under `extensions/<name>/`, already
  superseded by ADR-015, ends with the removal of the in-tree BIRD
  definition.

### ADR-015

- The build tool, recipe schema and reusable workflow live in
  `katl-dev/katl`. No `katl-dev/katlext` repository is created.
  `katl-dev/extensions` and a template repository remain.
- BIRD does not move to `katl-dev/extensions` as the first consumer. The
  in-tree definition is removed, and a BIRD extension for the new ABI is a
  separate recipe. The first Katl-published external extension is gVisor.
- `katlc` no longer resolves an explicit bundle tag during operation
  preparation. The workstation resolves and admits it; the node fetches by
  digest, inspects, and makes the compatibility decision. Release-relative
  resolution on the node is unchanged. A host upgrade reuses the recorded
  pin of an explicit selection and never advances its tag.
- A normal host upgrade preserves an explicit bundle only when the
  compatibility decision admits it against the target's facts, evaluated
  from the persisted requirements, and the target's legacy rule allows it.

## Alternatives considered

### Change the native token to introduce the ABI

A new `SYSEXT_LEVEL` would let systemd refuse a legacy image. It would also
need a bridge release whose agent permits the transition, a Kubernetes
payload rebuilt on the new token for every supported version and swapped in
the same reboot, a rollback contract across the change, and an atomic
replacement of any legacy extension. systemd's match is weak evidence in any
case, because it skips a mismatched image silently. Katl's admission and its
observation after the merge are authoritative with or without a new token.

### Bind extensions to `VERSION_ID`

This suits artifacts rebuilt for every release, which is how kernel-bound
extensions behave. A user's repository would have to rebuild on every KatlOS
release.

### Allow host libraries, or only static binaries

Linking host libraries makes the ABI as wide as the base distribution and
binds an extension to one release's package set. Requiring static binaries
excludes software that uses name-service lookups or plugins.

### Typed integration fields rendered by the builder

Typed recipe fields for containerd handlers, sysctl settings, module loading
and D-Bus names would add owners beside the existing ones without
guaranteeing their effect: a sysctl key has two spellings and file precedence
decides its value, and the boot owner does not act on a bundled fragment.
Native files with a scoped validator keep one owner and derive the claim
from the bytes that have the effect.

### Private content under `/usr`

Private directories under `/usr/lib/<id>` and `/usr/share/<id>`, and regular
files in `/usr/bin`, follow the layout of a distribution package. Such
content can reach a node only by being merged into `/usr`, and systemd-sysext
replaces a merged set by unmerging every image before it merges the new set.
A change to one extension on a running node then removes the content of
every extension for a moment, the Kubernetes payload included. Narrowing the
layout needs a new ABI version, so allowing these paths in the first version
would bind every later release to the merge. A prefix under `/opt` is merged
by the first release and can be mounted by a later one.

### A prefix chosen at activation

An extension that does not know its prefix could be placed anywhere. Its
units, its handler file and its configuration name its programs by absolute
path, so Katl would have to rewrite them at activation, and a unit file
would no longer be a native one. Software that compiles its prefix in could
not be shipped without a rebuild that removes it.

### Verify signatures on the node

The workstation already sets the node's configuration, including the trust
policy. A node-side verifier would defend against the party that can turn
the policy off, and would add a trust root and its rotation to the runtime.

### Require provenance by default

Every locally built bundle would need an exception, which makes verification
routine operator ceremony.

### Author commands in `katlctl`

An operator's `katlctl` follows the cluster's release, and a recipe repository
pins its tool with its SDK. One program cannot follow both, and every author
command would be part of the operator interface.

### A separate build-tool repository

The tool must use the bundle producer, the validator and the compatibility
decision. A second Go module cannot import them and would implement them
again.

### One image name for both classes

The sysext and confext are merged from different directories, so systemd
would accept the same name for both. The bundle envelope requires unique
file names and a generation identifies a payload by repository and file
name. A distinct confext name keeps both rules and needs no change to the
envelope, the handoff or activation.

## Consequences

Extension authors get a stated contract and a builder that enforces it.
Operators see an incompatibility in a plan, before a node changes, on every
path including a host upgrade that fetches nothing.

A combined host upgrade document may carry the OCI manifest and blobs of an
explicit selection, because its preparation cannot reach a registry. The node
verifies them against the selection's manifest digest, as
[ADR-016](adr-016-opaque-host-upgrade-handoff.md) describes.

The first ABI version is narrow. Software that needs D-Bus policy, udev
rules, firmware or bundled sysctl settings cannot be built for it until the
corresponding path class is provided.

Software whose build fixes its installation prefix is built for the
extension's private prefix, or is started through a wrapper that passes it
its paths. A static program that takes its paths from configuration is
placed under the prefix as it is.

Bundled libraries are not updated by a KatlOS upgrade. Extension publishers
own those rebuilds, and persistent state is not rolled back with an
extension's version.

Clusters that select the in-tree BIRD extension must replace it before
upgrading to a refusing release. Clusters that route the Kubernetes API VIP
through it depend on a replacement being available, which is why that release
waits for one.

An unattended host upgrade can stop before staging when a selection needs
admission. That is deliberate: the node cannot admit, and silently keeping or
advancing a selection would bypass the policy.

Target facts and their inventories, the persisted records, the v3 reader's
rejection rules, the admission record and the observation after the merge
become correctness-critical interfaces. `katlctl` takes a Sigstore
verification dependency; the node agent does not.

## Follow-up

- Run the image reader's conformance fixtures on macOS, and set the numeric
  inspection limits, with the image reader's delivery.
- Measure, review and freeze the glibc baseline manifest from the first
  release that will advertise the ABI.
- Decide the guest runner after a time-boxed experiment on booting a KatlOS
  guest from a hosted runner and a workstation without external networking.
- Decide under ADR-013 whether an extension may deliver firmware, once probe
  timing against the merge has been measured.
- Track applying a bundle from a private registry as separate work. Public
  registries are the supported path for the first release.
- Remove the fixed limits on image size, expanded size, bundle size and
  source size and add the check against available space
  ([#1678](https://github.com/katl-dev/katl/issues/1678)), and deliver
  extension payloads at install without holding them in memory
  ([#1674](https://github.com/katl-dev/katl/issues/1674)), as
  [Payload size](#payload-size) decides.
- Narrow the inspector, the builder and the scaffold to the private prefix
  and the named entries before the ABI is advertised
  ([#1683](https://github.com/katl-dev/katl/issues/1683)).
- Implement activation that provides each extension's prefix by mounting
  its image, so that one extension changes on a running node, as
  [ADR-022](adr-022-mounted-extension-activation.md) decides
  ([#1686](https://github.com/katl-dev/katl/issues/1686)). It needs no
  change to what an image may contain.
