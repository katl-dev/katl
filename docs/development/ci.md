# Continuous integration

**CI** is the required check for pull requests and the merge queue, and it also
runs fast checks on main. A short **Plan** job selects VM coverage from changed
paths and [driver qualification](driver-qualification.md) from the candidate's
input digests, so image builds and driver qualification start with the run
rather than after **Fast checks**. CI fails if any selected job fails, is
cancelled, or is skipped. CI expects unselected jobs to be skipped.

## Production images

Merge groups and pull requests into a `release/[0-9]*` series branch select both
Production flavours through `production-build.yml` and retain the assembled
artifacts, bundle metadata, and extension publication inputs for one day.
A merge group skips the Production build, Production VM, and bundle jobs when
every changed path is prose: `README.md`, `AGENTS.md`, or Markdown under
`docs/` other than `docs/support.md` and `docs/releases/`, which feed release
staging. Any other path requires both flavours. A prose-only merge group still resolves the production
identity and renders release notes so CI catches invalid commit trailers.

The build runs the production
checks (`check-runtime-root`, `check-runtime-boot-asset`, `check-installer-image`,
and the KatlOS image checks) with `KATL_VMTEST_IMAGE_SUPPORT=0` on production
bytes, in parallel with fast checks and VM regression. The **Production bundle**
job downloads each flavour's `katl-release-metadata-<flavour>-<sha>` artifact.
It runs `katl-release-artifacts combine-metadata` on the checksums, inventories,
and release notes to verify shared files, agree on a release version, and
derive the combined checksums. Production VM installs each flavour's assembled
bytes, reboots, upgrades from the previous stable release, and rolls back
through `TestReleaseLifecycle` with no test agent. On the installed candidate it
merges each release extension from the same bytes and loads every module it
ships. Without a GPU the other NVIDIA modules stop when `nvidia` does, so only
`nvidia` is proven to fit its runtime
([#927](https://github.com/katl-dev/katl/issues/927)). A second job in the same workflow
upgrades each flavour directly from the release pinned in
`scripts/production-nonreader-baseline.txt`, which predates boot-move records,
through `TestReleaseNonReaderUpgrade` and
`TestReleaseNonReaderUpgradeOldClient`, so the selection form that release
reads is proven with both the candidate and the old `katlctl`. Production VM
starts when the builds end and runs
alongside the VM regression lanes, which remain the longer path. CI requires all of
these jobs whenever the plan selects them. A change
that breaks a release check or the production lifecycle therefore fails before merge
rather than at tag time.
The assembled bytes remain available for one day as `katl-assembled-<flavour>-<sha>`.
The `vmtest` label on other pull requests selects regression VMs. Production
builds on pull requests are reserved for release series branches.

The build carries a development version above its upgrade source. Pull
requests, pushes and the merge queue all take the upgrade source from
`scripts/production-upgrade-baseline.txt` at the tested commit, as release runs
do; the release process updates the pin after publication. The notes renderer uses the earlier
upgrade baseline pinned at the tested commit when available. Otherwise it starts
at the highest published stable version below the build version, including
releases tagged on sibling branches.

## VM coverage

GitHub-hosted Ubuntu runners execute the existing libvirt suite with KVM. Each
selected kernel flavour builds immutable test inputs once and runs five lanes in
parallel, balanced by measured test duration. `cmd/katl-vmtest-plan` budgets the
planned duration of each lane's tests at 15 minutes. The two-node lane is allowed
about 18, because its single test does not fit in 15 while it includes the
power-cut journey ([#1089](https://github.com/katl-dev/katl/issues/1089)).

- **Readdress:** worker re-addressing, storage authority, and reinstallation on
  disks with an existing ESP or Katl installation.
- **Two-node:** two-node bootstrap, including power cuts during configuration
  apply and reboot.
- **Cluster:** three-node installation, external worker join, volume binding,
  moving a trusted-network node to mTLS management, and ISO/PXE boot.
- **Config:** configuration apply modes, link health and recovery, activation
  failure, and service security.
- **Lifecycle:** installation and local handoff, management rotation and
  identity recovery, and update/rollback.

VM suites run in the merge queue, on a pull request into a `release/[0-9]*` series
branch, and on any other pull request only while it carries the `vmtest` label.
Pushes to `release/[0-9]*` branches run fast checks. A pull request without
either runs fast checks, the `katlctl` Nix build and tests on x86-64 Linux and
Apple Silicon macOS, and any selected driver qualification.
Adding `vmtest` reruns the head commit's CI with the VM suites, cancelling a run
still in progress; other labels do not affect CI. Pull requests from forks
cannot be restarted this way, so push a commit instead. Add `vmtest` early in
the life of a branch. Pushes to main run driver qualification for any flavour
that still needs evidence for its committed inputs. The merge queue covers
general VM regression.

The required check names the base CI tested. A pull request into a release
series branch publishes `CI (release)`; every other event publishes `CI`, and the
release branch ruleset waits for `CI (release)`
([release rulesets](release-rulesets.md)). A rerun replays the original
event, so it keeps the name of the base it tested. After a pull request is
retargeted onto a release branch it therefore has no `CI (release)` result:
open release pull requests with `gh pr create --base release/...`, or rebase and
push after retargeting.

A member of a native stack is planned and checked against the stack's base, the
branch it will merge into, rather than the branch of the member below it.

A pull request run fails unless it tested the branch the pull request merges into
now: its checkout must be the test merge of the head into a commit of that
branch. A member above the bottom of a stack into `main` is exempt from the
checkout requirement, because its merge is made on the member below and the merge
queue retests the result. It also passes when its run tested its own base, the
branch of the member below: a member must be opened against that branch before
it can join a stack, and joining starts no run, so the first run of every upper
member names the branch below. That run tested the same merge a run made after
the join would, and it is planned as any run of a stack into `main`: the check is
named `CI`, and the changed range covers the member's own changes. Every other
mismatch fails, including a bottom member or a standalone pull request whose base
changed after the run, and an upper member whose run tested a branch that is
neither. For an upper member the failure advises rebasing onto the branch below,
because a rebase onto `main` would rewrite the member below. Above the bottom of
a stack into any other branch, release branches included, the run fails; open
each change directly against that branch.

Changing a pull request's base, adding it to a stack, removing it or changing the
stack's base starts no run and leaves the earlier result on the head; adding an
upper member to a stack into `main` needs no new run, as above. Otherwise rebase onto
the new base with `git rebase --force-rebase origin/<base>`, then push with
`git push --force-with-lease`. Closing and reopening can reuse the test merge
made on the earlier base, which the run then refuses.

Every selected test must emit a Go JSON pass event. Labelled pull requests into
main run the affected suites on both standard and LTS. Merge groups and release
series pull requests run the full hosted suite on both flavours. For a
documentation-only diff, both the flavour and scenario matrices are empty, and
CI expects the hosted VM job to report skipped. Scheduled and manually
dispatched VM runs, including the nightly candidate, run the full hosted suite.

The planner compares the event's tested base SHA with the checked-out merge
commit for a pull request or the group head for a merge group. It includes both
paths of a rename, so moving a file into documentation still accounts for the
removed input. Only explicitly mapped scenario fixtures can narrow the suite.
Shared image, harness, and packaging inputs take precedence over fixture and
documentation rules. The planner resolves Go build and test dependencies,
embedded files, and VM input symlink targets in both trees. A missing base,
an unmapped non-documentation path, or an inventory failure selects the full
suite.

The **Plan** summary records the suites and the selection reason. While
`selectAffectedMergeGroupVMs` in `cmd/katl-vmtest-plan/vm_selection.go` is
false, full merge-group runs also publish `vm-shadow` with the affected suites
and estimated runner-minutes saved. The estimate sums the measured durations
of omitted tests across both flavours.

Before enabling affected selection on merge groups, collect at least 20 full
merge-group runs targeting main over at least three days, each with published
`vm-shadow` output. Every VM suite failure must occur in a suite selected by
the shadow plan. If an omitted suite fails, fix the mapping and restart the
count.

Also collect shadow runs for representative changes to every narrow rule.
For each rule, seed a regression in its mapped input on a test branch and
confirm that a suite in the shadow plan catches it in the full run. Include
a group with changes to two different rules and confirm its shadow lists
both sets of suites. Record the run links, selected suites, failure evidence
and estimated savings in the change that enables the switch.

The weekly schedule and manual dispatch both force driver qualification for
both flavours.

Kubernetes producer changes select the newest supported Kubernetes candidate.
The shared image job verifies and stages that bundle, and the two-node lane
exercises it. The separate scheduled **Kubernetes Bundle Artifacts** workflow
owns discovery and publication, rather than repeating the PR image build.

Use **Hosted VM scenarios** to dispatch the complete suite for a source commit
and kernel flavour. The default runner is `ubuntu-24.04`.
`KATL_VMTEST_RUNNER` can select a supported hosted provider. Run output is deleted
on success; small diagnostic artifacts expire after three days. Every image
build runs the builder that `mkosi-builder.lock` pins, described under
[Builder image](#builder-image); build input identities still control artifact
and package-cache reuse.

## Builder image

The CI image jobs run the flake's mkosi on the host and take the Fedora
tools from the image built from `Containerfile.mkosi`. **Builder Image** publishes that image as
`ghcr.io/katl-dev/katl/mkosi-builder` and proposes its digest in
`mkosi-builder.lock`; CI and `scripts/mkosi` pull exactly that digest.
Builder Image is the only workflow that publishes this package; other
workflows, actions and scripts may read or pull it.
`scripts/mkosi-builder` owns the rule and the lock format.

The content tag is `fedora-RELEASE-HASH`, where `RELEASE` is the Fedora
release from `mkosi.conf` and `HASH` is the first 16 hex digits of the SHA-256
of `Containerfile.mkosi`. The builder is built with an empty context, so those
two values are its only inputs. The committed digest is current when the lock's
`tag` equals the checkout's content tag. A change to either input therefore
makes the lock stale until a new image is published. While the lock is stale,
`scripts/mkosi-builder tools-tree` builds `Containerfile.mkosi` locally with
Podman or Docker and unpacks that image, on a runner as on a development host,
so a changed Containerfile qualifies before its image is published. That
local build is the only use of a container runtime on the build path; the
images themselves are always built on the host.

`.github/actions/mkosi-builder` unpacks the tools tree for the pinned digest, in
place of pulling an image into a container runtime, and configures package
downloads. The build enters a user namespace with the runner's subordinate
UID and GID ranges through `scripts/mkosi-userns`. On GitHub-hosted Ubuntu, the
setup grants AppArmor `userns` permission to the flake's `unshare` binary.
The shared VM image job keeps the builder digest in its evidence.

On a push to `main` that leaves the lock stale, **Builder Image** builds and
pushes the content tag once, or reuses it when it already exists. The weekly
schedule and manual dispatch rebuild on the current Fedora packages and push
under a dated tag `fedora-RELEASE-HASH-YYYYMMDD`, leaving the content tag in
place; a second refresh on one day takes the next free `-2`, `-3` suffix, so no
tag is overwritten. That holds because the workflow's concurrency group runs
one publication at a time. Publication reads the registry through `skopeo`,
which reports the registry's error code: only `MANIFEST_UNKNOWN` or
`NAME_UNKNOWN` means a tag is missing, and any other error stops the run. GHCR
answers `MANIFEST_UNKNOWN` to the logged-in job for a package that does not
exist yet, so the first publication creates it. In both cases a changed digest
is proposed as an `automation/mkosi-builder-*` pull request, so the merge queue
tests the new builder with the code that runs it. Only the newest open
proposal stays open: the automation app's builder proposals are ordered by the
workflow run that described them, and each older one gets a comment naming the
newest, loses its branch and is closed. A rerun keeps its run's ID, so a rerun
of an old run closes its own proposal rather than a newer one. A change to
`Containerfile.mkosi` qualifies through a local build of the file, and the new pin
qualifies through the pinned image.

GitHub creates a new container package as private. After the first
publication, an organization owner must make the `katl/mkosi-builder` package
public in its package settings, so pull requests and local builds can pull it
without credentials. Until then, CI fails on the first proposal pull request,
because its jobs cannot pull the pin it introduces; that failure is the gate
that keeps an unreachable pin out of `main`. Local builds fall back to building
the image.

## Extension SDK image

Each release candidate and final release publishes the extension SDK image
that `katl-extension new`, `pin`, `fetch`, `build` and `test` run, as
`ghcr.io/katl-dev/katl/extension-sdk:VERSION`. `scripts/extension-sdk` builds
it from `Containerfile.extension-sdk` with podman: the Fedora release that the
file pins for the toolchain, `gcc`, `make`, binutils, `pkg-config`,
`erofs-utils`, the static `cmd/katl-extension-builder` and a copy of
`internal/glibcabi/x86-64.tsv` that the build checks against the repository
file's SHA-256. Before saving the image, it compiles and packs
`internal/extensionsdk/testdata/probe` without network, which fails when
inspection refuses what the toolchain produces. It writes an OCI layout and prints the manifest digest.

The `extension-sdk` job of **Katl Release Artifacts** builds the layout in
every run and, in a run the Release workflow calls, attests the manifest
digest with `actions/attest`; it publishes nothing. The artifact's name comes
from `katl-release extension-bundles`, whose `sdk` entry also names the
repository. The Release workflow's `publish-candidate` and `publish` jobs run
`katl-release push-extension-sdk` after their registry login and before
they publish the release, so each follows its own gate. The command verifies
the manifest's attestation against `release-artifacts.yml` on the version's
release branch before it pushes, pushes the image under the version tag
without ever moving an existing tag, and then verifies
`oci://ghcr.io/katl-dev/katl/extension-sdk@DIGEST`. A superseded candidate's
tag stays published.

GitHub creates a new container package as private. After the first
publication, an organization owner must make the `katl/extension-sdk` package
public in its package settings, so that `katlctl` and the build workflow can
resolve and pull it without credentials.

## Retries

Network-dependent steps retry through one owner per language. Go code uses
`internal/retry`. Shell scripts use `scripts/retry`, which runs each attempt
under a time limit, makes a bounded number of attempts with jittered
exponential backoff, announces each retry as a workflow warning and the final
failure, with its reason, as a workflow error, and reports a malformed attempt,
timeout, kill-after or backoff override as a usage error before the first
attempt. A caller that names a file to watch for stalls finds it on each
attempt as the previous one left it, so the command can resume it.
`.github/scripts/hosted-download`, `.github/scripts/hosted-apt-install`,
`scripts/mkosi-builder` and the `.github/actions/setup-tools` action, which
realises the flake's ci shell, call it. `hosted-apt-install` retries the index
update and the package download as separate, named phases under one
`KATL_APT_BUDGET_SECONDS` budget (default 420), which every calling step's
`timeout-minutes` must exceed. A killed download resumes from apt's partial
files.

The shell owner exists because those callers cannot rely on a Go module. When
a VM workflow tests an explicit source ref, it runs its scripts from a sparse
checkout of the workflow's own revision that holds only its actions and
scripts and none of the repository's Go packages, so a script there cannot
call `internal/retry`. That checkout must therefore include `scripts/`
wherever it runs a caller. The setup-tools action runs before the ci shell
provides Go, so it cannot call `internal/retry` either; its callers use full
checkouts.

### Artifact and release downloads

Every workflow downloads artifacts and release assets through
`.github/scripts/hosted-download`, never `actions/download-artifact` or a direct
`gh run download` or `gh release download`, so each download has a bounded
attempt, retries, is verified and fits its step's budget; `TestWorkflowBudgets`
enforces this. By name or pattern, each name selects its newest unexpired
artifact in the run, ties going to the higher ID, which is the rule
`actions/download-artifact` applies, so a re-run attempt downloads its own
artifacts rather than an earlier attempt's. A caller that must use a specific
earlier attempt's artifact, such as a resumed release candidate, passes the
artifact's ID with `--id`; the artifact must carry the expected name and
belong to the given run. An ID that does not exist, has expired or names
another artifact fails once, without retrying. A release download takes a
published release's assets; a draft release has no tag to find it by.

Each file, an artifact archive or a release asset, has its own retry sequence
and is selected once, so every attempt asks for the same ID, size and `sha256`
digest. A transfer aborts when, over the last
`KATL_DOWNLOAD_STALL_SECONDS` seconds (default 60), it received nothing, or
received so little that even a quarter more would not bring the rest of the file
within what is left of the budget. A transfer only just too slow is therefore
abandoned late in the budget, and one only just fast enough is left alone. The
next attempt requests only the bytes still missing on a new
connection, so a slow or broken link does not start the file over and one slow
connection does not use up the budget. The last attempt is aborted only when it
receives nothing. If a resume is
ended without receiving a byte, the next attempt asks for the whole file
instead. A complete file
is used only when it matches the digest GitHub reports for it. A mismatch
discards its bytes and fetches the file again, and a file for which GitHub
reports no `sha256` digest fails the call before any transfer starts. The
attempt log records the file's name, ID, expected size, and bytes transferred.
Up to five release assets transfer at once, artifacts one at a time, and the
destination receives files only after all of them are verified.

`KATL_DOWNLOAD_BUDGET_SECONDS` bounds selection, transfers, retries and
backoff across all files of one call (default 1170 seconds), with up to five
additional seconds to kill an unresponsive command. Each file has up to six
attempts within it.

The CI **Production bundle** job uses a 90-second download budget and a
20-second stall window for the two metadata artifacts. The release bundle
job uses the default budget and stall window when downloading both assembled
artifacts to stage the full publication bundle.

### Checkout

`actions/checkout` makes three attempts at a failed `git fetch`, waiting 10 to
20 seconds between them, but never times one out, and it runs before the
repository exists, so no repository action can wrap it. Every workflow that
checks out therefore sets `GIT_HTTP_LOW_SPEED_LIMIT=1` and
`GIT_HTTP_LOW_SPEED_TIME=15` in its workflow `env`: Git abandons an HTTP
request that moves less than one byte per second for 15 seconds, and checkout
retries it. A checkout step's budget must exceed 116 seconds, the allowance for
three such attempts, their waits and setup. A called workflow does not inherit
its caller's `env`, so each workflow sets these itself. A sparse checkout also
sets `filter: blob:limit=1g`, because the default blobless filter fetches file
contents during `git checkout`, which is not retried.

The bound does not cover a TCP connect or a TLS handshake that stalls: that
checkout ends at its step's timeout. Every checkout is therefore two steps. The
first has an `id` and `continue-on-error: true`, and the next, with
`id: ID-retry` and `if: steps.ID.outcome == 'failure'`, repeats it with the same
`with` and timeout. The job fails only when both do. A job's timeout budgets
both steps. After failed checkouts the repository may be absent, so a later step
that runs on failure and uses a repository file requires
`(steps.checkout.outcome == 'success' || steps.checkout-retry.outcome == 'success')`.

`ci.yml`, `hosted-vmtests.yml`, `kernel-qualification.yml`,
`production-build.yml` and `production-vmtests.yml` also write Git's curl
trace, without transferred data, to `/tmp/katl-git-curl-trace.log`. A job whose
checkout fails both times uploads it as a `checkout-git-trace-ID` artifact. The trace's
last connection lines show which phase stalled:

| Last trace lines | Stalled phase | Bounded |
| --- | --- | --- |
| `Trying ADDRESS...` only | TCP connect | no |
| `ALPN: curl offers` without `SSL connection using` | TLS handshake | no |
| `Send header:` request without `Recv header:` | HTTP response | yes, ending in `Operation too slow` |

Artifacts get no log masking. Git redacts the authorization and cookie headers
that it sends, but neither a secret embedded in a URL nor a response
header. The trace upload is therefore allowed only in a job with no write
permission, environment, app token or secret, and it directly follows the
job's leading checkouts so that the artifact holds only their Git calls. No
workflow may set `GIT_TRACE_REDACT`, and no step before the upload may use a
URL that embeds a secret. `TestCheckoutWorkflows` in `internal/scriptstest`
enforces the bound, the second attempt, the trace and its placement.

## Job budgets

`TestWorkflowBudgets` requires each job's timeout to exceed the sum of its
step budgets, and caps every job that a pull request or merge group runs at
100 minutes. A `failure()` step preceded only by checkouts, such as the trace
upload, runs only when a checkout failed and no later work does, so that sum
leaves it out. The job's timeout must instead also exceed the budgets of the
leading checkouts, that step and every later `always()` or `failure()` step.
Neither the test nor this document relates a step budget to its
observed runs. Drivers' steps sum to 99 minutes, so its build and DRBD steps
are sized to fit the cap: the build has 28 minutes, about 1.5 times its worst
observed run of 1108 s, and the DRBD step has 28 minutes, about 1.7 times its
worst of 974 s. Those 28 minutes cover four image builds and then the DRBD
test; in the five slowest observed runs the builds took up to 439 s and the
test, with its artifact index, up to 535 s. The test's 18-minute
`go test -timeout`, about twice that worst, therefore fires before the step's
budget even after the slowest builds: 7.3 + 18 = 25.3 of 28 minutes. #1079
tracks splitting the job if these budgets prove too tight.

## Nix setup

Every job that installs Nix does so through the
`.github/actions/install-nix` action, which owns CI's Nix configuration. It
writes that configuration into the job's `nix.conf`, so every later nix
command in the job inherits it: substitution only from `cache.nixos.org`, a
`connect-timeout` of 10 s and a `stalled-download-timeout` of 30 s. Nix's
default stall timeout of 300 s would let one stalled substitution consume most
of a job's budget; at 30 s Nix abandons the download and fails or retries it
within the command's own attempt, and any retry beyond that belongs to the
caller's `scripts/retry`. `TestWorkflowsInstallNixThroughOwner` in
`internal/scriptstest` fails when any other workflow or action uses
`cachix/install-nix-action` directly. Like any local action, it needs a full
checkout before the step that uses it.

## Build caches

Only runs on `refs/heads/main` save GitHub Actions caches, whatever the
event. Every other ref (pull requests, merge groups, release branches and other
branches) only restores, because no other ref can restore what those runs would
save. On a cache miss they rebuild the missing inputs.

[`.github/cache-policy.json`](../../.github/cache-policy.json) declares every
cache family: its key prefix, the jobs that save it, its size budget and how
many generations it keeps. `TestActionsCachesFollowPolicy` in
`internal/scriptstest` fails when a workflow or composite action uses a cache
the policy does not declare, keys a cache by commit, saves off `main`, or saves
a family from a job the policy does not name. The policy lists the existing
exceptions as known violations, and an exception that no longer occurs fails
the test, so the list only shrinks.

The image cache action runs its steps in the ci shell. A cache is never a
correctness gate: when the action cannot resolve the storage root, it warns on
the job and in its summary, skips the restore and the save, and lets the job
continue to a cold build.

The daily **CI health** workflow runs `katl-queue cache --apply` from `main`.
It deletes entries saved off `main`, entries matching no family, and keys
beyond a family's generation limit, writes usage per family to the job
summary, and fails when what remains exceeds a family's budget or the
policy's alert threshold. Run `katl-queue cache` locally to see the same
report without deleting anything.

### Host package archives

A hosted job that provisions libvirt and QEMU downloads about 28 MB from the
Ubuntu archive, and a slow mirror (84.6 kB/s took 5 minutes 29 seconds in the
#1286 merge group) outlasts any step budget that a retry can shorten. The
`hosted-apt-install` action, which every caller of
`.github/scripts/hosted-apt-install` uses, restores the downloaded `.deb`
archives from the `apt-archives` cache family and points apt at them. apt
checks each restored archive against the current index and downloads again
whatever is stale or damaged, so a stale or empty cache costs only the retried,
budgeted download. The index update still reaches the archive, because the
archives must match it.

An entry's key is the package set followed by a digest of the archives it
holds, which the action computes after the install, once apt has dropped the
archives the index no longer offers. No key is known before the install, so a
job restores the newest entry for its package set. When Ubuntu publishes an
update, or a runner image needs other dependencies, the archives and their
digest change, and the scheduled run's `images` job saves them under a new key.
Until then, a job downloads only the replaced archives. Keying the entry by the
package names and the runner image instead would leave every job after an
archive update downloading the updated packages, until the runner image
changed.

Alternatives considered: a prebuilt runner image holds the packages without a
download, which is the prepared ARC runner path and needs infrastructure that a
hosted job does not have. A different mirror is still a public network
dependency that can be just as slow.

## Kernel updates

**Kernel Updates** captures signature-verified RPM sets, retains the immutable
inputs, verifies anonymous retrieval, and opens a ready-for-review PR. CI
qualifies each changed kernel lock on the pull request and in the merge queue.
For the affected flavour, it builds both boot artifacts and every release
extension, verifies module composition, and exercises production DRBD upgrade,
replication, and removal. The merge queue also runs the regression lanes.

**Kernel Updates** calls **Merge Qualified Automation** after opening the PR. The
shared workflow enables native auto-merge for the captured revision when the
PR is App-authored, comes from the same repository, and changes only kernel
locks. Required checks must pass for GitHub to admit it to the merge queue.
The same workflow enables auto-merge after pull-request CI for builder and
upgrade-baseline proposals. These virtual machines do not qualify NVIDIA
hardware.

The shared workflow uses GitHub metadata and calls `gh` directly, so the job
that holds the promotion App token runs without a source checkout. Trusted
release tooling already running Go uses `automationpr.EnableAutoMerge` for the
same head-pinned GitHub operation.

Install an automation GitHub App on this repository with **Contents** and
**Pull requests** write access, and **Checks** and **Actions** read access. Set
the repository variable `KATL_AUTOMATION_CLIENT_ID` to its client ID and the
repository secret `KATL_AUTOMATION_PRIVATE_KEY` to its private key. Keep these
credentials in the trusted proposal and promotion jobs; PR test jobs use the
read-only built-in token. See [Creating a GitHub App](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/registering-a-github-app).

The optional `katl-vmtest` ARC pool is restricted to trusted main revisions by
workflow routing, which today means manual dispatches and the nightly candidate
on main. Before enabling it, enforce trusted workflow/ref admission
vsock CIDs share the host kernel. Qualify the deployed pool manually before
setting `KATL_VMTEST_MAIN_RUNNER=katl-vmtest`.

The VM jobs take their tools from the flake's ci shell, so a `katl-vmtest`
runner has two further requirements. It must be able to run
`cachix/install-nix-action`, which setup-tools runs through
`.github/actions/install-nix`. The ci shell's Bubblewrap must also pass the
nested user-namespace probe in `.github/scripts/hosted-hermetic-setup`
unaided: that script grants an AppArmor exception only on GitHub-hosted
runners, and fails on any other runner whose probe fails.

## Release promotion

**Katl Release Artifacts** runs on manual dispatch, nightly on main, and when
the **Release** workflow calls it; it publishes nothing. The nightly candidate
is a dispatch-equivalent run at the development version above the pinned
upgrade baseline, with its own concurrency group so it never queues behind or
cancels a dispatch or a called run. It retains its bundle, assembled
artifacts, bundle metadata, and extension publication inputs for 7 days. Other
release runs retain those artifacts for 30 days. A failed night
appears as a failed scheduled run.
Merged revisions are qualified by the merge queue without a second release-artifact build.
Release builds use the same notes renderer as CI. A candidate and its final
release share the same version boundary when the renderer selects the baseline.
Each flavour is built by the reusable `production-build.yml` workflow (inputs `flavour`,
`version`, `retention-days`), and its Production VM qualification starts
when that build ends. Releases run regression for both flavours and qualify each
flavour's assembled production bytes,
including installation, reboot, upgrade from the pinned baseline, and rollback
without a test agent. The release bundle job combines the assembled files with
`katl-release-artifacts combine`, which checks shared files, versions, and
components using the same rules as CI's metadata check. Release validation
checks that the publication bundle contains the same qualified bytes. See
[Release KatlOS](releases.md) for the promotion contract and failure handling.
