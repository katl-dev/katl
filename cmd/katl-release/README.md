# katl-release

Use `scripts/katl-release` from the Katl checkout to run and follow a release,
inspect and download its GitHub Actions bundle, or verify release evidence.
The wrapper runs the checkout's Go source. Commands that consult
GitHub require an authenticated `gh` with access to `katl-dev/katl`.
The [release procedure](../../docs/development/releases.md) describes source
selection, qualification, and publication through GitHub Actions.

Run `scripts/katl-release --help` for command syntax.

### `check-checkout`

Run `scripts/katl-release check-checkout` at session start after
`git fetch origin`. The check uses the local `origin/main` ref. It warns on
standard error if that ref is missing or the checkout is behind. A stale
checkout warning gives the number of missing commits and reports differences
in `AGENTS.md`, `dev/agents`, and each tool's sources. The check exits
successfully when it prints a warning.

## Cut a release branch

### `cut`

```sh
scripts/katl-release cut 2026.12.1 main
```

Supply a complete final version such as `2026.12.1` and a revision reachable
from `main`. To patch the stable release, supply its next patch version and the
commit of its tag instead; that cut takes no work from `main`, so it leaves the
milestones and notes alone. The
command resolves the revision on GitHub, prints the commit, and checks for an
existing release branch and tags. If the branch already
points to the selected commit, the branch step is complete, even after the
version has been tagged.

For a new cut, the command dispatches **Cut release** on `main`, prints the
run URL, follows the job, and verifies the branch head before printing the
`release` command. If the run fails, the command reports the failed job and
the run URL.

After the branch exists, including on a repeat cut, the command rotates the
milestones, so the work tracked in the rolling `next-release` milestone
becomes the release's milestone:

1. If `v<version>` is closed, the command stops.
2. If `v<version>` does not exist, the command lists the open work of the one
   open `next-release` milestone and then renames it. Linked issues keep their
   milestone as history. If neither milestone exists, create `next-release` and
   rerun.
3. If no open `next-release` exists, the command creates one.
4. The command moves open issues and PRs of `v<version>` that lack the
   `release-blocker` label to `next-release`. Blockers and the notes pull
   request below stay. This covers the work listed before the rename and any
   listed after it.

Each step reads the current state first and prints one line per action. The
rename also writes a `Rotation: moving open work to next-release.` line to the
milestone description, and the finished rotation replaces it with
`Rotation: open work moved to next-release.` A repeat cut leaves work added
afterwards where it is, and resumes an unfinished rotation. If `v<version>` and
`next-release` both exist and the description has neither line, for example
because it was replaced, the command moves nothing and says which line to add.

GitHub can list too few items in a milestone for a while, such as just after a
rename. A step that reads a milestone's open work, here and in
`close-milestone` and `merge-milestone`, waits until the list matches the
milestone's own open item count. If they still disagree after two minutes, the
command fails and records nothing for that step; rerun it.

When the branch carries a notes commit, `cut` also opens a pull request of that
change to `main` from `release-notes/<version>` and enables auto-merge pinned to
its head, so the next release starts from an empty `next.md`. The pull request
joins `v<version>`, which therefore cannot close before `main` has the notes.
The command reads whether `main` has the notes from
`docs/releases/<version>.md` at its tip, so it opens no pull request when
`main` already has them and opens a new one when an earlier pull request was
closed without merging. After a failure, rerun the same `cut` command to
resume.

### `cut-branch`

The **Cut release** workflow builds `katl-release` from the checkout without
any restored cache and runs `katl-release cut-branch VERSION REVISION` with a
full commit SHA. It uses the same checks, creates the branch if needed, and
reads it back. It does not rotate milestones or open pull requests, because the
workflow token cannot. Use `cut` to start the workflow from a checkout.

When `docs/releases/next.md` holds guidance at the revision, the cut adds a
notes commit above it. That commit moves the guidance to
`docs/releases/<version>.md` and empties `next.md`, so the candidate and the
final build the same commit. The command refuses guidance beside an existing
`docs/releases/<version>.md` before any write. An existing branch counts as cut
only when the commits above the revision are the notes commit, if the revision
holds guidance, and then the version commit described below. Later commits may
follow them. The notes commit must hold the revision's guidance as
`docs/releases/<version>.md`.

After the notes commit, if any, the cut adds a commit that writes the version to
`scripts/release-version.txt`. The branch head is that commit, including for a
patch cut from the stable release's tag. `flake.nix` stamps the recorded version
into its builds, and `scripts/katl-release-artifacts` refuses to build a final or
candidate binary of any other version. `main` does not receive the file.

Once the final is tagged, CI refuses a change to the release branch that keeps
the file, because builds of that change would report the release. Delete the
file in the same change.

### `release-version`

```sh
scripts/katl-release release-version 2026.12.1-rc.1 < scripts/release-version.txt
```

Prints the release that the file records. Given a build's version, it refuses a
final or candidate of another release. Development versions pass.

### `journeys`

```sh
scripts/katl-release journeys 2026.12.1
```

Run this after pushing the release branch, with the final version. The
previous final release is the tag in `scripts/production-upgrade-baseline.txt`
at the release branch head (`scripts/katl-release-artifacts upgrade-baseline`
prints it). The command lists outstanding journey PRs in the release and open
gap fixes, and exits nonzero if work remains or GitHub cannot complete the
check.

## Release kernel updates

### `kernel-release`

The **Kernel Release** workflow runs `katl-release kernel-release` after a
kernel lock changes on `main`, after **Cut release** and **Release** runs, and
hourly. It needs the workflow token and the automation App token, so it does not
run from a checkout. See
[kernel releases](../../docs/development/releases.md#kernel-releases) for what
it does and what it reports.

## Retrieve a bundle

Releases before the **Release** workflow were built by tag pushes of
`release-artifacts.yml`, which no longer starts on a tag. `inspect` and
`download` also read those runs.

### `inspect`

```sh
scripts/katl-release inspect "$RUN_ID"
```

Set `RUN_ID` to the positive integer in the Actions run URL. The command
accepts a dispatched Release run on `release/VERSION` or a pushed KatlOS
tag run from `release-artifacts.yml`. It prints JSON with the run, attempt,
source commit, and bundle artifact metadata. For a Release run, the bundle
must be for that branch's final version or one of its release candidates.

If the bundle is unavailable, check the run URL and status. If multiple
bundles match, resolve the ambiguity before qualification. An expired bundle
requires a fresh build and fresh qualification.

### `download`

```sh
scripts/katl-release download "$RUN_ID" _build/releases/2026.12.0-rc.1
```

Use a destination that does not exist and create its parent directory first.
The command selects the same final artifact as `inspect`, downloads it,
verifies checksums and provenance, and prints the run and artifact JSON.
It verifies provenance against the source commit and release branch ref for
a Release run, or against the source commit and tag ref for a tag-push run.
You can download the final bundle while publication waits for approval.
The command checks the run attempt, commit, and artifact again after verification.
If a rerun replaced the candidate, or if the download was interrupted,
inspect the retained directory and download into a fresh directory before
qualifying the candidate.

## Verify release evidence

Set `BUNDLE` to the directory containing the final release files and
`SHA256SUMS`. For commands that take a commit, supply the full source SHA.

### `verify`

```sh
scripts/katl-release verify v2026.12.0-rc.1 "$QUALIFIED_SHA" "$BUNDLE"
scripts/katl-release verify --branch v2026.12.0-rc.1 "$QUALIFIED_SHA" "$BUNDLE"
```

Use `verify` on an existing bundle. It checks the files as `checksums`
does, then verifies provenance for every asset and `SHA256SUMS`. The
attestations must match `katl-dev/katl`, its release build workflow, and the
exact source commit. Use the default tag ref for bundles built by the legacy
tag workflow. Use `--branch` for bundles built by **Release**, which uses
the branch of the final version for both candidate and final builds. For
trusted-root fetch errors, check network access to
`tuf-repo-cdn.sigstore.dev` and `tuf-repo.github.com`. For per-file
attestation errors, check `gh attestation verify` and network access.

### `checksums`

```sh
scripts/katl-release checksums "$BUNDLE"
```

This local check requires a nonempty, flat bundle of regular files. It refuses
malformed checksum entries, unsafe or duplicate filenames, missing or
unlisted files, and digest mismatches. Recover the complete bundle from its
source if the files fail verification.

### `equivalent`

```sh
scripts/katl-release equivalent "$BUNDLE" \
  "standard=$STANDARD_SUMS" "lts=$LTS_SUMS"
```

Set `STANDARD_SUMS` and `LTS_SUMS` to the `SHA256SUMS` files from the
production VM qualification of each flavour. The command verifies the bundle
and requires matching qualified digests for all published files other than
the rendered `RELEASE_NOTES.md`. Both flavour entries are required. Unknown
or duplicate flavours, missing files, and mismatched or unqualified bytes
fail the check. Use the exact qualified artifacts, or qualify the changed
artifacts again.

### `regression`

```sh
scripts/katl-release regression 2026.12.0-rc.1 "$QUALIFIED_SHA"
```

The command checks CI evidence for the exact source commit. The **Fast
checks** job must succeed in a CI merge-queue run for a commit that landed on
`main`, or in a CI push or manual run on `release/<base-version>`, even if
another job failed that run. For example, `2026.12.0-rc.1` uses
`release/2026.12.0`. If Fast checks evidence is missing, pending, failed, or
unreadable, the command exits nonzero and prints recovery instructions to
stderr. A read that kept failing transiently asks for the Release to be
dispatched again. A read that would fail the same way again, such as a
refused or not-found listing, asks for CI to be dispatched on the release
branch, or for a `katl-release` defect to be reported if that does not help.

When Fast checks pass, the command prints one JSON object to stdout and names
the CI run that supplied Fast checks on stderr. Its `decision` is `skip` if
the merge-queue run's latest attempt succeeded and passed VM regression for
both flavours with the default Kubernetes payload. Then `vm_flavours` is `[]`
and `evidence` is the merge-queue run URL. If the VM evidence is missing,
incomplete, or unreadable, `decision` is `run`, `vm_flavours` is
`["standard","lts"]`, `evidence` is an empty string, and stderr says why no
VM evidence was taken. This command reports commit evidence from CI. The
Release workflow uses the selected published candidate's recorded job results
to cover commit gates for a same-commit final.

### `record`

```sh
scripts/katl-release record 2026.12.0-rc.1 qualified "$SHA256SUMS_DIGEST"
```

The Release workflow uses this command to write the
[release record](../../docs/internal/release-state-machine.md#records) of a
candidate or final version. The phase is `building`, `failed` or `qualified`;
only `qualified` takes the SHA-256 of the bundle's `SHA256SUMS` as 64
lowercase hexadecimal digits. The command reads the run attempt from
`GITHUB_SERVER_URL`, `GITHUB_REPOSITORY`, `GITHUB_RUN_ID` and
`GITHUB_RUN_ATTEMPT`, so it runs only in GitHub Actions, and it writes with
the workflow token, which needs `statuses: write`. A record is trusted only on
its run attempt's commit and from a run on the version's release branch, so
the command writes on `GITHUB_SHA` and refuses unless `GITHUB_REF` is
`refs/heads/release/<final version>` for the version given, such as
`refs/heads/release/2026.12.0` for `2026.12.0-rc.1`.

## Release state

The [release state machine](../../docs/internal/release-state-machine.md)
defines the release decisions. The commands share one decision, read from Git and
GitHub on every call; a read that fails stops the command without a
decision.

### `release`

```sh
scripts/katl-release release 2026.12.1
scripts/katl-release release 2026.12.1 --retry 'runner lost during Production VM (lts)'
```

Start from a checkout of the head of the published release branch and supply
its complete final version without the `v` prefix. The command prints the
decision and dispatches Release only if the state machine allows it. Supply
`--retry` with a reason when the decision calls for retrying a failed build.
After dispatch, the command prints the run URL and follows it through the
same steps as `wait`.

### `wait`

```sh
scripts/katl-release wait 2026.12.1
```

Follow the newest Release run for the version, including one that has already
completed. The command reports job progress and prints the approval URL when
a final run is waiting. It keeps following until the run ends. If the run
fails, the command exits with the failed jobs and run URL. After a successful
run, it checks the publication against the release record and reports the
published tag and digest, or that a new commit superseded the candidate.

### `status`

```sh
scripts/katl-release status 2026.12.1
```

Read-only. Prints the state of `release/2026.12.1`, the step a dispatch
without a retry reason would take or the refusal it would give, the
candidate's and final's records with their run attempts and digests, and a
pending approval with its URL. Statuses that look like records but fail the
trust rule are listed as warnings. On a repository without the Release
workflow it fails, saying so. Run it from a checkout of the release
branch's head, because the workflow decides with that branch's own
`katl-release`.

### `next`

```sh
scripts/katl-release next --ref "$GITHUB_REF" --dispatch "$GITHUB_SHA" --retry "$RETRY"
```

The Release workflow's decide job runs this and acts on its JSON output.
`--ref` and `--dispatch` default to `GITHUB_REF` and `GITHUB_SHA`, and the
run named by `GITHUB_RUN_ID` is not counted as an active run. It exits zero
for every decision, a refusal included.

## Check the release credential

After cutting `release/<version>` and before dispatching a candidate or final
release, run the credential check with the release branch as `--ref`.

```sh
gh workflow run release-credential.yml --ref release/2026.12.1
```

Approve the `release` deployment and confirm that the run succeeds. The run
summary reports that the App minted a token scoped to this repository with
Contents write permission and that the token read repository contents. Final
publication is the first step that exercises the App's final-tag ruleset bypass.

## Publish a qualified bundle

The Release workflow uses these commands after qualification. Submit release
work through the [Release workflow](../../docs/internal/release-state-machine.md#actions).

### `require-candidate`

```sh
scripts/katl-release require-candidate 2026.12.1-rc.1
```

The pre-release job proceeds only if the decided version is a release
candidate numbered 1 or higher.

### `confirm-final`

```sh
scripts/katl-release confirm-final 2026.12.1 "$QUALIFIED_SHA" "$SHA256SUMS_DIGEST"
```

After approval, the final **Publish** job checks that the state machine
still selects this version and commit and that the qualified digest belongs
to the current run attempt. The job also recalculates the candidate's
unit and VM regression coverage and checks that this attempt passed any
uncovered gates. If the branch moved or an extension reference
already exists, the command reports the state machine's refusal.

### `confirm-kernel-release`

```sh
scripts/katl-release confirm-kernel-release 2026.12.2 "$QUALIFIED_SHA"
```

The **Publish kernel release** job runs this from `main` before it publishes a
kernel patch without approval. It prints the qualified digest and the run that
built it, or why the release needs approval. See
[publishing a kernel release without approval](../../docs/internal/release-state-machine.md#publishing-a-kernel-release-without-approval).

### `draft`

```sh
scripts/katl-release draft 2026.12.1-rc.1 "$QUALIFIED_SHA" "$BUNDLE"
```

Verifies the bundle against the release branch, then creates a draft,
uploads the bundle and checks the uploaded asset digests. If a transient
failure interrupts drafting, the command starts over with a fresh draft of
the same tag. An already-published release with matching checksums completes
this step without a write.

### `publish`

```sh
scripts/katl-release publish 2026.12.1-rc.1 "$QUALIFIED_SHA" "$BUNDLE"
```

After pushing the qualified extensions, the workflow checks the draft's
asset digests and publishes it, creating the tag at the source commit if
needed. If the request fails, it checks whether GitHub published the release
and retries a transient failure only while the same verified draft remains.
It reads back the tag, release and checksum file. A candidate publishes as a
pre-release. If a timeout leaves the outcome unresolved, the error says to
rerun the same command, which reconciles from GitHub's current state.

An already-published matching release is verified without publishing again.
If GitHub published the release under a different ID than the draft, the
command confirms that release's tag, commit and checksum file before
removing any stale draft. On that path, and when a rerun finds the release
already published, it removes leftover drafts of the same tag. Each draft is
read again by ID first and deleted only while it is still a draft of that
tag.

### `candidate-artifacts`

```sh
scripts/katl-release candidate-artifacts 2026.12.1-rc.1 "$QUALIFIED_SHA" "$RUN_ID" "$RUN_ATTEMPT"
```

When resuming a pre-release, the workflow uses the recorded run and attempt
numbers to find the bundle and both flavours' extension inputs. This
command prints their artifact IDs as JSON. If the bundle has expired, push
a commit to the release branch to qualify the next candidate.

### `extension-bundles`

```sh
scripts/katl-release extension-bundles "$GITHUB_SHA"
```

Supply the full source commit SHA. The command prints JSON with a
`bundles` array containing the flavour and artifact name for each set of
extension publication inputs, and an `sdk` object with the artifact name
and registry repository of the extension SDK image. The `pattern` field
matches those names for the GitHub Actions download step.

### `push-extension-sdk`

```sh
scripts/katl-release push-extension-sdk VERSION COMMIT DIRECTORY
```

Push the extension SDK image of a release candidate or final version from
the OCI layout in DIRECTORY, which the release build uploaded and attested.
The command verifies the attestation of the layout's manifest against the
release workflow for the version's branch and COMMIT before it pushes
anything, pushes the image to the SDK repository under the tag VERSION, and
then verifies the pushed `oci://` reference. It refuses to move a tag that
names another image, and a repeated run reports the existing publication.

## Version grammar

These commands let scripts use the one owner of the
[calendar version](../../docs/internal/adrs/adr-009-katlos-calendar-versioning.md)
grammar instead of a pattern of their own.

### `version`

```sh
scripts/katl-release version 2026.12.1-rc.1
```

Fails, naming the problem, unless the argument is a canonical version
without the `v` prefix.

### `tag-name`

```sh
scripts/katl-release tag-name 2026.12.1-rc.1
```

Prints the Git tag for the parsed version, such as `v2026.12.1-rc.1`.

### `stable-tags`

```sh
scripts/katl-release stable-tags v2026.12.1 v2026.12.1-rc.1 nightly
```

Prints the arguments that are final release tags, in their order.

### `baseline-tag`

```sh
scripts/katl-release baseline-tag < scripts/production-upgrade-baseline.txt
scripts/katl-release baseline-tag scripts/production-nonreader-baseline.txt
```

Prints the final release tag that a pin names, or fails with the error
`journeys` reports for the same content. Without a file it reads the content
of `scripts/production-upgrade-baseline.txt` from stdin, so a script can pass
the pin at another revision; with one it reads that pin and names it in its
errors. `scripts/production-nonreader-baseline.txt` pins the release before
the first boot-move reader that production VM qualification upgrades from
directly. The pin is exactly
one line holding a final release tag, with an optional trailing newline.

### `bundle-name`

```sh
scripts/katl-release bundle-name 2026.12.1-rc.1 "$GITHUB_SHA"
```

Prints the name of the bundle artifact that a build of the version at that
full commit uploads, such as `katl-2026.12.1-rc.1-x86_64-0123456789ab`.

## State and logs

GitHub Actions holds the run logs, artifact metadata, and final bundle.
The tool writes inspection JSON to stdout and download and verification
progress to stderr. Downloaded files, including any partial download, stay
in the directory you supplied. Verification fetches the Sigstore trusted root
once into a temporary `katl-release-*` directory outside the bundle and removes
it when the check finishes. The GitHub workflow publishes after its
validation gates pass.

## Close and merge milestones

### `propose-upgrade-baseline`

**Release Follow-up** runs `scripts/katl-release propose-upgrade-baseline TAG`
with the automation App token after final publication. It opens or resumes the
version's baseline PR on `main`, where the standard automation promotion and
merge queue qualify it. An equal or newer pin requires no PR. To retry the
follow-up independently of publication, dispatch `release-follow-up.yml` on
`main` with the published tag.

### `close-milestone`

```sh
scripts/katl-release close-milestone 2026.12.1
```

Run this after the release is published. The command refuses while the
GitHub release for `v2026.12.1` is unpublished or while the milestone still
has open issues or PRs, which it lists, or while `main` lacks the
`docs/releases/<version>.md` that the release branch carries. Otherwise it
closes the milestone.
On a milestone that is already closed, it reports so and succeeds.
**Release Follow-up** passes `--if-ready` for publication and milestone item
events. That mode also waits for the production upgrade baseline to reach at
least the released version, and reports pending conditions without failing.

### `merge-milestone`

Use `merge-milestone` once the release team has confirmed that a version
will not ship. Pass one final version without the `v` prefix. Its open work
moves to the open `next-release` milestone. If the source milestone
description links a plan issue titled `plan: v<version> scope and priorities`,
that issue must be closed, and the command comments on it. Without a linked
plan, the command skips the plan checks and the comment. The command also
closes an open notes pull request of the version, with one comment. If `main`
already has `docs/releases/<version>.md`, it opens a pull request from
`release-notes-fold/<version>` with auto-merge that moves those notes back
into `next.md`, ahead of any guidance already there. A fold branch left on an
older tip of `main` is refused and must be deleted.

```sh
scripts/katl-release merge-milestone 2026.12.1
```

The preview lists the open issues and PRs to move, the plan issue to
comment on if there is one, and the milestone to close. A published final
release prevents the merge. A published candidate is compatible with
abandoning its final version. The command refuses, before any write, while
the plan issue is open; close it as not planned, then rerun.

```sh
scripts/katl-release merge-milestone --apply 2026.12.1
```

Apply requires GitHub write access to issues and pull requests. Each move
preserves labels, and closed work stays in the source milestone. With a plan
issue, the command comments once with a link to `next-release`. It then
closes the source. If a write fails, rerun the same command to finish.
[Release agent procedure](../../dev/agents/roles/release.md#merge-an-unshipped-milestone)
