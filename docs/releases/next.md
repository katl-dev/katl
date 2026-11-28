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
