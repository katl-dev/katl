# Publish Kubernetes bundles

Use this page to understand how the producer selects a Kubernetes release,
how publication resumes after a failure, and which checks cover a bundle.
For the version selection that an operator sees, read
[Kubernetes release delivery](../concepts/kubernetes-releases.md).

Katl automatically discovers the newest stable Kubernetes patch in each of the
three newest minor branches every hour. Drafts and prereleases are excluded.
Discovery follows all pages of the upstream release listing and compares numeric
versions. Older published artifacts remain available; discovery does not delete
versions or upgrade any cluster. A missed intermediate patch is superseded by
the newest patch in its minor. An exact stable version can also be built through
workflow dispatch.

## Publication and recovery

Each version resolves exact kubeadm, kubelet, kubectl and cri-tools RPM versions
from its upstream minor repository. Missing packages fail that version's job;
the next scheduled run retries. Other versions continue independently.

## Tags

Katl's published bundles follow one set of tag rules, stated in
[ADR-020](../internal/adrs/adr-020-external-extension-abi.md) for extensions:
a build tag names one digest for ever, no tag without a build number and no
`latest` is published, and only a named pointer moves, by its one owner and
after the checks. A Kubernetes build tag is `vX.Y.Z-N`; an extension build tag
is `<version>-katl.<N>`.

| Tag | Meaning | Changes |
| --- | --- | --- |
| `vX.Y.Z-N` | One build | Never |
| `compatible-vX.Y.Z-ARCH-INTERFACE` | The build a KatlOS release with that runtime interface uses | Only `katl-kubernetes-release promote` moves it, after the checks |
| `vX.Y.Z` | Versions already published with a bare tag | Never moved or deleted, and none is added |

`spec.kubernetes.version` stays the upstream version, so nobody has to know a
build number. A client does not list tags and take the highest build, because
that build may not have passed its checks.

The build suffix stays at `1` under the current policy, and each upstream patch
has one publication: Katl releases, build recipe changes and RPM rebuilds do not
create additional Kubernetes releases. Pull requests still validate affected
build recipes; publication runs through scheduled upstream discovery or explicit
workflow dispatch, not pushes to Katl main.

The producer checks for a published version before resolving packages or
building images. Existing publications are reused, including bundles published
under the older numeric revision scheme. A partially uploaded candidate resumes
verification without replacing its bytes. Promotion writes only the
compatibility tag, and refuses to replace a digest already named by it or by the
version's bare tag. A runtime compatibility change requires an explicit release
policy decision; ordinary recipe changes do not make that decision.

Publication checks the runtime and sysext, verifies the anonymous registry
contents, and verifies GitHub provenance before moving the compatibility tag.
Released nodes select a bundle as soon as it is promoted, so promotion also
requires the current release to boot it. The bundle workflow installs that
release from its published assets and, with its own `katlctl`, bootstraps a
control plane at the candidate and upgrades another to it from the newest
promoted patch below it. A candidate that fails stays unpromoted, and the next
run resumes it.

Release qualification covers the other direction. It requires the newest
promoted patch of each maintained minor to pass the runtime checks on the new
release, and upgrades a control plane from the default Kubernetes version to the
next minor on it. Candidate and final builds both run it, as does CI when it
builds production images.

## Compatibility selection

The registry's `compatible-` tag for a version points directly to a verified
Kubernetes bundle. The bundle contains its payload version, architecture,
runtime interfaces, and layer descriptors; no separate catalog or generated
source pull request is needed for delivery. Promotion is per version, so another
version's failure cannot withhold a successful release. Released CLIs that ask
for the bare `vX.Y.Z` tag first fall back to the `compatible-` tag when it is
absent.

`katlctl` keeps its embedded, digest-pinned selections for offline use. For a
version absent from that snapshot, it reads the promoted bundle's metadata,
checks the requested version and runtime, and carries the resolved immutable
`repository@sha256:…` reference into the install bundle or upgrade operation.
The Kubernetes version is recorded separately and checked against fetched bundle
metadata; tags are never used to infer the payload version. Nodes still verify all
payload bytes while staging. Subsequent discovery does not change an operation
already holding a digest. Clients predating registry discovery need a one-time
Katl CLI update to use this path.

A weekly audit resolves current upstream versions
through the same compatibility path used by operators, checks anonymous
availability and verifies provenance; an upstream release that has not reached
promotion is reported as a failure rather than silently excluded from the audit.

## Developer validation

The producer has a stable pull-request check. Image builds run when the recipe
changes; unrelated pull requests keep the check without rebuilding images.
Normal development unit tests cover discovery pagination and release filtering,
metadata compatibility and immutable selection. Publication and promotion run
only from main. Manual dispatch defaults to validation without publication.

A release investigation can use read-only commands:

```sh
go run ./cmd/katl-kubernetes-release discover
go run ./cmd/katl-kubernetes-release resolve --payload-version v1.37.0
go run ./cmd/katl-kubernetes-release inspect \
  --payload-version v1.37.0
```

For local candidate preparation, run `scripts/mkosi builder-version` to prepare
the Fedora builder, then use `candidate --payload-version VERSION --repoquery
scripts/kubernetes-repoquery`. Candidate JSON supplies the exact build inputs.
The checked-in supported-version manifest remains a development fixture and
legacy release snapshot; adding a version there is not required for discovery
or publication.
