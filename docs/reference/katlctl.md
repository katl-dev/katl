# `katlctl` command map

`katlctl` is the public workstation client for KatlOS installation and bounded
lifecycle operations. Use the binary from the same release as the KatlOS
artifacts. Run `katlctl COMMAND --help` for the exact flags and examples in your
installed release.

| Command group | Purpose |
| --- | --- |
| `katlctl config` | Create, validate, inspect, compare, and compile `ClusterConfig`. |
| `katlctl install` | Inspect a known installer, enable installer SSH, and submit configuration. |
| `katlctl cluster` | Inspect or apply selected nodes, bootstrap kubeadm, retrieve kubeconfig, inspect and snapshot etcd, and perform explicit cluster wipes. |
| `katlctl node` | Inspect status and logs, join, reboot, shut down, upgrade, or explicitly wipe one node, and manage the unlock credentials of its encrypted state. |
| `katlctl kubernetes` | Create, import, and inspect reusable Kubernetes identity; plan and execute supported Kubernetes upgrades. |
| `katlctl operations` | Inspect current and recent durable node operations. |
| `katlctl context` | Save, select, inspect, and delete workstation records of installed nodes. |
| `katlctl management` | Create, export, inspect, and recover durable cluster management secrets. |
| `katlctl system-extension` | Build, inspect, validate, publish, and query system extensions. |

## Input conventions

The normal cluster input is always `--config ./cluster.yaml`. Commands that
accept config also accept a configuration bundle (`.katlcfg`) through the same
flag. An optional saved `--context` can shorten repeated day-two commands, but
it is not a second desired-state source.

`--endpoint` overrides only the address used to contact one selected installer
or node. It does not change node identity or bypass the selected authentication
mode. An address-only connection without a selected context uses trusted-network
mode and cannot access an mTLS node.

`KATLCTL_NODE` supplies a default node. A positional `NODE` or explicit `--node`
overrides that default. Passing both positional `NODE` and `--node`, or passing
an empty node argument, is an error.

## Output conventions

Text output is designed for interactive use. Commands that expose `--output
json` provide the bounded automation surface. Progress is written separately
from the final result so scripts should consume the structured output rather
than parse human progress lines.

`system-extension status` shows extension summaries and unit failures by default.
A mounted extension also has a `mount` line naming the directory it is mounted at,
whose last element is the image digest.
Use `--verbose` to include artifact digests, payloads, files, and healthy units.
JSON output includes the full report regardless of `--verbose`. See
[System extension admissions](#system-extension-admissions) for what it reports
about each extension's provenance. `status NAME` takes the name from the `NAME`
column, or its last segment, such as `chrony`, when only one extension on the
node ends in it.

`node status` includes API proxy details when a configured cluster has a proxy
problem. Use `--verbose` to also show healthy proxy details and listener
addresses. JSON output always includes those details.

On a control plane, `node status` also shows the kubeadm certificate that
expires first, named as `kubeadm certs check-expiration` names it. The
candidates are the certificates that `kubeadm certs renew all` renews; CAs and
kubelet certificates are excluded. `cluster status` shows the certificate only
when it expires within 30 days or has expired, and both commands then point to
[Renew Kubernetes certificates](../operations/renew-certificates.md). JSON output always includes `kubernetes.certificateExpiry`
with `name`, `notAfter`, and a `state` of `ok`, `expiring`, or `expired`.

## Operator journey

Prefix each command below with `katlctl`.

| Task | Command |
| --- | --- |
| Prepare and check configuration | `config init ./cluster.yaml --installer 192.0.2.11`, then `config validate ./cluster.yaml` |
| Install each node | `install apply --config ./cluster.yaml --node cp-1` |
| Inspect an installer | `install status --config ./cluster.yaml --node cp-1` |
| Start Kubernetes | `cluster bootstrap --config ./cluster.yaml --init-node cp-1` |
| Add a node to the configuration | `config add-node ./cluster.yaml --installer 192.0.2.22` |
| Join another installed node | `node join worker-1 --config ./cluster.yaml` |
| Preview configuration changes | `cluster apply --config ./cluster.yaml --node cp-1 --plan` |
| Apply configuration | Repeat without `--plan` |
| Upgrade KatlOS | `node upgrade cp-1 --config ./cluster.yaml --version VERSION --plan`, then repeat without `--plan` |
| Switch kernel flavour | `node upgrade cp-1 --config ./cluster.yaml --version VERSION --flavour lts` (or `standard`) |
| Upgrade Kubernetes | Change the version in config, then `kubernetes upgrade --config ./cluster.yaml --plan` |
| Get Kubernetes access on another workstation | `cluster kubeconfig ./kubeconfig --config ./cluster.yaml` |
| Inspect health | `cluster status --config ./cluster.yaml` |
| Diagnose a node | `node logs cp-1 --config ./cluster.yaml -u kubelet` |
| Reprovision | `node wipe cp-1 --config ./cluster.yaml --plan`, then follow the reviewed wipe/reinstall journey |

Install commands use the selected node's `management.address` or the address
you pass with `--endpoint`. To inspect a waiting installer before creating a
configuration, run `katlctl install status --endpoint 192.0.2.11`.
Install commands talk to the installer on TCP 8080 by default. Once the node
boots its installed system, use node/cluster commands on TCP 9443. `install apply`
replaces the system disk; it is not a day-two apply. Bootstrap prepares
Kubernetes. Install your CNI and GitOps/workloads separately, or have bootstrap
apply them with repeatable `--manifest` files; `--pre-wait` conditions are
checked before those manifests are applied and `--wait` conditions afterwards.
Run `katlctl cluster bootstrap --help` for the condition syntax.

Commands using `--config` observe the current installation in memory. They do
not create or change a saved context. Only explicit context commands persist
that record. `context delete NAME` removes it without changing any node or
external secrets. Deleting the current selection never selects another cluster.

`install apply` without `--node` or `--endpoint` installs every configured
node in `cluster.yaml` order. It skips nodes whose installer is unreachable or
not waiting, logs them with `--verbose`, and exits with status 1 when no node
was waiting; see
[Install KatlOS](../installing.md#apply-the-configuration).

Installed-node commands accept `NODE` or `--node NAME`, not both. Selection is
optional when the configuration has one node. `cluster apply --node NAME` is
repeatable and defaults to all configured nodes. Bootstrap's `--init-node`
selects the initial control plane rather than limiting cluster membership.

Use `--plan` for bootstrap, apply, upgrade, and wipe previews. Apply plans
validate host configuration on selected nodes without accepting operations.
Kubernetes component readiness is checked during execution. A plan does not
reserve the observed state.

`cluster apply --plan` and `node apply --plan` list, for each node, every change
by group (host configuration, Kubernetes, extensions, other), with each path
marked added, changed or removed and how the change applies. Plans show names
and change kinds, never file contents or secret values. When a node would
refuse the plan because staged changes and Kubernetes configuration cannot
apply together, the plan still lists the changes, marks the conflicting ones,
and the error gives the commands that stage them separately. `--output json`
carries the same list.

`cluster apply --mode auto` applies safe live changes and stages changes needing
a reboot. `--mode live` refuses reboot-requiring changes; `--mode next-boot`
stages host changes. When any selected node stages host changes for the next
boot, apply skips its Kubernetes component phases and names the staged nodes;
reboot them with `node reboot`, then rerun the same apply to reconcile
Kubernetes configuration online. Apply never implicitly joins nodes or upgrades
Kubernetes. See [Apply cluster configuration](../operations/configure-nodes.md)
for the full workflow.

A changed `.netdev` unit takes effect when networkd next creates the device, so
auto mode stages it for the next boot and `--mode live` refuses it; see
[Virtual network devices](cluster-config.md#virtual-network-devices).

When `cluster.yaml` moves a worker to a new `management.address`, pass the
address it answers at now. `cluster apply --node NAME --endpoint CURRENT`
stages the move for the next boot, and
`node reboot NAME --config ./cluster.yaml --endpoint CURRENT` waits for the same
installation at either address. See
[Re-address a worker](../operations/change-cluster-nodes.md#re-address-a-worker).

Timeout flags use Go durations, such as `90s` or `15m`, and must be positive.
Bootstrap and apply default to a 30-minute overall deadline; wipe is capped at
25 minutes. Other commands describe their deadline or wait scope in `--help`.
Ctrl+C stops the workstation wait. Accepted node operations remain durable:
inspect `operations status --watch` and resume the original command where
supported instead of assuming nothing happened or immediately wiping the node.

## Build a system extension

An extension author builds a bundle from a recipe and checks it against a KatlOS
image, without root. The commands start the extension SDK image of this
katlctl's release, by its digest, with rootless podman or docker. The only code
of the extension that any of them runs is the build script of a recipe that has
one, in a container without network. The container sees only the workspace and,
for `test`, the target image, read-only. A katlctl and an SDK that declare different
contracts refuse to run together; install the katlctl release that matches. A
development build of katlctl has no published SDK: pass
`--sdk ghcr.io/katl-dev/katl/extension-sdk@sha256:DIGEST` on `new`, `pin`,
`build` and `test`.

```sh
katlctl system-extension new node-exporter
$EDITOR extensions/node-exporter/recipe.yaml
katlctl system-extension pin node-exporter 1.0.0
katlctl system-extension build node-exporter
katlctl system-extension test node-exporter --target katlos-install-2026.11.9-x86_64.squashfs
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
  entries.
- A containerd runtime handler goes in the confext. The shim that containerd
  derives from its `runtime_type`, such as `containerd-shim-runsc-v1` for
  `io.containerd.runsc.v1`, is a command entry of the extension or a program
  that KatlOS provides. A `runtime_path`, if set, names an executable under the
  prefix.

Inspection refuses a regular file at a command or plugin path, and any other
content outside the prefix. Bundled libraries go directly in
`/opt/katl/NAME/lib`. Software that expects to be installed in `/usr` is built
for the prefix instead, for example with `--prefix=/opt/katl/NAME`. A source
that is not an archive is made executable when it is installed under the
prefix's `bin`, `sbin` or `libexec`; an archive member keeps its mode.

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
reproducible. The SDK has `gcc`, `make`, binutils and `pkg-config`, and builds
against glibc only: a library that the SDK lacks is not available to the script.
The script has no network and cannot change the workspace. Configure it for the
prefix, such as with `make DESTDIR="$DESTDIR" prefix=/opt/katl/NAME install`,
and link each command into `$DESTDIR/usr/bin` or `rootfs/usr/bin`. A program or
library that links dynamically needs one `$ORIGIN`-relative `RUNPATH` to
`/opt/katl/NAME/lib`, also when it needs only glibc; for a program in the
prefix's `bin`, link with `-Wl,--enable-new-dtags,-rpath,'$ORIGIN/../lib'`.

`pin NAME VERSION` and `build NAME` read `extensions/NAME` under the current
directory, the workspace root, where `build` also keeps `_build`.

`pin` downloads the sources of that entry and writes their digests into the recipe in place, leaving every other byte, and
every other entry, as written. `--reset-revision` also sets the entry's
revision to 1, for a new upstream version. It never prompts, so a workflow can
run it.

`build NAME [VERSION]` fetches the pinned sources, runs the build script when
the recipe has one, builds the
images with the SDK's `mkfs.erofs`, and writes an OCI layout to
`_build/extensions/NAME/VERSION-katl.REVISION`. The bundle declares the
requirements and claims that bundle inspection derives from those images, so
the recipe lists neither. The command states the version entry, the
architecture, the layout's path, the bundle's manifest digest and the SBOM's
digest and path, and names the `test` command that checks the extension against a
target, which `build` does not do.

The SBOM is an SPDX 2.3 JSON document that the layout holds as an OCI referrer of
the bundle. It lists each source of the entry with its URL, SHA-256 and
`license`, or `NOASSERTION` for a source without one, and each file of the images
with its digests and the source it came from. It is written from the recipe and
the files that went into the images, and building unchanged inputs again writes
the same document.

Content that inspection refuses fails the build with inspection's message, which
names the offending path, and leaves any layout from an earlier build unchanged.
`build` inspects against the base extension policy and cannot yet take a target,
so it also refuses content that only a target's facts can judge: a containerd
drop-in, which needs the target's CRI runtime plugin, and a unit that sets
`SupplementaryGroups=`, or `Group=` without `DynamicUser=yes`, which needs the
target's base groups.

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
newer than the SDK reads. For newer facts, use the `katlctl` and extension SDK of
the image's KatlOS release. A release refuses the bundles that `build` writes
until one advertises the extension ABI `katl-extension-1`, so until then their
static tier fails.

## Publish a system extension

`publish` pushes the layout that `build` wrote to a registry:

```sh
katlctl system-extension publish node-exporter 1.0.0 --ref registry.example/extensions/node-exporter
```

It builds nothing and starts no container. The tag is `VERSION-katl.REVISION`,
and the command prints `REPOSITORY:TAG@sha256:DIGEST`, which is a
`systemExtensions[].bundle` value. Repeating it succeeds and changes nothing.
A tag that already names another digest is refused: raise the entry's
`revision` in the recipe and build again. `VERSION` may be omitted when the
recipe lists one version.

Registry credentials come from the Docker configuration, as `docker login` or
`podman login --compat-auth-file` writes it. The registry must serve HTTPS. For
a private certificate authority, set `SSL_CERT_FILE` to its certificate. The
SBOM stays in the layout; `publish` uploads the bundle alone.

## System extension admissions

`cluster apply`, `config render-node`, `node join` and `node upgrade --config
--apply-config` admit each `bundle:` selection of `ClusterConfig` YAML before
they send it: katlctl resolves the tag once, checks the attestations of that
digest and sends the node the digest it checked, as `REPO:TAG@DIGEST`. A node
that already runs that digest under the tag you wrote keeps the reference. An
`EXTENSIONS` table lists each node's repository, digest and verdict; a selection
with `release:` is shown as `release-owned`. An `unsigned` attestation whose
signer no policy source allows prints the `systemExtensionPolicy.sources` entry
that would accept it.

`config bundle` and `install apply` with `ClusterConfig` YAML check each
selection before they download the extension and list the same table. The config
bundle keeps the reference as you wrote it, with the content and the verdict of
the digest that was checked. `install apply` checks every node it may install
before it contacts an installer. An `invalid` verdict writes no bundle and
installs no node. `install apply --plan` stops after the table and contacts no
installer.

An `invalid` verdict stops the command before any node is changed. So does a
`--timeout` that expires during admission, which is not a verdict; rerun with a
longer one. A verdict that a node already holds is checked again from its
evidence and kept, so repeating an apply downloads no attestations. Only an
`unavailable` verdict is collected again.

A node whose release has no extension admission stores no verdict. The default
policy still applies to it and the output says `not recorded`; upgrade the node
to record it. Any other `systemExtensionPolicy` is refused for such a node.

The `ADMISSION` column of `system-extension status` gives the verdict that the
node's current generation records for each extension's bundle: `verified`,
`invalid`, `unavailable`, `unsigned`, or `inherited` for a selection that the
node carried from before admission records existed. Status verifies each record
again on the workstation from the evidence the node retained, and the
`admission` row under the extension gives the result: `re-verified on this
workstation`, `does not re-verify` with the reason, or, for an `inherited`
record, that it carries no evidence to verify. Only `verified` and `invalid` are
backed by evidence. `inherited`, `unsigned`, `unavailable` and `-` rest on what
the node reports, because a node that retains no evidence can report any of
them.

A `-` means status has no record for the extension, and its `admission` row says
why: the current generation records none, the record belongs to a staged bundle
that status reads only after the node boots that generation, or the staged
generation no longer selects the extension. When the node cannot supply readable
records at all, because its release predates them or the stored records are
damaged or newer than the node can read, an `Extension admissions:` note
explains that instead.

Re-verification uses the `systemExtensionPolicy` from `--config`; a saved context
does not supply it. Without `--config`, status assumes the default policy and
says so with an `Extension policy:` line whenever it verified a record, so a
record admitted under another policy does not re-verify. JSON output carries the
same facts in `admissions`, keyed by extension name with `verdict`, `reverified`
and `reason`, in `admissionNote` and in `defaultPolicyAssumed`.

Status exits successfully whatever the records say. A script that must act on
them passes `--fail-on-reverification-failure`, which prints the same report and
then exits non-zero if a record does not re-verify or an `Extension
admissions:` note says the records cannot be re-verified. An `inherited` record
and an extension without a record do not fail it, since neither holds evidence
to verify, so success does not mean that every extension is `verified`.

```sh
katlctl system-extension status --config ./cluster.yaml --node cp-1 \
  --fail-on-reverification-failure
```

## Cluster management secrets

New configurations default to `managementAuthentication: mtls`, and
`config init` creates the management secrets. A configuration with
`managementAuthentication: trusted-network` needs no management keys; the
`katlctl management identity` commands apply to `mtls`. See
[management authentication](../operations/management-auth.md) for choosing a
mode, the secrets file, SOPS encryption, rotation, and recovery.

| Command | Use |
| --- | --- |
| `config init` | Create `management-secrets.yaml` beside a new configuration and reference it in `spec.managementIdentity` |
| `management identity create --config CONFIG` | Create the secrets file for a hand-written new configuration |
| `management identity export --config CONFIG` | Migrate an existing cluster's original management authority from the legacy workstation store |
| `management identity rotate --config CONFIG --output NEW` | Replace an installed management authority through host-key-verified root SSH |
| `management identity recover --config CONFIG` | Replace an installed management authority through root SSH when the secrets are lost |
| `management identity path`, `inspect`, `import` | Legacy workstation-store recovery and inspection |

Keep the secrets file across reinstalls. A workstation context is only a
workstation record that `katlctl context save` can recreate from `cluster.yaml`.
Routine configuration bundle and install commands read the file and never
generate a missing management authority; there are no routine TLS flags. The
saved context contains only the operator client leaf and never exposes it
through `katlctl context show`.

The rotate output path must differ from the old secrets path; after a partial
failure, repeat the same command and output path. Use `--ssh-key` and
`--ssh-known-hosts` when the trusted root SSH identity and host keys are outside
your default SSH configuration.

The legacy recovery commands operate on workstation-store management identity
backups:

```sh
katlctl management identity path homelab
katlctl management identity inspect ./homelab.katlkey
katlctl management identity import ./homelab.katlkey
```

These backups use the same `.katlkey` extension as a Kubernetes identity file
but hold the management identity, not the kubeadm CA and signing keys. Import is
idempotent for the same identity and refuses to replace a different identity
for that cluster.

## Operation semantics

Mutating commands submit idempotent, durable node operations and normally wait
for a terminal result. A lost workstation connection does not cancel accepted
node-local work. Use `--no-wait` only when intentionally detaching, then inspect
the result with:

```sh
katlctl operations list --config ./cluster.yaml --node cp-1
katlctl operations status --config ./cluster.yaml --node cp-1 --watch
```

Supply an operation ID only when selecting a particular historical record.
Use `--diagnostics verbose` when the normal redacted status does not contain
enough recovery evidence.

Planning and dry-run flags do not authorize mutation. For node volumes,
[`wipe: true`](cluster-config.md#wipe-authorization) authorizes erasing
existing contents during provisioning, without an additional acknowledgement.
Replacing a generation-bound volume still requires the operation-specific
`--rebind-volume NODE/VOLUME` flag.

## Kubernetes identity

```sh
katlctl kubernetes identity create \
  --cluster-name homelab --output ./homelab-kubernetes-identity.katlkey
katlctl kubernetes identity inspect ./homelab-kubernetes-identity.katlkey
katlctl cluster bootstrap --config ./cluster.yaml \
  --identity ./homelab-kubernetes-identity.katlkey --init-node cp-1
```

The identity is a mode-`0600` operator secret, not a config field or publishable
install artifact. See [Preserve Kubernetes
identity](../operations/kubernetes-identity.md) for import, rebuild, security,
and backup semantics.

## Diagnostics and access

```sh
katlctl node logs cp-1 --config ./cluster.yaml --unit kubelet --follow
katlctl node logs cp-1 --config ./cluster.yaml --boot=-1 --lines 200
katlctl node logs cp-1 --config ./cluster.yaml --since '1 hour ago' -o json
katlctl cluster kubeconfig ./kubeconfig --config ./cluster.yaml
```

`node logs --output json` streams newline-delimited native journal objects.
Other JSON commands emit a final document. Progress goes to stderr. File-producing
commands use `--output` for a path where their help says so, such as `config bundle`.

Kubeconfig retrieval tries configured control planes, or uses `--node` when
specified. It defaults to the configured API endpoint; `--server` and optionally
`--tls-server-name` allow an alternate route. It does not assert that the endpoint
is reachable. Files are mode 0600; different existing content requires `--force`.
It neither merges into `~/.kube/config` nor switches a kubectl context. Command
output reports the path and endpoint, never credential contents.
Each control plane holds its own admin credentials, so retrieval skips a node
whose credentials have expired and reports the renewal guidance if no node has
valid ones. It warns when the credentials it writes expire within 30 days.

`cluster etcd members` shows allocated database space in **DB SIZE** and space
currently in use in **IN USE**. Compare these columns for each member to
estimate how much space defragmentation could reclaim. A dash marks an
unreported size.

`cluster etcd defrag [NODE]` reclaims unused database space on stacked etcd
members, one at a time. Pass `--config` to select the cluster, `--coordinator`
to select the control plane that coordinates the run, and `--timeout` to
override the 45-minute default. See [Defragment stacked etcd](../operations/defragment-etcd.md).

`cluster etcd snapshot` likewise tries configured control planes, or uses
`--node`, and downloads a verified snapshot to a new `--output` file with mode
0600; see [Back up etcd](../operations/back-up-etcd.md).

The management API must be reachable for logs and kubeconfig retrieval. Use SSH
or the physical/serial console for failed boot, network, or agent recovery.
`kubectl`, your CNI installer, and GitOps remain the interfaces for Kubernetes
workloads. `katlctl` does not provide an arbitrary remote shell, an automatic
fleet rollout scheduler, or a complete etcd backup/restore system.

The Nix flake package installs Bash, Fish, and Zsh completion scripts. For
other installations, generate a script with `katlctl completion bash`, `fish`,
`zsh`, or `powershell`, and install it using your shell's completion convention.

Bootstrap reads management and Kubernetes addresses from ClusterConfig. Set
`management.address` and, when distinct, `kubernetes.address` there so every
readiness and bootstrap phase uses consistent targets. The `--node-address`
override is a hidden flag, and bootstrap rejects it together with `--config`.
The older `node upgrade VERSION NODE` invocation remains accepted; use the
explicit `--version` form shown above for new scripts.

### Boot generation management

`katlctl node generations list`, `select`, and `remove` inspect and manage a
node's [generations](../concepts/generations.md). Selection changes the next
boot without rebooting immediately; `--one-shot` returns to the persistent
default on the following boot. See
[Boot generations and retention](../operations/configure-nodes.md#boot-generations-and-retention)
for the commands and
[`generationRetention`](cluster-config.md#generation-retention) for automatic
cleanup.
