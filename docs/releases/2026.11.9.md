## Kubernetes state survives a power loss after a join

Earlier releases could lose a node's Kubernetes files, such as
`/var/lib/kubelet/config.yaml` or `/etc/kubernetes/kubelet.conf`, when the
node lost power shortly after `katlctl cluster bootstrap` or
`katlctl node join` reported success. kubeadm and kubelet had written them,
but they had not reached the disk, while Katl's own record of the join had.

KatlOS now makes everything kubeadm, kubelet and etcdctl wrote to the state
partition durable before it records a completed step, reports success or
changes the boot target. Upgrade every node with the
[host upgrade procedure](https://github.com/katl-dev/katl/blob/v2026.11.9/docs/operations/upgrade-host.md);
the guarantee applies to joins and changes made after the upgrade.

If the state disk reports a write error at one of these points, the
operation fails with `the state disk reported a write error; check the node's
kernel log and disk, then retry the same command`. Check the disk; a
bootstrap or join that failed this way after its kubeadm step was recorded
resumes when you retry the same command.

## Boot health waits for a missing management link

A boot outside a boot trial, such as the first boot after install, no longer
fails when a required management link is not online after 90 seconds. It
waits on the same boot and passes boot health once the link comes online;
`katlctl node status` reports `pending` with the link to connect. Units
ordered after `katl-boot-complete.target` start only once the wait ends.
`multi-user.target` no longer wants that target; `katl-boot-health.service`
pulls it in, so the system reaches `multi-user.target` while the boot waits.
`systemctl is-system-running` reports `starting` while the boot waits with
`multi-user.target` active.
Boot trials still fail and fall back after 90 seconds as before.

## Rename legacy confext images that sort after Katl's configuration layer

Katl now orders a legacy system extension bundle's confext image against its
generated configuration layer, `zzzz-katl-node`, with systemd's version
comparison instead of a byte-wise comparison. A legacy bundle whose confext
image name systemd orders after `zzzz-katl-node`, such as a name beginning
with a digit like `9tools`, is now refused when the configuration is planned,
because systemd would merge it above Katl's generated configuration. Rename
the confext image so it begins with a letter, for example `tools-conf`, and
republish the bundle.

A plain `katlctl node upgrade` keeps an already selected bundle with such a
confext image name. The upgrade succeeds without a warning and the image stays
merged above Katl's generated configuration. The next `katlctl cluster apply`
refuses the configuration, even though it is unchanged, and tells you to rename
the image. To clear this, change the selection in `cluster.yaml` to a
republished bundle whose confext image name begins with a letter, then apply it
and reboot each affected node:

```sh
katlctl cluster apply --config cluster.yaml
katlctl node reboot NODE --config cluster.yaml
```

Older generations keep the old image for rollback. The refusal message also
suggests a v3 bundle, but this release rejects v3 bundles because it does not
provide the extension ABI they require.

## Known limitations

When generation activation fails after boot health has already passed,
`katlctl node status` still reports `HEALTH OK`. The activation failure beside
it is the accurate state, and the node refuses changes as it does after a
failure during boot (#1450).

After an activation failure, `katlctl node generations select` also accepts an
earlier generation from before the node bootstrapped or joined Kubernetes, and
the node boots that generation without Kubernetes. On a cluster with a single
control plane, selecting such a generation on that control plane takes the
Kubernetes API down. Neither the activation failure diagnostic nor
`katlctl node generations list` says which generations predate bootstrap or join
(#1388). Selecting the generation that bootstrap or join created and rebooting
returns the node to Kubernetes once the cause of the failure has gone. See
[generation activation failed](https://github.com/katl-dev/katl/blob/v2026.11.9/docs/operations/troubleshoot.md#generation-activation-failed).
