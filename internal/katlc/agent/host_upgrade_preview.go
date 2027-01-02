package agent

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/imagemount"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/kernelcmdline"
)

func (s *Server) previewHostUpgrade(ctx context.Context, req *agentapi.SubmitOperationRequest) (preview *agentapi.HostUpgradePreview, resultErr error) {
	if err := s.validateHostUpgradePlan(ctx, req.HostUpgrade, req.DryRun); err != nil {
		return nil, err
	}
	executor, ok := s.Dispatcher.(*Executor)
	if !ok {
		return nil, fmt.Errorf("host upgrade planner is not available on this agent")
	}
	request := hostUpgradeFromProto(req.HostUpgrade)
	if err := cleanupHostUpgradeStorage(ctx, s.Root, request.ImageLocalRef, executor.toolRunner(), s.clock()); err != nil {
		return nil, fmt.Errorf("clean obsolete host upgrade workspace: %w", err)
	}
	if req.OperationKind == operationKindHostUpgradeHandoff {
		payload, err := executor.resolveHostUpgradeOpaque(ctx, request)
		if err != nil {
			return nil, err
		}
		var prepared preparedUpgrade
		defer func() {
			if imagemount.Retained(resultErr) {
				preview = nil
				return
			}
			if err := prepared.close(); err != nil {
				preview = nil
				resultErr = errors.Join(resultErr, err)
				return
			}
			if err := payload.Close(); err != nil {
				preview = nil
				resultErr = errors.Join(resultErr, err)
			}
		}()
		previous, previousStatus, err := generation.ReadGeneration(s.Root, req.ExpectedCurrentGenerationId)
		if err != nil {
			return nil, err
		}
		kubernetesState, err := inspectKubernetesNodeState(s.Root, s.Store)
		if err != nil {
			return nil, fmt.Errorf("inspect Kubernetes node state: %w", err)
		}
		if err := katlosimage.ValidateHostUpgradeSource(previous, previousStatus, kubernetesState.bootstrapped); err != nil {
			return nil, err
		}
		if err := payload.ValidateUpgradeCompatibility(previous, nodeRequirements(executor.readStateVolume, s.Root, previous.GenerationID)...); err != nil {
			return nil, err
		}
		if err := kernelcmdline.ValidateRequiredCompatibility(previous.ConfiguredKernelCommandLine, payload.Boot.Compatibility.KernelCommandLine); err != nil {
			return nil, err
		}
		active := executor.activeHostUpgradeImage(payload)
		unchanged := &agentapi.HostUpgradePreview{
			ImageSha256: payload.ImageSHA256, ImageSizeBytes: payload.ImageSizeBytes,
			PreviousVersion: previous.RuntimeVersion, Version: payload.Index.Version,
			NoChanges: true,
		}
		if active && request.ConfigYAML == "" {
			return unchanged, nil
		}
		slot, err := inactiveRoot(previous.Root.Slot)
		if err != nil {
			return nil, err
		}
		slots, err := executor.findRootSlots(ctx, previous.Root.PartitionUUID)
		if err != nil {
			return nil, err
		}
		operationID := "host-upgrade-plan"
		if !req.DryRun {
			operationID = "host-upgrade-acceptance"
		}
		handoff := generation.UpgradeHandoff{
			Version: generation.UpgradeHandoffVersion, OperationID: operationID,
			SourceGenerationID: previous.GenerationID, CandidateGenerationID: request.CandidateGenerationID,
			ImageSHA256: payload.ImageSHA256, ImageSizeBytes: payload.ImageSizeBytes,
			RootSlot: slot, RootPartitionUUID: slots.InactivePartUUID,
			UKIPath:                generation.UKIDirectory + "/katl-" + slot + "-1.efi",
			LoaderEntryPath:        generation.HostUpgradeEntryPath(request.CandidateGenerationID),
			CreatedAt:              time.Now().UTC(),
			KubernetesBootstrapped: kubernetesState.bootstrapped,
		}
		if request.ConfigYAML != "" {
			handoff.ConfigurationSHA256 = hostUpgradeConfigurationDigest(request.ConfigYAML)
		}
		// Only a dry run can answer a refusal with a preview. Acceptance of the
		// same configuration must keep failing.
		reportRefusal := wantsRefusalReport(req)
		prepared, err = executor.prepareUpgradeInNamespace(ctx, payload, handoff, request.ConfigYAML, reportRefusal)
		if refusal := reportableRefusal(reportRefusal, err); refusal != nil {
			return &agentapi.HostUpgradePreview{
				ImageSha256: payload.ImageSHA256, ImageSizeBytes: payload.ImageSizeBytes,
				PreviousVersion: previous.RuntimeVersion, Version: payload.Index.Version,
				ChangedDomains: refusal.domains,
				DomainActions:  configApplyDomainActionsToProto(refusal.actions),
				Refusal:        refusal.message,
				RefusedDomains: refusal.refused,
			}, nil
		}
		if err != nil {
			return nil, err
		}
		// Only the target planner can tell whether a configuration changes
		// the effective one, so an installed image is reported after it.
		if active && len(prepared.result.ChangedDomains) == 0 {
			unchanged.Warnings = prepared.result.Warnings
			unchanged.ContainerdRuntimes = containerdRuntimesToProto(prepared.result.ContainerdRuntimes)
			return unchanged, nil
		}
		return &agentapi.HostUpgradePreview{
			ImageSha256: payload.ImageSHA256, ImageSizeBytes: payload.ImageSizeBytes,
			PreviousVersion: previous.RuntimeVersion, Version: payload.Index.Version,
			ChangedDomains: prepared.result.ChangedDomains,
			DomainActions:  configApplyDomainActionsToProto(prepared.result.DomainActions),
			Warnings:       prepared.result.Warnings,

			ContainerdRuntimes: containerdRuntimesToProto(prepared.result.ContainerdRuntimes),
		}, nil
	}
	resolve := executor.ResolveHostUpgrade
	if resolve == nil {
		resolve = executor.resolveHostUpgrade
	}
	payload, err := resolve(ctx, request)
	if err != nil {
		return nil, err
	}
	var prepared preparedHostUpgrade
	defer func() {
		if imagemount.Retained(resultErr) {
			preview = nil
			return
		}
		if err := prepared.close(); err != nil {
			preview = nil
			resultErr = errors.Join(resultErr, err)
			return
		}
		if err := payload.Close(); err != nil {
			preview = nil
			resultErr = errors.Join(resultErr, err)
		}
	}()
	if payload.ImageSHA256 == "" || payload.ImageSizeBytes == 0 {
		return nil, fmt.Errorf("target image identity is incomplete")
	}
	if req.HostUpgrade.ResolveTargetOnly {
		return &agentapi.HostUpgradePreview{
			ImageSha256:      payload.ImageSHA256,
			ImageSizeBytes:   payload.ImageSizeBytes,
			Version:          payload.Index.Version,
			ExtensionRelease: agentapi.ExtensionReleaseFromManifest(payload.Index.ExtensionRelease),
		}, nil
	}
	active := executor.activeHostUpgradeImage(payload)
	unchanged := &agentapi.HostUpgradePreview{
		ImageSha256:    payload.ImageSHA256,
		ImageSizeBytes: payload.ImageSizeBytes,
		Version:        payload.Index.Version,
		NoChanges:      true,
	}
	if active && req.HostUpgrade.GetConfigYaml() == "" {
		return unchanged, nil
	}
	prepared, err = executor.planHostUpgrade(ctx, operation.OperationRecord{
		OperationID:                 "host-upgrade-preflight",
		HostUpgradeRequest:          &request,
		ExpectedCurrentGenerationID: req.ExpectedCurrentGenerationId,
	}, payload)
	if err != nil {
		return nil, err
	}
	if active && len(prepared.domains) == 0 {
		unchanged.Warnings = prepared.warnings
		unchanged.ContainerdRuntimes = containerdRuntimesToProto(prepared.containerdRuntimes)
		return unchanged, nil
	}
	if !req.DryRun && len(prepared.extensions.document) != 0 {
		// Preserve the acquired configuration in the accepted operation. The
		// executor must not resolve a mutable tag again after preflight.
		req.HostUpgrade.ConfigYaml = string(prepared.extensions.document)
	}
	preview = &agentapi.HostUpgradePreview{
		ChangedDomains:   prepared.domains,
		DomainActions:    configApplyDomainActionsToProto(prepared.extensions.actions),
		ImageSha256:      payload.ImageSHA256,
		ImageSizeBytes:   payload.ImageSizeBytes,
		PreviousVersion:  prepared.previous.RuntimeVersion,
		Version:          payload.Index.Version,
		ExtensionRelease: agentapi.ExtensionReleaseFromManifest(payload.Index.ExtensionRelease),
		Warnings:         prepared.warnings,

		ContainerdRuntimes: containerdRuntimesToProto(prepared.containerdRuntimes),
	}
	if prepared.previous.ExtensionRelease != nil {
		preview.PreviousKernel = prepared.previous.ExtensionRelease.Target.Kernel.Release
	}
	changes := map[string]*agentapi.HostUpgradeExtensionChange{}
	for _, ref := range append(append([]generation.ExtensionRef(nil), prepared.previous.Sysexts...), prepared.previous.BundledConfexts...) {
		changes[ref.Name] = &agentapi.HostUpgradeExtensionChange{
			Name:           ref.Name,
			PreviousDigest: ref.SHA256,
		}
	}
	for _, ref := range append(append([]generation.ExtensionRef(nil), prepared.plan.Spec.Sysexts...), prepared.plan.Spec.BundledConfexts...) {
		change := changes[ref.Name]
		if change == nil {
			change = &agentapi.HostUpgradeExtensionChange{Name: ref.Name}
			changes[ref.Name] = change
		}
		change.Digest = ref.SHA256
	}
	for _, change := range changes {
		preview.Extensions = append(preview.Extensions, change)
	}
	sort.Slice(preview.Extensions, func(i, j int) bool { return preview.Extensions[i].Name < preview.Extensions[j].Name })
	return preview, nil
}

// activeHostUpgradeImage reports whether the running known-good generation was
// committed by an upgrade to this exact image.
func (e *Executor) activeHostUpgradeImage(payload katlosimage.Payload) bool {
	currentID, err := currentGenerationID(e.Root)
	if err != nil {
		return false
	}
	current, state, err := generation.ReadGeneration(e.Root, currentID)
	if err != nil || !generation.IsKnownGood(state) || state.CommittedByOperation == "" || current.RuntimeVersion != payload.Index.Version {
		return false
	}
	record, err := e.Store.Read(state.CommittedByOperation)
	if err != nil || (record.OperationKind != OperationKindHostUpgrade && record.OperationKind != operationKindHostUpgradeHandoff) || !record.Terminal || record.Result != operation.ResultSucceeded || record.CandidateGenerationID != currentID || record.HostUpgradeRequest == nil {
		return false
	}
	// The operation that committed this generation owns its complete image identity.
	return record.HostUpgradeRequest.ImageSHA256 == payload.ImageSHA256 && record.HostUpgradeRequest.ImageSizeBytes == payload.ImageSizeBytes
}

// wantsRefusalReport reports whether the request asks for a refused
// configuration as a preview. A request that can mutate never does.
func wantsRefusalReport(req *agentapi.SubmitOperationRequest) bool {
	return req.DryRun && req.HostUpgrade.GetReportRefusal()
}
