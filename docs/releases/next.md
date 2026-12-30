## Node state and data volumes can be encrypted

`storage.state.encryption` in the ClusterConfig encrypts a node's `/var` with
LUKS2, unlocked at boot by the node's TPM 2.0 and, when the TPM cannot, by a
recovery key that `katlctl install apply` saves to `recovery-keys.yaml`. Back
that file up. Encryption is set only at install, so an existing node gets it by
being wiped and reinstalled. See
[Manage encrypted node state and data volumes](https://github.com/katl-dev/katl/blob/main/docs/operations/storage-encryption.md).

`encryption` on a data volume does the same for that volume, with its own
recovery key. It needs a `disk` selector and `wipe: true`, which erases the
disk, and can be added to an installed node with `katlctl cluster apply`. See
[Encrypt a data volume](https://github.com/katl-dev/katl/blob/main/docs/reference/cluster-config.md#encrypt-a-data-volume).
Every node that gets an encrypted volume needs this release: `katlctl` refuses
an older one and names the upgrade.

A node with anything encrypted cannot be installed from a compiled config
bundle. With an installer that carries no OS image, such as one started from the
system disk, pass the ClusterConfig to `katlctl install apply` and name the image
with `--katlos-image-url` and `--katlos-image-metadata`.

`katlctl install apply` refuses, before it touches the target disk, an image
that cannot unlock what the cluster configuration encrypts.

A node with encrypted state cannot be upgraded or rolled back to a release that
cannot unlock it. While a node has an encrypted data volume, an upgrade to such a
release is refused, and retained generations of such a release are kept but
cannot be booted: the boot menu and automatic fallback do not offer them,
`katlctl node generations select` refuses them, and `katlctl node generations
list` says why. `katlctl cluster apply --plan` names them before the volume is
added, and says when no generation of an earlier release will remain as a
fallback. They become bootable again once the configuration has no encrypted
volume. A release that cannot unlock the volume cannot read the newer
generations that declared it, so `katlctl node generations select` on that
release cannot choose them. To return from it, first select a generation of the
newer release that does not declare the volume, such as the one the upgrade
created or the one that removed it, and reboot. Then select the generation you
rolled back from and reboot again. You can also pick it in the boot menu at the
console.

## Upgrade and selection check the shared kubelet base

A node whose kubeadm configuration uses `sharedKubeletBase` can no longer be
upgraded to, or select a generation of, a release older than 2026.10.2, which
cannot render it. The installer already refused such a release.
