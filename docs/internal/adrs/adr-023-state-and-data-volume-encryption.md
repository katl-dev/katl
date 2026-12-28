# ADR-023: LUKS2 encryption of node state and data volumes

Status: proposed.

Date: 2026-12-28.

This ADR specifies behaviour to implement. None of it is implemented yet, and it names no release: the feature ships when it is ready.

## Context

An operator must be able to dispose of or return a drive, including one too broken to erase, without exposing what KatlOS or its workloads wrote to it. The threat is offline access to a drive removed from its node. A stolen complete machine, trusted boot, attestation and a privileged process on the running node are out of scope.

`KATL_STATE`, mounted at `/var`, holds etcd, Kubernetes PKI, host credentials, generations and logs. The root slots and the ESP hold generic artifacts and boot metadata. The runtime root boots before `/var` is needed, so state can be unlocked in the booted system rather than in the initrd.

## Decision

Encryption is optional and per volume. Katl formats an encrypted volume as LUKS2 with a volume key unique to that volume, and enrols two unlock credentials at creation: this node's TPM2, for unattended boot, and a recovery key held by the operator. Unencrypted installs and volumes stay supported and unchanged.

`katlctl` generates the recovery key and saves it on the workstation before it sends it to a node. A node never creates a credential that only it has seen, so no interruption can leave an encrypted volume whose recovery key was lost in transit.

### Configuration

```yaml
spec:
  defaults:
    storage:
      state:
        encryption:
          type: luks2        # luks2 or none (default)
          unlock:
            tpm2: {}
  nodes:
    - name: worker-1
      storage:
        volumes:
          - name: data
            selector: {disk: {byID: /dev/disk/by-id/ata-KATL_WORKER_1_DATA}}
            filesystem: xfs
            wipe: true
            encryption:
              type: luks2
              unlock:
                tpm2: {}
```

`type` names the on-disk format and `unlock` the mechanisms, one key each. A later mechanism (`tang`) or TPM policy (`tpm2: {pin: ...}`) adds a key without changing the shape. `tpm2: {}` is required with `luks2`. The recovery key is always enrolled and is not configured.

`encryption` merges as one value, so `type: none` on a node overrides a default. Changing `storage.state.encryption` on an installed node is classified as wipe-reinstall. Changing a data volume's encryption requires `wipe: true`. In-place conversion and volume-key re-encryption are not supported.

Data-volume encryption requires a disk selector. A partition selector is refused, because `systemd-repart` cannot encrypt an existing partition in place and the images ship no `cryptsetup` command.

A bundle that uses encryption lists `storage-encryption-v1` in `requiredInstallerFeatures`, so an installer without support refuses it. A running node advertises the operation kind `storage-encryption/v1`, and `katlctl` refuses to submit encrypted volumes to a node that does not.

### TPM2 binding

The credential is sealed to the TPM's storage root key with no PCR policy, no PIN and no signed policy. OS upgrades, trial boots, rollback and firmware updates therefore keep access without re-enrolment. This matches the threat model: a drive without its TPM cannot be unlocked, but whoever holds the complete machine can boot it. PCR 7 or signed PCR 11 policies need Secure Boot orchestration and are a separate decision.

### Provisioning

Before the first destructive command the installer requires a recovery key for every encrypted volume and a working TPM2, proved by sealing and unsealing a random value. Otherwise it refuses:

```text
error: node worker-1 requests encrypted storage, but it has no usable TPM2 device. Enable the TPM
(often "fTPM" or "PTT") in firmware setup and boot the installer again, or set
storage.state.encryption.type to none. Nothing was changed on this node.
```

`systemd-repart` creates the partition with:

```text
Encrypt=key-file+tpm2
KeyFile=<recovery key, 0600 on installer tmpfs, no trailing newline>
EncryptKDF=minimal
Discard=yes
```

It runs with `--offline=no --tpm2-device=auto --tpm2-pcrs=`. Repart uses the recovery key as one keyslot and enrols the TPM as another. It writes the partition table last, so `KATL_STATE` never exists with only one credential. `EncryptKDF=minimal` suits a 256-bit random key. `Discard=yes` is explicit because Katl passes `--discard=no`, which would otherwise disable discards and make the enabled `fstrim.timer` ineffective; the cost is that an offline reader can see which blocks are unused.

`Encrypt=key-file` without a key file makes repart use an empty key. The definition renderer returns an error rather than emit that combination.

Before mounting, the installer attaches the volume with the recovery key, detaches it, and attaches it through the TPM. Both credentials are proved before any state is written. Any failure fails the install; there is no fallback to a plaintext volume.

### Recovery key

The key is 256 random bits in the systemd recovery-key format (eight groups of eight modhex characters), one per volume. Separate keys let a volume be added without the operator presenting an existing key.

`katlctl` stores keys in `recovery-keys.yaml` beside the cluster's management identity, using the same rules: 0600, fsynced, never overwritten blindly, group and other access refused, SOPS accepted. Each entry records cluster, node, volume, LUKS UUID once known, creation time and `pending`, `active` or `superseded`. Superseded keys are kept, because a drive already removed may still need one.

```text
$ katlctl install apply --config cluster.yaml
worker-1: recovery key for state saved to ./recovery-keys.yaml
          Back this file up. Without it, state cannot be read if the TPM or motherboard is replaced.
worker-1: state encrypted (LUKS2, TPM2 + recovery key)
```

Saving the file and telling the operator to back it up is enough for the install to proceed, because the key is on the workstation before the node is touched. `katlctl` asks for no confirmation and takes no acknowledgement flag.

The key travels in its own request, `POST /v1/recovery-keys`, accepted only while the installer waits for configuration and held in memory. It is never part of ClusterConfig, the bundle, the install manifest, status, a generation or an operation record. The installer API is plain HTTP on the trusted installer network and already carries the node's management private key, so exposure does not grow in kind.

Unattended installs, from a seed device, URL or kernel command line, have no workstation to hold the key. They refuse encryption and name `katlctl install apply`.

An interrupted install is retried by booting the installer and rerunning the same command. `katlctl` reuses the node's `pending` key, and the disk is wiped and recreated.

### Unlock at boot

`katl-system-disk-generator` stays the owner of `/var`. After resolving the state partition it reads that partition's header. If it is LUKS2, the generator writes a crypttab in its output directory, runs `systemd-cryptsetup-generator` with `SYSTEMD_CRYPTTAB` pointing at it, and sets `What=/dev/mapper/katl-state`:

```text
katl-state /dev/disk/by-diskseq/N-partM - luks,tpm2-device=auto,tries=0
```

The order is then native: device, `systemd-cryptsetup@katl\x2dstate.service`, `var.mount`, `katl-generation-activate.service`. Every input comes from the disk and the immutable root; nothing is read from `/var`, the boot entry or the ESP. The header is the only record that state is encrypted, so no second record can disagree with it.

If the TPM cannot unseal, the node waits at its console for the recovery key, without a limit on attempts. It does not enter emergency mode, format anything or continue without `/var`. The node is not reachable over the network at this point.

### Data volumes

The generation's confext carries `/etc/katl/volumes.crypttab`. The generator passes its lines to the same `systemd-cryptsetup-generator` run after the confext is active, with `noauto,nofail,headless=true`. `/etc/crypttab` stays the operator's.

`katlc volumes check` resolves the binding before anything is unlocked. The binding schema is unchanged: the recorded filesystem UUID is the partition's superblock UUID, which for an encrypted volume is the LUKS UUID. A volume that stays locked is reported and does not fail the generation, like any other refused volume.

| Requested | Found | `wipe: false` result |
| --- | --- | --- |
| luks2 | LUKS2, unlocks, filesystem matches | preserved |
| luks2 | LUKS2, does not unlock | refused as locked; names `enroll-tpm` |
| luks2 | plaintext filesystem | refused; needs `wipe: true` |
| none | LUKS | refused as encrypted; needs `encryption` or `wipe: true` |
| any | LUKS1 or another container | refused as unsupported |
| any | nothing | refused as uninitialised; needs `wipe: true` |

A failed unlock is never treated as an empty device.

### Enrolment changes

Enrolment lives in the LUKS header, outside generations. Apply, rollback and upgrade never change it.

```text
katlctl node encryption status NODE
katlctl node encryption recovery-key NODE [--volume NAME]      print the saved key
katlctl node encryption enroll-tpm NODE                        replace the TPM credential
katlctl node encryption rotate-recovery-key NODE [--volume NAME]
```

Each change adds and proves the new credential before removing the old one. Rerunning after an interruption converges. Removing the last TPM or the last recovery credential is not offered.

`enroll-tpm` unlocks with the saved recovery key, runs `systemd-cryptenroll --tpm2-device=auto --tpm2-pcrs= --wipe-slot=tpm2` on state and every encrypted volume, and starts volumes that were locked. `rotate-recovery-key` saves the new key as `pending` before contacting the node.

The requests are synchronous management RPCs under the host configuration lock. They create no operation record. The journal and responses name the node, volume and slot type only. As ADR-021 states for secret files, `trusted-network` mode sends them unencrypted over the management LAN, and `katlctl` says so.

The `io.systemd.CryptEnroll` Varlink API lists slots as structured data, and Katl uses it for that. It cannot enrol a TPM2, so enrolment uses the command.

### Status

`NodeStatus` reports, for state and each volume: requested type, actual type, `unlocked`, `locked`, `missing`, `unsupported` or `uninitialised`, enrolled credential types, and LUKS UUID. Actual encryption is read from the device-mapper table and header, never from configuration. A difference between requested and actual makes the node unhealthy.

### Upgrade and rollback

Every generation unlocks the same header. A runtime older than the first release with this feature cannot mount encrypted state, so host upgrade and generation selection refuse it on a node whose state is encrypted.

systemd guarantees that newer releases read older enrolments but not the reverse. A TPM credential enrolled under a newer release may therefore be unreadable after rollback; the recovery key remains valid. A systemd update that changes the TPM2 token format must pass the enrol, roll back and boot VM test before it ships.

## Failure and recovery

| Event | Result | Operator action |
| --- | --- | --- |
| TPM missing or cleared, motherboard replaced, drive moved | Waits at console | Enter the recovery key, then `enroll-tpm` |
| Wrong recovery key | Asks again | `node encryption recovery-key NODE` on the workstation |
| Recovery key and TPM both lost | Data is unrecoverable | Reinstall |
| Install interrupted | Partial disk, no usable state | Rerun the install |
| Enrolment interrupted | Old, new or both credentials work | Rerun the command |
| Damaged LUKS header | Boot stops; nothing is formatted | Reinstall and restore from backup |

## Limits to document

Encryption protects only data written after it was enabled. It does not sanitise an SSD that previously held plaintext, and it is not a verified media sanitisation procedure. Ceph and other storage systems encrypt the disks they own.

## Rejected alternatives

- **The node generates the recovery key and returns it.** `systemd-cryptenroll --recovery-key` prints it once. The key would exist only on the installer until delivered, so the install would need a pause and an acknowledgement endpoint, and a lost reply would lose the key.
- **An encryption flag on the kernel command line.** It would be a second record of what the header states.
- **Unlock in the initrd.** The root is unencrypted; nothing before switch-root needs `/var`.
- **Data-volume keys stored on encrypted state.** Unsafe when state is plaintext, and it creates a second unlock mechanism.
- **A Katl-owned `/etc/crypttab`.** It would take over a file operators can manage today.
