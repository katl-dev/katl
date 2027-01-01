# Keep cluster versions current with Renovate

Katl ships a [Renovate](https://docs.renovatebot.com/) preset for the repository that holds your `cluster.yaml`. It raises pull requests for newer Kubernetes versions and extension bundles.

## Use the preset

Add the preset to the repository's Renovate configuration, such as `renovate.json`:

```json
{
  "extends": ["config:recommended", "github>katl-dev/katl//renovate/cluster"]
}
```

The preset follows Katl's `main` branch, so changes to it reach your repository without an edit.

## What it updates

The preset reads every YAML file whose document has `kind: ClusterConfig`, whatever the file is called.

- `spec.kubernetes.version` gets one pull request for the newest patch of its minor version and a separate one for the newest patch of the next minor. It never goes further than the next minor, which is as far as Katl can upgrade in one step. Only versions that Katl has promoted for the `katl-runtime-1` runtime interface on `x86_64` are offered.
- An extension `bundle:` reference tagged `VERSION-katl.N` moves to the highest version and then the highest build number, with its tag and digest changed together. A reference without a digest gains one. A prerelease is not offered to a reference on a release, and a changed digest under an unchanged tag is not offered.

Other extension tags, references by digest alone and `release:` selections are not updated. A [release-owned extension](../reference/cluster-config.md#release-owned-extensions) follows the KatlOS release.

## Apply a merged update

Merging changes your files only. No node changes until you apply the change:

- For a Kubernetes version, plan and run the [Kubernetes upgrade](upgrade-kubernetes.md).
- For an extension bundle, [apply the cluster configuration](configure-nodes.md). The plan says whether the change [applies now or at the next boot](../reference/cluster-config.md#when-an-extension-change-applies).

The preset does not know which KatlOS release your nodes run. A Kubernetes build is guaranteed to work on the current release, and an extension build can need a newer release than yours, which `katlctl cluster apply` refuses before it changes any node. [Upgrade KatlOS](upgrade-host.md) first.

A replacement build of the Kubernetes version you already run changes no line in your files, so it raises no pull request.

## Stay on your Kubernetes minor version

Add this rule after the `extends` line to receive patches only:

```json
{
  "packageRules": [
    {
      "matchDepTypes": ["katl-kubernetes"],
      "matchUpdateTypes": ["minor"],
      "enabled": false
    }
  ]
}
```

## Release age

The registry that holds Katl's packages reports no release timestamps, so `minimumReleaseAge` would hold these updates for ever. The preset therefore raises updates to packages under `ghcr.io/katl-dev/` at once: your delay does not apply to them, and Renovate warns that `Some release(s) did not have a releaseTimestamp`. The delay still applies to your other dependencies, including extension bundles from other registries or owners.
