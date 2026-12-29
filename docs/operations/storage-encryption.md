# Manage encrypted node state

A node with
[`storage.state.encryption`](../reference/cluster-config.md#state-encryption)
keeps `/var` in a LUKS2 volume with two unlock credentials: its TPM, which
unlocks it at every boot without input, and a recovery key that you hold.

## Keep the recovery key

`katlctl install apply` saves the key before it contacts the node:

```text
worker-1: recovery key for state saved to /home/me/lab/recovery-keys.yaml
          Back this file up. Without it, state cannot be read if the TPM or motherboard is replaced.
worker-1: state encrypted (LUKS2, TPM2 + recovery key)
```

`recovery-keys.yaml` is kept beside the cluster's management secrets file, or
beside `cluster.yaml` for a trusted-network cluster that names none. If you move
the management secrets, move this file with them. It holds the keys in clear
text with mode 0600; you can encrypt it with SOPS, and `katlctl` then writes it
encrypted for the same recipients. Keys are never removed from it, because a
drive you have already taken out may still need one.

With `--no-wait`, or if `katlctl` loses the installer before it reports, the key
is saved as `pending`. It works all the same.

## Check a node

```sh
katlctl node encryption status worker-1 --config ./cluster.yaml
```

This reports, for state and for each data volume, whether it is encrypted and
unlocked, and which kinds of credential are enrolled. It never shows a key.

## Unlock at the console

A node whose TPM cannot unlock state, for example after a firmware reset that
cleared the TPM, a motherboard replacement or a move of the drive to another
machine, waits for the key. It asks on the attached monitor and on the serial
console. The monitor shows `tty1`, with no need to switch virtual terminals:
the heading `KatlOS needs a recovery key`, what to do, and below that:

```text
Please enter passphrase for disk KATL_STATE (katl-state):
```

It is not reachable over the network until then. Print the saved keys on your
workstation:

```sh
katlctl node encryption recovery-key worker-1 --config ./cluster.yaml
```

Type one at the monitor or serial console. The characters show as `*`. If the
key is refused, the prompt appears again: try each of the other `active` and
`pending` keys. After the right key the node finishes booting and the monitor
changes to the status dashboard. Then make the node unlock by itself again:

```sh
katlctl node encryption enroll-tpm worker-1 --config ./cluster.yaml
```

## Replace the recovery key

```sh
katlctl node encryption rotate-recovery-key worker-1 --config ./cluster.yaml
```

The new key is saved before the node is asked to enrol it, and earlier keys no
longer open the volume. If the command is interrupted, run it again. You can
also run it after losing `recovery-keys.yaml`, as long as the node still boots,
because the TPM authorises the change.

A rotated key takes longer to unlock the volume at the console than the key the
node was installed with.

A trusted-network cluster sends recovery keys unencrypted over the management
network.

## Reinstall

An interrupted installation is retried by booting the installer and running the
same `katlctl install apply` again, which uses the saved key. A reinstall
erases the volume; if neither the TPM nor any saved key opens it, reinstalling
is the only way forward and the data is lost.

## Limits

Encryption protects only data written after it was enabled. It does not sanitise
an SSD that previously held plaintext and is not a verified media sanitisation
procedure. It does not protect against someone who has the whole machine. Data
volumes are not encrypted, and Ceph and other storage systems encrypt the disks
they own.
