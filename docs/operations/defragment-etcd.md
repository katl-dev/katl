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

## Recover from a refusal or interruption

The command refuses while any etcd alarm is active, a learner is still
joining, a member is unhealthy, or another agent operation is active on the
coordinator. Follow the error's recovery guidance and inspect the members
before retrying.

If a run stops partway through, the error lists completed and untouched
members based on the progress the workstation received. If the connection
was interrupted, the agent may have started a defragmentation that etcd is
still finishing. Wait for the cluster to be healthy, then rerun the same
command.
