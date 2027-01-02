# Recover a node whose agent cannot start

If the agent of a node on KatlOS 2027.1.1 or earlier reports that it cannot
read an operation's journal, see
[an operation directory without a journal](#operation-directory-without-a-journal).
That repair needs no installer media.

Use this procedure when a node upgraded from KatlOS 2026.11.8 to 2026.11.9
fails its trial boot, rolls back, and the Katl agent still does not start on
2026.11.8. The console reports that `katl-boot-health.service` did not run
because it requires `katlc-agent.service`, and the agent journal reports
`duplicate valid journal sequence 7`.

The cause is an extra entry in the operation journal of an older successful
operation. The failed trial boot appended a boot-reconciliation entry beside the
original entry for the same sequence, and both agents refuse a journal with two
entries for one sequence. The repair removes that one entry, keeps the original
successful operation, and saves what it removed. It accepts nothing else: any
other journal damage stops with the files and cause, and changes nothing.

> **Partly verified.** The installer media shell, the plan on a read-only
> mount, the apply, repeating it, interrupting it, booting the installed root
> and the rollback path were exercised in VMs on a build that contains the
> fix. The rollback path ran on real releases: the 2026.11.8 to 2026.11.9
> upgrade, repair from the media, booting the 2026.11.8 root and upgrading the
> repaired node to this release. Those nodes had no Kubernetes.
> [Setting the operation aside](#a-node-whose-only-root-is-2026119) was run from
> the 2027.1.2 installer media on a single control-plane node installed from
> 2026.11.9, with the forked journal placed on it by hand rather than by a failed
> upgrade. The node upgraded to 2027.1.2 and was `Ready` after a reboot. The
> `Ready` check on a node that boots 2026.11.8, and the cordon check, have not
> been run; treat them as unvalidated.
> Unlocking and mounting encrypted state from the installer media was exercised
> in a VM with the original TPM, a replaced TPM and no TPM, on a volume that
> needed no repair.

An operation listed as `journal-obstructed` whose next step says that nothing
ran needs no repair: power was lost while the node was recording the request,
before anything was done. It blocks nothing, so run the command again.

## Before you start

- Keep console or out-of-band access to the node and this release's installer
  media, which carries `katlc operations repair-journal`.
- Do not boot the node into a 2026.11.9 root while a repaired operation is in
  place: it cannot read the repaired journal and forks it again. If 2026.11.9 is
  the node's only root, set the operation aside first (see
  [A node whose only root is 2026.11.9](#a-node-whose-only-root-is-2026119)).
- Do not retry the upgrade to 2026.11.9, which repeats the failure. Repair the
  node first, then upgrade to this release, which reads such journals and
  refuses to write past a damaged one.

## Find and check the state volume

1. Power off the node and boot it from this release's installer media. The
   media carries `katlc`; the installer media of earlier releases does not. Open a
   shell on the installer, either on the console (`Ctrl+Alt+F2`) or over SSH from
   your workstation, with a private key that matches one of the node's authorized keys in `cluster.yaml`
   (`spec.nodes[].access.ssh.authorizedKeys`, including keys set in `defaults`).
   `katlctl install ssh` installs exactly those keys on the installer:

   ```sh
   katlctl install ssh --config ./cluster.yaml --node cp-1 --endpoint NODE_IP
   ssh root@NODE_IP
   ```

   The installer has no `tar`, `diff`, `cmp`, `jq` or `python`; this procedure
   needs none of them. The installed agent is not running, so nothing else
   writes to the node's state.
2. Identify the state partition. It holds the node's `/var` and is labelled
   `KATL_STATE`:

   ```sh
   lsblk -o NAME,PARTLABEL,SIZE,FSTYPE
   ```

   If the node has more than one disk, confirm the partition belongs to the
   node you are repairing before you continue.

3. Set `state` to the device that holds the filesystem. If `lsblk` shows
   `ext4` for the partition, that is the partition:

   ```sh
   state=/dev/disk/by-partlabel/KATL_STATE
   ```

   If it shows `crypto_LUKS`, the state is encrypted: unlock it, which adds the
   device `/dev/mapper/katl-state`, and use that instead. The partition itself
   does not mount.

   ```sh
   systemd-cryptsetup attach katl-state /dev/disk/by-partlabel/KATL_STATE - luks,tpm2-device=auto
   state=/dev/mapper/katl-state
   ```

   The node's TPM unlocks the volume without a prompt. If it cannot, for
   example after the TPM was cleared or disabled or the motherboard replaced,
   the command reports why and asks for a recovery key. Print the saved keys
   on your workstation and try each `active` and `pending` one:

   ```sh
   katlctl node encryption recovery-key cp-1 --config ./cluster.yaml
   ```

4. Mount it read-only. The volume is ext4, and a plain `ro` mount of an ext4
   volume that was not shut down cleanly still replays its journal and writes to
   the device. `noload` skips the replay, so the plan reads the volume without
   changing it:

   ```sh
   mkdir -p /mnt/katl-var
   mount -o ro,noload "$state" /mnt/katl-var
   ```

   Because `noload` skips the replay, the plan can see files as they were before
   an unclean shutdown. If the plan reports a problem you do not expect, unmount
   the volume, mount it with `-o ro` and plan again.
## Plan the repair

Run the plan against the read-only mount:

```sh
katlc operations repair-journal --state-mount /mnt/katl-var --plan
```

The plan prints the node name and machine ID it read from the volume. Check
them against the node you meant to repair. For every operation with the known
fork, it names the entry it keeps and the entry it removes, and prints the
`--apply` command for that operation, for example
`00000000000000000007.kubelet-config-backup-complete.json` and
`00000000000000000007.boot-reconcile-stale-ambiguous.json`. These are the file
names that older releases wrote (`<seq>.<eventID>.json`). This release
writes `<seq>.json` and reads entries by content, so the names on your node can
differ from this example. The plan does not change anything. An operation that
an earlier apply repaired is listed as `already-repaired`.

A journal with any other problem is listed as `not repairable` with its files
and cause, and the command exits with an error. Stop there: leave the volume as
it is, keep the plan output, and report it.

## Apply the repair

1. Mount the volume read-write, only for this step. You mounted it with
   `noload`, and `mount -o remount,rw` would keep it without journal replay, so
   unmount it and mount it again without `ro` and `noload`. The ext4 journal
   then replays before apply reads the files:

   ```sh
   cd /
   umount /mnt/katl-var
   mount "$state" /mnt/katl-var
   ```

   Apply on a read-only mount stops at once with an error that says to unmount
   the volume and mount it read-write again. Even when it refuses, apply can leave an empty
   `lib/katl/operations/.mutation.lock` on the volume; the agent creates the same
   file and ignores it.

2. Repair the operation the plan named:

   ```sh
   katlc operations repair-journal --state-mount /mnt/katl-var \
     --operation ID --apply
   ```

   Apply checks the node identity and the plan again under the node's locks.
   Before it changes anything it saves the operation's `record.json` and journal,
   including both entries, under `lib/katl/recovery-backups/journal-fork-ID-HASH` on
   the volume, where HASH is the start of the SHA-256 of the removed entry. It then moves only the extra entry into that directory, replays the
   original chain, and rebuilds `record.json`.

3. If the command is interrupted, run the same command again. It recognises the
   saved copy and finishes, or reports `already-repaired`. If the journal forks
   again later, for example because a 2026.11.9 root booted (see below), run
   the plan and apply again: the new entry is preserved in its own directory
   and the earlier copy stays.
4. Repeat for every operation the plan listed. If 2026.11.9 is the node's only
   root, now follow
   [A node whose only root is 2026.11.9](#a-node-whose-only-root-is-2026119)
   while the volume is still mounted. Then leave the volume and unmount it.
   Unmounting fails with "target is busy" while your shell is inside the mount:

   ```sh
   cd /
   umount /mnt/katl-var
   ```

   If you unlocked the volume, close it with
   `systemd-cryptsetup detach katl-state`.

   To compare the volume before and after, use `sha256sum` on the files under
   `lib/katl/operations` and `lib/katl/recovery-backups`.
5. Boot the node into a root that can read the repaired journal. A node whose
   only root is 2026.11.9 boots it after setting the operations aside. Otherwise
   do not boot a KatlOS 2026.11.9 root. The shipped 2026.11.9 agent cannot read
   this journal at all: it stops at the transition from sequence 6 to 7, sees an operation
   that looks stale and appends a second sequence 7, which forks the journal
   again. Repair cannot prevent that. Boot the 2026.11.8 root, which is the
   default generation after the rolled-back upgrade, or upgrade to this release. At the console, open the boot menu and pick the 2026.11.8 entry if
   the default is another. Once the agent is up, check which generation runs and
   make the right one the default:

   ```sh
   katlctl node generations list cp-1 --config ./cluster.yaml
   katlctl node generations select GENERATION cp-1 --config ./cluster.yaml
   ```

   If a 2026.11.9 root already booted and forked the journal again, boot the
   installer media and repeat this procedure from the plan.

## A node whose only root is 2026.11.9

The 2026.11.9 agent cannot read the repaired journal, and upgrading to a release
that can needs a running agent. Set the repaired operation aside so that
2026.11.9 starts without it, upgrade, and leave it aside. The operation had
already finished successfully. Its journal is kept on the volume, but
`katlctl operations list` and `katlctl operations status` no longer show it.

Do this only for operations that apply reported as `repaired` or
`already-repaired`, with the volume still mounted read-write on the installer
media. Set `id` to the operation and move its directory:

```sh
id=OPERATION_ID
mv "/mnt/katl-var/lib/katl/operations/$id" \
  "/mnt/katl-var/lib/katl/recovery-backups/set-aside-$id"
```

Unmount the volume as in step 4 above and boot the 2026.11.9 root. If the agent
again reports `duplicate valid journal sequence`, another old operation has the
same history: boot the installer media again, then plan, apply and set aside
that operation too. Once the agent is up, upgrade the node to this release or
later; see [Upgrade a KatlOS host](upgrade-host.md):

```sh
katlctl node upgrade cp-1 --config ./cluster.yaml --version VERSION
```

Do not move the directory back. The 2026.11.9 root remains the rollback target
of that upgrade, and it would fork the journal again.

## Check the node

The node boots 2026.11.8, this release, or 2026.11.9 if you set the operation
aside, and the agent starts. Check the node from your workstation:

```sh
katlctl node status cp-1 --config ./cluster.yaml
```

For a repaired operation that you did not set aside, also check the operation,
which reports its original terminal success:

```sh
katlctl operations status ID --config ./cluster.yaml --node cp-1
```

Skip this for an operation that you set aside: the command fails with
`NotFound`.

Then check the two conditions the failed upgrade can leave behind, separately:

- Readiness: `kubectl get node cp-1` reports `Ready`, and `katlctl node status`
  reports a healthy generation.
- Scheduling: the failed upgrade left the node cordoned. Uncordon it with
  `kubectl uncordon cp-1` once you are satisfied, and check that the node-local
  workloads that were pending have started. A node that reports `Ready` can
  still be cordoned.

Keep `recovery-backups/journal-fork-ID-HASH`, and any
`recovery-backups/set-aside-ID`, until the node has upgraded successfully on
this release.

If the node does not run this release or a later one yet, upgrade it; see
[Upgrade a KatlOS host](upgrade-host.md).

## Operation directory without a journal

A node that loses power while it records a request can be left with a directory
under `/var/lib/katl/operations` that has no journal and no record. Nothing ran
for that request. The agent of KatlOS 2027.1.1 or earlier does not start while
the directory exists, so `katlctl` cannot manage the node, and
`repair-journal` refuses the directory as not the known fork. Move the directory
aside over SSH; the node keeps its state.

Connect as root with an SSH key from `cluster.yaml` and read why the agent
stopped:

```sh
ssh root@192.0.2.11
journalctl -b -u katlc-agent.service
```

This procedure applies when the log reports `read operation` followed by either
`read operation journal: ... no such file or directory` or
`has no valid journal events`. On the node, list every directory that holds
neither a record nor a journal entry:

```sh
cd /var/lib/katl/operations
for dir in */; do
  dir=${dir%/}
  [ -d "$dir" ] || continue
  [ -e "$dir/record.json" ] && continue
  ls "$dir"/journal/*.json >/dev/null 2>&1 && continue
  echo "$dir"
done
```

Move only directories that the loop prints. A directory with a `record.json` or
a journal entry records work that may have changed the node: leave it. If the
loop prints nothing, stop and keep the log. For each printed name, set `id` to
it and move the directory:

```sh
id=OPERATION_ID
mkdir -p /var/lib/katl/recovery-backups
mv "/var/lib/katl/operations/$id" "/var/lib/katl/recovery-backups/unaccepted-$id"
```

After you have moved all of them, restart the agent, which fails while any
remains:

```sh
systemctl restart katlc-agent.service
```

`katlctl node status` now answers, but still reports the health check that this
boot missed. From your workstation, reboot the node and check that it reports
`OK`:

```sh
katlctl node reboot cp-1 --config ./cluster.yaml
katlctl node status cp-1 --config ./cluster.yaml
```

Run the interrupted command again.
