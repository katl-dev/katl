# Run Kubernetes pods with gVisor

The KatlOS 2026.11.9 x86-64 gVisor bundle adds the containerd runtime handler `runsc`. Pods opt in through a Kubernetes RuntimeClass. Ordinary pods continue to use the node's default runtime, `crun`.

## Select gVisor on a node

Add this fragment to the existing node entry under `spec.nodes` in your ClusterConfig. You can include the same entry when installing a fresh node.

```yaml
systemExtensions:
  - bundle: ghcr.io/katl-dev/katl/extensions/gvisor:20261207.2-katl.1
```

For an installed node, replace `worker-1` with the selected node's name. Preview the change, then apply it to stage both images. Wait until the drain succeeds before rebooting the node. After the reboot, check that gVisor is active before resuming scheduling.

```sh
katlctl cluster apply --node worker-1 --config ./cluster.yaml --plan
katlctl cluster apply --node worker-1 --config ./cluster.yaml
kubectl drain worker-1 --ignore-daemonsets
katlctl node reboot worker-1 --config ./cluster.yaml
katlctl system-extension status --node worker-1 --config ./cluster.yaml
kubectl uncordon worker-1
```

Label the node after it reports gVisor active. Add the label to each node where you have activated gVisor.

```sh
kubectl label node worker-1 katl.dev/gvisor=true
```

Save the following RuntimeClass as `gvisor.yaml`, then run `kubectl apply -f gvisor.yaml`. The scheduler uses the label to select nodes with the `runsc` handler.

```yaml
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: gvisor
handler: runsc
scheduling:
  nodeSelector:
    katl.dev/gvisor: "true"
```

Verify the handler by running a pod with `runtimeClassName: gvisor` and checking for gVisor in the pod's kernel log.

```sh
kubectl run gvisor-check --image=docker.io/library/busybox:1.37 --restart=Never \
  --overrides='{"spec":{"runtimeClassName":"gvisor"}}' --command -- dmesg
kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod/gvisor-check --timeout=120s
kubectl logs gvisor-check | grep -i gVisor
kubectl delete pod gvisor-check
```

Run `katlctl cluster apply --node worker-1 --config ./cluster.yaml` again with the same selection. The unchanged configuration reuses the active generation.

## Remove gVisor from a node

Remove the bundle selection from the node's ClusterConfig and preview and apply the change. Remove the scheduling label before draining so gVisor workloads can move to other labeled nodes. Wait for the drain to finish before rebooting.

```sh
katlctl cluster apply --node worker-1 --config ./cluster.yaml --plan
katlctl cluster apply --node worker-1 --config ./cluster.yaml
kubectl label node worker-1 katl.dev/gvisor-
kubectl drain worker-1 --ignore-daemonsets
katlctl node reboot worker-1 --config ./cluster.yaml
katlctl system-extension status --node worker-1 --config ./cluster.yaml
kubectl uncordon worker-1
```

After the reboot, the extension list omits gVisor. On the node, `containerd config dump` shows `crun` as the default runtime and no `runsc` handler.

## Build and verify the bundle

Run the builder in the Katl development shell. The build records the SHA-256 of the resulting sysext and confext after extracting them and checking the files.
The bundle uses the upstream [gVisor 20261207.2 release](https://github.com/google/gvisor/releases/tag/release-20261207.2). The recipe pins the upstream SHA-512 and the SHA-256 of the same x86-64 archive. The bundle includes the upstream Apache-2.0 license.

```sh
nix develop -c env SOURCE_DATE_EPOCH=0 scripts/build-system-extension gvisor
nix develop -c env SOURCE_DATE_EPOCH=0 scripts/build-system-extension gvisor --pack-only
```

The release branch workflow publishes the checked bundle when its version is added or updated on that branch. Pull requests run the same build and in-memory OCI pack.
