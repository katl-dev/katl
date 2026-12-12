## Recover a node whose agent cannot start after an upgrade from 2026.11.8

A node upgraded from 2026.11.8 to 2026.11.9 can roll back to 2026.11.8 with an
agent that fails to start, because the failed trial boot left a duplicate entry
in an older operation's journal. The installer media of this release carries
`katlc operations repair-journal`, which repairs the journal offline; boot the
node from this release's installer media and follow
[Recover a node whose agent cannot start](https://github.com/katl-dev/katl/blob/main/docs/operations/recover-operation-journal.md).
This release also reads such journals and refuses to write past a damaged one,
so a node that runs it does not repeat the failure. Do not retry the upgrade to
2026.11.9 on a node you have not repaired, and upgrade to this release instead.

## Clear a spurious kubeadm configuration change on nodes upgraded earlier

A node whose Kubernetes was upgraded with an earlier release keeps the old
`kubernetesVersion` in its stored kubeadm input, so every `katlctl cluster
apply` plans a kubeadm configuration change that you did not make, and refuses
to combine it with a next-boot host change. Upgrades with this release store
the target version and do not have the problem. To clear it on a node that
was upgraded earlier, run one `katlctl cluster apply` with the configuration
unchanged and `spec.kubernetes.version` set to the version the cluster runs,
and let that apply finish before you stage host changes. The apply writes the
current input into a new generation and runs its Kubernetes steps from that
generation's input, not from the running boot's `/etc/katl/kubeadm`, so it
should complete without a reboot. If that apply fails, run `katlctl node
reboot` for the node and run the same `katlctl cluster apply` again. Later
applies plan only the changes you make, and an apply that follows a Kubernetes
upgrade before the next reboot does the same.

## Known limitations

On an 80x25 console, when the node and Kubernetes panes are tall and a boot
alert is shown, no journal lines fit under the Journal heading
([#1638](https://github.com/katl-dev/katl/issues/1638)). Run
`katlctl node status <node>` to see the full alert text.
