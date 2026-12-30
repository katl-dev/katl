# kubeadm Config Input Design

Status: current design.

This document defines how Katl accepts kubeadm configuration without hiding
kubeadm behind a lossy abstraction and without letting users write arbitrary
runtime `/etc` content.

Katl renders validated kubeadm input into Kubernetes-capable generations. Node
configuration and normal `katlc apply` do not decide whether a node runs
`kubeadm init` or `kubeadm join`. An explicit operator action, such as
`katlctl cluster bootstrap`, may ask `katlc` to prepare kubeadm-ready candidate
generations and then coordinate kubeadm init/join.

[External workers](../operations/external-workers.md) use a separate
enrollment contract: explicit external ownership, native kubelet configuration,
and a transient CA-pinned bootstrap kubeconfig. Kubelet owns CSR submission and
client certificate rotation; the external cluster owns approval, renewal policy,
and add-ons. Katl reuses generation preparation and input persistence, but never
invokes kubeadm or creates cluster-side kubeadm configuration in this mode.
Configuration apply renders the selected native kubelet input locally. Kubernetes
upgrades reuse payload activation and generation promotion while validating the
external API version and bypassing kubeadm cluster operations. Both paths derive
control-plane ownership from persisted configuration before selecting execution.

## Decision

The ordinary path is Katl-owned complete kubeadm configuration selected from a
node's compiled role, derived from `controlPlane`. The bounded advanced path
adds one native input to `ClusterConfig` without exposing Katl's internal names
or references:

```yaml
spec:
  kubernetes:
    version: v1.36.1
    kubeadm:
      configFile: ./kubeadm.yaml
      patchesDir: ./kubeadm-patches
```

The paths are resolved relative to the `ClusterConfig` file and embedded into
the compiled `.katlcfg`. They are not runtime host paths. `patchesDir` is
optional; setting it requires `configFile`.

`kubeadm.yaml` is native kubeadm YAML, not YAML embedded as a
string inside Katl YAML:

```yaml
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
clusterName: katl
networking:
  podSubnet: 10.244.0.0/16
  serviceSubnet: 10.96.0.0/12
---
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
cgroupDriver: systemd
```

Katl renders the selected config into generated confext under:

```text
/etc/katl/kubeadm/control-plane/config.yaml
/etc/katl/kubeadm/control-plane/patches/
/etc/katl/kubeadm/worker/config.yaml
/etc/katl/kubeadm/worker/patches/
```

Katl splits the native documents by role. Control-plane input contains
`InitConfiguration`, `ClusterConfiguration`, and any common kubelet or
kube-proxy document. Worker input contains `JoinConfiguration` and common
documents. Missing role documents, the selected Kubernetes version, the
containerd CRI socket, and safe patch paths are supplied by Katl. Control-plane
join material is derived from the selected init input. Tokens, discovery
hashes, and certificate keys are injected only by the accepted bootstrap
operation and are never read from ClusterConfig.

Operator-authored kubeadm YAML omits values already owned by Katl:

- `ClusterConfiguration.kubernetesVersion` comes from
  `spec.kubernetes.version`.
- `ClusterConfiguration.controlPlaneEndpoint` is injected for bootstrap; a
  conflicting authored value is rejected.
- The selected endpoint hostname, `127.0.0.1` and the advertised VIP are added
  once to `ClusterConfiguration.apiServer.certSANs` in the rendered init config.
  A later control-plane config apply compares only the operator's SANs.
- kubelet `node-ip`, `InitConfiguration.localAPIEndpoint.advertiseAddress`,
  and control-plane join
  `JoinConfiguration.controlPlane.localAPIEndpoint.advertiseAddress` come from
  the optional exact `nodes[].kubernetes.address`; conflicting native values
  are rejected.
- `InitConfiguration` and `JoinConfiguration`
  `nodeRegistration.criSocket` default to containerd.
- `InitConfiguration.nodeRegistration.taints` defaults to `[]`, so control
  planes stay schedulable. Node taints and labels belong in ClusterConfig:
  Katl renders `nodes[].kubernetes.taints` into `nodeRegistration.taints` and
  `nodes[].kubernetes.labels` into the kubelet `node-labels` argument for each
  node, and rejects native values for either. Inline kubeadm input that sets
  any of these fields is accepted, Katl replaces the values, and planning warns
  which fields it replaced.
- `KubeletConfiguration.volumePluginDir` is enforced as
  `/var/lib/kubelet/plugins/volume/exec`.
- `KubeletConfiguration.systemReserved.memory` defaults to `1Gi` when omitted
  and remains operator-overridable in the common or per-node native kubelet
  input.

The input path always holds the node's kubeadm input, whatever the operation. Bootstrap renders the config that `kubeadm init` reads, with the cluster endpoint, its SANs and the delegated health phase, as a separate file in the bootstrap generation. A join reads its temporary join config. Node-local `katlc` operation wrappers run:

```text
kubeadm init --config /etc/katl/bootstrap/kubeadm-init.yaml
```

or:

```text
kubeadm join --config /etc/katl/kubeadm/worker/config.yaml
```

Operators and tests do not run kubeadm directly as Katl-managed bootstrap. They
request an explicit bootstrap or join operation, and node-local `katlc` runs
kubeadm under the accepted `OperationRecord`. Manual kubeadm remains out of
band unless a later explicit import or repair operation records and validates
that state. Kubeadm-aware operations remain explicit operator actions and are
never implied by node configuration, install manifest processing, normal
generation activation, or the kubeadm-ready target.

## API Boundary

Katl owns:

```text
complete default control-plane and worker kubeadm input
internal profile naming and role selection
ClusterConfig-relative file resolution and bundle embedding
kubeadm config parsing and compatibility validation
safe render paths under /etc/katl/kubeadm/
generated confext staging and generation selection
```

The complete default keeps kube-proxy enabled, permits scheduling on
control-plane nodes, configures `10.244.0.0/16` as the Pod subnet so a
Kubernetes-IPAM CNI can bring a newly bootstrapped cluster into service, and
declares kubeadm's conventional `10.96.0.0/12` Service subnet. An
operator-supplied `ClusterConfiguration` replaces that default document rather
than being silently supplemented with Katl policy.

Kubeadm owns:

```text
bootstrap action semantics
/etc/kubernetes output
control-plane static pod manifests
certificates and kubeconfigs
kube-system kubeadm and kubelet ConfigMaps
kubeadm upgrade and reconfiguration behavior
```

The greenfield stacked-etcd ownership and data policy for kubeadm control-plane
bootstrap is defined in
`docs/internal/stacked-etcd-bootstrap-data-policy.md`.

The operator owns:

```text
optional native kubeadm settings and patches
when to run kubeadm init or join
when to run kubeadm upgrade or other cluster reconfiguration
cluster add-ons, CNI, GitOps, workloads, and ongoing Kubernetes lifecycle after
bootstrap
```

## Validation

Katl parses the referenced kubeadm YAML as multi-document YAML and rejects
inputs that violate the runtime OS boundary.

Allowed document families for the first implementation:

```text
kubeadm.k8s.io/v1beta4 InitConfiguration
kubeadm.k8s.io/v1beta4 JoinConfiguration
kubeadm.k8s.io/v1beta4 ClusterConfiguration
kubelet.config.k8s.io/v1beta1 KubeletConfiguration
kubeproxy.config.k8s.io/* KubeProxyConfiguration, when kube-proxy tests need it
```

Unknown document kinds should fail validation until there is a concrete test or
user need. The kubeadm API version must be compatible with the selected
Kubernetes sysext. When the sysext Kubernetes minor changes, Katl should
validate or require review of the kubeadm config API version instead of silently
reusing an old schema.

Katl should reject kubeadm config or patches that try to own Katl-managed,
immutable, or kubeadm-output paths. Denied host paths include:

```text
/etc/kubernetes
/etc/passwd
/etc/shadow
/etc/group
/etc/gshadow
/etc/sudoers
/etc/sudoers.d
/etc/pam.d
/etc/security
/etc/ssh
/usr
/boot
/efi
/run
/var/run
/tmp
/var/lib/katl/generations
/var/lib/katl/kubernetes
/var/lib/containerd
/var/lib/kubelet
```

`kubeadmconfig.ValidateHostPaths` owns this list, and the config compiler, the
patch checks and the live plan all call it. Cleaning the path first means a
`..` element cannot reach a denied path. The check refuses YAML anchors,
aliases, merge keys and duplicate keys in kubeadm input and patches, because
they would let a value or a `readOnly` setting come from somewhere the check
does not read.

`/run` is denied except for secret-file sets (ADR-021). A path at or below
`/run/katl/secret-files/<set>` is accepted only when `<set>` is declared for
the node, written without `..`, and used as the `hostPath` or `mountPath` of a
volume with `readOnly: true` or as the value of a control-plane component's
`extraArgs` entry. Writable volumes, the `/run/katl/secret-files` directory
itself, undeclared sets, kubelet arguments and every other `/run` path stay
denied. Callers declare no sets yet.

Kubeadm may create output under `/etc/kubernetes` at runtime. Katl-generated
confext must not pre-create or overwrite that output.

For kubeadm patches, Katl copies only regular files from the declared
`patchesDir`, rejects path traversal and symlinks, and renders them under the
selected role directory. Operator input omits `patches.directory`; Katl writes
the role-specific `/etc/katl/kubeadm/<role>/patches` path while compiling the
bundle. Control-plane profiles receive the full patch set; worker profiles
receive only `kubeletconfiguration` patches. Arbitrary patch directories are
not accepted.

For kubeadm `extraVolumes` or other host-path-like fields, Katl should allow
only paths that are already part of the kubeadm contract or explicitly
allowlisted for a tested scenario. Any hostPath under the denied path list must
fail validation.

Operators should omit `kubernetesVersion`; Katl writes the version selected by
`spec.kubernetes.version`. A redundant matching value remains valid, while a
conflict fails before install or runtime config activation. For first install,
the selected payload version comes from Katl bootstrap intent and the exact
matching Kubernetes payload bundle fetched and verified by `katlc`. Release
compatibility resolution selects the bundle outside native kubeadm YAML; no
catalog references or sentinel values are written into it.

The CRI socket defaults to containerd's socket and any different value is
rejected until Katl intentionally supports another runtime. Control-plane
registration taints are defaulted empty; users configure node labels and taints
through ClusterConfig rather than duplicating that intent in native kubeadm
YAML. They take effect when the node registers with Kubernetes at init or join;
Katl records later changes but does not update an existing Node.

## Rendered Files

Generated confext renders kubeadm input files as regular read-only config under
`/etc/katl`:

```text
/etc/katl/kubeadm/<role>/config.yaml
/etc/katl/kubeadm/<role>/patches/<patch-files>
```

Suggested modes:

```text
directories: 0755 root:root
config.yaml: 0644 root:root
patch files: preserve executable bit only if kubeadm requires it; otherwise 0644
```

Rendered kubeadm input is not secret storage by default. Bootstrap tokens,
certificate keys, and other sensitive values should be handled through a later
secret input design or injected at operator action time, not committed into the
default Katl config repository format.

## Desired Input And Live Drift

A runtime configuration update can change the desired kubeadm input:

```text
new Katl YAML/configuration
katlctl validates and compiles the bounded native kubeadm input
katlc renders a new generated confext generation
/etc/katl/kubeadm/<role>/config.yaml changes after activation
```

That does not reconfigure a running cluster by itself.

Katl owns the desired kubeadm/kubelet input it renders under `/etc/katl`.
Kubeadm and kubelet own the live state derived from that input. Normal Katl
generation activation must not reconcile, overwrite, or roll back live
kubeadm/kubelet state.

Bootstrap selects desired input from the operation's recorded source generation,
including configuration applied before Kubernetes initialization. Acceptance
pins the native input digest after projecting the selected node address. Init,
temporary join configuration, rendered candidate files, and the candidate's
durable desired configuration all consume that same snapshot. Reconstruction
checks the recorded generation and digest before mutation. Missing legacy input
can use the generation reader's installation fallback; corrupt selected input
or broken ancestry cannot.

Installed cluster intent retains node identity, installation provenance, legacy
profile aliases that still map to the selected input, and the existing
Kubernetes payload-version compatibility restriction. It does not override a
generation's selected kubeadm configuration or receive copies of later applies.
Health-only continuation reuses the prepared candidate and never reruns native
kubeadm. A receipt without a pinned input digest requires the candidate's own
local snapshot to match the recorded source generation; missing or conflicting
proof requires repair.

Live kubeadm cluster state lives in Kubernetes objects and node-local kubeadm
outputs, including:

```text
kube-system/kubeadm-config ConfigMap
kube-system/kubelet-config ConfigMap
/etc/kubernetes/manifests
/etc/kubernetes/admin.conf
/etc/kubernetes/pki
/var/lib/kubelet/config.yaml
/var/lib/kubelet/kubeadm-flags.env
/var/lib/etcd
kubeadm-managed Kubernetes API objects
```

Applying desired kubeadm changes to a running cluster must be an explicit
kubeadm-aware operator action. Later `katlctl` commands may request node-local
`katlc` planning or execution, but `katlc` must report which kubeadm and
Kubernetes objects will change and the action must not be hidden inside normal
confext activation.

The same rule applies during Kubernetes upgrades. Rendering new desired kubeadm
or kubelet input into a candidate generation does not make that input live by
itself. A version transition or reconfiguration becomes live only through an
explicit kubeadm-aware operation that records kubeadm phases, mutation evidence,
target kubeadm access, kubelet activation gates, and recovery status.

When rendered desired input differs from live state, Katl reports drift and
records that an explicit kubeadm-aware action is required. The drift report is
advisory until an operator runs a bootstrap, join, upgrade, reset, or
reconfiguration operation.

The supported v0.1 live control-plane reconfiguration surface, serial rollout,
and rollback boundary are defined by
`docs/internal/adrs/adr-010-kubeadm-control-plane-config-operation.md`.

### Effective kubelet configuration

Bundles require the `shared-kubelet-base-v1` installer feature only when a
serialized node input carries the shared-base marker. Selecting a plain node
does not inherit a requirement from an unused node-local input. The bundle
schema remains version 1; installers that do not recognize this feature reject
the bundle before accepting it.

Installer support alone does not prove that the selected runtime implements
these semantics. The runtime declares `shared-kubelet-base-v1` as a node
capability in its [target facts](adrs/adr-020-external-extension-abi.md#target-facts),
or, when it predates capabilities there, in
`/usr/lib/katl/configuration-capabilities-v1`. Before disk planning or
preparation, the installer reads the declaration from the verified runtime root
squashfs, and host upgrade and generation selection read it from the target's
root before anything changes. Each requires the exact name for marked input.
The declaration belongs to the runtime source, including when an image
assembler uses an overridden runtime artifact. Both explicit runtime selection
and the installer media default use the same check. Plain and retained unmarked
inputs do not require this declaration.

When older installer media rejects this feature, use installer media from the
KatlOS release matching `katlctl` and repeat `katlctl install apply`. If an older
installed node rejects `sharedKubeletBase` during configuration validation,
upgrade its runtime before repeating the apply. Katl preserves the rejection
and does not strip the marker or retry with reduced semantics.

The selected plan keeps the unpatched shared `KubeletConfiguration` in its
Config document. Ordinary native patches retain their relative paths under
`patches/00-native`; the node-local merge patch under `patches/10-node`
contains only explicitly authored overlay fields. Native kubeadm traversal
therefore applies the overlay after the complete ordinary patch tree during
bootstrap, refresh, and upgrade.

For a Katl-managed init operation, Katl adds `wait-control-plane` to the rendered
`InitConfiguration.skipPhases` while preserving operator-selected skips. Native
kubeadm still runs the other init phases, applies patches once, and uploads the
unpatched shared kubelet base. Its internal wait reads that base rather than
the patched local kubelet configuration, so it cannot own readiness when a node
disables or changes its kubelet health endpoint.

Katl owns the post-kubeadm health gate before generation promotion: kubelet must
be active, the local API must pass `/readyz`, and all local control-plane static
pods must report `ContainersReady`. Container probe results remain meaningful
before CNI installation, when NodeLifecycle can mark the mirror pods' `Ready`
condition false. Node readiness remains a separate requirement for status and
upgrade workflows. The existing two-minute post-kubeadm health budget and safe
continuation after a failed gate apply; native API writes retain kubeadm's
configured `kubernetesAPICall` timeout. The stored desired input, its digest,
the shared kubelet document, and join behavior are unchanged by this delegation.

An online refresh captures its health requirement before any external mutation.
When a shared upload is needed, the coordinator validates the selected input and
uploads the base. Refresh then renders the effective local configuration through native
`kubeadm upgrade node phase kubelet-config --dry-run`. The private dry-run
directory carries the actual node instance configuration or legacy kubeadm
flags. Preview and apply use the same operation-owned patch tree. Katl compares
the complete canonical native output with the local file for no-op detection
and again after a write. An interrupted restart still requires convergence,
even when the file already matches.

Only a shared upload consumes the selected bootstrap document. Other refreshes
use the authoritative cluster ConfigMaps and do not require join discovery
credentials.

The preview runs after a required shared upload so native JSON patch tests see
the intended base. These phases do not form an atomic cluster transaction. If
the shared upload succeeds and a local patch fails, the valid base remains
uploaded and the operation reports that repair is required. Correcting the
source and repeating `katlctl cluster apply` completes the local transition.

`SharedKubeletBase` records that the selected plan uses this representation.
Previously published bundles can contain node-local fields projected into the
Config document. Both bootstrap init and online shared uploads require the
marker when the selected input has a node-local overlay, and bind that plan to
the requested config identity. Older installed inputs can lack persisted
ownership metadata. Matching node metadata from the selected source generation
can identify these as node-local and require regeneration; it cannot grant
permission to publish a shared base. An ambiguous retained bundle must be
regenerated from its original ClusterConfig source; the shared base cannot be
reconstructed safely from the projected document.

Rolling back rendered `/etc/katl/kubeadm/<role>/config.yaml` restores desired
input only. It does not restore kubeadm output, kubelet runtime config, etcd
contents, or kubeadm-managed ConfigMaps. Applying or undoing those live changes
requires an explicit kubeadm-aware operation.

## Test Harness Use

The single-node API smoke should use a ClusterConfig with bounded native
kubeadm input and then drive the same explicit bootstrap path used by operators:

```text
run katlctl cluster bootstrap against the installed generation 0 node
verify the bootstrap operation asks katlc to create and activate generation 1
wait for katl-kubeadm-ready.target before kubeadm runs
verify /etc/katl/kubeadm/control-plane/config.yaml exists
run kubeadm init through the node-local katlc bootstrap operation with that
  rendered config
assert kubeadm output under projected /etc/kubernetes
assert kubectl can reach /readyz
```

This keeps the smoke test honest: Katl proves it can deliver validated kubeadm
input and a kubeadm-ready OS; `katlctl` proves the explicit control-client
boundary; kubeadm proves it can bootstrap the control plane.

## Deliberate Boundaries

- ClusterConfig exposes one cluster-wide native file and patch directory, not
  multiple named objects or per-node references.
- Katl writes the concrete selected Kubernetes version; native sentinel values
  are not accepted.
- Bootstrap tokens, discovery hashes, and certificate keys remain operation
  inputs and are never stored in source configuration.
- Accepting desired native input does not expand the supported live
  reconfiguration allowlist in ADR-010.
