# Defragment stacked etcd

Defragment etcd to return unused database space to the filesystem after etcd
has compacted old revisions. Use the ClusterConfig and management credentials
for your running KatlOS cluster.

## Inspect and reclaim space

1. Compare **DB SIZE** and **IN USE** for each member. A large difference
   indicates space that defragmentation can reclaim.

   ```sh
   katlctl cluster etcd members --config ./cluster.yaml
   ```

2. Choose a maintenance window. Defragmentation temporarily blocks reads and
   writes on the member being defragmented and can briefly delay Kubernetes
   API requests, particularly while the leader is being defragmented. Run one
   defragmentation at a time and wait for control-plane joins, upgrades, or
   other maintenance on any node to finish first.

3. Defragment all members.

   ```sh
   katlctl cluster etcd defrag --config ./cluster.yaml
   ```

   The coordinator checks every member's health before and between
   defragmentations. It selects followers in node-name order and defragments the
   current leader last, updating the remaining order if leadership changes.
   Progress on stderr shows the initial order and each member's before and
   after sizes in bytes. The stdout summary reports the number of completed
   members and total bytes reclaimed.

4. Run `katlctl cluster etcd members --config ./cluster.yaml` again to inspect
   the new sizes. A repeat defragmentation is safe and generally reclaims
   little space until more history has been compacted.

To reclaim space on a single node, include its name. The same cluster-wide
health checks apply.

```sh
katlctl cluster etcd defrag cp-2 --config ./cluster.yaml
```

By default, the command uses the first configured control-plane node in
name order. Use `--coordinator cp-2` to choose a different control plane.
`--timeout` defaults to 45 minutes.

## Recover from a `NOSPACE` alarm

etcd raises `NOSPACE` when its database reaches its space quota, and then
rejects writes until the alarm is cleared. kube-apiserver cannot compact old
revisions in that state, so defragmentation alone does not free enough space.

1. Take a snapshot first. Recovery permanently discards etcd's history of
   earlier revisions, and the snapshot keeps it. See
   [Back up etcd](back-up-etcd.md).

   ```sh
   katlctl cluster etcd snapshot --config ./cluster.yaml --output etcd-before-recovery.db
   ```

2. Defragment all members. A node name cannot be given.

   ```sh
   katlctl cluster etcd defrag --config ./cluster.yaml
   ```

   The command compacts history up to the current revision, defragments every
   member, and then clears the alarm. Current Kubernetes objects are kept.
   Watches and paginated lists in progress start again, as they do after
   routine compaction. Progress on stderr names the compacted revision, and the
   summary ends with `compacted-revision=N cleared-alarm=NOSPACE`.

The coordinator must run a KatlOS release with this recovery; an earlier one
refuses and reports the alarm. The alarm stays set if a step fails, and the
same command can be rerun.

### When the data does not fit the quota

The command also leaves the alarm set, and says that the data does not fit the
quota, if a member is still at its quota after defragmentation. etcd rejects
new and changed objects in this state but still accepts deletions, so free
space by deleting Kubernetes objects you no longer need. The same applies when
the alarm returns soon after a recovery.

1. Find the resource types with the most objects.

   ```sh
   kubectl get --raw /metrics | grep '^apiserver_storage_objects' | sort -k2 -g -r | head
   ```

2. Delete objects you no longer need, such as large or accumulated ConfigMaps,
   Secrets or custom resources. Delete whatever creates them too, or it
   creates them again once the alarm clears. An object with finalizers stays
   until its finalizers are removed, and removing them is a change that etcd
   rejects, so choose objects without them.

3. Run the recovery again. It compacts the deleted objects out of history,
   defragments, and clears the alarm once every member is under quota.

   ```sh
   katlctl cluster etcd defrag --config ./cluster.yaml
   ```

Katl cannot raise the etcd space quota of a running cluster.

## Recover from a refusal or interruption

The command refuses while a `CORRUPT` or unrecognised etcd alarm is active, a
learner is still joining, a member is unhealthy for a reason other than
`NOSPACE`, or another agent operation is active on the coordinator. Follow the
error's recovery guidance and inspect the members before retrying.

If a run stops partway through, the error lists completed and untouched
members based on the progress the workstation received. If the connection
was interrupted, the agent may have started a defragmentation that etcd is
still finishing. Wait for the cluster to be healthy, then rerun the same
command.
