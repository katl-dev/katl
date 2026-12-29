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
bundle, which includes the installer started from the system disk, and cannot
be upgraded or rolled back to a release that cannot unlock it.
