# Build and Test Storage

Status: decided design; migration in progress ([#1486](https://github.com/katl-dev/katl/issues/1486)).

This document defines where development tooling keeps build and test data, how that data is shared between worktrees, gates and runners, which code owns each operation on it, and when each directory is released. It covers `scripts/mkosi` and its helpers, `scripts/vmtest-run` and the gate in `cmd/katl-vmtest-plan`, artifact pinning in `cmd/katl-resource-lock`, the copy sites in development Go tools, and the clean-up scripts. Shipped binaries (`katlc`, `katlos-install`, `katlctl` and the others) are outside its scope: their copy sites in `internal/kernelmodule`, `internal/extensionbuild` and `internal/installer/sysextcatalog` keep their own implementations and never import the storage owner.

Each section separates three kinds of statement. **Current** describes `main` at the time of writing. **Decided** is the target this document fixes; the sub-issues of #1486 implement it. **Open** names a question that is not settled and the step that settles it. Proposed values that a measurement may change, such as retention periods, are marked as starting values.

## Requirement

The requirements are recorded in #1486 and are not repeated here. In short: one owner decides where every cache, build directory, workspace and run directory lives, how a new one is seeded from an existing one, and when it is released. Filesystem capability sits behind that owner, which selects a backend once per storage root. Correctness never depends on a filesystem feature or a host setting; btrfs, XFS and ZFS share blocks where they can, and ext4, which hosted CI uses, behaves as it does today. `KATL_DEV_CACHE` is the only variable that relocates storage. Go caches are shared by path, which #1486 decided and this document does not reopen.

## Current architecture

### Where data lives

`devstorage.Root()` resolves the storage root, `scripts/katl-devstorage root` prints it, and no script derives it a second way (#1488). `scripts/mkosi` and `scripts/mkosi-builder` resolve their directories as follows:

| Data | Location |
| --- | --- |
| outputs | `$KATL_MKOSI_BUILD_DIR`, otherwise `<worktree>/_build/mkosi` |
| image cache | `<root>/mkosi/image-cache[-lts]` |
| package cache | `<root>/mkosi/package-cache` |
| output lock | `<outputs>/lock` |
| cache lock | `<root>/mkosi/lock` |
| a build's caches | `<root>/mkosi/checkouts/<id>/{image-cache[-lts],package-cache}`, or the shared directories where seeding is not cheap |
| tools trees | `<root>/tools/<digest>` |
| mkosi build directory | `<outputs>/builddir` |
| workspace | `<outputs>/workspace` |
| Go caches | `go env GOMODCACHE`, `go env GOCACHE` |

`scripts/mkosi` runs `scripts/mkosi-host` through `katl-devstorage checkout`, which hands it the two mkosi caches of the build's checkout as arguments. `KATL_MKOSI_BUILD_DIR` selects the output directory only, so a gate's builds share the caches with every other build of the checkout. `scripts/mkosi-host` is the one place that names the workspace and reads the repository and the output directory through bind mounts, because mkosi refuses a workspace inside a build source (see the established facts).

`cmd/katl-vmtest-plan/gate.go` gives each flavour `_build/gate/<flavour>/mkosi` for outputs, and `scripts/vmtest-run` derives the fixture cache as the `vmtest` directory beside the output directory: `_build/gate/<flavour>/vmtest` for a gate and `_build/vmtest` for a plain run. Every run writes its working data to `${TMPDIR:-/tmp}/katl-vmtest/<run-id>` and its evidence record to the evidence store entry `vmtest/<run-id>`, which `katl-dev-evidence` expires.

### Where builds execute

One build path exists (#1498). It runs the flake's mkosi in the full subordinate-ID namespace that `scripts/mkosi-userns` creates (#1496), with the Fedora tools from the tools tree that `scripts/mkosi-builder tools-tree` unpacks from the pinned builder image (#1495). Files the build writes belong to subordinate IDs on the host, and no step re-owns them. Hosted image jobs and developer hosts take the same path.

### Locking

The output lock `<outputs>/lock` keeps other builds out of one output directory, and the cache lock `<root>/mkosi/lock` is held only to check a build's caches out and in (#1489). `scripts/mkosi` re-runs itself under `katl-devstorage hold` on the output lock, which waits without a limit and names the holder, and a nested build inherits the lock through `KATL_MKOSI_LOCK_FD`. `scripts/vmtest-run` takes the output lock through `scripts/mkosi with-lock` before its first build, so its builds inherit it, and releases it once every artifact is pinned and verified against its sidecar digest, before the first VM starts. A gate runs one such job per test group, so it no longer holds a lock between jobs. Every scenario reads pinned artifacts only (#1493). `katldev` builds run under `scripts/mkosi with-lock` as well and release it after the VMs start from the ISO they hashed. Builds in different output directories no longer wait for each other where seeding is cheap; elsewhere they take the cache lock for the whole build, which serialises them as the single lock did. `scripts/check-runtime-reproducibility` runs against its own root, seeded with `SeedRoot` with the image cache released, so it never touches a shared cache. The tools trees have their own lock and per-tree shared leases; `scripts/mkosi-builder` retires a superseded tree once no build holds its lease.

### Copy sites

| Site | Mechanism today |
| --- | --- |
| `internal/vmtest/libvirt_vm.go` `copyFile` | whole file through memory, temporary name and rename; copies the OVMF variables, the UKI and, from `first_install_runtime_fixture.go`, the installed runtime qcow2 |
| `internal/vmtest/first_install.go` `copyArtifact` | whole file through memory, written in place; logs and launch commands |
| `internal/vmtest/first_install.go` `copyRequiredFile`, used by `copyOptionalDir`, `installed_world.go` and `world_fixtures.go` `copyOrRejectStaleFile` | `io.Copy` with truncation, written in place |
| `internal/vmtest/installed.go` `copyDir`, used by `first_install_runtime_fixture.go` and `world_fixtures.go` `copyOrRejectStaleTree` | file by file through memory |
| `internal/vmtest/first_install.go` `ExtractInstalledESPArtifacts` | `qemu-img convert` of the installed disk to a raw file |
| `cmd/katl-resource-lock/pin.go` `pinFile`, `cloneOrCopy` | hard link, then `FICLONE`, then `io.Copy`, through a temporary name |
| `cmd/katl-mkosi-artifacts/kernel_extension.go` | hard link with no fallback |
| `cmd/katl-runtime-rpms/main.go` `copyFile` | `io.Copy`, written in place |
| `internal/releaseextensions/files.go` `CopyRegular` | `io.Copy` into a new file |
| `scripts/mkosi-artifact-steps` | `cp --reflink=auto` for the runtime kernel and initrd, `cp -a` into the initrd overlay |
| `scripts/build-katlos-install-image`, `scripts/build-installer-iso`, `scripts/katl-release-artifacts` | `cp` of build outputs into staging trees |
| `.github/scripts/hosted-download` | rename, else `cp -a --link` |
| `.github/scripts/hosted-vmtest-package` | `tar --sparse` of `_build/mkosi` |
| `scripts/mkosi-builder` `remove_tools_tree`, `internal/devclean` | `chmod u+w` then `rm -rf`; devclean removes trees through `scripts/mkosi-userns` |

Where both ends of an `io.Copy` are files, Go uses `copy_file_range`, which may share blocks on one filesystem or silently copy, and which fills holes where it copies.

## Two places for data

**Decided.** Data that does not depend on a commit lives in one **storage root** per checkout. Data built from a commit stays in the **worktree** that built it, under `_build`. Run data lives in the run directory, and run evidence in the evidence store. Deleting the storage root never changes a result, because it holds only caches and tools.

**Decided.** The root is `$KATL_DEV_CACHE` when set. Otherwise it is `katl-dev` inside the checkout's Git common directory (`git rev-parse --path-format=absolute --git-common-dir`), so every worktree of a checkout, including the worktrees of a bare repository, resolves the same root with no configuration.

The default sits in the Git common directory rather than in the user's cache directory keyed by the checkout, for three reasons. Seeding a build's private caches from the root and publishing them back are cheap only on one filesystem, and a checkout's common directory almost always shares a filesystem with its worktrees, while `~/.cache` is often a separate mount or tmpfs. The root's lifetime follows the checkout's, so deleting a checkout leaves no orphaned key for a collector to find. `scripts/hermetic` already binds the common directory writable, so sandboxed jobs reach the root with no new bind. The cost is that tens of gigabytes live inside `.git`; Git ignores the directory, and a host that wants it elsewhere sets `KATL_DEV_CACHE`. The root replaced `shared_repo_root`, which put the same data in the main checkout's `_build/mkosi`.

The storage owner creates the root as a btrfs subvolume where the backend can, so a runner can seed from it by snapshot and a host's snapshots of the enclosing subvolume do not carry cache data.

### Layout

**Decided**, except where marked.

```
<root>/
├── mkosi/
│   ├── lock                  the cache lock, held only to check out and check in
│   ├── image-cache/          mkosi's cached image trees, standard flavour
│   ├── image-cache-lts/      the same for lts
│   ├── package-cache/        dnf metadata and packages, both flavours
│   └── checkouts/<id>/       a build's private caches, with its lock
├── kernel-rpms/              verified kernel RPMs by lock identity, published by rename, never collected
├── tools/<digest>/           the pinned builder image unpacked as a tools tree, with its lease
├── environment               the environment key of the inputs that `prepare` filled the root for
└── prepared/                 scratch outputs of `prepare`, released when it ends

<worktree>/_build/
├── mkosi/                    output directory of plain builds
│   ├── lock                  the output lock
│   ├── builddir/             mkosi's build directory
│   └── workspace/            mkosi's workspace
├── vmtest/                   fixture cache of plain runs
└── gate/<flavour>/
    ├── mkosi/                output directory of a gate flavour, laid out as above
    └── vmtest/               fixture cache of a gate flavour

${TMPDIR:-/tmp}/katl-vmtest/<run-id>/    working data of a run
~/.local/state/katl-dev/evidence/        evidence records, owned by katl-dev-evidence
```

Other directories under `_build` (`katldev`, `katlctl`, `katl-queue`, `test-fixtures` and the rest) are unchanged.

The issue text proposed private checked-out caches under each output directory. They go under `<root>/mkosi/checkouts` instead, because then seeding and publishing never cross the root's filesystem: the filesystem of the root serves every check-out and check-in, and check-in publishes by rename without risking `EXDEV`. mkosi moves `root` and `build-overlay` from its workspace into the image cache, so a workspace on another mount than the cache copies them instead of renaming; see the established facts for what #1490 observed.

Go caches have no directory in the root. Tooling uses the `GOCACHE` and `GOMODCACHE` that `go env` reports, as `scripts/hermetic` and the host build path already do, and passes the same two into image builds. A runner that wants them inside a seeded root sets those standard variables to directories in it.

## Sharing model

**Decided.** One solution family per kind of data:

| Data | Family | Shared between | Guarded by |
| --- | --- | --- | --- |
| Go build and module caches | shared by path | everything the user builds, inside and outside image builds | Go: the build cache is keyed by inputs, modules are verified by checksum |
| mkosi image cache | shared root, private copy per build (check-out and check-in) | every worktree, plain builds and gates | the cache lock, held only to seed and to publish |
| mkosi package cache | shared root, private copy per build | every worktree and both flavours | the cache lock, held only to seed and to publish |
| tools tree | immutable, keyed by the builder digest, published by rename | every worktree whose `mkosi-builder.lock` names that digest | the tools lock to publish, a shared lease while in use |
| build outputs, mkosi build directory, workspace | private per output directory, published by rename | nothing | the output lock |
| pinned artifacts | private per run, bound by clone, hard link or copy | nothing | the run |
| VM disks | qcow2 overlays on a pinned base | nothing | the run |
| fixture cache | private per output directory | nothing | the run |
| evidence | evidence store entry per run | nothing | `katl-dev-evidence` |

Outputs stay private because they are built from one commit and because the two flavours write the same file names. The fixture cache stays private because installed-runtime fixtures have one slot per node name, so two runs at once must not share it.

The image and package caches are shared, which removes the full first build of every gate. A build gets a private copy rather than the shared directory itself, because mkosi replaces a cached tree by removing it and moving a new one in, and dnf writes into the package cache without coordination; a private copy lets builds in many worktrees run at once without a lock over the whole build. Where the backend cannot copy cheaply, the private copy degenerates into the shared directory held under the cache lock for the whole build, which is exactly today's behaviour.

### Rejected alternatives

- **Shared by path under one long lock**, as today for plain builds. Correct, but every build of a checkout waits for every other, and a gate holding it for its run would block all builds on the host.
- **Private caches per gate directory**, as today for gates. Correct, but every new worktree's first gate builds from nothing, and this is where most of the 298G that #1486 measured came from.
- **overlayfs layering** of a private upper directory on the shared cache. A btrfs snapshot of a 2.1G tree took 3 ms against 626 ms to mount and read an overlay; directory renames inside an overlay become copies; hard links break on copy-up; and publishing a layer back needs a whiteout-aware merge. Its one advantage, cheap private copies on filesystems without clones, was not measured, and hosted CI, the main such filesystem, runs one build per runner and has nothing to share with.
- **A content-addressed store** for outputs or caches. Pinning already hard-links or clones the immutable outputs, and the code audit found several sites that write through a path in place (`copyRequiredFile`, `copyArtifact`, `cmd/katl-runtime-rpms` `copyFile`), which would corrupt a hard-linked store entry. mkosi's own cache is not content-addressed and is replaced in place.
- **Per-worktree Go caches**, as `scripts/mkosi` defaults to on the container path. They duplicated about 40G and buy nothing, because concurrent use of one Go cache from different commits is safe.

### Isolation for a runner

**Decided.** Tooling shares everything by path inside one root, and isolation is a different root. A developer's host uses one root per checkout and never seeds. A runner that must keep code under development from writing a cache that a trusted build later reads gives each work item its own root, seeded from a root that only builds of `origin/main` write, and points `GOCACHE` and `GOMODCACHE` into it. Go caches are not a provenance boundary, since any code running as the user can plant entries, so the runner's trusted root must be unwritable by the work item. This isolation is added by the root the runner supplies; it changes nothing on a developer's host.

## The storage owner

**Decided.** One Go package, `internal/devstorage`, implements every operation on build and test storage, and one command, `katl-devstorage`, exposes the same implementation to shell. `scripts/mkosi`, `scripts/mkosi-builder`, `scripts/vmtest-run`, `scripts/vmtest-clean` and `scripts/worktree-clean` call the command; Go tools import the package. The package depends only on the standard library and `golang.org/x/sys`. `katlctl` does not import `internal/vmtest` (checked with `go list -deps ./cmd/katlctl`), so the issue's concern that the owner would reach a shipped binary through it does not apply; the scope rule above still keeps shipped packages from importing it.

`internal/devclean` keeps its policy, deciding whether a run directory or worktree may be deleted, and uses the storage owner to delete. Its `MkosiUserNS` removal (through `scripts/mkosi-userns`, since #1498) and its private `tree.remove` move into the owner, so removal has one implementation and no clean-up path needs a container runtime. The duplicated build-from-source fallback in `scripts/vmtest-clean`, `scripts/worktree-clean` and `scripts/vmtest-run` becomes `scripts/katl-devclean`. Files that a build left under subordinate IDs can be deleted only from the build namespace of `scripts/mkosi-userns`, so `katl-devclean` enters it for the deletion of each tree and nowhere else: the policy before it, including `git fetch origin`, runs as the caller, because the caller's SSH configuration belongs to the overflow ID inside the namespace and OpenSSH refuses it.

### Operations

The operations, with their contracts. Every operation that creates a destination writes it under a temporary name in the destination's directory and renames it into place, so a failed or interrupted operation leaves nothing at the destination.

| Operation | Contract |
| --- | --- |
| `Root()` | resolves the storage root from `KATL_DEV_CACHE` or the Git common directory, creating it (as a subvolume where possible) on first use |
| `CloneFile(src, dst, mode)` | `dst` holds the bytes of `src`, sharing blocks where the filesystem can, with holes preserved otherwise |
| `Pin(src, dst)` | `dst` holds the bytes `src` has now, whatever later happens to `src`'s path; read-only unless it is a hard link |
| `SeedTree(src, dst)` | `dst` is a tree equal to `src`, including nested subvolumes, ownership, modes, symbolic links and hard links |
| `Release(dir)` | `dir` and everything under it on the same filesystem are gone, including read-only snapshots, nested subvolumes, read-only directories and files owned by subordinate IDs; it refuses a tree that holds a mount point |
| `CheckOut(flavour)` / `CheckIn(publish)` | a build's private mkosi caches, described under Locking |
| `SeedRoot(src, dst)` | creates a root from another: snapshot where the filesystem allows one, clone where it can, empty otherwise |
| `Acquire(lock)` / `Hold(lock, command)` | an exclusive lock on a file, waiting without a limit and naming the holder, and a command run with such a lock held and inherited |
| `Touch(dir)` / `Collect()` | records a directory's last use, and releases what the lifecycle rules say has expired |

The command mirrors these as subcommands: `clone`, `pin`, `release`, `seed-root`, `collect`, `root` to print the resolved root, `prepare`, `fits`, `hold LOCKFILE -- COMMAND` and `checkout [--flavour F] -- COMMAND`. `checkout` is one wrapper and not a check-out subcommand followed by a check-in one: the process that holds the checkout's lock has to outlive the build and check in when it ends, or a killed caller leaves a window in which the checkout looks abandoned. It replaces `{image-cache}` and `{package-cache}` in the command's arguments with the directories, passes the lock on to the command's descendants, forwards termination signals, and ends with the command's status. A cache that cannot be published is a warning, because a cache never changes a build's result.

Callers never test for a filesystem, a mount option or a tool version, and no code outside the owner names a filesystem, a clone ioctl or a reflink flag.

### Backends

**Decided.** Each operation tries the native mechanism of the filesystem it runs on and falls back to the copy column when that mechanism fails, so no backend is selected or persisted and a moved or copied root never carries a stale choice. A failed clone or snapshot creates nothing, which makes the attempt itself the probe; contract tests select the copy column directly. The cost of deciding per operation is that `SeedTree` cannot report whether a seed is cheap, so `CheckOut` asks first: it clones one small file between two temporary files in `<root>/mkosi`, and seeds privately only when that succeeds. The probe is the same attempt `CloneFile` makes, so a filesystem that clones for one clones for the other, and the copy backend never passes it. Each operation's meaning per backend:

| Operation | btrfs snapshot | reflink (XFS, ZFS with block cloning, btrfs without subvolume support) | copy (ext4 and the rest) |
| --- | --- | --- | --- |
| `CloneFile` | `FICLONE` | `FICLONE` | copy of the data segments found with `SEEK_DATA` and `SEEK_HOLE` |
| `Pin` | clone, then hard link, then copy | clone, then hard link, then copy | hard link, then copy |
| `SeedTree` | snapshot of the tree, then of each nested subvolume into its place | walk the tree cloning each file | not cheap: `CheckOut` falls back to the shared directory; other callers copy |
| `Release` | clear each snapshot's read-only property; delete subvolumes in one step where the host allows it, otherwise empty them and remove them | remove | remove |
| `SeedRoot` | snapshot, then each nested subvolume | clone each file | empty root |

A file clone that fails leaves its destination empty, so `CloneFile` falls back to the copy on any clone error and lets the copy report a real failure such as a full disk; it does not classify error codes. Before cloning it gives the destination the source's no-copy-on-write attribute, because clones fail with `EINVAL` between files that differ in it and a file created in a no-copy-on-write directory inherits it. `copy_file_range` is never used, because it can succeed while silently copying and fills holes where it copies.

Pinning moves from today's hard link, clone, copy to **clone, then hard link, then copy**. A clone is immune to a later in-place write to the build output, which a hard link is not; a hard link stays the cheap path where clones are unavailable, and is safe there only because the builder publishes by rename. A run directory under `/tmp` is usually on another filesystem from the outputs, so a pin there is a clone where the filesystem allows and a copy otherwise.

Host settings are used when present and never required. With the `user_subvol_rm_allowed` mount option, the owner of a subvolume deletes it in one step (a subvolume of 50,000 files went in 0.04 s); without it, deletion fails with `EPERM` and the fallback of clearing the read-only property and removing the contents took about 0.6 s. Release always clears the property first and runs in the build namespace, so the option only makes it faster. Quota groups, which have no fallback, are not used.

mkosi keeps its default `UseSubvolumes=auto`. On btrfs it creates each cached image tree as a subvolume and reuses it by snapshot, which took 3 ms for a 2.1G tree against 0.65 s and 38M of metadata for a reflink copy. The owner therefore handles subvolumes nested anywhere inside a directory it manages, without knowing mkosi's naming. ZFS snapshots need privilege and get no backend. OpenZFS clones blocks by default from 2.3; on 2.2.1 to 2.2.8 the probe finds clones unavailable unless the host sets `zfs_bclone_enabled`, and the copy backend applies.

## Where builds execute

**Decided**, implemented by #1492. Every build runs mkosi on the host, without the builder container, inside one user namespace that maps the full subordinate ID range. `scripts/mkosi-userns` is the one owner of entering it, and refuses with a message naming what the host lacks: a subordinate ID range, `newuidmap`, or, on Ubuntu, an AppArmor `userns` grant for `unshare`. mkosi comes from the flake's shared tool list, pinned by `flake.lock`. The Fedora tools (dnf5, rpm, the squashfs tools, ukify and the rest) come from the tools tree that `scripts/mkosi-builder tools-tree` unpacks from the image pinned in `mkosi-builder.lock`. A `flake.lock` update that moves mkosi is therefore a change to the images and gets the same image comparison and gates as a change to `mkosi-builder.lock`.

The build namespace is created first, and any sandbox goes inside it. `bwrap` sets no-new-privileges, so the setuid `newuidmap` gains nothing inside `scripts/hermetic` or a runner's sandbox, while a `bwrap` started inside the full-range namespace keeps the range as long as it does not unshare the user namespace again. `scripts/vmtest-run` already calls `scripts/mkosi` outside `scripts/hermetic`.

The storage owner runs `SeedTree`, `Release`, `CheckOut`, `CheckIn` and `SeedRoot` on build data through the same namespace, because a build tree can hold files owned by subordinate IDs that the host user cannot read or delete. Inside a sandbox, where the namespace cannot be entered, the owner runs them in the caller's namespace; they succeed there only for trees the caller owns entirely, which covers every tree a sandboxed test creates. File operations always run as the caller.

**Measured** (#1693, #1492). The flake's dnf5 and rpm, put in place of the Fedora ones in a copy of the tools tree, build the same runtime and installer images only with Fedora's rpm configuration restored. Both builds used one commit, one `SOURCE_DATE_EPOCH` and the same mkosi seed, and the runtime comparison covers every path, mode, owner, link target and content hash of the image tree.

- The flake's pin does not qualify. `flake.lock` gives rpm 4.20.1 and dnf5 5.4.2.1, and the flake carries no dnf5. The Fedora tools tree has rpm 6.1.0 and dnf5 5.4.10.0. With the pinned pair the package sets match except that `gpg-pubkey` is named differently, but `/etc/passwd`, `/etc/group` and the shadow files differ, as does the initrd that contains them. rpm 4.20.1 does not run package `sysusers` scriptlets, so `useradd` creates the system accounts with other IDs and with `/sbin/nologin` in place of `/usr/sbin/nologin`.
- nixpkgs' rpm 6.1.0 with dnf5 5.4.6.0 gives the same package set and versions, including `gpg-pubkey`, but still differs in the accounts, because nixpkgs configures rpm for its own store. It points `%_sysusersdir` into the store and replaces `%__systemd_sysusers` with a shell shim, so accounts are created by `useradd`. It also reads and writes its database in `/var/lib/rpm`, where Fedora uses `/usr/lib/sysimage/rpm`, and it lacks Fedora's `%_transaction_color 3`, which rpm records in every package header of the image's rpm database.
- With rpm 6.1.0 and dnf5 5.4.6.0 and a macro file that sets `%_dbpath /usr/lib/sysimage/rpm`, `%_sysusersdir /usr/lib/sysusers.d`, `%__systemd_sysusers /usr/bin/systemd-sysusers` and `%_transaction_color 3`, the runtime tree differs from the tools-tree build at only four of 20,800 paths: the `-shm` files of the rpm and dnf5 databases, the dnf5 `-wal` file and `/var/cache/ldconfig/aux-cache`. Two builds that both use the tools tree differ at the same four paths, so these are the non-determinism of #975. The rpm database file and every header in it match. The installer image, built before the transaction colour was set, has the same 165 packages and an identical initrd tree apart from `aux-cache`; its cpio's early-microcode part carries the build time, as it does between two tools-tree builds.
- `scripts/check-runtime-reproducibility` passes with the substituted tools and with the tools tree.
- The builder-side Go step does not download. A worktree that had never built, sharing the host module cache, ran `go mod download` with `GOPROXY=off` and succeeded, and neither the runtime nor the installer build log contains `go: downloading`.

The builder image therefore stays for now. dnf5 and rpm can come from the flake only after `flake.lock` carries rpm 6.1 or later, a dnf5 and a macro file that sets the four values above, and the squashfs tools, ukify, depmod, the Go toolchain and the sandbox's `/usr` would still come from the tools tree: the comparison did not replace them. #1730 tracks the remaining work, and the builder image goes only when every tool in it has the same comparison.

## Locking

**Decided.** The one build lock is split by what it protects.

- **The output lock**, at `<output directory>/lock`, keeps other builds out of one output directory. A build holds it while it writes outputs. A run holds it, through the existing `KATL_MKOSI_LOCK_FD` inheritance, from its first build until it has pinned every artifact it reads (#1493), and then releases it; a gate does the same. It contends only inside one worktree and flavour.
- **The cache lock**, at `<root>/mkosi/lock`, is held only to check out and check in, never while a build runs.
- **The tools lock and leases** keep their current design under `<root>/tools`.

A build checks the caches out before mkosi starts. Where seeding a tree is cheap, check-out creates `<root>/mkosi/checkouts/<id>`, takes the cache lock, seeds the image and package caches into it with `SeedTree`, and releases the lock; with a snapshot this takes milliseconds. The build holds the checkout's own lock file for its lifetime, so a collector can tell a live checkout from a killed build's. mkosi then runs against the private caches with no lock, so builds in any number of worktrees run at once.

Check-in takes the cache lock briefly and publishes what the build changed. A new or replaced image cache tree is moved into the shared cache by rename, replacing the older entry, and the checkout is released. A build that changed nothing publishes nothing. Two builds that produced the same cache entry both hold a valid one, and the later rename wins. A failed build publishes nothing.

Where seeding a tree is not cheap, check-out returns the shared directories themselves and keeps the cache lock until check-in, which is what every build does today. A build that finds a lock held waits with a message naming the holder, with no limit: a limit made several cold builds fail while they queued for one, and a build that is waiting is not failing. `Hold`, which `scripts/mkosi` and `katldev` call in place of the shell `flock` code, owns this wait for the output lock, and a nested build that inherits the lock holds it without waiting. Callers do not see the difference, and hosted CI, which runs one build per runner, loses nothing.

Check-in merges the package cache by adding only the files and directories that the shared cache lacks, and never overwrites a shared file. When two builds refreshed repository metadata differently, the shared copy stays and the later build's differing copy is dropped: metadata that describes another build's downloads would otherwise point dnf at packages that the cache does not hold, whereas missing downloads cost only time. Check-in finds changed image cache entries by comparing each entry's mode, size, modification time and inode with what the seed recorded, because mkosi gives no signal of which entries it used. A replaced shared entry moves to `<root>/mkosi/retired/` before the new one moves in, and is released after the cache lock is dropped. A new entry may be a read-only btrfs subvolume, which btrfs refuses to rename across parents, so check-in clears the property first. A checkout's top-level directories are plain directories and its nested subvolumes are snapshots, so that every rename stays on one filesystem.

## Lifecycle

**Decided.** Every directory has an owner derivable from where it is, and a release condition. The owner records a directory's last use with `Touch`, a stamp file, because access times are not reliable. 14 days matches the evidence store's retention and is a starting value.

| Directory | Owner | Released when |
| --- | --- | --- |
| an entry of `<root>/mkosi/image-cache*` | the root | no check-in or check-out has used it for 14 days |
| `<root>/mkosi/package-cache` | the root | never by age while builds use it |
| `<root>/mkosi/checkouts/<id>` | the build that holds its lock | at check-in; a collector releases one whose lock is free |
| `<root>/tools/<digest>` | the root | a newer tree is published and no build holds its lease, as `scripts/mkosi-builder` does today |
| `_build/gate/<flavour>/vmtest` | the gate | every job of that flavour passes; after a failure the gate keeps it for the retry, and the next gate of that flavour that passes, or 14 days, releases it |
| `_build/mkosi`, `_build/gate/<flavour>/mkosi` | the worktree | the worktree is removed, or nothing has used it for 14 days |
| `_build/vmtest` | the worktree | the worktree is removed, or nothing has used it for 14 days |
| a run directory | the run | the run passes, unless `KATL_VMTEST_KEEP` keeps it; after a failure, when `scripts/vmtest-clean` removes it |
| an evidence entry | `katl-dev-evidence` | by the store's age, pin and size-budget rules |
| a seeded root | whoever seeded it | by that caller's rule; Katl never releases a root it did not create |

The issue proposed a 14-day rule for tools trees. They keep their existing rule, retirement once superseded and unleased, because it already releases them sooner and has one implementation.

One `Collect` operation applies these rules. It runs at the start of `scripts/vmtest-run`, after that run has touched its own fixture cache, and from `scripts/worktree-clean`. It finds the checkout's worktrees with `git worktree list` and takes the lock of whatever it removes: the cache lock for a cache entry, a checkout's own lock for a checkout, the output lock for an output directory, which it skips when the lock is held. `katl-devstorage hold` touches the directory of the lock it takes, so an output directory is in use for as long as a build holds it and for 14 days after. Collection from `scripts/katl-devstorage` enters the build namespace where it can, because a build leaves files under subordinate IDs that only that namespace can release. A collection that fails is a warning. There is no daemon. Deleting a cache never changes a result, so a collector that releases too early costs only time.

The age of an image cache entry is the later of its stamp, which a check-in writes to `<root>/mkosi/used/<cache>/<entry>` when it publishes the entry, and its own last change. mkosi gives no signal of which entries a build read, so an entry that builds only read is released 14 days after the last build that changed it and is rebuilt once. Entries a check-in set aside under `retired/` are released by the check-in after it drops the lock; a collector takes over only those older than an hour, which a killed build left.

**Decided.** The package cache is never released by age, because every build reads its metadata and downloads and nothing records which of its files a build used. The size bound it needs is a separate question: see Verification.

### Run directories and evidence

**Decided and implemented** by #1500. A run's working data and its evidence record have different lifetimes, so they get different places. Working data (disks, VM directories, pinned artifacts, network state) stays in `${TMPDIR:-/tmp}/katl-vmtest/<run-id>`. Runs use `qemu:///system`, so the hypervisor's user must reach the disks, which rules out a directory inside a home that others cannot enter. The evidence record goes to an entry of the evidence store that `katl-dev-evidence` owns, at `~/.local/state/katl-dev/evidence`, named for the run, and that owner expires it. `prune_old_runs` and `KATL_VMTEST_EVIDENCE_DAYS` go. The record cannot stay under `/tmp`, because systemd's default rule ages `/tmp` after 10 days, hosts set less, and some clear it at every boot.

VM disks stay qcow2 overlays, which are copy-on-write on every filesystem. The installed runtime disk fixture outlives the run directory that holds its source, so it is cloned with `CloneFile` rather than turned into an overlay. Raw disks are reconsidered only if a measurement shows qcow2 overhead matters.

## Configuration

**Decided and implemented** by #1488 and #1490, except the checked-out caches (#1489): until #1489, `scripts/mkosi-host` receives the shared caches in the root as its arguments. `KATL_DEV_CACHE` is the only variable that relocates storage, and no variable, flag or host setting turns a filesystem feature on or off. Every existing storage variable has the fate below. The issue stated that only `KATL_MKOSI_BUILD_DIR` has callers outside tests; that is not so: `scripts/mkosi` sets three mkosi variables for `scripts/mkosi-host`, and the gate sets `KATL_VMTEST_CACHE_DIR`. Those are internal hand-offs between Katl's own scripts, which is why they can go without affecting a user.

| Variable | Current use | Fate |
| --- | --- | --- |
| `KATL_DEV_CACHE` | none | added; relocates the storage root |
| `KATL_MKOSI_BUILD_DIR` | selects the output directory; about 30 reading lines in scripts, `cmd/katl-mkosi-artifacts`, the gate, three `mkosi.build` scripts and two workflows | stays as plumbing: it is how a gate and `scripts/check-runtime-reproducibility` name an output directory, and it no longer moves the caches |
| `KATL_MKOSI_CACHE_DIR` | overrides the image cache; set by `scripts/mkosi` for `scripts/mkosi-host` | removed; the build gets its checked-out cache as an argument to `scripts/mkosi-host` |
| `KATL_MKOSI_PACKAGE_CACHE_DIR` | overrides the package cache; set by `scripts/mkosi` for `scripts/mkosi-host` | removed, the same way |
| `KATL_MKOSI_WORKSPACE_DIR` | overrides the host-path workspace; set by `scripts/mkosi` for `scripts/mkosi-host` | removed (#1490); `scripts/mkosi-host` derives `<output directory>/workspace` |
| `KATL_VMTEST_CACHE_DIR` | selects the fixture cache; set by the gate | removed; the fixture cache is the `vmtest` directory beside the output directory, which equals both of today's defaults |
| `KATL_GO_MOD_CACHE`, `KATL_GO_BUILD_CACHE` | override `_build/go-mod` and `_build/go-cache` on the container path; set only by tests | removed; the standard `GOMODCACHE` and `GOCACHE` replace them |
| `KATL_GOMODCACHE` | no occurrence in the repository | nothing to remove |
| `KATL_MKOSI_LOCK_FD` | inherits the build lock | stays, naming the output lock |
| `KATL_MKOSI_TOOLS_TREE` | internal re-exec of `scripts/mkosi` with a leased tools tree | stays as internal plumbing |
| `KATL_CONTAINER_RUNTIME`, `KATL_MKOSI_IMAGE` | select the container path | removed by #1498 |
| `KATL_VMTEST_RUN_DIR` | places the run directory | stays; it is the run directory, not a cache |
| `KATL_VMTEST_EVIDENCE_DAYS` | evidence age in `scripts/vmtest-run` | removed (#1500) |

The Go cache defaults that were hard-coded in `scripts/check-installer-image`, `scripts/check-runtime-boot-asset` and `scripts/check-runtime-root` (`GOCACHE=${GOCACHE:-$repo_root/_build/go-cache}`) went with the variables, so those scripts use `go env` like everything else. The `mkosi.build` scripts already take their Go caches from the environment the wrapper passes; none hard-codes `$BUILDDIR/go-build` any more.

CI restores only the package cache, at `<root>/mkosi/package-cache`, through `.github/actions/image-caches`, which asks the action's own copy of `scripts/katl-devstorage` for the root. The container Go cache restore, save and cache-policy family are gone, in step with #881: every build reads the host `go env` caches. A source revision named by `ref` in `hosted-vmtests.yml` that predates the root builds with its own cache paths and so starts without the restored package cache.

## Copy site fates

**Decided.** Every copy site in scope calls the storage owner, and its local implementation is deleted (#1487).

| Site | Fate |
| --- | --- |
| `internal/vmtest/libvirt_vm.go` `copyFile` | `CloneFile`; the installed runtime qcow2 stops passing through memory |
| `internal/vmtest/first_install.go` `copyArtifact` | `CloneFile` |
| `internal/vmtest/first_install.go` `copyRequiredFile`, `copyOptionalDir`, `world_fixtures.go` `copyOrRejectStaleFile` | `CloneFile`, writing through a temporary name; the stale check stays in its caller |
| `internal/vmtest/installed.go` `copyDir`, `world_fixtures.go` `copyOrRejectStaleTree` | `SeedTree` |
| `internal/vmtest/first_install.go` `qemu-img convert` to raw | stays: it is a format conversion that `mcopy` needs, not a copy, and its output is released with the run |
| `cmd/katl-resource-lock/pin.go` `pinFile`, `cloneOrCopy` | `Pin` |
| `cmd/katl-mkosi-artifacts/kernel_extension.go` hard link | `Pin`, which falls back across filesystems |
| `cmd/katl-runtime-rpms/main.go` `copyFile` | `CloneFile` |
| `internal/releaseextensions/files.go` `CopyRegular` | `CloneFile`; the package is imported only by `cmd/katl-mkosi-artifacts` |
| `scripts/mkosi-artifact-steps` `cp --reflink=auto` and `cp -a` | `katl-devstorage clone` |
| `scripts/build-katlos-install-image`, `scripts/build-installer-iso`, `scripts/katl-release-artifacts` `cp` | `katl-devstorage clone` |
| `.github/scripts/hosted-download` `cp -a --link` | `mv -T` of each staged file: staging is discarded, so the files move and nothing is cloned or pinned |
| `.github/scripts/hosted-vmtest-package` `tar --sparse` | stays: it packs an upload archive, not a copy on one host |
| `scripts/mkosi-builder` `remove_tools_tree`, `internal/devclean` `MkosiUserNS` | `Release` |
| container-path `chown -R` and `chmod` in `scripts/mkosi` | removed with the container path by #1498 |

Moves by rename (`mv -T`, `os.Rename`) are not copies and stay where they are; each already publishes a finished file into place.

## Runner interface

**Decided.** A runner prepares, builds, checks and gates through the same commands a developer uses:

| Step | Command |
| --- | --- |
| seed a work item's root | `scripts/mkosi-userns scripts/katl-devstorage seed-root --for <worktree> <trusted root> <new root>`, in the build namespace because the tools trees belong to subordinate IDs |
| fill the root from the network | `katl-devstorage prepare`, run in the worktree with `KATL_DEV_CACHE` set |
| ask whether the root fits | `katl-devstorage fits`, run in the worktree; status 1 and the reason on standard error if not |
| build | `KATL_OFFLINE=1 scripts/mkosi <target>` |
| check | `scripts/check-fast`, `scripts/hermetic -- go test ./...` |
| gate | `scripts/vmtest-run --flavour <flavour>` or `--affected` |
| release | `katl-devstorage release <dir>` |

The runner supplies one root through `KATL_DEV_CACHE`, points `GOCACHE` and `GOMODCACHE` into it, creates the build namespace first and sandboxes inside it, with the root as one bind mount and the worktree as another. It may delete any directory under a root it created, and the `_build` directory of a worktree with nothing running in it, at any time, because caches and outputs can be evicted by least recent use without changing a result.

### Prepare

**Decided.** `katl-devstorage prepare` is the one step that needs the network. In the worktree it runs, in order, `go mod download` into the module cache that `go env` reports, `scripts/mkosi-builder tools-tree`, which unpacks the pinned builder image into `<root>/tools`, and, for each supported flavour, `scripts/mkosi build-installer` and `scripts/mkosi build-katlos-install-image` into the scratch directory `<root>/prepared/<flavour>`. mkosi has no download-only mode, so the builds are how the dnf packages and the kernel RPMs reach the root and how the image and package caches get filled; the scratch outputs are released afterwards, with `scripts/mkosi-userns`, because they belong to subordinate IDs. The steps are the existing owners of their downloads, and prepare adds none of its own. The Go module and tools tree downloads run through the shared retry owner (`internal/retry`), with at most three attempts and the shared jittered exponential backoff; a command's exit status does not say whether the network caused it, so any failure is retried within those bounds. The image builds run once, because dnf retries its own downloads and a deterministic build failure would otherwise repeat a whole build. Prepare always covers every supported flavour, so a recorded key means the root can build each of them.

Prepare is idempotent: a repeat finds the Go modules, the tools tree, the kernel RPMs and the caches present and has nothing new to download. It removes the root's environment record before it starts and writes the record after the last step, so a root whose prepare failed or is running records nothing and does not fit.

`KATL_OFFLINE=1` makes `scripts/mkosi` build from a prepared root without the network. It skips `go mod download`, sets `GOPROXY=off` for every Go command of the build and passes `--cache-only=metadata` to mkosi, which never refreshes repository metadata, so a package that prepare did not fetch fails the build, with the network unreachable, instead of being downloaded. The verified kernel RPMs, which `scripts/mkosi` keeps in each output directory because the image build reads them there, are also kept in `<root>/kernel-rpms`. `katl-kernel-release prepare --store` is the one owner of both directions: it copies a set the store holds into the output directory's cache, and a set the cache gains into the store, with the same verification, pinned modification times and rename publication as a fetched set, and it never replaces a set that is present. A work item's fresh worktree then finds the sets without the network. Prepare covers the targets `build-installer` and `build-katlos-install-image`, which includes the runtime image. A target that downloads anything else, such as the Kubernetes sysexts a gate fetches, is outside the offline guarantee until it is added to prepare.

### Root key

**Decided.** A root records the environment it was filled for in `<root>/environment`: `v1:` and the SHA-256 digest of the sorted names and content digests of `flake.lock`, `mkosi-builder.lock`, `Containerfile.mkosi`, `go.mod`, `go.sum`, `mkosi.conf`, the `.conf` files under `mkosi.conf.d` and `mkosi.profiles`, and every file under `mkosi.kernel-lts`, `kernels` and `packages`. These are the inputs that decide which tools, modules and packages a root holds. The key is computed by `devstorage.EnvironmentKey`, the one owner of the set; it is a different contract from the per-target stamp of `scripts/mkosi`, which asks whether outputs are current, not whether a root fits. The digest covers content only, so another worktree of the same inputs, or a file that does not decide the packages, gives the same key, and the `v1` prefix retires every record when the set or the digest changes.

`katl-devstorage fits` compares the recorded key with that of the worktree. `seed-root --for <worktree>` applies the same comparison to the source root: on a match it seeds as before and the new root carries the record; on a mismatch, or where the source records nothing, it does not use the source. It creates an empty root, prints why on standard error and exits successfully, because an empty root is a correct start that a build fills from nothing and the runner can then run `prepare` on it. Seeding without `--for` still copies whatever the source holds, which is what the trusted root of a developer's own host needs. A runner that must never build from an unfit root runs `fits` first.

### Runner workflow

**Decided.** For a trusted root that tracks `origin/main` and a work item in its own worktree:

1. In a worktree at `origin/main`, with `KATL_DEV_CACHE=<trusted root>`, run `scripts/katl-devstorage prepare`.
2. For a work item, create the worktree, then run `scripts/mkosi-userns scripts/katl-devstorage seed-root --for <worktree> <trusted root> <work item root>`.
3. In the work item worktree, with `KATL_DEV_CACHE=<work item root>`, run `scripts/katl-devstorage fits`. When it fails, because the work item changed a locked input, run `scripts/katl-devstorage prepare` against the work item root while the network is available.
4. Run `KATL_OFFLINE=1 scripts/mkosi <target>`, `scripts/check-fast` and the gate commands with no network.
5. Release the work item root with `katl-devstorage release`.

**Open.** Whether the VM gates' own downloads, such as the Kubernetes sysexts and the DRBD tools image, belong to prepare. #1692 settles the mkosi path, the Go modules and the tools tree, and leaves them to the issue that makes the gates run offline.

## Verification

**Decided.** The storage owner has contract tests that run against the copy backend everywhere and against the native backend of whatever filesystem the test directory is on; the test selects the backend rather than building a filesystem. No test needs root or inspects extents. Each test names the wrong implementation it rejects:

| Test | Rejects |
| --- | --- |
| an interrupted or failing `CloneFile`, `SeedTree` or `Pin` leaves nothing at the destination | writing the destination in place |
| the copy backend reproduces bytes exactly and keeps a sparse file's holes | `io.Copy` or `copy_file_range` between files |
| a pinned file keeps its bytes after the source is rewritten in place | hard linking before cloning |
| `Release` removes a tree holding a read-only directory and, on btrfs, a read-only nested snapshot | `rm -rf` without clearing modes and properties |
| two builds check out at once and both publish; the shared cache holds a complete entry | holding no lock at check-in, or holding the cache lock for the whole build |
| a killed build's checkout is collected and a live one is not | a collector that ignores the checkout's lock, or releases every checkout |
| an image cache entry unused for 14 days is released, one a check-in published or changed recently is kept, and the package cache is kept | releasing by the entry's own age, by stamp alone, or releasing the package cache |
| a held cache lock or output lock stops collection of what it guards | a collector that deletes what a running build holds |
| a passing gate releases its flavour's fixture cache and a failing flavour keeps its own | a gate that never releases, or releases on failure |
| two worktrees resolve the same root with no environment, and `KATL_DEV_CACHE` moves it | a root derived from the worktree |

Snapshot and reflink behaviour is observed once on a btrfs host and recorded on the implementing PR. The existing gates on hosted ext4 runners are the regression check for the copy backend.

**Decided.** One focused standard-kernel gate (`scripts/vmtest-run --flavour standard`, one first-install boot test) in a fresh worktree, against a warm storage root on btrfs, leaves 5.30 GB allocated (5.26 GB apparent) under `_build/gate/standard/mkosi`, the gate's own output directory, before and after the cache change alike. The storage root did not grow, its package cache is 0.4 GB, and no copy the storage owner makes is sparse: the sparse files are mkosi's own outputs (3 of 100 files over 1 MiB, such as `katl-endpoint-advertiser.raw`) and the VM disks in the run directory, which the run deletes. The test used no fixture cache, so `_build/gate/standard/vmtest` was empty before and absent after. The size of the output directory is the data that only the 14-day rule or removing the worktree releases. The measurement gave no reason to bound the package cache, so none is added.

## Established facts

These were observed for #1491 and support the decisions above.

- Creating a subvolume, snapshotting it and clearing a snapshot's read-only property work unprivileged on the host, inside `scripts/hermetic` and inside the builder container. Deleting a subvolume in one step fails with `EPERM` without `user_subvol_rm_allowed`, after `btrfs subvolume delete` has printed its "Delete subvolume" line. With the option, the owner deletes it in one step on the host, in the build namespace and in `bwrap`, including subvolumes that hold directories owned by a subordinate ID; it still fails for a read-only snapshot until the property is cleared, and for a subvolume whose own root belongs to a subordinate ID, which only the build namespace can delete.
- The builder container writes every file as its root user, a subordinate ID on the host, so the host user can neither snapshot, clone nor delete an image cache it nominally owns. The host build path wrote 25,217 files owned by the host user and two by a subordinate ID, against 76,088 foreign-owned files from the container.
- mkosi creates its cache trees as subvolumes on btrfs and on the host path leaves them as read-only snapshots. It reuses a cache by snapshot, or by reflink copy when the source is not a subvolume, and only reuses a tree its current user owns. A snapshot of a parent directory does not include nested subvolumes. mkosi locks neither its image cache nor its package cache.
- `--workspace-directory` on the command line overrides every `WorkspaceDirectory=` line, and `--cache-directory` and `--package-cache-directory` override the cache lines, so the lines in `mkosi.conf` and the profiles were dead and are gone (#1490). mkosi creates a fresh workspace per run.
- mkosi 26 refuses a workspace that lies inside any build source (`check_workspace_directory`: "cannot be a subdirectory of any source directory"), comparing paths after resolving them, so a symlinked alias does not help. The builder container avoided this because its sources were at `/work/src` and its workspace in the separate mount `/mkosi-build`. On the host, the repository is a build source, and it holds `_build`, and the output directory is a build source too, so `<outputs>/workspace` is accepted only when mkosi reads both through bind mounts that are not ancestors of it. `scripts/mkosi-host` makes them in the mount namespace that `scripts/mkosi-userns` creates inside the build user namespace, at mount points in a temporary directory outside both trees, because a mount point inside the tree it shows would make that tree contain itself. The repository view is remounted read-only, so nothing reached through it changes the checkout, which is why the mount points mkosi needs under it (`_build/go-cache`, `_build/go-mod` and `_build/mkosi-host-output`) are created first. `mkosi` itself runs in the real directory, so `scripts/mkosi box` commands see the real repository root and can rename between paths of one mount. The repository view is passed with `--build-sources` and the profiles no longer name `BuildSources=../..`.
- The rule guards against overlapping sources: upstream added it in 94c1e78a for overlayfs mounts with volatile sources. The views hide that overlap from the check, so `BuildSourcesEphemeral` must stay unset; an ephemeral source would overlay a tree that contains the workspace.
- mkosi's final move of an output is a rename, with `cp --reflink=auto` as the fallback on `EXDEV`. A workspace under `/tmp` gave `EXDEV` and then a clone on this btrfs host. A rename needs the same mount and the same subvolume as the outputs. Hosted runners keep `/tmp` on the checkout's ext4, so they already renamed. What the workspace beside the outputs gives is that the output directory owns the workspace and releases it with the outputs, that it is never a tmpfs, and that the move is a rename on every backend.
- mkosi moves `root` and `build-overlay` from the workspace into the image cache. A runtime build log shows `build-overlay` falling back to a copy into the image cache of the storage root, which is a subvolume on a separate mount from a worktree under `~/.local/state`. That is an input for #1489, which places the private caches.
- A failed whole-file clone leaves the destination empty. Clones fail with `EINVAL` between files that differ in the no-copy-on-write attribute, `EXDEV` across filesystems and `EOPNOTSUPP` where unsupported. Renames fail across two bind mounts of one filesystem, while clones work.
- The full subordinate ID range cannot be obtained inside `bwrap`, and a `bwrap` started inside the full-range namespace keeps it as long as it does not unshare the user namespace again.
- A hosted `ubuntu-24.04` runner builds on the host path given one AppArmor `userns` grant for the flake's `unshare` (#1494); it already has `newuidmap` and a subordinate ID range. This settles the question of whether CI can use the host path.
- `katlctl` does not depend on `internal/vmtest` or `internal/releaseextensions`.

## Migration

The sub-issues of #1486 implement this design. #1492 and its children (#1494 to #1497 done, #1498 in progress) move builds to the host. #1493 (done) binds every artifact a run reads and narrows the gate's lock. #1487 adds the storage owner and routes the copy sites and removal through it. #1488 resolves the root and removes the path variables. #1490 gives the workspace one definition. #1489 splits the lock, adds check-out and check-in, and adds release. #1500 moves evidence to the evidence store.
