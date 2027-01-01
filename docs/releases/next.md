## Recover a node that cannot list its generations

On v2027.1.1 and earlier, a Kubernetes upgrade that fails while it prepares the
new generation, for example on a full disk, can leave that generation's
directory without all of its records. The node keeps running and `katlctl node
status` still reports it healthy, but `katlctl node generations list`, `node
upgrade`, `cluster apply` and `kubernetes upgrade` fail with an error that ends
like one of these:

```
open /var/lib/katl/generations/kubernetes-1-37-1-cp-1-1798807312/metadata.json: no such file or directory
open /var/lib/katl/generations/kubernetes-1-37-1-cp-1-1798807312/status.json: no such file or directory
```

The directory to recover is the part of that path between `generations/` and the
file name, here `kubernetes-1-37-1-cp-1-1798807312`.

A reboot does not clear it, and neither does upgrading KatlOS, because the
installed release refuses the upgrade. Move the directory out of the way first.
Check that no operation is still running on the node:

```sh
katlctl operations list --config cluster.yaml --node cp-1 --active
```

Then connect as root with an SSH key from `cluster.yaml`, set `id` to that
directory name, and move it:

```sh
ssh root@192.0.2.11
id=kubernetes-1-37-1-cp-1-1798807312
cd /var/lib/katl/generations
if [ -e "$id/status.json" ] || [ -e "$id/metadata.json" ]; then echo "$id is a generation: leave it"; else mv "$id" "/var/lib/katl/incomplete-$id"; fi
```

Never move or remove a directory that holds `status.json` or `metadata.json`.
Run `katlctl node generations list cp-1 --config cluster.yaml` again. If it
names another directory, check and move that one the same way. Once the list
succeeds, fix what stopped the Kubernetes upgrade and run it again, or upgrade
the node. You can then delete the `/var/lib/katl/incomplete-*` directories.

## Kubernetes upgrades prune old etcd recovery data

After a successful control-plane upgrade, Katl now keeps the two newest
kubeadm etcd backups under `/etc/kubernetes/tmp` and deletes older ones, so the
first upgrade on this release can remove several gigabytes of backups that
earlier upgrades left. Copy any you want to keep off the node before you upgrade
Kubernetes. Pre-upgrade snapshots are now saved in
`/var/lib/katl/etcd-snapshots` instead of inside the etcd data directory; update
anything that collects them from `/var/lib/etcd/katl-snapshots`. See
[what an upgrade keeps](https://github.com/katl-dev/katl/blob/main/docs/operations/back-up-etcd.md#what-an-upgrade-keeps).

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

## Recover a node whose agent stopped after a power loss

On v2027.1.1 or earlier, a node that loses power while it records a request can
come back with its management agent stopped, so that `katlctl` cannot upgrade
it. The agent log reports `read operation` followed by `no such file or
directory` or `has no valid journal events`. Nothing ran for that request. Move
the directory aside over SSH and reboot; the node keeps its state. Follow
[an operation directory without a journal](https://github.com/katl-dev/katl/blob/main/docs/operations/recover-operation-journal.md#operation-directory-without-a-journal).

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

`katl-extension` runs the extension SDK that the workspace's
`katl-extensions.yaml` names, whatever the tool's own version. A file with
`sdk: "1"`, which the extension template carried, names no SDK and is refused:
delete that line, or set it to a KatlOS release.
[Read how a workspace names its SDK](https://github.com/katl-dev/katl/blob/main/docs/reference/katl-extension.md#the-workspaces-sdk).

## Kubernetes is mounted, not merged

A node now mounts the Kubernetes image read-only instead of merging it into `/usr` with `systemd-sysext`. Published Kubernetes bundles and `cluster.yaml` do not change, and a node that returns to the previous release merges the same image again. A Kubernetes upgrade no longer refreshes the sysext merge, so it leaves other extensions in place.

What changes on a node:

- `kubeadm`, `kubelet`, `kubectl`, `crictl`, `ethtool` and `socat` in `/usr/bin` are links into `/run/katl/kubernetes`. A pod that mounts the host's `/usr/bin` cannot follow them; one that mounts a single program, such as `/usr/bin/kubectl`, or enters the host root gets the program.
- The other files of the socat package (`filan`, `procan`, `socat1` and the `socat-*.sh` scripts) and the `ethtool` shell completion are no longer on the host.
- `kubelet.service` and its kubeadm drop-in are in `/run/systemd/system`.
- `systemd-sysext status` no longer lists `katl-kubernetes`.
