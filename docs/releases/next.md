## Node state can be encrypted

`storage.state.encryption` in the ClusterConfig encrypts a node's `/var` with
LUKS2, unlocked at boot by the node's TPM 2.0 and, when the TPM cannot, by a
recovery key that `katlctl install apply` saves to `recovery-keys.yaml`. Back
that file up. Encryption is set only at install, so an existing node gets it by
being wiped and reinstalled. See
[Manage encrypted node state](https://github.com/katl-dev/katl/blob/main/docs/operations/storage-encryption.md).

Data volumes are not encrypted. A node with encrypted state cannot be installed
from a compiled config bundle, which includes the installer started from the
system disk, and cannot be upgraded or rolled back to a release that cannot
unlock it.
