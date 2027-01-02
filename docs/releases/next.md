## Time synchronisation is on by default

Every node now runs `systemd-timesyncd` without any configuration, including a
node you upgrade: it starts when the upgraded node boots. Earlier releases ran it
only when `hostConfiguration.enabledUnits` listed it, and you can keep or remove
that line. `katlctl node upgrade --plan` says
`will enable-and-start systemd unit systemd-timesyncd.service` for a node where
the upgrade starts it.

If your nodes keep time another way, such as with a time daemon that runs in
Kubernetes, add `systemd-timesyncd.service` to
[`hostConfiguration.maskedUnits`](https://github.com/katl-dev/katl/blob/main/docs/reference/cluster-config.md#masked-units)
and run `katlctl cluster apply` before you upgrade, so that two daemons never
adjust the same clock. Removing the unit from `enabledUnits` no longer stops it.

## Extensions selected by tag on older nodes

`katlctl cluster apply` sends each `bundle:` selection with the digest it
checked. A node on a release before v2026.11.9 stages that as a change to its
extensions, so the first apply of a selection written with a tag takes effect
after one reboot.

## Kubernetes bundle tags

New Kubernetes versions are published under build tags such as `v1.37.0-1`, with
no bare version tag such as `v1.37.0`. If you run v2027.1.1, select Kubernetes by
version with `spec.kubernetes.version` and do not write a bundle reference by
hand: a bare tag is not found for a new version.

## Extension authoring moved to `katl-extension`

`katlctl system-extension new`, `pin`, `build`, `test` and `publish` are
removed. Use `katl-extension new`, `pin`, `build`, `test` and `publish`, which
take the same arguments. `katlctl system-extension status`, `inspect` and
`validate` are unchanged. An operator's `katlctl` follows the cluster's release,
while a recipe repository pins its tool together with its SDK, and one program
cannot follow both.
[Install `katl-extension`](https://github.com/katl-dev/katl/blob/main/docs/reference/katl-extension.md#install)
from a KatlOS release, and change any script or workflow that calls the removed
commands. A `katlctl` up to v2027.1.1 that you already have keeps its commands.

A recipe source `url` with a user name, password, query string or fragment is
now refused, because the published SBOM records the URL. Use a URL that names
the file in its path and needs no credentials.

`katl-extension` runs the extension SDK that the workspace's
`katl-extensions.yaml` names, whatever the tool's own version. A file with
`sdk: "1"`, which the extension template carried, names no SDK and is refused:
delete that line, or set it to a KatlOS release.
[Read how a workspace names its SDK](https://github.com/katl-dev/katl/blob/main/docs/reference/katl-extension.md#the-workspaces-sdk).

`katl-extension build` and `test` make no request. Run `katl-extension fetch`
first, which downloads the SDK, the target facts and the sources, and writes the
missing digests into `katl-extensions.yaml`.
[Read about fetching the inputs](https://github.com/katl-dev/katl/blob/main/docs/reference/katl-extension.md#fetch-the-inputs).

## Kubernetes is mounted, not merged

A node now mounts the Kubernetes image read-only instead of merging it into `/usr` with `systemd-sysext`. Published Kubernetes bundles and `cluster.yaml` do not change, and a node that returns to the previous release merges the same image again. A Kubernetes upgrade no longer refreshes the sysext merge, so it leaves other extensions in place.

What changes on a node:

- `kubeadm`, `kubelet`, `kubectl`, `crictl`, `ethtool` and `socat` in `/usr/bin` are links into `/run/katl/kubernetes`. A pod that mounts the host's `/usr/bin` cannot follow them; one that mounts a single program, such as `/usr/bin/kubectl`, or enters the host root gets the program. A running pod keeps the program it started with across a Kubernetes upgrade, unless it mounts the host root with `mountPropagation: HostToContainer`, which sees the new version.
- The other files of the socat package (`filan`, `procan`, `socat1` and the `socat-*.sh` scripts) and the `ethtool` shell completion are no longer on the host.
- `kubelet.service` and its kubeadm drop-in are in `/run/systemd/system`.
- `systemd-sysext status` no longer lists `katl-kubernetes`.

## BIRD extension tags

Katl qualified the published `ghcr.io/katl-dev/katl/extensions/bird` tags
against this release's standard and LTS runtime roots: every program and
library in the extension resolves against the runtime. These OCI manifest
digests passed, and Katl claims continued operation for no others:

| Tag | Digest |
| --- | --- |
| `v3.4.0-katl.1` | `sha256:27defdbce1872d39f69b2582657b6db7c3c0441a27a9cb94288e28865d46f401` |
| `v3.4.0-katl.3` | `sha256:e6831445ecefdc82adb4d7215ca4c3b9b62db945c4d4d815753ea0abfaf234a4` |
| `v3.4.0-katl.4` | `sha256:04591ee6aec7083ef126e9b4bb5c4244e615190b0ade3d5ce32fbc8da7add7ba` |
| `v3.4.0-katl.5` | `sha256:5b9f0e9d64b17a495d3a65fb3ef587c1dacffac8b26242f1f15024a3da0471a4` |
| `v3.4.0-katl.6` | `sha256:f4520d4e8a39f48296b3ddbbb2cd40b5f402a6d12ab19d1781acd6300fe6d76d` |
| `v3.4.0-katl.7` | `sha256:8e458b8b530fe4ebb03ed3f147a118c9659a8bba2aab50804cb76262e36abb78` |
| `v3.4.0-katl.8` | `sha256:eabb84ba5abecde4004e5a1d4b8aab2958afc031a93c1d171dc2b80af38e4170` |
| `v3.4.0-katl.9` | `sha256:d8275987fc71a7faaf9e69e4c6795e9e1069cecae796de31a1d5955a7caaa32a` |

The `v3.3.1-katl.*` tags do not start on this release, because they need the
OpenSSL 3 library and the runtime does not ship it. If you select one,
move to a passing tag before you upgrade.

## Host upgrades check the node's extensions first

`katlctl node upgrade` now checks every selected system extension against the
image you are upgrading to, including the ones you pinned yourself, and stops
before it changes the inactive slot when one does not fit: its requirements, a
file it shares with Katl or another extension, or a confext that would override
Katl's configuration. Change or remove the extension, run
`katlctl cluster apply`, then upgrade again.

## An image added by hand stops containerd

Each boot now requires the merged system extensions and configuration extensions
to be exactly the ones the node's generation selects. An image you placed in
`/var/lib/extensions`, `/etc/extensions` or another systemd extension directory
on a node stops `containerd` at the first boot of the new release. The upgrade
then fails boot health and the node returns to the previous release. Remove such
images before you upgrade, or select the extension in `cluster.yaml`. See
[merged extensions differ from the generation](https://github.com/katl-dev/katl/blob/main/docs/operations/troubleshoot.md#merged-extensions-differ-from-the-generation).

## Name the time daemon that replaces timesyncd

To run a time daemon from a system extension, such as chrony, set
`timeSync.provider` to its service, for example `chronyd.service`, and select an
extension that declares it replaces `systemd-timesyncd.service`. Katl starts the
provider and masks `systemd-timesyncd.service`. Upgrade a node before you apply
the setting to it. If your nodes have `systemd-timesyncd.service` in
`hostConfiguration.maskedUnits` for an extension you already run, remove that
line in the same apply. See
[the time sync provider](https://github.com/katl-dev/katl/blob/main/docs/reference/cluster-config.md#time-sync-provider).
