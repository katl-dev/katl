# Release KatlOS

A dispatch of the **Release** workflow on a release branch takes the next step
of that version's release: it builds, qualifies, tags, and publishes a
candidate, or rebuilds and publishes the final version. GitHub publishes the
built artifacts only after **Release validation** passes, and the final also
waits for approval in the `release` environment, unless it is an automated
[kernel release](#kernel-releases). Release tags come only from
the Release action, and no workflow at a commit made since the removal of the
tag trigger starts on a tag push.
[Release state machine](../internal/release-state-machine.md) defines how each
dispatch chooses its step.

## Prepare a release

Follow the [release lifecycle](../../dev/agents/README.md#release-lifecycle)
to cut the branch and track blockers. Triage findings through final
publication under the
[release admission rule](../../dev/agents/roles/release.md#release-admission-rule).

1. Confirm that the planned final version is unused, then merge the intended
   changes and their required checks. Their issues and PRs are in the open
   `next-release` milestone. Use canonical `YYYY.M.PATCH` for the final version.
   Versions with `-alpha.N`, `-beta.N`, or `-rc.N` receive GitHub's
   prerelease designation.
2. Add or update `docs/releases/next.md` when operators need upgrade
   instructions, required actions, compatibility notices, known limitations, or
   recovery guidance. Merge the notes to `main` before the cut; the cut moves
   them to the version's file. The `Release-Note` trailers carried from PR bodies into
   squash commits supply the release entries, sorted alphabetically; of the
   entries that share a `Release-Note-Key` trailer, only the newest is kept.
   The notes open with guidance, ahead of the generated `## Changelog`, from
   the first non-empty file among `docs/releases/VERSION.md`,
   `docs/releases/BASE.md` for a prerelease's final version BASE, and `next.md`. A
   release candidate and its final release therefore render the same
   guidance from `next.md`. The notes use the upgrade baseline pinned at the
   release commit and omit commits reachable from that tag, including when
   the tag is on a sibling release branch. If the release commit has no pin
   for an earlier version, the notes use the highest stable tag below the
   version being rendered that has a published, non-prerelease GitHub release.
3. Cut the release branch from the selected commit on `main`. Use the
   complete final version and pass `main` or the full commit SHA. The next
   patch of the stable release can instead be cut from the commit of that
   release's tag. Such a cut takes no work from `main`, so it rotates no
   milestone and moves no notes.

   ```sh
   scripts/katl-release cut 2026.12.1 main
   ```

   The cut adds its own commits on top of the selected commit. If
   `docs/releases/next.md` holds guidance there, the first renames `next.md` to
   `docs/releases/2026.12.1.md` and leaves an empty `next.md`. The last writes
   `2026.12.1` to `scripts/release-version.txt`, which every cut adds, including
   a patch cut from the stable tag. The candidate and the final both build the
   branch head, so the final reuses the candidate's workflow runs. Because the
   head is not a merge-queue commit, no earlier VM regression evidence covers
   it, so the first candidate runs the VM regression itself.

   A flake cannot see tags, so its builds of the branch report the version in
   that file, as do candidate builds because they share the final's commit.
   `main` does not have the file, so its flake builds report `git-<commit>`.
   After the final is tagged, CI refuses a change to the branch that keeps the
   file, so delete it in the same change.

   The **Cut release** workflow creates the branch in the `release-cut`
   environment. The command follows the run and verifies the resulting branch
   head. The release branch creation ruleset,
   `.github/rulesets/release-branch-creation.json`, enforces this path: only
   the App that the workflow uses can create release branches. See the
   [release rulesets](release-rulesets.md).

   Once the branch exists, `cut` rotates the milestones. It renames
   `next-release` to `v2026.12.1`, which keeps every linked issue and PR on
   the release milestone as history, creates a new `next-release`, and moves
   the open items without the `release-blocker` label into it. Open
   `release-blocker` items stay in `v2026.12.1`. When the branch carries a
   notes commit, `cut` also opens a PR from `release-notes/2026.12.1` with
   auto-merge, so `main` receives the same move and its `next.md` starts
   empty for the next release. If `next.md` on `main` gained guidance after the cut, that PR conflicts; resolve it by keeping that new guidance in `next.md` and the cut guidance in `VERSION.md`. If a GitHub write fails,
   rerun the same `cut` command: each step checks what exists and finishes
   only what is missing.

   After the cut, check the journey gate. It takes the previous final release
   from `scripts/production-upgrade-baseline.txt` on the release branch
   (`scripts/katl-release-artifacts upgrade-baseline`).

   ```sh
   scripts/katl-release journeys 2026.12.1
   ```

   A successful check prints that the gate is clear. If the command lists
   outstanding PRs or open journey gap fixes, resolve them and repeat the
   check before dispatching a candidate. Repeat the check after admitting
   changes to the release branch. If the command refuses the pin because it
   is missing, malformed, not earlier than the release or names a tag GitHub
   lacks, update the pin on the release branch through a pull request, then
   repeat the check.

   [Check the release credential](../../cmd/katl-release/README.md#check-the-release-credential)
   before dispatching a candidate or final release.
4. Dispatch **Release** on the branch to build, qualify, tag, and publish the
   next candidate as a pre-release. `status` reports the step a dispatch would
   take when it runs from a checkout of the branch head, and `release`
   dispatches that step from such a checkout.

   ```sh
   scripts/katl-release status 2026.12.1
   scripts/katl-release release 2026.12.1
   ```

   `release` prints the run URL and follows the run until it finishes; the run
   also appears in
   [Release](https://github.com/katl-dev/katl/actions/workflows/release.yml).
   To retry a build that did not qualify, run
   `scripts/katl-release release 2026.12.1 --retry REASON`. Until
   [#863](https://github.com/katl-dev/katl/issues/863) loads the modules in
   the workflow, check each extension of the published candidate against its
   runtime (kernel release, bound runtime digest, and unresolved symbols)
   and record the result on the rc tag issue.
5. Once the candidate is releasable, dispatch **Release** on the branch again.
   It rebuilds the final version at the candidate's commit, and its publish
   job waits for approval in the `release` environment before it publishes the
   final release and its tag.
6. **Release Follow-up** opens a PR against `main` to set
   `scripts/production-upgrade-baseline.txt` to the published stable tag.
   This sets the source release for Production VM upgrades, release notes,
   and the journey gate. CI and the merge queue qualify the PR. The follow-up
   closes the milestone once main has the baseline and the release notes and
   every issue and PR in the milestone is closed or moved. Close or move any
   remaining `Tag` issues and admitted fixes as usual.

   ```sh
   gh workflow run release-follow-up.yml --ref main -f tag=v2026.12.1
   ```

   Dispatch the follow-up again if it failed or needs another check after
   milestone work moves. It checks the published release and the current
   state of main before writing. Closed milestones stay linked to their issues
   as the record of what each release held.

Guidance that you find after the cut belongs in `docs/releases/VERSION.md`,
not `next.md`, because the notes read the version file first. Make the change
on the release branch through a backport PR, which creates the file when the
cut found no guidance, and then cherry-pick that commit onto `main` through a
PR. Do not add it to `main`'s `next.md`, or the next release repeats it.

The nightly schedule of `release-artifacts.yml` builds and qualifies a
development version of `main`, and a manual dispatch with `version` builds and
qualifies that version of the dispatched ref. Neither publishes anything.

Every Release build repeats the VM regression suite for both flavours.
Production build and qualification always run, because the bytes embed the
version.

## Kernel releases

A kernel update that merges to `main` is released without a dispatch. The
**Kernel Release** workflow runs when a kernel lock changes on `main`, when
**Cut release** or **Release** completes, and hourly. Each run reads GitHub and
takes at most one step for each version, so a repeated or interrupted run is
safe. It works on up to two versions:

- The stable release, through its next patch. It cuts the patch branch from the
  stable release's tag with **Cut release**, proposes `main`'s kernel locks and
  the upgrade baseline pin of that tag in one PR, and dispatches **Release**
  for the candidate and then for the final. The patch takes nothing else from
  `main`.
- The newest release branch that has no published final, when one exists. It
  proposes the kernel locks to that branch. If the branch already has a
  candidate and only kernel updates landed since, it dispatches the next
  candidate. Promoting that candidate stays a release decision.

The gates are those of every release: `CI (release)` on the backport PR, the
[journey gate](#prepare-a-release) before a candidate, and qualification. A
kernel backport is not `user-facing`, so the journey gate stops a patch only
for an open `release-blocker` with `journey: gap`.

The final of a kernel patch is published without approval. The **Release** run
that built it asks for none. Kernel Release then dispatches **Release** on
`main`, whose **Publish kernel release** job runs in the `release-kernel`
environment, which only `main` can use. That job publishes only when GitHub
shows all of the following, and reads them with `main`'s code:

- The version is the next patch of the stable release.
- Kernel Release cut the branch and started the run that qualified the final,
  at the branch head.
- The branch differs from the stable release only in kernel locks, each byte
  for byte `main`'s, in the upgrade baseline pin of that release, and in the
  version that the cut records.
- That run passed the unit tests and both VM regressions, or the candidate
  did, and its final is recorded as qualified.

Every other final waits for approval in the `release` environment, including
one that a maintainer starts on a patch branch with
`scripts/katl-release release VERSION`.

A release branch whose `release.yml` predates the job still asks for approval
on a final that Kernel Release started. Nobody needs to answer it: Kernel
Release publishes from `main` and then cancels the request.

What it cannot finish it reports in one issue for each version, titled
`release: VERSION kernel release is blocked`, and it closes the issue once the
version needs nothing more. A run that cannot read the release state reports
`release: kernel release automation is failing`. The report names what to do:

- Approve or reject a final that is waiting in the `release` environment.
- Fix the cause of a **Publish kernel release** job that failed and re-run its
  failed jobs. To publish that final with approval instead, run
  `scripts/katl-release release VERSION`.
- Re-run a **Cut release** or **Release** run that failed before recording a
  result. Retry a build that did not qualify with a retry reason, as for any
  release.
- Fix a backport PR whose check fails or that does not merge. Closing one keeps
  those kernels out of the branch until it is reopened.
- Release the branch that holds the patch number. A branch that the workflow did
  not cut, or that holds anything but kernel updates, is left to whoever cut
  it, and the stable release cannot be patched until it is released.
- Cut the next candidate of a branch that holds other changes as well as the
  new kernels.
- Ship the kernels by hand when `main` builds another Fedora release than the
  release does, because **Kernel Updates** only updates `main`'s.

To stop automatic releases, disable the workflow.

## Publish a security advisory

After verifying final release publication, update the draft advisory. Put
references in the description because the advisory API has no `references`
field. Read the draft back and verify the patched versions, vulnerable range,
description, and references. Publish only after verification succeeds, in a
separate operation from the update.

[#778](https://github.com/katl-dev/katl/issues/778) tracks a command for this
procedure.

## Qualification and promotion

Both standard and LTS flavours must pass:

- Runtime, installer, extension closure, module composition, image integrity,
  and publication-bundle checks.
- The [VM regression suite](ci.md), including bootstrap, configuration,
  management, storage, and update/rollback journeys.
- Production-image installation and reboot through SSH and the release
  `katlctl`, with management and persisted boot health checked independently.
- Upgrade from the pinned stable release to the candidate and rollback to
  the source generation, preserving machine identity. These tests use the
  production images without a VM test agent.
- Loading of every module that each release extension ships, on the installed
  candidate runtime with that extension merged. The candidate's extension
  closure must hold exactly the extensions that the release recipes declare.
  Any load failure, such as an unknown symbol or an invalid module format,
  fails the candidate and names the module. The one exception is NVIDIA: the
  runner has no GPU, so `nvidia` stops with "No such device" after its symbols
  and format are checked, which proves that the root module fits its runtime.
  `nvidia_uvm`, `nvidia_modeset` and `nvidia_drm` stop because `nvidia` does
  not load, before their own symbols are resolved, so qualification does not
  prove that they fit. [#927](https://github.com/katl-dev/katl/issues/927)
  tracks checking their symbols offline during composition.

Each flavour is built by the reusable `production-build.yml` workflow. Its own
Production VM job (`qualification-standard`, `qualification-lts`) qualifies the
assembled bytes as soon as that build ends, while the other flavour and the
publication bundle are still building, and uploads the checksums it verified. Release validation
additionally requires those qualified checksums to equal the bundle's; only
`RELEASE_NOTES.md`, which the bundle renders, is exempt. Publication consumes
those artifacts without rebuilding.
Skipped, failed, or cancelled required VM tests prevent promotion. Release
publishes the extension OCI bytes and GitHub release assets of a qualified
build. Asset attestations must match the source commit and release branch
before GitHub release publication.

These VM gates do not establish NVIDIA hardware behavior or replace focused
hardware and workload qualification for changes that affect those paths.

## Inspect a release or diagnose qualification

A Release run's summary reports the version, source commit, and `SHA256SUMS`
digest of the bundle it qualified. To check a bundle downloaded from the run's
`katl-VERSION-x86_64-COMMITPREFIX` artifact, run:

```sh
scripts/katl-release verify --branch v2026.12.1-rc.1 "$COMMIT" _build/releases/2026.12.1-rc.1
```

Verification checks checksums and GitHub attestations. Review
`RELEASE_NOTES.md` and `SUPPORT.md` for the selected release.

When qualification fails, inspect the failed job's small VM evidence before
retrying. Guest disks are excluded from retained artifacts. Fix the defect and
dispatch **Release** again; a rebuilt candidate must qualify its own bytes. Do
not bypass **Release validation** or promote a different run's artifacts.

To run `TestReleaseLifecycle` locally against a downloaded bundle, first
compose each flavour's release extensions for its own install image into
`KATL_VMTEST_RELEASE_EXTENSIONS_DIR`. The command takes the install image and
a flavour directory that must not exist yet, and checks the image's extension
closure against the recipes in the checkout:

```sh
mkdir -p _build/release-extensions
nix develop -c go run ./cmd/katl-mkosi-artifacts compose-release-extensions \
  _build/releases/2026.12.1/katlos-install-2026.12.1-x86_64.squashfs \
  _build/release-extensions/standard
export KATL_VMTEST_RELEASE_EXTENSIONS_DIR="$PWD/_build/release-extensions"
```

Use the `katlos-lts-install-*.squashfs` image and an `lts` directory for the
LTS flavour, with `KATL_FLAVOUR=lts`. Composition mounts the extension images,
so it currently needs root or systemd-mountfsd;
[#926](https://github.com/katl-dev/katl/issues/926) tracks removing that need.
