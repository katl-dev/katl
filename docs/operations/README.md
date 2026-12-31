# Operate and recover KatlOS

Use these guides when KatlOS is installed or when an installation needs
attention. To set up a new lab from the release ISO, start with
[Build your first KatlOS cluster](../getting-started.md).

## Bring installed nodes into service

- [Access installed nodes](access.md) to check a fresh install, save the nodes
  in a context, and reach them through SSH, the console, and `katlctl`.
- [Secure the management API](management-auth.md) to choose mTLS or
  trusted-network access before installation and to keep, rotate, or recover mTLS secrets.
- [Bootstrap Kubernetes](bootstrap-kubernetes.md) when all the intended nodes
  are installed and reachable.
- [Preserve Kubernetes identity](kubernetes-identity.md) before bootstrap if
  you need to keep the cluster's trust keys across a rebuild.
- [Run Cilium on KatlOS](cilium.md) to connect workloads, starting with the
  host settings you need before installation.

## Change or maintain a running cluster

- [Apply cluster configuration](configure-nodes.md) to change supported host
  and kubeadm settings. Use the [configuration reference](../reference/cluster-config.md)
  when you need to look up a field.
- [Change cluster membership](change-cluster-nodes.md) to add, replace, or
  remove a node from a healthy cluster.
- [Prepare a node for maintenance](maintain-node.md) to protect workloads
  before a reboot or shutdown.
- [Maintain a node that uses Rook-Ceph](maintain-node.md#rook-ceph) to check
  storage teardown before taking it offline.
- [Upgrade a KatlOS host](upgrade-host.md) to change the host OS version.
- [Upgrade Kubernetes](upgrade-kubernetes.md) to change the Kubernetes version
  across the cluster.
- [Keep cluster versions current with Renovate](renovate.md) to receive pull
  requests for newer Kubernetes versions and extension bundles.
- [Back up etcd](back-up-etcd.md) to save etcd snapshots on your workstation.
- [Defragment stacked etcd](defragment-etcd.md) to reclaim unused database space.
- [Renew Kubernetes certificates](renew-certificates.md) before the kubeadm
  certificates expire.
- [Manage encrypted node state and data volumes](storage-encryption.md) to keep recovery keys,
  unlock a node at its console, and replace its unlock credentials.

## Diagnose and recover

- [Troubleshoot KatlOS](troubleshoot.md) to identify what failed and what you
  can safely retry.
- [Recover a node whose agent cannot start](recover-operation-journal.md) to
  repair an operation journal that a failed 2026.11.9 upgrade left forked.
- [Wipe and reinstall](wipe-reinstall.md) to reinstall before bootstrap or
  deliberately discard a whole cluster.
- [Understand generations](../concepts/generations.md) to see what a host
  rollback to a previous generation can restore.

## Keep the files you need for recovery

Keep these away from the nodes:

- `cluster.yaml`, its referenced files, and the release tag
- the kubeconfig
- any Kubernetes identity and management secrets
- `recovery-keys.yaml`, when a node's state or a data volume is
  [encrypted](storage-encryption.md)
- independent [etcd](back-up-etcd.md), workload, and data backups

A host rollback restores only a generation, so cluster state and data come back
from your backups; see
[rollback is not a backup](../concepts/generations.md#rollback-is-not-a-backup).

If an operation fails after it begins changing a node, keep its result and
check the node's recorded operation state before retrying. See
[operation semantics](../reference/katlctl.md#operation-semantics) for the
difference between an accepted operation, a completed operation, and a
generation that has passed boot health.
