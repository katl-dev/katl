# Troubleshoot KatlOS

Use node status, logs, and operation records to find which step failed and
whether it changed the node. Check the operation state before you retry.

## First classification

| Symptom | Primary evidence |
| --- | --- |
| Installer never becomes ready | installer console; `katlos-install.service` journal |
| Configuration bundle rejected | `katlctl config bundle` output; selected node; validation error |
| Installed node does not complete boot | boot console; boot-health and management services |
| Status reports `failed` and names `katl-generation-activate.service` | [Generation activation failed](#generation-activation-failed) |
| Agent cannot be reached | saved context or mTLS management secrets; expected node name; `katlc-agent.service`; network path to TCP 9443 |
| Bootstrap or join fails | `katlctl` phase output; node operation record; kubelet/containerd/kubeadm journals |
| Config apply stalls or rolls back | `katlctl node status` and `katlctl operations list`; generation and operation records |
| Routed API endpoint is unavailable | `katlctl cluster status`; per-node local API, route, peer, and exchange state |
| Host upgrade does not stage or boot | host-upgrade operation; boot selection; boot-health journal |
| Wipe is refused | wipe JSON refusals; selected nodes; Kubernetes cleanup diagnostics |

## Check status from your workstation

When the management API is reachable, start from your workstation:

```sh
katlctl cluster status --config ./cluster.yaml
katlctl node logs cp-1 --config ./cluster.yaml -u katlc-agent.service -u kubelet
katlctl node logs cp-1 --config ./cluster.yaml --boot=-1 --lines 200
katlctl operations status --config ./cluster.yaml --node cp-1 --watch
```

Use `--follow` to stream new journal entries and Ctrl+C to stop. JSON logs use
one native journal object per line. The console dashboard remains visible when
the agent or network is unavailable, and SSH works while the selected generation is
active. After a failed generation activation, SSH key login is unavailable
because the authorized keys come from that generation; see
[Generation activation failed](#generation-activation-failed).

On an attached VGA or ipKVM console, `tty1` is the KatlOS status dashboard and
includes current network addresses plus a live journal tail. An installed node
has no local login shell. On installer media the dashboard also shows what the
installer is waiting for or why it stopped. The last rendered dashboard is also available at
`/run/katl/console/rendered.txt` for collection over SSH.

## Collect installed-node evidence

First discover current and recent durable operations through the agent:

```sh
katlctl operations list --config ./cluster.yaml --node cp-1
```

Add `--endpoint ADDRESS` to override the node's address from `cluster.yaml`.
Use `katlctl operations status ID --diagnostics verbose` when an exact record
needs deeper inspection.

An active operation whose failure reason starts with `startup recovery failed` is one the agent could not settle when it started. It keeps its locks, so the node refuses other changes, including `katlctl node reboot`. The agent retries the recovery by itself, at least once a minute, so a failure that clears needs no action. If the reason stays, correct the cause it names.

Then run these commands on the affected node and preserve timestamps:

```sh
systemctl --failed --no-pager
systemctl status katl-boot-complete.target katl-boot-health.service katlc-agent.service --no-pager
systemctl status katl-boot-recovery.service katl-boot-deadman.timer --no-pager
journalctl -b --no-pager
journalctl -b -u katl-boot-health.service -u katl-boot-recovery.service -u katlc-agent.service --no-pager
journalctl -b -1 -u katl-boot-health.service -u katl-boot-recovery.service --no-pager
cat /var/lib/katl/boot/selection.json
find /var/lib/katl/generations -maxdepth 2 -type f -print
find /var/lib/katl/operations -maxdepth 3 -type f -print
```

If the agent is unavailable, use SSH as a break-glass evidence path and read
the record without editing it. The journal directory is authoritative when a
snapshot looks stale:

```text
/var/lib/katl/operations/$OPERATION_ID/record.json
/var/lib/katl/operations/$OPERATION_ID/journal/
```

Do not edit operation, generation, or boot-selection records as a repair method.

After a failed trial, the previous-boot journal shows why boot health failed and
whether `katl-boot-recovery.service` or `katl-boot-deadman.service` requested
the single automatic fallback reboot. The rejected generation is listed as
failed and unhealthy by `katlctl node generations list`.

Boot health that fails outside a boot trial changes nothing and does not reboot
the node. That covers the first boot after install, a reboot of the default
generation, and a generation booted from the boot menu or by manual selection.
`katlctl node status` reports health `failed` with the failed unit or offline
link, `katl-boot-deadman.timer` is inactive, and `katl-boot-recovery.service`
is failed with a journal line naming the running generation, the default, the
next boot, and what to do next. Fix the cause, then run `katlctl node reboot`.
When the failure is generation activation, the node stays reachable; see
[Generation activation failed](#generation-activation-failed).

A boot outside a trial whose only problem is a required management link that
is not online waits for the link instead of failing. The console and journal
show `katl-boot-health ... result=waiting` with the link and the action, and
`katlctl node status` reports health `pending` with the same text. Connect the
link or fix the switch port; at the next retry after systemd-networkd reports
the link online, boot health passes on the same boot, without a reboot.
`katlctl cluster apply` is refused with the same text until then. If an
operation such as `katlctl cluster bootstrap` changes the boot selection
during the wait, status reports `unhealthy` at once, names the operation and
the generation that boots next, and a late link changes nothing. The
`result=superseded` journal line appears at the next retry, up to 30 seconds
later. Run `katlctl node reboot <node>`. If status reports that the wait stopped, inspect
`journalctl -b -u katl-boot-link-wait` on the node, then reboot.

If status or the console says that a `.network` unit names an interface that
the node does not have, the name in `cluster.yaml` is wrong. A first boot that
never passed boot health refuses configuration changes, so correct the name,
boot the node from installer media and run
`katlctl install apply --config cluster.yaml --node <node>`. Read
[wipe and reinstall](wipe-reinstall.md) first for what reinstalling erases,
including data volumes with `wipe: true`. On a node that has
booted healthy before, correct the name with `katlctl cluster apply` if the
node is still reachable.

### No usable fallback

If a failed trial has no usable fallback, Katl does not reboot and reports that
recovery is required. Repair the cause and run `katlctl node reboot`; a healthy
boot of the generation clears the state. Otherwise preserve the journal and
move the node to a known-good generation:

```sh
katlctl node generations list cp-1 --config ./cluster.yaml
katlctl node generations select GENERATION cp-1 --config ./cluster.yaml
katlctl node reboot cp-1 --config ./cluster.yaml
```

Select without `--one-shot`. A generation that has not passed boot health, has a
damaged or missing record, or cannot boot is refused; choose another from the
list. The node reports recovery required until the selected generation passes
boot health. If it fails, select another; this works only when the selected
generation runs this release or later, because earlier releases refuse selection
while recovery is required. Then, or if the node cannot be reached, boot a
known-good generation from the boot menu at the console; its healthy boot makes
it the default and clears recovery. If the fallback also failed,
Katl does not reboot again. If no healthy generation remains, reinstall
the node without treating host rollback as a Kubernetes or data backup.

## Installer evidence

While the installer is still waiting for configuration, enable its ephemeral
key-only SSH access without starting an install:

```sh
katlctl install ssh --config ./cluster.yaml --node cp-1
ssh root@192.0.2.11
```

The command uses only the selected node's configured public keys. The
installer media also opens a root shell without a password on `tty2`
(`Ctrl+Alt+F2`), so the offline recovery procedures work without a network.
This is accepted because the live media already offers root SSH on a trusted
network to whoever holds the node's key. The shell exists only on the
installer media, and no installed node has it. From the installer environment collect:

```sh
journalctl -b -u katlos-install.service --no-pager
find /var/lib/katl/install -maxdepth 2 -type f -print
```

Also retain the installer console, exact release filename and SHA-256,
configuration bundle, selected node, and disk identity. A failure before
validation completes must leave the partition table intact. Record the state of
the disk before attempting recovery.

| Symptom | What to inspect |
| --- | --- |
| Configuration rejected | Run `katlctl config validate ./cluster.yaml` and review the selected node, SSH key, and disk. For PXE, check that the configuration bundle was compiled with the intended image URL and descriptor. |
| Disk missing or ambiguous | Compare the installer disk inventory with the stable ID in the configuration. If the disk is absent, check the firmware and storage controller. |
| Automatic install refused | Check whether the PXE profile enabled automatic install and whether the installed-disk guard refused it. See [Keep PXE first safely](../install-pxe-matchbox.md#keep-pxe-first-safely). |
| Image digest mismatch | Use the image and its published descriptor from the same release. Replace any altered copy with the published file. |

## Interpret operation state

| State | Meaning and action |
| --- | --- |
| `terminal: false` | The operation may still be running or interrupted. Check the latest journal event and agent service before acting. |
| `result: succeeded` | The operation completed its current phase; a staged generation may still need reboot and boot-health promotion. |
| `result: failed-needs-repair` or `recoveryRequired: true` | Preserve evidence and stop automatic retry. |
| `the agent stopped before this operation finished` | Power was lost or the agent stopped during the operation. The node accepts changes again; follow the operation's next action, which is normally to run the same command again. |
| `externalMutationStarted: true` | Assume the named mutation scopes may have changed even if the command returned an error. |
| Lost client connection | Does not cancel the node-local operation. |

A successful host rollback does not prove that kubeadm, etcd, Kubernetes API,
CNI, or workload mutations were reverted; see
[rollback is not a backup](../concepts/generations.md#rollback-is-not-a-backup).

## Merged extensions differ from the generation

Every boot checks that the extensions systemd merged and KatlOS mounted are
exactly the ones the generation selects. When they differ, `containerd` does not start and
`katlctl node status` reports health `failed` with a diagnostic that names
`katl-extension-merge-check.service`. This also happens to a generation that
booted healthy before, for example after an image was placed in
`/var/lib/extensions` or `/etc/extensions` on the node.

Read which extension or image differs and why. Each failure has one line:

```sh
katlctl node logs cp-1 --config ./cluster.yaml --unit katl-extension-merge-check.service
```

A trial generation that fails the check is rejected and the node falls back. Add
`--boot=-1` to read the rejected boot.

For `merged but not selected`, remove the named file from the node over SSH or
the console, then reboot with `katlctl node reboot cp-1 --config ./cluster.yaml`.
To retry a rejected generation, select it first with
`katlctl node generations select GENERATION cp-1 --config ./cluster.yaml`.

For `selected but not merged`, systemd skipped the image, usually because it was
not built for this KatlOS release. A configuration apply that keeps it is refused.
Remove its extension from `systemExtensions`, or select a release of it built
for this KatlOS version, then apply again.

A line that starts with `extension NAME:` is about an extension that KatlOS
mounts, such as `selected but not mounted`. Read why the mount failed with
`katlctl node logs cp-1 --config ./cluster.yaml --unit katl-extension-mount.service`.
If a reboot does not mount it, select another release of the extension or remove
it from `systemExtensions`, then apply again.

A live configuration apply runs the same check after it merges configuration
extensions again, and fails with the same lines. Rolling an apply back runs the
check too. A difference does not stop the rollback: it restores the previous
configuration and its units, then reports itself failed because the running
system still differs. Fix the difference as described above, then apply again.

The agent also runs the check before it reverses an apply that it did not finish.
When it fails there, the node keeps the interrupted configuration: run
`katlctl cluster apply` again, or reboot the node.

## Agent access failures

Confirm the service and listener on the isolated management network:

```sh
systemctl status katlc-agent.service --no-pager
ss -lntp | grep ':9443'
```

For missing mTLS management secrets, restore the original file at
`spec.managementIdentity` (relative to the cluster configuration), including
access to its SOPS decryption key if encrypted. Do not generate new secrets for
already-installed nodes: a new authority does not restore their trust.
Deleting the workstation context cannot reset the nodes and is unnecessary; rebuild
it with `katlctl context save --config PATH_TO_YOUR_CONFIG`. See
[Recover lost secrets](management-auth.md#recover-lost-secrets) for legacy migration
and the limits of lost-key recovery.

A trusted reinstall using the same secrets is accepted automatically. Katl
still refuses a node that changes installation during an operation. Inspect
that node before retrying the command.

A certificate-name failure usually means the address answered as another node.
Do not override verification. Correct the address or use `katlctl context rebind
--node NODE --endpoint ADDRESS`, which verifies both TLS and enrollment before
saving it. Do not solve reachability by exposing port `9443` to an untrusted
network or disabling TLS verification.

## Generation activation failed

If `katlctl node status` reports health `failed` with a diagnostic that names
`katl-generation-activate.service`, the selected generation's extensions and
configuration are not active. Katl keeps the node reachable by writing a
[recovery network](../internal/boot-health-semantics.md#recovery-network) before
networkd starts, so `katlctl` reaches the node at its usual address when that
address comes from DHCP or from the generation's own verified network files.

1. Read the status. The diagnostic describes the recovery network in use and
   names the commands that work on the node:

   ```sh
   katlctl node status cp-1 --config ./cluster.yaml
   ```

2. Read why activation failed:

   ```sh
   katlctl node logs cp-1 --config ./cluster.yaml --unit katl-generation-activate
   ```

If the diagnostic says that the boot selection record is unreadable,
[rebuild the record](#rebuild-an-unreadable-boot-selection-record)
instead of continuing with these steps.

Otherwise, continue. While activation has failed, the node refuses live
configuration changes, kubeadm configuration changes, host upgrades, Kubernetes
upgrades, cluster bootstrap and node joins. It accepts a configuration change
that requests `--mode next-boot`, and keeps that change only after it boots
healthy.

It also still plans a host upgrade, which replaces nothing on the node and can
help you choose a recovery:

```sh
katlctl node upgrade cp-1 --config ./cluster.yaml --version VERSION --plan
```

A plan is not always possible. It needs a current generation that has booted
healthy before, and it fails with a `preserved confext` SHA-256 mismatch when the
generation's configuration image is damaged, because an upgrade carries that
image into the new generation. Recover the node first in either case.

3. List the boot targets:

   ```sh
   katlctl node generations list cp-1 --config ./cluster.yaml
   ```

4. Select an earlier healthy generation from the list:

   ```sh
   katlctl node generations select GENERATION cp-1 --config ./cluster.yaml
   ```

5. Reboot the node, which activates the selected generation and removes the
   recovery network:

   ```sh
   katlctl node reboot cp-1 --config ./cluster.yaml
   ```

If no earlier healthy generation is listed, for example on a node that has only
generation `0`, there is nothing to select. If the cause has already gone,
`katlctl node reboot` alone is enough, because it runs activation of the same
generation again. Otherwise repair the node in place, or replace it if that
cannot work.

### Repair the node in place

This keeps the node's name and its Kubernetes and etcd membership. Change the
node's configuration in `cluster.yaml` to remove the cause, stage the change for
the next boot, and reboot:

```sh
katlctl cluster apply --config ./cluster.yaml --node cp-1 --mode next-boot
katlctl node reboot cp-1 --config ./cluster.yaml
```

A node on its recovery network can answer at an address other than its
`management.address`. Add `--endpoint ADDRESS` to both commands then. The reboot
waits for the node at either address.

An unchanged configuration stages nothing. The node has to have booted healthy
before. A node whose first boot never became healthy refuses the change: correct
`cluster.yaml` if the cause is there, then
[reinstall it from the installer](wipe-reinstall.md#reinstall-from-the-installer).

### Replace the node

If a configuration change cannot repair a node that has joined Kubernetes,
[replace it](change-cluster-nodes.md#replace-one-node-without-renaming-it).
The wipe removes it from Kubernetes, including its etcd member on a control
plane, and erases its boot artifacts. The reinstall replaces the system disk,
and data volumes follow their configured wipe policy, so first secure any data
that exists only on this node.

```sh
katlctl node wipe worker-1 --config ./cluster.yaml \
  --kubeconfig ./kubeconfig --plan
katlctl node wipe worker-1 --config ./cluster.yaml \
  --kubeconfig ./kubeconfig
```

Boot the installer on the powered-off machine, then install it, record the new
installation and join it again:

```sh
katlctl install apply --config ./cluster.yaml --node worker-1
katlctl context save --config ./cluster.yaml
katlctl node join worker-1 --config ./cluster.yaml
```

A configuration that uses mutual TLS without `spec.managementIdentity` takes
node identities from the saved context, so `node join` refuses the new
installation until `context save` records it. `context save` needs every
configured node to answer.

A control plane can be wiped only while etcd keeps quorum without it:

- In a cluster with three or more control planes, the others must be healthy
  enough to keep quorum. Katl refuses the wipe otherwise.
- In a cluster with two control planes, Katl refuses to wipe one whose etcd
  member is down, because the other alone is below quorum. Repairing the node in
  place, selecting an earlier healthy generation or rebooting restores quorum if
  it recovers the node. If none does, KatlOS has no supported way to replace the
  node and keep the cluster: [rebuild the cluster](#rebuild-the-cluster).
- Katl refuses to wipe the only control plane. No KatlOS command replaces it and
  keeps the cluster, and KatlOS cannot restore etcd from a snapshot. If the node
  cannot be repaired, [rebuild the cluster](#rebuild-the-cluster).

### Rebuild the cluster

Rebuilding discards all Kubernetes and etcd state and replaces every node's
system disk, workers included. Data volumes follow their `wipe` setting. Review
the plan, then wipe every node:

```sh
katlctl cluster wipe --config ./cluster.yaml --all --plan
katlctl cluster wipe --config ./cluster.yaml --all
```

Boot every node from installer media, because `katlctl install apply` skips a
node whose installer is not waiting. Then install, save the new node identities
and bootstrap:

```sh
katlctl install apply --config ./cluster.yaml
katlctl context save --config ./cluster.yaml
katlctl cluster bootstrap --config ./cluster.yaml
```

If the old cluster's kubeconfig file is still in place, `cluster bootstrap` stops
and names `--overwrite-kubeconfig`.

`katlctl cluster wipe` reaches each node only at its `management.address`. For a
node that answers only at another address, set its `management.address` in
`cluster.yaml` to that address for the wipe and restore it before
`install apply`. For the only control plane,
`katlctl node wipe NODE --config ./cluster.yaml --endpoint ADDRESS --plan`
prints these steps with that edit.

### Rebuild an unreadable boot selection record

While the record is unreadable, `katlctl node status`, `katlctl node logs` and
`katlctl node generations list` work, and every change to the node is refused.
The status diagnostic names the generation that the node is running. Select
that generation and reboot:

```sh
katlctl node generations list cp-1 --config ./cluster.yaml
katlctl node generations select RUNNING_GENERATION cp-1 --config ./cluster.yaml
katlctl node reboot cp-1 --config ./cluster.yaml
katlctl node status cp-1 --config ./cluster.yaml
```

The selection rebuilds the record with the running generation as the boot
default, and warns that it did so. The record of the previous known-good
generation is lost with the damaged one, so the list shows no boot roles until
then, and a boot trial that was pending is discarded.

The selection is refused in two cases. If a live change promoted another
generation since the node booted, restart the node from its console or
out-of-band management and repeat the steps. If the running generation has not
passed boot health, boot a known-good generation from the boot menu and repeat
the steps. When neither is possible, reinstall the node. A node that still runs
KatlOS 2027.1.1 needs [the repair from installer media](#repair-a-node-that-still-runs-katlos-202711).

### Repair a node that still runs KatlOS 2027.1.1

KatlOS 2027.1.1 cannot rebuild the record, and its status diagnostic says to
reinstall the node. Rewrite the record from installer media instead, which keeps
the node's state and replaces that advice.

This repair was verified on a single control-plane node with the standard kernel,
unencrypted state, a truncated record, no upgrade, trial boot or next boot
pending, and `generations/0` still present. Encrypted state, the LTS kernel,
workers, clusters with several control planes and other kinds of damage have not
been verified.

1. Read the status and note the value under `GENERATION`:

   ```sh
   katlctl node status cp-1 --config ./cluster.yaml
   ```

2. Power the node off and boot the 2027.1.1 installer media. Do not run
   `install apply`. Open a shell on the installer, which has its own SSH host
   key:

   ```sh
   katlctl install ssh --config ./cluster.yaml --node cp-1
   ssh root@192.0.2.11
   ```

3. In that shell, set `G` to the generation from step 1 and rewrite the record:

   ```sh
   set -e
   G=GENERATION_FROM_STATUS
   mkdir -p /mnt/katl-var
   mount /dev/disk/by-partlabel/KATL_STATE /mnt/katl-var
   cd /mnt/katl-var/lib/katl
   test -f generations/$G/spec.json
   test -f generations/0/spec.json
   E=$(sed -n 's/.*"loaderEntryPath": *"\([^"]*\)".*/\1/p' generations/$G/spec.json)
   test -n "$E"
   cp -a boot/selection.json boot/selection.json.damaged
   cat > boot/selection.json <<REC
   {
     "recordType": "katl.boot.selection",
     "recordVersion": 1,
     "payload": {
       "apiVersion": "katl.dev/v1alpha1",
       "kind": "BootSelection",
       "defaultGenerationID": "$G",
       "bootedGenerationID": "$G",
       "generation0FallbackID": "0",
       "defaultBootEntry": "$E",
       "bootedBootEntry": "$E",
       "updatedAt": "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
     }
   }
   REC
   chmod 644 boot/selection.json
   cd /
   sync
   umount /mnt/katl-var
   ```

4. Power the node off, boot it from its system disk, and repeat the status
   command until health is `OK` and Kubernetes is `ready`, which takes a few
   minutes.

### Reinstall a node with an unreadable boot selection record

Use this only when the record cannot be [rebuilt](#rebuild-an-unreadable-boot-selection-record).
Reinstalling replaces the node's
system disk, and data volumes follow their `wipe` setting.

If the node has joined Kubernetes, first remove it from the cluster. For a
control plane, [remove its etcd member](change-cluster-nodes.md#recover-a-failed-control-plane),
then delete the Kubernetes Node through the Kubernetes API. A worker needs only
the second step. Then boot the node from installer media and install it:

```sh
katlctl install apply --config ./cluster.yaml --node cp-1
```

A node that had joined then has its new installation recorded, for the reason
given [above](#replace-the-node), and joins again:

```sh
katlctl context save --config ./cluster.yaml
katlctl node join cp-1 --config ./cluster.yaml
```

For the only control plane, or when Katl refuses the etcd removal because quorum
would be lost, KatlOS cannot keep the cluster.
[Rebuild the cluster](#rebuild-the-cluster), but skip both `cluster wipe`
commands: the wipe is refused while any node cannot report its current
generation, and booting the installer and running `install apply` replaces each
system disk without it.

### Reach a node at another address

If the status says the node is on DHCP because the generation's network
configuration could not be verified, and the node normally uses a static
address, read its current address from the status dashboard on the node's
`tty1` console. `katlctl node status`, `logs`, `generations`, `reboot`,
`upgrade` and `wipe` accept it as `--endpoint ADDRESS`.

While activation has failed, `katlctl cluster apply --node NODE --endpoint
ADDRESS` also treats the address as temporary, not as a move, so
[repairing the node in place](#repair-the-node-in-place) works from there. This
needs the saved context to record the node at the `management.address` that
`cluster.yaml` still has, so leave that address unchanged until the node has
recovered. Otherwise `--endpoint` on `cluster apply` declares an address move, and using it
to change a node that is on its recovery network for another reason is not
supported; this is tracked in #1389. `katlctl node join` has no `--endpoint`. If
the wipe plan for a control plane reports an etcd member identity mismatch, set
`nodes[].kubernetes.address` as the error says.

### What the recovery network does not restore

The recovery network has these limits:

- The node is reachable only if `/var` and `/efi` mount, because
  `katlc-agent` requires both. The console shows boot messages but has no login
  shell.
- SSH key login is not restored, because the authorized keys come from the
  generation that failed to activate. Use `katlctl`.
- A failed activation does not start `katl-boot-deadman.timer`, because
  activation arms it only after it succeeds. `katl-boot-health.service` fails by
  dependency and its `OnFailure=` starts `katl-boot-recovery.service`, which
  asks the boot-state owner to fail the trial. The owner fails it only when a
  trial authority bound to this boot can be read, and otherwise reports the
  failure and changes nothing. How a trial whose candidate failed activation
  resolves is tracked in #1258.

The recovery network does not make the boot healthy: health for that boot stays
`failed`, and a later successful activation removes the recovery files without
reloading networkd. Reboot to return to the generation's own configuration.
A `.link` file applies only to interfaces that appear after the recovery files
are written.

## Volume binding history cannot be read

An apply that erases a disk or partition is refused, even for an unused one, and
the error says that the node's record of bound volumes cannot be read. The
record shows which storage holds the data of a volume that the running
generation may not know about, so Katl cannot tell whether the storage is free.

The error names `--rebind-volume NODE/VOLUME` for each volume the apply erases.
Check what is on the selected storage, then repeat the apply with those flags
only if none of it must be kept:

```sh
katlctl cluster apply --config ./cluster.yaml --node cp-1 \
  --rebind-volume cp-1/VOLUME
```

A reinstall is not needed. The node keeps requiring the flag for later applies
that erase storage. A damaged binding record does not stop generations being
removed or pruned.

## A generation record cannot be read

`katlctl node generations list` shows `record cannot be read`, and the cause,
for a generation whose record is damaged. Katl does not boot it, and cleanup
keeps it. The other generations can still be listed, selected and removed, and
the node still accepts changes and upgrades.

Remove it once you no longer need to inspect it:

```sh
katlctl node generations list cp-1 --config ./cluster.yaml
katlctl node generations remove GENERATION cp-1 --config ./cluster.yaml
```

The list says why a generation is protected when it cannot be removed. If the
damaged generation is running, the boot default or the next boot, move the node
to a readable generation first:

```sh
katlctl node generations select OTHER cp-1 --config ./cluster.yaml
katlctl node reboot cp-1 --config ./cluster.yaml
katlctl node generations remove GENERATION cp-1 --config ./cluster.yaml
```

While the damaged generation is running or next to boot, `katlctl node status`
names it and leaves out extension status. While it is running, status also
leaves out volume status.

Select without `--one-shot`: a node cannot return to a damaged boot default, so
that is refused. Until the node has moved, a host upgrade is refused while the
boot default or next boot has a damaged `spec.json`, because the root slot it
boots from is unknown.

A record can also be damaged or lost while a configuration apply or host upgrade
waits for its trial boot.

- If it is the fallback's, run `katlctl node reboot`. A healthy candidate is
  promoted. A failed candidate leaves recovery required unless the boot default
  or the running generation can still take over; Katl does not search the other
  generations, so select a healthy one and reboot. Then remove the
  damaged generation. If the node comes back on the damaged generation, choose
  the trial's generation from the boot menu.
- If it is the candidate's and the node has not rebooted yet, the trial is
  abandoned and the node stays on its boot default. Remove the damaged
  generation and apply again.

If the damaged file is the generation's `spec.json`, Katl cannot tell which
volumes it had bound. Removing it does not lose that caution: later applies that
erase storage require `--rebind-volume`, as described under
[volume binding history](#volume-binding-history-cannot-be-read), until the
node is reinstalled.

## Required link reconfigured

If systemd-networkd reports no carrier on a required link for 20 seconds while
sysfs reports carrier up (`carrier=1`, `operstate` up), the link gets no DHCP
lease. KatlOS then reconfigures that link once per boot, and the boot-health
diagnostic in `katlctl node status` reports the attempt for the rest of the
boot, for example:

```text
Required link enp1s0 was reconfigured once in this boot after systemd-networkd reported no carrier while sysfs reported carrier up. No action is needed while the node is healthy
```

If the node is healthy, no action is needed. If the line says the link could
not be reconfigured, or that the result was not recorded, read the
link-recovery journal:

```sh
katlctl node logs cp-1 --config ./cluster.yaml -u katl-link-recovery.service
```

If the agent is unreachable, run `journalctl -b -u katl-link-recovery` on the
console instead. If the link stays offline, reboot the node with
`katlctl node reboot cp-1 --config ./cluster.yaml`, or from the console when
the link carries the only management path. KatlOS makes no second attempt in
the same boot.

## Reporting

Follow the [support-boundary reporting checklist](../support.md#report-a-problem).
Redact bearer tokens, private keys, kubeconfigs, join commands, certificate
material, registry credentials, and workload secrets. Use GitHub private
vulnerability reporting for security-sensitive findings.
