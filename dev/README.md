# Katl development tools

Use the [development guide](../docs/developing.md) to set up the build and test
environment and the [agent workflow](agents/README.md) for delivery roles
and hand-offs.

## `katl-queue`

Check whether a PR fits the GitHub merge queue, follow its progress, diagnose
removals, or plan queue work across a milestone. [katl-queue reference](../cmd/katl-queue/README.md)

## `katl-issue`

Check a proposed GitHub issue against existing issues before filing it. Use a
write-capable GitHub CLI login to file issues and a read-capable login to run
the report. [katl-issue reference](issue-intake.md)

## `katl-release`

Prepare a release tag, retrieve its final Actions bundle, or check release
integrity and qualification evidence. [katl-release reference](../cmd/katl-release/README.md)

## `katl-policy`

Print the effective agent policy, the model and effort of a tier, or check an
agent spawn against it. [katl-policy reference](../cmd/katl-policy/README.md)

## `codex-role`

Launch a scoped Codex job as a tracked systemd user service and capture its
report and exit status. [codex-role reference](../scripts/README.md#codex-role)

## `hermetic`

Run Go tests with Bubblewrap to isolate the test process from workstation
files. [hermetic reference](../scripts/README.md#hermetic)

## `vmtest-run`

Run automated VM tests in a libvirt world with recorded host capabilities and
per-run evidence. [vmtest-run reference](../scripts/README.md#vmtest-run)

## `katl-devstorage`

Clone, pin and release files and trees on development storage, and print the
storage root. Shell scripts call it through `scripts/katl-devstorage`, and Go tools import `internal/devstorage`,
so one implementation chooses between clones, snapshots, hard links and
copies. `clone` follows a symbolic link named as a source and keeps the links
inside a tree, and `release` takes only clean absolute paths. [Build and test storage design](../docs/internal/build-test-storage.md)

## `vmtest-clean`

Remove a retained VM test run and its recorded libvirt resources.
[vmtest-clean reference](../scripts/README.md#vmtest-clean)

## `worktree-clean`

Remove a linked worktree after checking its identity and whether its tracked
work has been preserved. [worktree-clean reference](../scripts/README.md#worktree-clean)

## `katldev`

Keep a persistent libvirt VM world for hands-on install and lifecycle journeys
through the public `katlctl` interface.
[katldev reference](../cmd/katldev/README.md)

## `programs.katl-dev`

Import `katl.homeManagerModules.katl-dev` on a Linux development host to
install the packaged `katl-queue` and checkout-based development tools with
`enable`. Use `watcher.enable` to install the packaged queue command and its
systemd user service and socket, `labels.enable` to run
`katl-queue labels --apply` from a systemd user timer, and `runner.enable` to install
`katl-dev-run` and its user slice. [Home Manager setup](../docs/developing.md#set-up-release-coordination-with-home-manager)
and [module source](../contrib/home-manager/katl-dev.nix).

## `katl-dev-run`

Run `katl-dev-run CMD [ARG...]` to put a development command in a delegated
systemd user scope under `katl-dev.slice`. The wrapper sets a Podman
configuration override so rootless containers use `cgroupfs` inside that
scope. [Runner setup and example](../docs/developing.md#set-up-release-coordination-with-home-manager)
and [runner source](../contrib/home-manager/katl-dev.nix).
