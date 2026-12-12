# ADR-021: Secret files are a node-local encrypted store outside generations

Status: accepted.

Date: 2026-12-12.

## Context

Operators need to place secret-bearing native files on KatlOS nodes: a
kube-apiserver `EncryptionConfiguration`, a WireGuard private key, registry
credentials, or a credential an extension reads. They already keep those
secrets in 1Password, Vault, SOPS or local files, and they need a node to boot
and recover without reaching that provider.

ADR-011 carries native files as generation-scoped confext and explicitly
excludes secrets. Two properties of that contract make it the wrong carrier:

```text
resolved bytes are copied into the .katlcfg bundle, install material,
  /var/lib/katl/install/manifest.json, every generation manifest, the
  confext tree, config-apply request copies and operation records

selecting an earlier generation restores the earlier files
```

The second property is a correctness defect for secrets, not only an exposure:
restoring an obsolete kube-apiserver encryption configuration after a key
rotation makes objects encrypted with the newer key unreadable.

The install handoff is plaintext HTTP on the trusted installer network and the
installer environment has no access to the installed system's credential key.
The runtime management API is gRPC that uses the cluster's management
authentication mode: mutually authenticated TLS 1.3 with `mtls`, or no
transport encryption with `trusted-network`.

## Decision

ClusterConfig declares secret files under `hostConfiguration.secretFiles`.
ClusterConfig, the config bundle, generations and operation records carry only
a descriptor of each secret file: its set name, file names and modes, never its
bytes or a digest of its bytes.

`katlctl` resolves each file's bytes on the workstation, from an environment
variable or a local file, at the moment it submits to a node. It sends them only
over the management API.

Each node keeps one secret store, independent of generations, at
`/var/lib/katl/secret-files`. The store holds each file as a credential
encrypted on that node with `systemd-creds`. At boot and after every change,
Katl decrypts the store into the memory-backed directory
`/run/katl/secret-files/<set>/`. Consumers read that directory, or load a file
from it with native `LoadCredential=`.

Provisioning only adds or replaces sets. A set leaves the store when a
committed generation no longer declares it. Generation selection, rollback and
KatlOS upgrade otherwise never read or change the store, so an earlier
generation sees the current secrets, not the ones it was created with. The
external source stays the authority for every secret.

## Operator Workflow

The first consumer is Kubernetes encryption at rest. The operator keeps the
`EncryptionConfiguration` in 1Password and starts from installer media booted on
three control-plane nodes.

```yaml
spec:
  nodes:
    - name: cp-1
      controlPlane: true
      hostConfiguration:
        secretFiles: &apiserverEncryption
          kube-apiserver-encryption:
            files:
              - name: encryption.yaml
                source:
                  env: KATL_APISERVER_ENCRYPTION
    - name: cp-2
      controlPlane: true
      hostConfiguration:
        secretFiles: *apiserverEncryption
```

The kubeadm `ClusterConfiguration` consumes the file natively:

```yaml
apiServer:
  extraArgs:
    - name: encryption-provider-config
      value: /run/katl/secret-files/kube-apiserver-encryption/encryption.yaml
    - name: encryption-provider-config-automatic-reload
      value: "true"
  extraVolumes:
    - name: katl-secret-apiserver-encryption
      hostPath: /run/katl/secret-files/kube-apiserver-encryption
      mountPath: /run/katl/secret-files/kube-apiserver-encryption
      readOnly: true
      pathType: Directory
```

```text
$ export KATL_APISERVER_ENCRYPTION='op://homelab/apiserver-encryption/config'
$ op run -- katlctl install --config cluster.yaml
  installs each node, waits for its first boot over the management API, then
  provisions its secret files and reports, per node:
    secret files: kube-apiserver-encryption provisioned (key: tpm2+host)

$ op run -- katlctl cluster bootstrap --config cluster.yaml
  checks that every control-plane node has the declared secret files
  materialised before kubeadm init or join, provisioning any that are missing

$ op run -- katlctl node join cp-3 --config cluster.yaml
  provisions cp-3's secret files, then joins it with the same check

$ katlctl node status cp-1
  secret files: kube-apiserver-encryption ready (1 file, key: tpm2+host)
```

`op run` resolves the `op://` reference into the environment of `katlctl` only.
Vault (`vault kv get -field=...`), SOPS (`sops exec-env`) and a local file
work the same way, and Katl has no provider integration.

Routine changes use the same commands:

```text
$ op run -- katlctl cluster apply --config cluster.yaml
  unchanged secret files: no mutation
  changed contents: replaced atomically on each selected node, and consumers
    that watch the file, such as kube-apiserver with automatic reload, reload
  a set removed from the config: removed by the node when the generation
    that no longer declares it is committed, which for a next-boot change is
    after the reboot that promotes it

$ katlctl cluster apply --config cluster.yaml       # without op run
  error: secret file kube-apiserver-encryption/encryption.yaml reads
  environment variable KATL_APISERVER_ENCRYPTION, which is not set; run the
  command with the secret available, for example under 'op run --'
  (no node was changed)
```

A node that reboots with the provider unreachable materialises its secrets from
the local store. A node that cannot decrypt its store reports the failure and
the command that repairs it:

```text
$ katlctl node status cp-1
  secret files: kube-apiserver-encryption unavailable: the node credential key
  changed since it was provisioned; run 'katlctl cluster apply --config
  CLUSTER.yaml --node cp-1' with the secret available to provision it again
```

## Configuration

`hostConfiguration.secretFiles` follows the merge rules of
`hostConfiguration.fileSets`: it may appear under `spec.defaults` or on a node,
sets are keyed by name, a node set replaces an inherited set of the same name,
and `state: absent` removes an inherited set.

```yaml
secretFiles:
  <set>:
    files:
      - name: <file>
        source:
          env: <VARIABLE>   # exactly one of env or file
          file: <path>      # relative to the ClusterConfig source root
        mode: "0400"        # 0400 (default) or 0600
    state: present          # or absent
```

Set and file names are lower-case DNS labels with `.` and `_` permitted in file
names; they name the materialised path, so they need no collision rules: Katl
owns `/run/katl/secret-files` and nothing else may write there. An operator
does not choose a destination path. A fixed namespace keeps every secret off
Katl-owned and generation-scoped paths, and a native consumer accepts a path or
a credential, so a chosen path would add collision and ownership rules without
adding capability.

Every file is owned by `root:root` in a `0700` directory. A consumer that runs
as another user receives the file through `LoadCredential=` in its own unit,
which systemd delivers with the unit's ownership; Katl does not offer group
ownership.

A `file` source uses the same source-root rules as file-set sources: relative,
no escape, no symlinks. Variables must be named `[A-Z_][A-Z0-9_]*`. An unset or
empty variable, a missing file, or content larger than 64 KiB per file or 1 MiB
per node is an error before any node is changed.

`katlctl config validate` reads every source of every node's effective
configuration, applying the same readers and size caps as submission, and
discards the bytes: it proves availability only, so a validate that passes
means submission will not fail on a source. Bytes are therefore read at validate
and at submission. `config add-node` edits the file and submits nothing, so it
does not read sources and succeeds with an unset variable.

Secret content is opaque. Katl does not template it. Composition of several
values belongs to the provider tool, such as `op inject`, `vault agent`
templates or SOPS, whose output `katlctl` reads as one variable or file. Sprout
templating inside Katl was considered and rejected: the provider tools already
compose values, and a second template language would put secret-handling
policy in Katl.

## Bundle, Request and Record Contents

The config bundle records each set's name, state, file names, modes and source
kind and reference (variable name or relative path). Source references are not
secret, and nodes never resolve them. The bundle never holds the bytes, and no
persisted Katl artifact holds a digest of them: a digest of a low-entropy
secret is a guessable copy of it. Unlike a file-set source, a secret-file source is
never replaced by its content in the normalized source the bundle retains, or in
the source digest computed from it.

`katlctl` refuses to provision secret files from a prebuilt `.katlcfg`, because
the bundle has no access to the workstation environment or source root:

```text
error: the bundle declares secret files; run the command with the ClusterConfig
it was compiled from so katlctl can read their sources
```

Secrets travel only in the `ProvisionSecretFiles` RPC of the management API.
That request carries complete sets, each with all its files' bytes, and adds or
replaces those sets; it never removes one. `katlc` handles it synchronously
under the host configuration lock. It does not create an operation record, does
not log or echo the request, and its response, errors and journal messages name
sets and files only. `katlctl` sends plaintext only from memory and `katlc`
passes it to `systemd-creds` only on standard input. The request digest of a
config apply covers secret descriptors and never secret bytes.

The transport follows the cluster's management authentication mode, as the
Kubernetes identity bootstrap input already does. With `trusted-network` the
bytes cross the management LAN unencrypted; `katlctl` says so when it
provisions and names `katlctl management enable-mtls`. The trusted home-lab
network is the supported threat model, and mTLS is the stricter option. The
Kubernetes identity input differs in lifetime, not transport: it is
operation-scoped staging consumed by `kubeadm init`, while secret files are
persistent node state, so the two share the API and redaction rules but not a
store.

## Node Store

```text
/var/lib/katl/secret-files/                 root:root 0700
  store.json                                current revision and descriptors
  revisions/<revision>/<set>/<file>.cred    systemd-creds ciphertext, 0600
```

`store.json` records the current revision and, for each set and file, its
name, mode, ciphertext SHA-256, key protection and the systemd version that
wrote the credential.

Provisioning a changed store:

```text
1 encrypt every desired file into a new revision directory with
    systemd-creds encrypt --name=katl-secret-file.<set>.<file>
2 fsync the files and directory
3 replace store.json atomically through persistedrecord.WriteFileAtomic
4 materialise the new revision into /run
5 delete unreferenced revision directories
```

An interruption before step 3 leaves the previous store current, and the next
provisioning or boot deletes the unreferenced revision. An interruption after it
leaves the new store current. Materialisation is reconciled against the current
revision on every provisioning call, every `katlc` start and every boot, so a
retry that finds the store unchanged still repairs a stale `/run`. The credential
name binds each ciphertext to its set and file, so a ciphertext copied to another
name does not decrypt.

`katlc` compares desired bytes with the current store by decrypting the current
credential in memory. Identical contents and descriptors leave the store
unchanged, so a repeated apply does not mutate the node.

Katl chooses the key explicitly: `--with-key=host+tpm2` when `systemd-creds
has-tpm2` reports a usable TPM2, and `--with-key=host`, which uses
`/var/lib/systemd/credential.secret`, otherwise. It passes `--tpm2-pcrs=` empty so
the credential is not bound to PCR state that an upgrade changes, and KatlOS
images ship no `tpm2-pcr-public-key.pem`, so no signed PCR policy is added
implicitly. Katl records the key it requested, which is the key the credential
was written with, and reports it in node status. A host
key on an unencrypted disk does not protect the store from an attacker who reads
the disk offline; only a TPM-bound credential does. Katl reports the protection
and does not refuse host-key-only storage, because a trusted home-lab network is
the supported threat model.

## Materialisation

One Go owner materialises the store. `katl-secret-files.service` runs it at
boot, and `katlc` calls the same code after provisioning, after pruning and at
start.

`katl-secret-files.service` is a oneshot unit that runs after `/var` is mounted
and before `containerd.service`, `kubelet.service` and
`katl-kubeadm-ready.target`. It decrypts the current revision into
`/run/katl/secret-files/<set>/<file>`, removes sets the store no longer holds,
and records the materialised revision in `/run/katl/secret-files/.revision`.
Node status compares that observed revision with the store's.

Each file is written to a temporary name in its set directory and renamed over
the previous file, so a reader sees either the old or the new complete file.
kube-apiserver mounts the set directory rather than the file, so it observes the
rename and reloads with automatic reload enabled; a bind mount of the file itself
would keep the replaced inode.

A provisioning call that changes the store materialises it immediately. It does
not restart consumers: a consumer that watches its file reloads natively, and a
consumer that reads it only at start needs its own restart through the operator's
existing workflow.

If a credential does not decrypt, the unit leaves the other sets materialised,
removes the failed set's files but keeps its directory, so a consumer's existing
bind mount sees the set when it is provisioned again, exits
with failure, and node status reports the set unavailable with the cause and the
repair command. A decryption failure does not fail boot health or trigger
generation rollback, because the store is shared by every generation and
rollback cannot repair it. Consumers fail natively; kube-apiserver does not
start without its encryption configuration.

## Kubernetes Consumers

The kubeadm host-path policy denies `/run`. It allows a host path at or below
`/run/katl/secret-files/<set>` when the set is declared for that node, and only
as a read-only volume. The two current copies of the denied host-path list in
`kubeadmconfig` and `kubeadmplan` become one owner as part of this change.

Bootstrap, join and control-plane configuration operations check before
running kubeadm that every secret-file path in the selected kubeadm
configuration is declared and materialised on the node. `katlctl cluster
bootstrap` provisions missing secret files before that check. Removing a set
that the selected or staged kubeadm configuration references is refused.

This decision covers encryption at rest configured before `kubeadm init`.
Enabling it on an existing cluster, and rotating keys, are operator procedures:
the operations guide documents phased rotation (add the new key as a secondary
provider on every control-plane node, make it primary, rewrite Secrets, remove
the old key) and states that a successful apply on every node does not prove
that every object has been rewritten. Automated cluster-wide rotation needs a
separate coordination design.

## Lifecycle

```text
install        the installer handoff carries descriptors only; katlctl
               install provisions after the node's first boot over the
               management API; with --no-wait it says that bootstrap, join
               or apply will provision
bootstrap/join provisions missing sets, then checks materialisation
cluster apply  provisions added and changed sets before the generation is
               applied
commit         when a generation is committed, katlc removes the sets it does
               not declare and materialises the result; this is the only
               removal path
OS upgrade     no store change; the new root materialises the same store
rollback       no store change; the earlier generation sees current secrets;
               a set it declares that was pruned reports missing with the
               provisioning command
reinstall/wipe the store is lost with the state partition; provision again
key loss       TPM clear or host key loss: sets report unavailable; provision
               again from the external source
```

A secret required before the management API is reachable, such as a WireGuard
key for the management path itself, is not supported. Supporting it needs a
protected installer transport and is a separate decision.

Rotating secret contents is a provisioning call with new bytes. Rotating the
local encryption key is not a Katl operation: a lost or replaced key is
recovered by provisioning again.

## Credential Format Compatibility

systemd v262 writes TPM2 credentials in an SRK-pinned format that earlier
systemd versions cannot read, and offers no option to write the earlier format.
KatlOS images are built on Fedora 45, whose systemd is 262 or later, so every
image that contains the secret-file materialiser reads the format it writes.

The remaining boundary is a generation that predates the feature. Its image has
no materialiser and its configuration cannot declare secret files, so selecting
it materialises nothing and leaves the store untouched for the next generation
that declares them. Node status reports the store as present but not
materialised on such a generation.

Katl records the writing systemd version for each credential and never
re-encrypts the store on upgrade. If a later systemd changes the format again,
provisioning must write credentials that every retained generation containing
the materialiser can read, using the systemd version recorded for those
generations, before an image with that systemd ships.

## Rejected Alternatives

```text
secret bytes in fileSets or confext
  generation-scoped, restored by rollback, copied into every artifact

client-side encryption to a node key
  systemd-creds has no public-key encryption to a node; Katl would own a
  bespoke envelope format

installer handoff transport
  plaintext HTTP, and the installer has no target credential key

/etc/credstore.encrypted under confext
  generation-scoped again; a later decision may expose the store to
  ImportCredential= through /run/credstore.encrypted

a Katl provider protocol for Vault or 1Password
  provider tools already resolve on the workstation; node-side providers
  belong in extensions using LoadCredential= from a file or AF_UNIX socket
```

## Extensions And Node-Side Providers

A node-side provider, such as a Vault Agent extension, renders its own secrets
into its own `/run` directory and its consumers read them with native
`LoadCredential=`. It is not part of the Katl store. A provider that runs inside
the Kubernetes cluster cannot supply secrets that cluster needs to boot.

## Consequences

The store adds one node-local state owner outside generations, listed in the
persistent state inventory and writable state layout. Leak tests provision a
canary secret through install, bootstrap, join and apply, then search the
`.katlcfg`, install material, `/var/lib/katl`, the journal as read through
`katlctl node logs`, and operation attachments for its bytes.

The VM test world has no TPM. TPM-bound credentials and TPM loss need an swtpm
fixture in the libvirt world; until it exists, host-key behaviour is tested in
VMs and TPM behaviour is a recorded capability gap.
