Katl no longer builds BIRD, and published tags are unchanged.

## Kubernetes state survives a power loss after a join

Earlier releases could lose a node's Kubernetes files, such as
`/var/lib/kubelet/config.yaml` or `/etc/kubernetes/kubelet.conf`, when the
node lost power shortly after `katlctl cluster bootstrap` or
`katlctl node join` reported success. kubeadm and kubelet had written them,
but they had not reached the disk, while Katl's own record of the join had.

KatlOS now makes everything kubeadm, kubelet and etcdctl wrote to the state
partition durable before it records a completed step, reports success or
changes the boot target. Upgrade every node with the
[host upgrade procedure](https://github.com/katl-dev/katl/blob/main/docs/operations/upgrade-host.md);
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
republish the bundle, or select a v3 bundle.
