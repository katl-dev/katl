package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

type hostExtensionPlan struct {
	kubeadm    kubeadmconfig.NodeInput
	document   []byte
	manifest   manifest.Manifest
	desired    []manifest.SystemExtension
	materials  []configapply.SystemExtensionPayload
	admissions []extensionprovenance.Record
	replace    []string
	sysexts    []generation.ExtensionRef
	confexts   []generation.ExtensionRef
	// actions are the planner's per-domain changes of the combined configuration.
	actions []generation.ConfigApplyDomainAction
}

// planHostExtensions plans the whole selection of a plain upgrade: explicit
// selections keep their artifacts, which source retains under root, and
// release-owned ones follow the target.
func planHostExtensions(ctx context.Context, root string, source generation.GenerationSpec, current manifest.Manifest, payload katlosimage.Payload, candidate string, fetch func(context.Context, systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error)) (hostExtensionPlan, error) {
	if fetch == nil {
		fetch = payload.ResolveReleaseExtension
	}
	plan := hostExtensionPlan{manifest: current}
	plan.manifest.Node.SystemExtensions = slices.Clone(current.Node.SystemExtensions)
	target := generation.RootSelection{
		RuntimeVersion:        payload.Index.Version,
		Architecture:          payload.Index.Architecture,
		Flavour:               payload.Index.Flavour,
		RuntimeInterface:      payload.Index.RuntimeInterface,
		RuntimeArtifactSHA256: payload.Runtime.SHA256,
	}
	for i, selected := range current.Node.SystemExtensions {
		if selected.Release == "" {
			// An explicit selection preserves its resolved artifact, even when its
			// original tag has moved.
			continue
		}
		if payload.Index.ExtensionRelease == nil {
			return hostExtensionPlan{}, fmt.Errorf("target release does not provide extension %q; choose a release that includes it", selected.Release)
		}
		desired, resolved, err := systemextensionbundle.ResolveSelection(ctx, payload.Index.ExtensionRelease.Target, payload.Index.ExtensionRelease, selected, fetch)
		if err != nil {
			return hostExtensionPlan{}, fmt.Errorf("resolve upgrade extension %q: %w", selected.Repository(), err)
		}
		plan.manifest.Node.SystemExtensions[i] = desired
		plan.materials = append(plan.materials, configapply.ResolvedMaterials(resolved)...)
	}
	plan.desired = plan.manifest.Node.SystemExtensions
	var err error
	plan.materials, err = configapply.RetainedExtensionMaterials(root, source, current, plan.desired, plan.materials)
	if err != nil {
		return hostExtensionPlan{}, fmt.Errorf("the node's system extensions cannot be inspected for the upgrade: %w; the upgrade stopped before staging. Remove the extension with katlctl cluster apply, then retry katlctl node upgrade", err)
	}
	if err := plan.selectPayloads(candidate, target, payload.Index.ExtensionRelease, current); err != nil {
		return hostExtensionPlan{}, refuseUpgradeExtensions(payload, err)
	}
	// KatlosImage describes installation input. The generation spec owns the
	// running runtime identity; resolved extension selections above follow it.
	return plan, nil
}

// selectPayloads plans the candidate's images of the desired selection, which
// replace every payload that current selects.
func (plan *hostExtensionPlan) selectPayloads(candidate string, target generation.RootSelection, release *extensionrelease.Manifest, current manifest.Manifest) error {
	for _, selected := range current.Node.SystemExtensions {
		for _, previous := range selected.Payloads {
			plan.replace = append(plan.replace, selected.PayloadID(previous.Name))
		}
	}
	var err error
	plan.sysexts, plan.confexts, err = configapply.PlanSystemExtensions(candidate, target, release, plan.desired, plan.materials)
	return err
}

// refuseUpgradeExtensions reports a selection that the target image does not
// admit. Damaged and unreadable records carry their own recovery.
func refuseUpgradeExtensions(payload katlosimage.Payload, err error) error {
	if errors.Is(err, generation.ErrExtensionRecordsDamaged) || errors.Is(err, persistedrecord.ErrUnsupportedRecord) {
		return err
	}
	return fmt.Errorf("upgrade image %s does not admit the node's system extensions: %w; the upgrade stopped before staging. Change or remove the extension in the cluster configuration and run katlctl cluster apply, or upgrade to a release that satisfies it", payload.Index.Version, err)
}
