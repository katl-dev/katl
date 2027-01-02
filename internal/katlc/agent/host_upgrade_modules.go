package agent

import (
	"context"
	"path/filepath"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
)

func (e *Executor) prepareHostModuleIndexes(ctx context.Context, payload katlosimage.Payload, plan *katlosimage.HostUpgradePlan, extensions hostExtensionPlan) (configapply.PreparedModuleIndexes, error) {
	sources := e.upgradeSources(*plan)
	prepared, err := configapply.PrepareModuleIndexes(ctx, configapply.ModuleIndexRequest{
		Root:             runtimeRoot(e.Root),
		GenerationID:     plan.Spec.GenerationID,
		Runtime:          plan.Spec.Root,
		Release:          payload.Index.ExtensionRelease,
		RuntimeImagePath: payload.ComponentPath(payload.Runtime),
		Extensions:       extensions.manifest.Node.SystemExtensions,
		Sysexts:          plan.Spec.Sysexts,
		Sources:          sources,
		Materials:        extensions.materials,
		WorkDir:          filepath.Join(runtimeRoot(e.Root), "var/lib/katl/artifacts/host-upgrade"),
	})
	if err != nil || prepared.Path == "" {
		return prepared, err
	}
	plan.Spec.Sysexts = append(plan.Spec.Sysexts, prepared.Ref)
	plan.BundledAssets = append(plan.BundledAssets, katlosimage.BundledAsset{
		Kind:       "module-indexes",
		Name:       prepared.Ref.Name,
		SourcePath: prepared.Path,
		TargetPath: prepared.Ref.Path,
		SHA256:     prepared.Ref.SHA256,
	})
	plan.Status, err = generation.NewGenerationStatus(plan.Spec, generation.CommitStateCandidate, generation.BootStatePending, generation.HealthStateUnknown, e.clock())
	if err != nil {
		_ = prepared.Close()
		return configapply.PreparedModuleIndexes{}, err
	}
	return prepared, nil
}

// upgradeSources maps the generation path of each asset of plan to the file
// that is staged there.
func (e *Executor) upgradeSources(plan katlosimage.HostUpgradePlan) map[string]string {
	sources := map[string]string{}
	for _, asset := range plan.PreservedAssets {
		sources[asset.TargetPath] = filepath.Join(runtimeRoot(e.Root), asset.SourcePath)
	}
	for _, asset := range plan.BundledAssets {
		sources[asset.TargetPath] = asset.SourcePath
	}
	return sources
}

// checkHostExtensionPaths evaluates the path conflicts of the candidate against
// the target's facts and the Katl images that it selects, and returns what the
// operator is told about a selection that it admits.
func (e *Executor) checkHostExtensionPaths(ctx context.Context, payload katlosimage.Payload, plan katlosimage.HostUpgradePlan, extensions hostExtensionPlan, records []generation.ExtensionEntry, indexes configapply.PreparedModuleIndexes) (configapply.SystemExtensionReport, error) {
	if len(records) == 0 {
		return configapply.SystemExtensionReport{}, nil
	}
	// Reuse only saves a measurement, so records that cannot be read leave the
	// layers to be measured again.
	previous, err := generation.ReadExtensionRecords(e.Root, plan.Spec.PreviousGenerationID)
	if err != nil {
		previous = nil
	}
	layers, err := generation.RecordStagedLayers(ctx, plan.Spec.Sysexts, e.upgradeSources(plan), previous, indexes.Generated())
	if err != nil {
		return configapply.SystemExtensionReport{}, err
	}
	return configapply.CheckSystemExtensionPaths(configapply.SystemExtensionPaths{
		TargetFacts: payload.MeasuredFacts,
		Node:        extensions.manifest.Node,
		Records:     records,
		Layers:      layers,
	})
}
