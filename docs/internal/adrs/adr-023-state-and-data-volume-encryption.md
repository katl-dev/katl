# ADR-023: LUKS2 encryption of node state and data volumes

Status: accepted.

Date: 2026-12-28.

This ADR names no release: the feature ships when it is ready. Each assumption under *To be proved* has been proved on KatlOS.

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

A bundle that uses encryption lists `storage-encryption-v1` in `requiredInstallerFeatures`, so an installer without support refuses it. A running node advertises the operation kind `encrypted-volumes/v1`, and `katlctl` refuses to submit encrypted volumes to a node that does not.

### TPM2 binding

The credential is sealed to the TPM's storage root key with no PCR policy, no PIN and no signed policy. OS upgrades, trial boots, rollback and firmware updates therefore keep access without re-enrolment. This matches the threat model: a drive without its TPM cannot be unlocked, but whoever holds the complete machine can boot it. PCR 7 or signed PCR 11 policies need Secure Boot orchestration and are a separate decision.

### Provisioning

Before the first destructive command the installer requires a recovery key for state and for every encrypted volume it will create, and a working TPM2, proved by sealing and unsealing a random value. Otherwise it refuses:

```text
error: node worker-1 requests encrypted storage, but it has no usable TPM2 device. Enable the TPM
(often "fTPM" or "PTT") in firmware setup and boot the installer again, or set
storage.state.encryption.type to none. Nothing was changed on this node.
```

`systemd-repart` creates the partition with:

```text
Encrypt=key-file+tpm2
KeyFile=<recovery key, 0600 on tmpfs, no trailing newline>
EncryptKDF=minimal
Discard=yes
```

It runs with `--offline=no --tpm2-device=auto --tpm2-pcrs=`. Repart uses the recovery key as one keyslot and enrols the TPM as another. It writes the partition table last, so `KATL_STATE` never exists with only one credential. `EncryptKDF=minimal` suits a 256-bit random key. `Discard=yes` is explicit because Katl passes `--discard=no`, which would otherwise disable discards and make the enabled `fstrim.timer` ineffective; the cost is that an offline reader can see which blocks are unused.

`Encrypt=key-file` without a key file makes repart use an empty key, and an empty or truncated key file gives a volume that such a key opens. Proving the credentials afterwards would not catch either, because the bad key works. One parser therefore decides what a recovery key is: exactly the format below, decoding to 256 bits. A node applies it to every key it receives, by any path, and again when it writes the key file, and refuses anything else before the first destructive command or header change. The definition renderer returns an error rather than emit `Encrypt=key-file+tpm2` without a key file. The file holds the formatted key exactly as the operator would type it at the console.

Before mounting, the installer attaches the volume with the recovery key, detaches it, and attaches it through the TPM. Both credentials are proved before any data is written. Any failure fails the install; there is no fallback to a plaintext volume.

A data volume created on a running node follows the same rules: the keys and the TPM are checked before the operation stops a volume or runs a destructive command, and both credentials are proved before the new volume is mounted. A failure fails the operation.

### Recovery key

The key is 256 random bits in the systemd recovery-key format (eight groups of eight modhex characters), one per volume. Separate keys let a volume be added without the operator presenting an existing key.

`katlctl` stores keys in `recovery-keys.yaml` beside the cluster's management identity, using the same rules: 0600, fsynced, never overwritten blindly, group and other access refused, SOPS accepted. Each entry records cluster, node, volume, LUKS UUID once known, creation time and a state. Keys are never deleted, because a drive already removed may still need one.

A trusted-network cluster that names no management identity keeps the file beside its ClusterConfig. A compiled config bundle records neither location, so every command that needs a key takes the ClusterConfig and refuses a bundle, rather than keep a second file for the same cluster. An installer that carries no OS image needs the image named; `install apply` takes that reference with the ClusterConfig, so it needs no bundle.

The state records what a node has proved, not what `katlctl` asked for:

| State | Meaning | Entered when |
| --- | --- | --- |
| `pending` | May open the volume | The key is saved, before it is sent |
| `active` | Opens the volume | A node reports that the key opened the volume with this LUKS UUID |
| `superseded` | Does not open the node's current volume | A node reports that another key opens the volume and this one does not, or that this key's slot was removed or its volume recreated |

A lost reply therefore leaves the working key `pending` and the previous key `active`. `pending` does not become `superseded`, because a request carrying it may still arrive. A volume has at most one `pending` key, and every retry reuses it.

`node encryption recovery-key` prints every saved key for the volume with its state and creation time, `active` and `pending` first, and says to try each of those. It never prints only the `active` one, which after a lost reply may no longer open the volume.

```text
$ katlctl install apply --config cluster.yaml
worker-1: recovery key for state saved to ./recovery-keys.yaml
          Back this file up. Without it, state cannot be read if the TPM or motherboard is replaced.
worker-1: state encrypted (LUKS2, TPM2 + recovery key)
```

Saving the file and telling the operator to back it up is enough for the install to proceed, because the key is on the workstation before the node is touched. `katlctl` asks for no confirmation and takes no acknowledgement flag.

### Key delivery

A key reaches a node in a request of its own, ahead of the request that creates the volume. It is never part of ClusterConfig, the bundle, the install manifest, status, a generation or an operation record, and the node never logs or echoes it.

| | Installer | Running node |
| --- | --- | --- |
| Request | `POST /v1/recovery-keys`, accepted only while waiting for configuration | `StageRecoveryKeys`, a synchronous management RPC |
| Used by | The config bundle submission | The configuration apply |
| Transport | Plain HTTP on the trusted installer network, which already carries the node's management private key | The cluster's management authentication mode; with `trusted-network` the key crosses the LAN unencrypted and `katlctl` says so, as ADR-021 states for secret files |

Both return a random reference, and the request that creates the volume names it. The reference is not secret and may be recorded. It ties the volume to the exact keys that this `katlctl` saved, so two workstations cannot create a volume with one key and record the other as `active`. A node holds one staged set, which a later request replaces; a creation request that names any other reference is refused.

`katlctl` learns which keys a live apply needs from `ValidateConfig`, which returns the encrypted volumes the plan would create, as it does for the storage acknowledgements. It saves the keys, stages them, then submits the apply. The node refuses an apply that creates an encrypted volume without a staged key, so a client that omits the step fails before anything changes. Volumes are only created by a live apply, so no key has to survive until the next boot.

On a running node the staged set stays in the memory of `katlc-agent`. It is dropped after 15 minutes if no apply uses it, and otherwise when the operation ends. Only `systemd-repart` needs a file: the executor writes it 0600 below `/run/katl/recovery-keys/<operation-id>/` immediately before the command and removes it afterwards, and the agent clears that directory when it starts. Keys are not staged in the operation's material directory, which is on `/var`: state may be plaintext, and its drive would then reveal the key of the data volume.

If the agent restarts or the node reboots before the volume is complete, the key is gone and the operation is not resumed. The new volume is not mounted and the generation is not committed. Rerunning the same command sends the same `pending` key and creates the volume again. The operation result names each created volume, its LUKS UUID and that both credentials were proved, so `katlctl` can mark the key `active` even if it lost the connection. The installer holds its set in memory too, and reports the same facts in `GET /v1/status`.

Unattended installs, from a seed device, URL or kernel command line, have no workstation to hold the key. They refuse encryption and name `katlctl install apply`.

An interrupted install is retried by booting the installer and rerunning the same command. `katlctl` reuses the node's `pending` key, and the disk is wiped and recreated.

### Unlock at boot

`katl-system-disk-generator` stays the owner of `/var`. After resolving the state partition it reads that partition's header. If it is LUKS2, the generator writes a crypttab in its output directory, runs `systemd-cryptsetup-generator` with `SYSTEMD_CRYPTTAB` pointing at it, and sets `What=/dev/mapper/katl-state`:

```text
katl-state /dev/disk/by-diskseq/N-partM - luks,tpm2-device=auto,tries=0
```

The order is then native: device, `systemd-cryptsetup@katl\x2dstate.service`, `var.mount`, `katl-generation-activate.service`. Every input comes from the disk and the immutable root; nothing is read from `/var`, the boot entry or the ESP. The header is the only record that state is encrypted, so no second record can disagree with it.

If the TPM cannot unseal, the node waits at its console for the recovery key, without a limit on attempts. It does not enter emergency mode, format anything or continue without `/var`. The node is not reachable over the network at this point. The wait has no time limit, so it can outlast the ten-minute job timeout of `katl-boot-health-settled.target`; boot health must still run and settle after a late unlock.

`/dev/console` is `tty3`, so `systemd-ask-password-console.service` asks there and on serial, while a monitor shows `tty1` until the dashboard starts. For encrypted state the generator also has it pull in `katl-unlock-console.service`, which moves kernel logs off `tty1`, says what the node is waiting for and runs a second password agent on it. The kernel command line stays as it is, so logs stay away from the dashboard.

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
katlctl node encryption recovery-key NODE [--volume NAME]      print the saved keys
katlctl node encryption enroll-tpm NODE                        replace the TPM credential
katlctl node encryption rotate-recovery-key NODE [--volume NAME]
```

At every step at least one credential that has just been shown to open the volume remains, and rerunning after an interruption converges. Removing the last TPM or the last recovery credential is not offered. Both changes are refused while a boot trial is pending: a TPM credential enrolled under the trial's newer systemd could be unreadable after automatic fallback, which would leave the node at its console.

**`enroll-tpm`** sends the volume's `active` and `pending` keys, and the node tries each. Only if none opens the volume does `katlctl` send the `superseded` ones, which a returned drive may need. If the TPM already unlocks the volume, nothing changes. Otherwise the node removes the dead TPM credential, enrols the TPM again and proves it by unlocking through it, for state and every encrypted volume, then starts volumes that were locked.

The dead credential has to go first. `systemd-cryptenroll` compares policies, not TPMs, and with no PCR, PIN or key every enrolment has the same policy. While the old token exists it reports "already enrolled", succeeds and enrols nothing, even with `--wipe-slot=tpm2`. The recovery key that authorised the change covers the gap: an interruption there leaves a node that asks for it at the console.

**`rotate-recovery-key`** is authorised through the TPM, or by a saved key if the TPM cannot unlock the volume. An operator who lost the key file can therefore still create a new key while the node boots. `katlctl` saves the new key as `pending`, and the node enrols it, then unlocks with it to authorise removing every other recovery slot. If a `pending` key exists, the command completes that change instead of making another key, and says so.

The requests are synchronous management RPCs under the host configuration lock. They create no operation record. The journal and responses never contain a key; a response names the volume, its LUKS UUID, slot types and which of the keys sent open it. As ADR-021 states for secret files, `trusted-network` mode sends them unencrypted over the management LAN, and `katlctl` says so.

Katl enrols recovery keys through the `io.systemd.CryptEnroll` Varlink API, which keeps the key out of arguments and the environment. That API cannot enrol a TPM2, so TPM enrolment uses the command and passes it the key on standard input. Slots are listed with the command.

A rotated key's slot gets the `systemd-cryptenroll` default Argon2 KDF, not the `EncryptKDF=minimal` that provisioning uses, so unlocking with it at the console is slower.

### Status

`NodeStatus` reports, for state and each volume: requested type, actual type, `unlocked`, `locked`, `missing`, `unsupported` or `uninitialised`, enrolled credential types, and LUKS UUID. Actual encryption is read from the device-mapper table and header, never from configuration. A difference between requested and actual makes the node unhealthy.

### Upgrade and rollback

Every generation unlocks the same header. A runtime without this feature cannot mount encrypted state, and boots but leaves encrypted data volumes locked, so install, host upgrade and generation selection refuse it for a node whose state is encrypted or whose configuration has an encrypted volume.

A retained generation whose runtime lacks a capability the node needs is kept and listed with the reason, and cannot be booted until the need is gone. The need is the node's encrypted state and the encrypted volumes declared by the configurations it is committed to (running, default, next boot and trial), so a retained generation that does not declare a volume is withheld as well. A new volume is never refused on a retained generation's account: its entries are withheld before the first write to the volume. A retained generation whose own records this release cannot read does not fail the change that asks: it is withheld with the cause while the node holds encrypted state or an encrypted volume, and stays offered on a node that holds neither.

`internal/generation` decides what systemd-boot may offer, from the needs `katlc` gives it. It renames a withheld loader entry to `.conf.withheld`, and an image in `EFI/Linux` that no offered entry boots to `.efi.withheld`, because systemd-boot reads neither. Hiding an entry without renaming it would leave it bootable. Releases without this rule keep their own files and records unchanged.

A runtime declares the feature as the `storage-encryption-v1` node capability in its [target facts](adr-020-external-extension-abi.md#target-facts), and a runtime that does not declare it lacks it. Version numbers play no part.

systemd guarantees that newer releases read older enrolments but not the reverse. A TPM credential enrolled under a newer release may therefore be unreadable after rollback; the recovery key remains valid. A systemd update that changes the TPM2 token format must pass the enrol, roll back and boot VM test before it ships.

## Failure and recovery

| Event | Result | Operator action |
| --- | --- | --- |
| TPM missing or cleared, motherboard replaced, drive moved | Waits at console | Enter the recovery key, then `enroll-tpm` |
| Wrong recovery key | Asks again | `node encryption recovery-key NODE` on the workstation, then try each `active` and `pending` key |
| Reply lost after an install, apply or rotation | The working key is still `pending` | None; the next `enroll-tpm` or `rotate-recovery-key` records it |
| Recovery key file lost, node still boots | The TPM still unlocks | `rotate-recovery-key` |
| Agent restart or reboot while creating a data volume | Volume not mounted, generation not committed | Rerun the apply |
| Recovery key and TPM both lost | Data is unrecoverable | Reinstall |
| Install interrupted | Partial disk, no usable state | Rerun the install |
| Enrolment interrupted | A recovery key works; the TPM may not | Rerun the command, after entering the key if the node rebooted |
| Damaged LUKS header | Boot stops; nothing is formatted | Reinstall and restore from backup |

## Proved

These came from systemd's documentation or source, or from unprivileged runs without a TPM. The named slice of #1533 proved each on KatlOS. The VM test interrupts `enroll-tpm` after it has removed the dead credential; interruption at the other steps, and of a rotation, is tested against a model of `systemd-cryptenroll`.

| Assumption | Proved by |
| --- | --- |
| `systemd-cryptsetup-generator` runs correctly from inside the Katl generator, and `systemd-gpt-auto-generator` adds no second unit for the encrypted state partition | S5, confirmed on an encrypted node in S7 |
| Seal, unseal and unattended unlock with a TPM2, including after the TPM is replaced | S7 |
| Online `systemd-repart` with `key-file+tpm2` on a block device. If it fails, repart uses `Encrypt=key-file` and `systemd-cryptenroll` adds the TPM before the volume is mounted | S7 |
| Boot health settles after a console wait longer than ten minutes | S7 |
| The two enrolment sequences, including a replaced TPM and an interruption at each step | S9 |

## Limits to document

Encryption protects only data written after it was enabled. It does not sanitise an SSD that previously held plaintext, and it is not a verified media sanitisation procedure. Ceph and other storage systems encrypt the disks they own.

## Rejected alternatives

- **The node generates the recovery key and returns it.** `systemd-cryptenroll --recovery-key` prints it once. The key would exist only on the installer until delivered, so the install would need a pause and an acknowledgement endpoint, and a lost reply would lose the key.
- **An encryption flag on the kernel command line.** It would be a second record of what the header states.
- **Unlock in the initrd.** The root is unencrypted; nothing before switch-root needs `/var`.
- **Data-volume keys stored on encrypted state.** Unsafe when state is plaintext, and it creates a second unlock mechanism.
- **A Katl-owned `/etc/crypttab`.** It would take over a file operators can manage today.
