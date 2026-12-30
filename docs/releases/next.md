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
bundle, which includes the installer started from the system disk.

A node with encrypted state cannot be upgraded or rolled back to a release that
cannot unlock it. While a node has an encrypted data volume, an upgrade to such a
release is refused, and so is selecting a generation that declares the volume on
one. A generation recorded before the volume was added does not declare it, so
it can still be selected, and it leaves the disk unmounted and unchanged. On a
release that cannot unlock the volume, `katlctl node generations select` cannot
read the newer generations that declare it, so return by picking the generation
you rolled back from in the boot menu at the console.

## Rolling back no longer exposes data volumes to `wipe: true`

Katl now asks for `--rebind-volume NODE/VOLUME` before it erases storage that
holds any volume the node has bound, including one that the running generation
predates or that has been removed. Changing the filesystem of a bound partition
volume, or giving a removed volume's storage to another one, now needs it too.
A volume recorded only by a generation that was removed before this upgrade is
not known to Katl.

KatlOS 2026.12.1 and earlier check only the running generation. On such a
release, set `wipe: false` before applying a configuration after
`katlctl node generations select`, or an apply that declares a volume added
since the selected generation erases it without asking. The same holds after
rolling back from this release to one of them. Generations pruned or removed
while running one of those releases are not added to the history, so this
release can later erase a volume that only they recorded without asking.
