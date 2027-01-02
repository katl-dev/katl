# `katl-extension` command map

`katl-extension` is what the author of a system extension runs, on a
workstation or in a recipe repository's workflow. It creates, pins, builds,
checks and publishes extensions. Selecting an extension for a cluster and
inspecting a published bundle stay in
[`katlctl`](katlctl.md). Run `katl-extension COMMAND --help` for the exact
flags and examples in your installed release.

| Command | Purpose |
| --- | --- |
| `katl-extension new` | Create a recipe and unit skeleton. |
| `katl-extension pin` | Write the SHA-256 of each source into the recipe. |
| `katl-extension fetch` | Download everything that `build` and `test` need. |
| `katl-extension build` | Build a recipe version into a local OCI layout. |
| `katl-extension test` | Check a built extension against a KatlOS image. |
| `katl-extension publish` | Publish a built extension, or prebuilt sysext and confext images, as a bundle. |

## Install

Download the binary for your workstation and its `.sha256` file from one
[KatlOS release](https://github.com/katl-dev/katl/releases):
`katl-extension-<version>-linux-amd64` for Linux on x86-64, or
`katl-extension-<version>-darwin-arm64` for an Apple Silicon Mac. In the
download directory, check the bytes and that the Katl release workflow built
them, then install the binary. Replace `RELEASE_VERSION` with the version in the
file name. A release candidate such as `2027.1.0-rc.1` is built from the branch
of its final version, `refs/heads/release/2027.1.0`.

```sh
VERSION=RELEASE_VERSION
PLATFORM=linux-amd64
sha256sum --check "katl-extension-$VERSION-$PLATFORM.sha256"
gh attestation verify "katl-extension-$VERSION-$PLATFORM" \
  --repo katl-dev/katl \
  --signer-workflow katl-dev/katl/.github/workflows/release-artifacts.yml \
  --source-ref "refs/heads/release/${VERSION%-rc.*}"
mkdir -p "$HOME/.local/bin"
install -m 0755 "katl-extension-$VERSION-$PLATFORM" "$HOME/.local/bin/katl-extension"
export PATH="$HOME/.local/bin:$PATH"
katl-extension version
```

On macOS, use `shasum -a 256 --check` in place of `sha256sum --check`.

With Nix flakes, `nix profile add "github:katl-dev/katl/v$VERSION#katl-extension"`
builds the tool of a release instead. That build reports a Git commit rather
than the release version, so it has no published extension SDK of its own and
needs a workspace that names one, or `--sdk`.

## The workspace's SDK

The author commands start an extension SDK image, and the workspace says which.
`katl-extensions.yaml` at the workspace root names it by the KatlOS release or
candidate that published it, and its digest:

```yaml
apiVersion: extensions.katl.dev/v1alpha1
kind: Workspace
sdk: 2027.2.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
targets:
  oldest: v2027.2.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
  newest: v2027.4.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

`targets` names the KatlOS releases that the workspace's extensions are tested
against, the `oldest` that it supports and the `newest`. Each is a release or
candidate version with a leading `v`, and the digest is that of the release's
target facts asset, `katlos-target-facts-VERSION.json`.

`new` writes this file when the workspace has none, with the version and digest
of the SDK it ran, and never changes a file that exists. Commit it, so that two
authors and a workflow build the same bytes from one commit.

A `katl-extension` of any version runs the SDK that the file names. The digest
selects the image. `build` and `test` need the digest. `new` and `pin` look up a
version without one by its tag, and without the file, or without `sdk` in it,
run the SDK of `katl-extension`'s own release.

When the named SDK and `katl-extension` declare different contracts, the command
stops before any container starts and names the `katl-extension` version to
install.

`--sdk ghcr.io/katl-dev/katl/extension-sdk@sha256:DIGEST` runs another image for
one command, such as a development build of the SDK. It is never written to the
file, so `new --sdk` does not create one.

## Fetch the inputs

`fetch` downloads everything that `build` and `test` need, so that they make no
request:

```sh
katl-extension fetch
```

It pulls the workspace's SDK, downloads the facts of each target and downloads
the sources of every version of every recipe. `fetch NAME` limits the sources to
one extension. No KatlOS image is downloaded. Facts are kept only after they
match the runtime that the metadata of the same release's image names, for each
published flavour.

Where `katl-extensions.yaml` names a version without a digest, `fetch` writes the
digest beside it and changes nothing else. It creates the file when the
workspace has none. Commit the result. A later `fetch` refuses a target whose
facts no longer match the recorded digest, and an `sdk` digest that is not the
one its version's tag names. A release that publishes no target facts cannot be
named as a target.

`fetch --sdk REFERENCE` fetches with another SDK image and writes nothing into
the file.

`build` and `test` refuse a workspace whose `sdk` or target has no digest, or
that lacks the SDK image or a source, and name `katl-extension fetch`.

## Build a system extension

An extension author builds a bundle from a recipe and checks it against a KatlOS
image, without root. The commands start the [workspace's extension SDK](#the-workspaces-sdk), by its digest, with rootless podman or docker. The only code
of the extension that any of them runs is the build script of a recipe that has
one. `build` and `test` run every container without network. The container sees only the workspace and,
for `test`, the target image, read-only.

```sh
katl-extension new node-exporter
$EDITOR extensions/node-exporter/recipe.yaml
katl-extension pin node-exporter 1.0.0
katl-extension build node-exporter
katl-extension test node-exporter --target katlos-install-2026.11.9-x86_64.squashfs
```

`new` writes `extensions/NAME/recipe.yaml`, and under `rootfs/` a unit skeleton
and the command entry of the program that the recipe installs. The recipe's `versions:` list has one entry for each supported
version, each with a `revision` and its `sources`, a `url`, a `sha256` and an
optional `license`. `license` is an SPDX license expression of identifiers from
the [SPDX License List](https://spdx.org/licenses/) and its exceptions, such as
`Apache-2.0 OR MIT`. `LicenseRef-` and `DocumentRef-` references are refused.
`${version}` and `${arch}` are the only substitutions in a URL. Put a
`# renovate:` annotation on the line above an entry to let Renovate update it.
`install` entries copy a source file, or a member of a tar or gzip-compressed
tar source, into the image, and the files under `rootfs/usr` and `rootfs/opt`
join the sysext. The files under `rootfs/etc` become a confext.

An extension's files live under one private prefix, `/opt/katl/NAME`, and they
name each other by paths under it. Its configuration goes under `/etc/NAME`.
It offers everything else to the host through a named entry:

- A command is a relative symbolic link `/usr/bin/<command>` to an executable
  file under the prefix, which puts `<command>` on the search path.
- A CNI plugin is the same kind of link at `/usr/libexec/cni/<plugin>`.
- A unit file goes in `/usr/lib/systemd/system`. Its `Exec*=` settings name the
  extension's programs by their paths under the prefix, not by their command
  entries. It may name a unit that KatlOS protects, such as
  `containerd.service`, only in `After=`, `Before=`, `PartOf=` and `Requisite=`,
  and it writes unit names literally, without specifiers or quotes, in every
  other directive that refers to a unit. The extension selection decides which
  units are enabled: `[Install]` may hold `WantedBy=` of an unprotected unit,
  which a release may ignore, and no `Alias=`, `Also=`, `RequiredBy=` or
  `UpheldBy=`. A unit name cannot have `-` directly before its suffix or before `@`, and a socket,
  timer, path or automount unit cannot share the name of a protected service or
  mount. A service runs as root unless it sets `DynamicUser=yes`.
- A containerd runtime handler goes in the confext. The shim that containerd
  derives from its `runtime_type`, such as `containerd-shim-runsc-v1` for
  `io.containerd.runsc.v1`, is a command entry of the extension or a program
  that KatlOS provides. A `runtime_path`, if set, names an executable under the
  prefix.

An extension that takes over the job of a base service, as a time daemon takes
over from `systemd-timesyncd.service`, lists that service in the recipe:

```yaml
replacesUnits: [systemd-timesyncd.service]
```

Exactly one service of the extension must also set `Conflicts=` on it in
`[Unit]`, or `build` fails. While the extension is selected, Katl masks the base
service, so operator drop-ins still apply to it but do not configure the
extension. A node admits the selection only when its release lets an extension
replace that service, which today is `systemd-timesyncd.service` alone, when no
other selected extension replaces it, when the node configuration names that
service in
[`timeSync.provider`](cluster-config.md#time-sync-provider), and when it neither
enables the base service nor provides its unit file.

A time daemon takes over what `systemd-timesyncd` does before the clock is
synchronised. Keep the clock from starting far in the past after a reboot, for
example with a drift file and `chronyd -s`. A service that waits for
synchronisation should order itself `Before=time-sync.target`; nothing else
holds that target back once `systemd-timesyncd` is masked.

Inspection refuses a regular file at a command or plugin path, and any other
content outside the prefix. Bundled libraries go directly in
`/opt/katl/NAME/lib`. Software that expects to be installed in `/usr` is built
for the prefix instead, for example with `--prefix=/opt/katl/NAME`. A source
that is not an archive is made executable when it is installed under the
prefix's `bin`, `sbin` or `libexec`; an archive member keeps its mode.

An extension cannot yet ship udev rules, D-Bus policy or service files,
firmware, `sysctl.d` or `modules-load.d` fragments, or CDI specifications.
Inspection refuses them, so the build fails. Remove these files.

To compile from source, add `build` to the recipe and write the script it names:

```yaml
build:
  script: build.sh
  sources: [source]
```

`sh` runs the script in the unpacked tar or gzip-compressed tar source that
`sources` names, which every version must have. When the archive holds one
top-level directory, the script starts inside it. It installs under `$DESTDIR`,
and only the paths that an extension may hold are accepted. `$SOURCE_DIR` is the
unpacked source and
`SOURCE_DATE_EPOCH` is set to 0, so that a build that honours it is
reproducible. The SDK has `gcc`, `make`, binutils, `pkg-config`, `flex`,
`bison` and `m4`. Besides glibc, it has the GNU Readline and ncurses headers and
static libraries, for a program that needs line editing. Link them with
`-l:libreadline.a -l:libtinfo.a`, because their shared libraries are not part of
the ABI. Readline is GPL-3.0-or-later, so a program that links it is distributed
under those terms. No other library is available to the script.
The script has no network. Of the workspace it sees only `extensions/NAME`, read-only, the
version's fetched sources and `$DESTDIR`, so keep patches and helper files in
the extension's directory. Configure it for the
prefix, such as with `make DESTDIR="$DESTDIR" prefix=/opt/katl/NAME install`,
and link each command into `$DESTDIR/usr/bin` or `rootfs/usr/bin`. A program or
library that links dynamically needs one `$ORIGIN`-relative `RUNPATH` to
`/opt/katl/NAME/lib`, also when it needs only glibc; for a program in the
prefix's `bin`, link with `-Wl,--enable-new-dtags,-rpath,'$ORIGIN/../lib'`.
Link each bundled library against every library whose symbols it uses. A library
cannot use symbols of the program that loads it, even when that program exports
them.

`pin NAME VERSION` and `build NAME` read `extensions/NAME` under the current
directory, the workspace root, where `build` also keeps `_build`.

`pin` downloads the sources of that entry and writes their digests into the recipe in place, leaving every other byte, and
every other entry, as written. It keeps what it downloaded, so `build` needs no
`fetch` for that version. `--reset-revision` also sets the entry's
revision to 1, for a new upstream version. It never prompts, so a workflow can
run it.

`build NAME [VERSION]` takes the pinned sources that `pin` or `fetch` kept under
`_build`, runs the build script when the recipe has one, builds the
images with the SDK's `mkfs.erofs`, and writes an OCI layout to
`_build/extensions/NAME/VERSION-katl.REVISION`.

A `version` is up to three numeric parts and an optional prerelease, such as
`1.2.3` or `1.2.3-rc.1`, without a leading `v`.

The bundle records the SDK image that built it and a fingerprint of the inputs:
the recipe's content, the selected version entry and every other file under
`extensions/NAME`, with modes and link targets. Comments in `recipe.yaml`, other
version entries and the SDK do not change it. Any other change does, a README
included, and needs a new `revision` before it can be published.

The bundle declares the
requirements and claims that bundle inspection derives from those images, so
the recipe lists neither. The one claim a recipe states is `replacesUnits`,
which inspection checks against the images and never derives. The command states the version entry, the
architecture, the layout's path, the bundle's manifest digest and the SBOM's
digest and path, and names the `test` command that checks the extension against a
target, including its requirements, which `build` does not evaluate.

The SBOM is an SPDX 2.3 JSON document that the layout holds as an OCI referrer of
the bundle. It lists each source of the entry with its URL, SHA-256 and
`license`, or `NOASSERTION` for a source without one, and each file of the images
with its digests and the source it came from. It is written from the recipe and
the files that went into the images, and building unchanged inputs again writes
the same document.

Content that inspection refuses fails the build with inspection's message, which
names the offending path, and leaves any layout from an earlier build unchanged.
Some content can only be judged with a target's facts: a containerd drop-in,
which needs the target's CRI runtime plugin, and a unit that sets
`SupplementaryGroups=`, or `Group=` without `DynamicUser=yes`, which needs the
target's base groups. `build` takes these facts from the newest release in the
workspace's `targets:`, which [`fetch`](#fetch-the-inputs) downloads, inspects
the content against every flavour of that release and names each in its output.
Content that any of them refuses fails the build. The target does not change the
bundle's bytes. In a workspace without `targets:`, `build` inspects against the
base extension policy and refuses such content, naming the facts it needs.

`test NAME [VERSION] --target IMAGE` checks the layout that `build` wrote against
a KatlOS install or upgrade image file. Its static tier inspects the extension's
content against the facts the image carries and evaluates the extension's
requirements against them. The report names the extension, the target's release,
flavour and architecture, and the result of each tier. A failed static tier lists
its reasons, and a failed requirement names itself and what to change.
`--output json` writes the same report as JSON. The guest tier is reported as
`not run`, because there is no guest runner.

`test` exits non-zero when the static tier fails. It also exits non-zero, without
a report, when it cannot check the extension, for example before `build`, with
an image that carries no target facts, or with an image whose target facts are
newer than the SDK reads. For newer facts, use the `katl-extension` and extension SDK of
the image's KatlOS release. A release refuses the bundles that `build` writes
until one advertises the `katl-extension-1` ABI, so until then their
static tier fails.

## Publish a system extension

`publish NAME [VERSION]` pushes the layout that `build` wrote to a registry:

```sh
katl-extension publish node-exporter 1.0.0 --ref registry.example/extensions/node-exporter
```

It builds nothing and starts no container. The tag is `VERSION-katl.REVISION`,
and the command prints `REPOSITORY:TAG@sha256:DIGEST`, which is a
`systemExtensions[].bundle` value. `VERSION` may be omitted when the recipe
lists one version.

What the command does depends on the fingerprint of `extensions/NAME` that the
tag records:

| The tag | Result |
| --- | --- |
| does not exist | the built layout is published; `build` first when there is none or the directory changed since |
| records the same fingerprint | succeeds and changes nothing; no layout is needed |
| records another fingerprint, or none it can compare | refused: raise the entry's `revision` |

When the tag's bundle was built by another SDK image than your layout, the
command says so. The tag keeps its bundle; raise the revision to publish the
new build.

The bundle is pushed first, then its SBOM as a referrer, and the tag last, so a
tag never names an incomplete publication. Repeating a failed `publish`
completes it. A registry has no way to write a tag only when it is absent, so
do not publish the same tag from two places at once.

A repository holds one extension of one ABI: `publish` refuses a repository
that holds legacy bundles or bundles of another extension ABI. Under
`ghcr.io/katl-dev/`, it publishes only to `ghcr.io/katl-dev/extensions/*`,
apart from Katl's own publication test package.

`katlctl system-extension inspect REFERENCE` reads the published bundle and
prints the digest of each attached SBOM.

Registry credentials come from the Docker configuration, as `docker login` or
`podman login --compat-auth-file` writes it. The registry must serve HTTPS. For
a private certificate authority, set `SSL_CERT_FILE` to its certificate.

## Publish prebuilt images

Without `NAME`, `publish` packs sysext and confext images that were built
elsewhere into a bundle and pushes it to an OCI repository. It needs no SDK or container engine, and it never replaces a tag
that names other content. `--pack-only` checks the bundle without contacting a
registry.

```sh
katl-extension publish --ref registry.example/routing:v1 --name routing \
  --artifact-version v1 --payload-version v1 --architecture x86_64 \
  --runtime-interface katl-runtime-1 --sysext routing.raw \
  --created-at 2026-01-01T00:00:00Z
```
