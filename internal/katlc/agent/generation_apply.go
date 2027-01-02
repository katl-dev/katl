package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/flavour"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/efiboot"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/networkdconfig"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	katlconfig "github.com/katl-dev/katl/internal/katlc/config"
	"github.com/katl-dev/katl/internal/kernelcmdline"
	"github.com/katl-dev/katl/internal/persistedrecord"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

const (
	ConfigApplyRequestKind = "ConfigApplyRequest"

	OperationKindGenerationApply = "generation-apply"
	OperationKindGenerationStage = "generation-stage"
	configApplyNoopPhase         = "desired-state-current"
)

func (s *Server) ValidateConfig(ctx context.Context, req *agentapi.ValidateConfigRequest) (*agentapi.ConfigValidationResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if req.ApiVersion != APIVersion {
		return nil, status.Errorf(codes.InvalidArgument, "apiVersion must be %q", APIVersion)
	}
	if req.Kind != "ValidateConfigRequest" {
		return nil, status.Errorf(codes.InvalidArgument, "kind must be %q", "ValidateConfigRequest")
	}
	if strings.TrimSpace(req.Actor) == "" {
		return nil, status.Error(codes.InvalidArgument, "actor is required")
	}
	if err := s.validateMutationTarget(req.ExpectedEnrollmentId, req.ExpectedInventoryNodeName, req.ExpectedMachineId, req.ExpectedCurrentGenerationId); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.NodeName) != strings.TrimSpace(req.ExpectedInventoryNodeName) {
		return nil, status.Error(codes.FailedPrecondition, "config nodeName does not match expectedInventoryNodeName")
	}
	applyMode := strings.TrimSpace(req.ApplyMode)
	if applyMode == "" {
		applyMode = generation.ApplyModeAuto
	}
	if err := validateApplyMode(applyMode); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if strings.TrimSpace(req.ClientRequestId) == "" {
		return nil, status.Error(codes.InvalidArgument, "clientRequestID is required")
	}
	candidateID := strings.TrimSpace(req.CandidateGenerationId)
	if candidateID == "" {
		return nil, status.Error(codes.InvalidArgument, "candidateGenerationID is required for validation")
	}
	if err := cleanPublicID("candidateGenerationID", candidateID); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if strings.TrimSpace(req.ConfigYaml) == "" {
		return nil, status.Error(codes.InvalidArgument, "configYAML is required")
	}
	provisionalOperationKind := OperationKindGenerationStage
	if applyMode == generation.ApplyModeLive {
		provisionalOperationKind = OperationKindGenerationApply
	}
	submitBase := &agentapi.GenerationApplyRequest{
		ApiVersion:                         APIVersion,
		Kind:                               "GenerationApplyRequest",
		ClientRequestId:                    req.ClientRequestId,
		Actor:                              req.Actor,
		ExpectedMachineId:                  req.ExpectedMachineId,
		ExpectedCurrentGenerationId:        req.ExpectedCurrentGenerationId,
		ExpectedEnrollmentId:               req.ExpectedEnrollmentId,
		ExpectedInventoryNodeName:          req.ExpectedInventoryNodeName,
		RequestDigest:                      "",
		OperationTimeout:                   req.OperationTimeout,
		CandidateGenerationId:              candidateID,
		NodeName:                           req.NodeName,
		ConfigYaml:                         req.ConfigYaml,
		DestructiveStorageAcknowledgements: append([]string(nil), req.DestructiveStorageAcknowledgements...),
		VolumeRebinds:                      append([]string(nil), req.VolumeRebinds...),
	}
	submit := generationSubmitRequest(submitBase, provisionalOperationKind, applyMode)
	requestDigest, err := RequestDigest(submit)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "request digest: %v", err)
	}
	if applyMode != generation.ApplyModeAuto {
		if err := s.validateSubmit(submit); err != nil {
			return nil, err
		}
	}
	rejected := func(err error, diagnostics []string) *agentapi.ConfigValidationResult {
		return &agentapi.ConfigValidationResult{
			ApiVersion:            APIVersion,
			Kind:                  "ConfigValidationResult",
			Accepted:              false,
			RequestDigest:         requestDigest,
			RequestedApplyMode:    applyMode,
			CandidateGenerationId: candidateID,
			Diagnostics:           diagnostics,
			FailureReason:         inventory.Redact(err.Error()),
		}
	}
	if err := s.validateCandidateGenerationAvailable(candidateID); err != nil {
		return rejected(err, nil), nil
	}
	base, err := s.configApplyBase(req.NodeName, candidateID)
	if err != nil {
		return rejected(err, nil), nil
	}
	configDiagnostics := validateConfigApplyDocument(req.ConfigYaml, base.KubeadmConfigs)
	if !configDiagnostics.Accepted() {
		diagnostics := configDiagnostics.Strings()
		return rejected(configValidationError(diagnostics), diagnostics), nil
	}
	prepared, err := configapply.PrepareNodeConfigurationChange(ctx, req.ConfigYaml, base, nil)
	if err != nil {
		return rejected(err, nil), nil
	}
	decoded := prepared.Request
	decoded.ApplyMode = applyMode
	decoded.GenerationID = candidateID
	desiredManifest, err := configapply.DesiredManifest(decoded)
	if err != nil {
		return rejected(err, nil), nil
	}
	volumePlan, err := s.validateVolumeTransition(ctx, req.NodeName, base.CurrentManifest, desiredManifest, base.CurrentRecord.VolumeBindings, req.DestructiveStorageAcknowledgements, req.VolumeRebinds)
	if err != nil {
		result := rejected(err, []string{inventory.Redact(err.Error())})
		result.RequiredVolumeRebinds = volumePlan.requiredRebinds
		return result, nil
	}
	decoded.VolumeBindings = append([]generation.VolumeBinding(nil), volumePlan.bindings...)
	decoded.VolumeBindingsSet = len(desiredManifest.Install.Volumes) == 0 || len(volumePlan.prepare) == 0
	decoded.SkipVolumeRendering = len(volumePlan.prepare) > 0
	plan, err := configapply.PlanTrustedBundle(decoded)
	if err != nil {
		if errors.Is(err, configapply.ErrNoChanges) {
			if filepath.Clean(s.Root) == "/" {
				drift := configapply.InspectHostConfiguration(ctx, s.Root, base.CurrentManifest.Node.HostConfiguration, commandRunnerFunc(runConfigApplyCommand))
				if len(drift) > 0 {
					diagnostics := configApplyEffectDiagnostics(drift)
					if configapply.HostConfigurationDriftIsLive(drift) {
						submit = generationSubmitRequest(submitBase, OperationKindGenerationApply, applyMode)
						if err := s.validateSubmit(submit); err != nil {
							return nil, err
						}
						requestDigest, err = RequestDigest(submit)
						if err != nil {
							return nil, status.Errorf(codes.InvalidArgument, "request digest: %v", err)
						}
						return &agentapi.ConfigValidationResult{
							ApiVersion:            APIVersion,
							Kind:                  "ConfigValidationResult",
							Accepted:              true,
							RequestDigest:         requestDigest,
							RequestedApplyMode:    applyMode,
							AcceptedApplyMode:     generation.ApplyModeLive,
							CandidateGenerationId: candidateID,
							ChangedDomains:        []string{configapply.DomainHostConfiguration},
							Diagnostics:           diagnostics,
							Warnings:              plan.Plan.Decision.Warnings,
						}, nil
					}
					return &agentapi.ConfigValidationResult{
						ApiVersion:            APIVersion,
						Kind:                  "ConfigValidationResult",
						Accepted:              true,
						RequestDigest:         requestDigest,
						RequestedApplyMode:    applyMode,
						CandidateGenerationId: candidateID,
						Diagnostics:           append([]string{"configuration files match, but runtime state is not current; reboot to reapply and verify the selected host configuration"}, diagnostics...),
						NoChanges:             true,
						Warnings:              plan.Plan.Decision.Warnings,
					}, nil
				}
			}
			return &agentapi.ConfigValidationResult{
				ApiVersion:            APIVersion,
				Kind:                  "ConfigValidationResult",
				Accepted:              true,
				RequestDigest:         requestDigest,
				RequestedApplyMode:    applyMode,
				CandidateGenerationId: candidateID,
				NoChanges:             true,
				Warnings:              plan.Plan.Decision.Warnings,
			}, nil
		}
		return rejected(err, configApplyDiagnostics(plan.Plan.Decision)), nil
	}
	if err := volumePlan.validateApplyMode(plan.Plan.Decision.AcceptedMode); err != nil {
		return rejected(err, []string{err.Error()}), nil
	}
	if err := refuseSkippedExtensions(ctx, s.Root, base.CurrentRecord, plan.Plan.GenerationRecord, s.RunSystemExtensionStatus); err != nil {
		return rejected(err, []string{err.Error()}), nil
	}
	if plan.Plan.Decision.AcceptedMode == generation.ApplyModeLive && filepath.Clean(s.Root) == "/" {
		if err := configapply.CheckLiveNetdevChanges(ctx, decoded, desiredManifest, managementAddress(ctx), commandRunnerFunc(runConfigApplyCommand)); err != nil {
			return rejected(err, nil), nil
		}
	}
	operationKind, err := configApplyOperationKind(plan.Plan.Decision.AcceptedMode)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	submit = generationSubmitRequest(submitBase, operationKind, applyMode)
	if err := s.validateSubmit(submit); err != nil {
		return nil, err
	}
	requestDigest, err = RequestDigest(submit)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "request digest: %v", err)
	}
	unbootable, err := s.unbootableWarnings(declaredEncryptedVolumes(desiredManifest))
	if err != nil {
		return rejected(err, nil), nil
	}
	return &agentapi.ConfigValidationResult{
		ApiVersion:            APIVersion,
		Kind:                  "ConfigValidationResult",
		Accepted:              true,
		RequestDigest:         requestDigest,
		RequestedApplyMode:    applyMode,
		AcceptedApplyMode:     plan.Plan.Decision.AcceptedMode,
		CandidateGenerationId: candidateID,
		ChangedDomains:        append([]string(nil), plan.Plan.Decision.ChangedDomains...),
		Diagnostics:           slices.Clone(plan.Plan.Decision.Warnings),
		ContainerdRuntimes:    containerdRuntimesToProto(plan.Plan.Decision.ContainerdRuntimes),
		Warnings:              unbootable,
		RequiredVolumeRebinds: volumePlan.requiredRebinds,
		DomainActions:         configApplyDomainActionsToProto(plan.Plan.Status.DomainActions),

		EncryptedVolumeCreations: volumePlan.encryptedCreations(),
	}, nil
}

func kubeadmConfigNames(configs map[string]kubeadmconfig.Plan) map[string]struct{} {
	if len(configs) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(configs))
	for name := range configs {
		out[name] = struct{}{}
	}
	return out
}

func configValidationError(diagnostics []string) error {
	if len(diagnostics) == 0 {
		return fmt.Errorf("config validation rejected")
	}
	return fmt.Errorf("config validation rejected: %s", diagnostics[0])
}

func (s *Server) ApplyGeneration(ctx context.Context, req *agentapi.GenerationApplyRequest) (*agentapi.OperationAccepted, error) {
	return s.submitGenerationOperation(ctx, req, OperationKindGenerationApply, generation.ApplyModeLive)
}

func (s *Server) StageGeneration(ctx context.Context, req *agentapi.GenerationApplyRequest) (*agentapi.OperationAccepted, error) {
	return s.submitGenerationOperation(ctx, req, OperationKindGenerationStage, generation.ApplyModeNextBoot)
}

func (s *Server) submitGenerationOperation(ctx context.Context, req *agentapi.GenerationApplyRequest, operationKind string, applyMode string) (*agentapi.OperationAccepted, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if req.ApiVersion != APIVersion {
		return nil, status.Errorf(codes.InvalidArgument, "apiVersion must be %q", APIVersion)
	}
	if req.Kind != "GenerationApplyRequest" {
		return nil, status.Errorf(codes.InvalidArgument, "kind must be %q", "GenerationApplyRequest")
	}
	submit := generationSubmitRequest(req, operationKind, applyMode)
	return s.SubmitOperation(ctx, submit)
}

func generationSubmitRequest(req *agentapi.GenerationApplyRequest, operationKind string, applyMode string) *agentapi.SubmitOperationRequest {
	return &agentapi.SubmitOperationRequest{
		ApiVersion:                  APIVersion,
		Kind:                        RequestKind,
		ClientRequestId:             req.ClientRequestId,
		OperationKind:               operationKind,
		Actor:                       req.Actor,
		ExpectedMachineId:           req.ExpectedMachineId,
		ExpectedCurrentGenerationId: req.ExpectedCurrentGenerationId,
		ExpectedEnrollmentId:        req.ExpectedEnrollmentId,
		ExpectedInventoryNodeName:   req.ExpectedInventoryNodeName,
		RequestDigest:               req.RequestDigest,
		OperationTimeout:            req.OperationTimeout,
		ConfigApply: &agentapi.ConfigApplyOperationRequest{
			CandidateGenerationId:              req.CandidateGenerationId,
			ApplyMode:                          applyMode,
			NodeName:                           req.NodeName,
			ConfigYaml:                         req.ConfigYaml,
			DestructiveStorageAcknowledgements: append([]string(nil), req.DestructiveStorageAcknowledgements...),
			VolumeRebinds:                      append([]string(nil), req.VolumeRebinds...),
			RecoveryKeysReference:              req.RecoveryKeysReference,
		},
	}
}

func (s *Server) ListGenerations(ctx context.Context, req *agentapi.ListGenerationsRequest) (*agentapi.ListGenerationsResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	mover, err := configuredBootMover(s.BootMover)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "inspect generations: %v", err)
	}
	items, selection, err := mover.Inspect()
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "inspect generations: %v", err)
	}
	out := &agentapi.ListGenerationsResponse{DefaultGenerationId: selection.DefaultGenerationID, NextBootGenerationId: selection.NextBootGenerationID(), OneShot: selection.OneShot && selection.TargetBootGenerationID != ""}
	if policy, err := s.generationRetention(); err == nil {
		count, age, err := policy.Limits()
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "generation retention: %v", err)
		}
		out.KeepLast = int32(count)
		out.MaxAge = age.String()
	}
	for _, item := range items {
		gen := &agentapi.Generation{GenerationId: item.Spec.GenerationID}
		if !item.Unreadable {
			gen, err = s.generationReadModel(item.Spec.GenerationID, req != nil && req.IncludeConfigApply)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "read generation: %v", err)
			}
		}
		gen.RootSlot = item.Spec.Root.Slot
		gen.UnavailableReason = item.UnavailableReason
		gen.ProtectedBy = item.ProtectedBy
		out.Generations = append(out.Generations, gen)
	}
	return out, nil
}

func (s *Server) GetGeneration(ctx context.Context, req *agentapi.GetGenerationRequest) (*agentapi.Generation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req == nil || strings.TrimSpace(req.GenerationId) == "" {
		return nil, status.Error(codes.InvalidArgument, "generationID is required")
	}
	if err := cleanPublicID("generationID", req.GenerationId); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	gen, err := s.generationReadModel(req.GenerationId, req.IncludeConfigApply)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "read generation: %v", err)
	}
	return gen, nil
}

func (s *Server) generationReadModel(id string, includeConfigApply bool) (*agentapi.Generation, error) {
	spec, genStatus, err := generation.ReadGeneration(s.Root, id)
	if err != nil {
		return nil, err
	}
	kernelFlavour, err := flavour.Normalize(spec.Root.Flavour)
	if err != nil {
		return nil, err
	}
	out := &agentapi.Generation{
		ExtensionRelease:     agentapi.ExtensionReleaseFromManifest(spec.ExtensionRelease),
		GenerationId:         spec.GenerationID,
		RootSlot:             spec.Root.Slot,
		UnavailableReason:    genStatus.UnavailableReason,
		RuntimeVersion:       spec.RuntimeVersion,
		RuntimeArchitecture:  spec.Root.Architecture,
		RuntimeFlavour:       kernelFlavour,
		PreviousGenerationId: spec.PreviousGenerationID,
		CommitState:          genStatus.CommitState,
		BootState:            genStatus.BootState,
		HealthState:          genStatus.HealthState,
		SpecDigest:           genStatus.SpecDigest,
		CreatedAt:            formatTime(spec.CreatedAt),
		UpdatedAt:            formatTime(genStatus.UpdatedAt),
	}
	for _, ref := range spec.Sysexts {
		out.Sysexts = append(out.Sysexts, &agentapi.ExtensionRef{
			Name:            ref.Name,
			Path:            ref.Path,
			ActivationPath:  ref.ActivationPath,
			Sha256:          ref.SHA256,
			ArtifactVersion: ref.ArtifactVersion,
			PayloadVersion:  ref.PayloadVersion,
			Architecture:    ref.Architecture,
		})
	}
	for _, ref := range spec.Confexts {
		out.Confexts = append(out.Confexts, &agentapi.GeneratedConfext{
			Name:           ref.Name,
			Path:           ref.Path,
			ActivationPath: ref.ActivationPath,
			Sha256:         ref.SHA256,
		})
	}
	if includeConfigApply {
		statusPath, err := generation.ConfigApplyStatusPath(s.Root, id)
		if err != nil {
			return nil, err
		}
		statusRecord, err := generation.ReadConfigApplyStatus(statusPath)
		if err == nil {
			out.ConfigApply = configApplyStatusToProto(statusRecord)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return out, nil
}

func configApplyStatusToProto(status generation.ConfigApplyStatus) *agentapi.ConfigApplyStatus {
	out := &agentapi.ConfigApplyStatus{
		Phase:                     status.Phase,
		RequestedApplyMode:        status.RequestedApplyMode,
		AcceptedApplyMode:         status.AcceptedApplyMode,
		ChangedDomains:            append([]string(nil), status.ChangedDomains...),
		FailureReason:             generation.RedactConfigApplyMessage(status.FailureReason),
		KubeadmActionRequired:     status.Kubeadm.Required,
		PreviousKubeadmConfigName: status.Kubeadm.PreviousConfigName,
		SelectedKubeadmConfigName: status.Kubeadm.SelectedConfigName,
		DomainActions:             configApplyDomainActionsToProto(status.DomainActions),
	}
	if status.Rollback != nil {
		out.RollbackTargetGenerationId = status.Rollback.TargetGenerationID
		out.RollbackResult = status.Rollback.Result
		out.RollbackReason = generation.RedactConfigApplyMessage(status.Rollback.Reason)
	}
	return out
}

func configApplyDomainActionsToProto(actions []generation.ConfigApplyDomainAction) []*agentapi.ConfigApplyDomainAction {
	out := make([]*agentapi.ConfigApplyDomainAction, 0, len(actions))
	for _, action := range actions {
		item := &agentapi.ConfigApplyDomainAction{
			Domain:     action.Domain,
			Action:     action.Action,
			Status:     action.Status,
			Sets:       append([]string(nil), action.Sets...),
			Paths:      append([]string(nil), action.Paths...),
			PathKinds:  maps.Clone(action.PathKinds),
			Diagnostic: generation.RedactConfigApplyMessage(action.Diagnostic),
		}
		for _, effect := range action.Effects {
			item.Effects = append(item.Effects, &agentapi.ConfigApplyEffect{
				Action:     effect.Action,
				Target:     effect.Target,
				Status:     effect.Status,
				Diagnostic: generation.RedactConfigApplyMessage(effect.Diagnostic),
			})
		}
		out = append(out, item)
	}
	return out
}

func (s *Server) acceptConfigApplyOperation(ctx context.Context, req *agentapi.SubmitOperationRequest, digest string, id string, locks []string, now time.Time) (operation.OperationRecord, *agentapi.OperationAccepted, error) {
	configReq := configApplyRequestFromProto(req.GetConfigApply())
	if strings.TrimSpace(configReq.CandidateGenerationID) == "" {
		configReq.CandidateGenerationID = id + "-candidate"
	}
	if err := s.validateCandidateGenerationAvailable(configReq.CandidateGenerationID); err != nil {
		return operation.OperationRecord{}, nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	base, err := s.configApplyBase(configReq.NodeName, configReq.CandidateGenerationID)
	if err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.FailedPrecondition, "config apply base state: %v", err)
	}
	configReq.NodeName = storageAuthorityNodeName(configReq.NodeName, base.CurrentManifest)
	if address := managementAddress(ctx); address.IsValid() {
		configReq.ManagementAddress = address.String()
	}
	if diagnostics := validateConfigApplyDocument(configReq.ConfigYAML, base.KubeadmConfigs); !diagnostics.Accepted() {
		return operation.OperationRecord{}, nil, status.Error(codes.InvalidArgument, configValidationError(diagnostics.Strings()).Error())
	}
	prepared, err := configapply.PrepareNodeConfigurationChange(ctx, configReq.ConfigYAML, base, nil)
	if err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.InvalidArgument, "config validation rejected: %v", err)
	}
	decoded := prepared.Request
	decoded.ApplyMode = configReq.ApplyMode
	decoded.GenerationID = configReq.CandidateGenerationID
	desiredManifest, err := configapply.DesiredManifest(decoded)
	if err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.InvalidArgument, "config validation rejected: %v", err)
	}
	volumePlan, err := s.validateVolumeTransition(ctx, configReq.NodeName, base.CurrentManifest, desiredManifest, base.CurrentRecord.VolumeBindings, configReq.DestructiveStorageAcknowledgements, configReq.VolumeRebinds)
	if err != nil {
		return operation.OperationRecord{}, nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	decoded.VolumeBindings = append([]generation.VolumeBinding(nil), volumePlan.bindings...)
	decoded.VolumeBindingsSet = len(desiredManifest.Install.Volumes) == 0 || len(volumePlan.prepare) == 0
	decoded.SkipVolumeRendering = len(volumePlan.prepare) > 0
	plan, err := configapply.PlanTrustedBundle(decoded)
	var unfinished *configapply.UnfinishedApplyError
	if errors.As(err, &unfinished) {
		return operation.OperationRecord{}, nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err == nil {
		if skippedErr := refuseSkippedExtensions(ctx, s.Root, base.CurrentRecord, plan.Plan.GenerationRecord, s.RunSystemExtensionStatus); skippedErr != nil {
			return operation.OperationRecord{}, nil, status.Error(codes.FailedPrecondition, skippedErr.Error())
		}
		if modeErr := volumePlan.validateApplyMode(plan.Plan.Decision.AcceptedMode); modeErr != nil {
			return operation.OperationRecord{}, nil, status.Error(codes.FailedPrecondition, modeErr.Error())
		}
		operationKind, err := configApplyOperationKind(plan.Plan.Decision.AcceptedMode)
		if err != nil {
			return operation.OperationRecord{}, nil, status.Error(codes.Internal, err.Error())
		}
		if req.OperationKind != operationKind {
			return operation.OperationRecord{}, nil, status.Errorf(codes.InvalidArgument, "operationKind %q does not match accepted applyMode %q", req.OperationKind, plan.Plan.Decision.AcceptedMode)
		}
	}
	// Freeze acquired selections before enqueueing; execution must not resolve
	// a mutable reference differently from the accepted operation.
	configPath, configSHA256, err := persistConfigApplyRequest(s.Root, prepared.Document)
	if err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.Internal, "persist config apply input: %v", err)
	}
	configReq.ConfigYAML = ""
	configReq.ConfigYAMLPath = configPath
	configReq.ConfigYAMLSHA256 = configSHA256
	if creations := volumePlan.encryptedCreations(); len(creations) > 0 {
		if err := s.recoveryKeys.claim(req.GetConfigApply().GetRecoveryKeysReference(), id, creations, now); err != nil {
			return operation.OperationRecord{}, nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	record := operation.OperationRecord{
		OperationID:                 id,
		OperationKind:               req.OperationKind,
		Scope:                       operationScope(req.OperationKind),
		ClientRequestID:             req.ClientRequestId,
		Actor:                       req.Actor,
		ExpectedMachineID:           req.ExpectedMachineId,
		ExpectedCurrentGenerationID: req.ExpectedCurrentGenerationId,
		ExpectedClusterIntentDigest: req.ExpectedClusterIntentDigest,
		RequestDigest:               digest,
		Phase:                       "accepted",
		PhasePlan:                   []string{"accepted", "render-generation", "record-operation-complete"},
		CandidateGenerationID:       configReq.CandidateGenerationID,
		ConfigApplyRequest:          &configReq,
		ActivationMode:              configApplyActivationMode(req.OperationKind),
		ActivationState:             operation.ActivationStatePending,
		GenerationCommitState:       operation.GenerationCommitCandidate,
		ResourceLocks:               locks,
		NextAction:                  "queued for katlc agent config apply executor",
	}
	created, err := s.Store.Create(record, "accepted", now)
	if err != nil {
		s.recoveryKeys.release(id)
		return operation.OperationRecord{}, nil, status.Errorf(codes.Internal, "create operation record: %v", err)
	}
	return created, nil, nil
}

func validateConfigApplyDocument(configYAML string, configs map[string]kubeadmconfig.Plan) katlconfig.Result {
	return katlconfig.ValidateNodeConfigurationChange(configYAML, katlconfig.Options{
		CheckKubeadmRefs:   true,
		KubeadmConfigNames: kubeadmConfigNames(configs),
	})
}

func (e *Executor) executeConfigApply(ctx context.Context, record operation.OperationRecord) error {
	if record.ConfigApplyRequest == nil {
		return fmt.Errorf("configApplyRequest is required")
	}
	if err := e.validateMutationBase(record.ExpectedCurrentGenerationID); err != nil {
		_, markErr := e.failRecordPhase(record.OperationID, "base-changed", "render-generation", "render-generation", "complete the pending generation or replan the operation", err)
		return errorsJoin(err, markErr)
	}
	startedAt := e.clock()
	if _, err := e.update(record.OperationID, "render-generation-start", "render-generation", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = "render-generation"
		record.NextAction = "render generation from accepted config apply request"
		record.UpdatedAt = startedAt
		return record, nil
	}); err != nil {
		return err
	}
	base, err := gatedConfigApplyBase(e.Root, record.ConfigApplyRequest.NodeName, record.ConfigApplyRequest.CandidateGenerationID, e.clock)
	if err != nil {
		_, markErr := e.failRecordPhase(record.OperationID, "render-generation-refused", "render-generation", "render-generation", "config apply base state could not be loaded", err)
		return errorsJoin(err, markErr)
	}
	configYAML, err := readConfigApplyRequest(e.Root, *record.ConfigApplyRequest)
	if err != nil {
		_, markErr := e.failRecordPhase(record.OperationID, "render-generation-refused", "render-generation", "render-generation", "persisted config apply request could not be loaded", err)
		return errorsJoin(err, markErr)
	}
	decoded, err := configapply.DecodeNodeConfigurationChange(strings.NewReader(configYAML), base)
	if err != nil {
		_, markErr := e.failRecordPhase(record.OperationID, "render-generation-refused", "render-generation", "render-generation", "config apply request failed validation", err)
		return errorsJoin(err, markErr)
	}
	decoded.ApplyMode = record.ConfigApplyRequest.ApplyMode
	decoded.GenerationID = record.ConfigApplyRequest.CandidateGenerationID
	desiredManifest, err := configapply.DesiredManifest(decoded)
	if err != nil {
		_, markErr := e.failRecordPhase(record.OperationID, "render-generation-refused", "render-generation", "render-generation", "config apply request failed desired-state resolution", err)
		return errorsJoin(err, markErr)
	}
	run := e.RunTool
	if run == nil {
		run = runChildProcess
	}
	volumePlan, err := planVolumeTransition(ctx, e.Root, e.volumeDevices, run, base.CurrentManifest, desiredManifest, base.CurrentRecord.VolumeBindings, record.ConfigApplyRequest.NodeName, record.ConfigApplyRequest.DestructiveStorageAcknowledgements, record.ConfigApplyRequest.VolumeRebinds)
	if err != nil {
		_, markErr := e.failRecordPhase(record.OperationID, "render-generation-refused", "render-generation", "render-generation", "volume transition preflight failed", err)
		return errorsJoin(err, markErr)
	}
	decoded.VolumeBindings = append([]generation.VolumeBinding(nil), volumePlan.bindings...)
	decoded.VolumeBindingsSet = len(desiredManifest.Install.Volumes) == 0 || len(volumePlan.prepare) == 0
	decoded.SkipVolumeRendering = len(volumePlan.prepare) > 0
	plan, err := configapply.PlanTrustedBundle(decoded)
	if err != nil {
		if errors.Is(err, configapply.ErrNoChanges) {
			return e.reconcileConfigApplyNoop(ctx, record, base.CurrentManifest.Node.HostConfiguration, e.clock())
		}
		cause := err
		if diagnostics := strings.TrimSpace(strings.Join(configApplyDiagnostics(plan.Plan.Decision), "\n")); diagnostics != "" {
			_, artifactErr := e.Store.AddDiagnosticArtifact(record.OperationID, "config-apply-plan-diagnostics", []byte(inventory.Redact(diagnostics)+"\n"), e.clock())
			cause = errorsJoin(err, fmt.Errorf("%s", diagnostics), artifactErr)
		}
		_, markErr := e.failRecordPhase(record.OperationID, "render-generation-refused", "render-generation", "render-generation", "config apply request failed planning", cause)
		return errorsJoin(err, markErr)
	}
	if err := volumePlan.validateApplyMode(plan.Plan.Decision.AcceptedMode); err != nil {
		_, markErr := e.failRecordPhase(record.OperationID, "render-generation-refused", "render-generation", "render-generation", "volume transition apply mode is unsafe", err)
		return errorsJoin(err, markErr)
	}
	// settleOffer brings the boot menu to what the committed generations need.
	// It runs before the outcome is recorded, so an operation reported finished
	// has a settled menu; the defer covers the earlier returns.
	settleOffer := func() {}
	// volumes is what this apply has done to the node's volumes. Every failure
	// after the first stop goes through it.
	volumes := &volumeRecovery{record: func(progress []operation.VolumeProgress) error {
		return e.Store.WriteVolumeProgress(record.OperationID, progress)
	}}
	if plan.Plan.Decision.AcceptedMode == generation.ApplyModeLive {
		if err := e.markLiveConfigApplyStarted(record.OperationID, plan, startedAt); err != nil {
			return err
		}
		settleOffer = sync.OnceFunc(func() {
			// The maintenance loop repeats this if it fails here.
			if err := e.offerBootGenerations(context.WithoutCancel(ctx), nil); err != nil {
				log.Printf("update bootable generations after %s: %v", record.OperationID, err)
			}
		})
		defer settleOffer()
		// Retained generations that could not unlock a volume stop being
		// bootable before the first write to it.
		if encrypted := declaredEncryptedVolumes(desiredManifest); len(encrypted) > 0 {
			if err := e.offerBootGenerations(ctx, encrypted); err != nil {
				err = fmt.Errorf("withhold generations that could not unlock an encrypted volume: %w", err)
				settleOffer()
				_, markErr := e.failRecordPhase(record.OperationID, "volume-transition-failed", "render-generation", "render-generation", "no volume was changed; correct the error and retry", err)
				return errorsJoin(err, markErr)
			}
		}
		bindings, volumeErr := e.applyVolumes(ctx, volumes, e.volumeKeys(record.OperationID), base.CurrentManifest, desiredManifest, base.CurrentRecord.VolumeBindings, record.ConfigApplyRequest.NodeName, record.ConfigApplyRequest.DestructiveStorageAcknowledgements, record.ConfigApplyRequest.VolumeRebinds)
		if volumeErr != nil {
			_, markErr := e.failRecordPhase(record.OperationID, "volume-transition-failed", "render-generation", "render-generation", volumes.nextAction("volume transition failed before generation rendering"), volumeErr)
			return errorsJoin(volumeErr, markErr)
		}
		if err := e.recordEncryptedVolumes(record.OperationID, volumePlan.encryptedCreations(), bindings); err != nil {
			err = volumes.restore(ctx, err)
			_, markErr := e.failRecordPhase(record.OperationID, "volume-transition-failed", "render-generation", "render-generation", volumes.nextAction("correct the error and retry"), err)
			return errorsJoin(err, markErr)
		}
		decoded.VolumeBindings = bindings
		decoded.VolumeBindingsSet = true
		decoded.SkipVolumeRendering = false
		plan, err = configapply.PlanTrustedBundle(decoded)
		if err != nil {
			err = volumes.restore(ctx, err)
			_, markErr := e.failRecordPhase(record.OperationID, "render-generation-refused", "render-generation", "render-generation", volumes.nextAction("config apply request failed exact volume rendering"), err)
			return errorsJoin(err, markErr)
		}
		executor := e.configApplyExecutor()
		executor.ManagementAddress = parseManagementAddress(record.ConfigApplyRequest.ManagementAddress)
		decoded.Executor = &executor
	}
	result, err := configapply.ApplyTrustedBundle(ctx, decoded)
	completedAt := e.clock()

	if err == nil {
		switch result.Plan.Decision.AcceptedMode {
		case generation.ApplyModeLive:
			if commitErr := e.promoteLiveGeneration(ctx, record, completedAt, "runtime configuration activated live and all domain actions passed"); commitErr != nil {
				err = commitErr
			} else {
				result.Status.HealthState = generation.HealthStateHealthy
				result.Status.UpdatedAt = completedAt
				err = generation.WriteConfigApplyStatus(result.StatusPath, result.Status)
				e.detachReplacedExtensions(context.WithoutCancel(ctx), result)
			}
		case generation.ApplyModeNextBoot:
			if commitErr := e.commitTrialGeneration(ctx, record, completedAt, "next-boot runtime configuration apply staged by katlc agent executor"); commitErr != nil {
				err = commitErr
			}
		}
	}
	settleOffer()
	if err != nil {
		// The previous volumes can be mounted only while the previous
		// configuration is the one in use.
		if runsPreviousConfiguration(result) {
			err = volumes.restore(ctx, err)
		} else {
			err = volumes.abandon(err)
		}
		_, artifactErr := e.Store.AddDiagnosticArtifact(record.OperationID, "config-apply-error", []byte(inventory.Redact(err.Error())), completedAt)
		_, markErr := e.failConfigApplyRecord(record.OperationID, result, volumes, "render-generation-failed", "render-generation", "render-generation", "config apply failed before completion", errorsJoin(err, artifactErr), completedAt)
		return errorsJoin(err, artifactErr, markErr)
	}
	return e.completeConfigApply(record.OperationID, generation.SpecFromRecord(result.Plan.GenerationRecord), result.Status, completedAt)
}

func (e *Executor) completeConfigApply(operationID string, spec generation.GenerationSpec, status generation.ConfigApplyStatus, completedAt time.Time) error {
	_, updateErr := e.update(operationID, "operation-complete", "operation-complete", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = operation.HostBookkeepingCompletionPhase
		record.CompletePhase("render-generation")
		record.CompletePhase(operation.HostBookkeepingCompletionPhase)
		record.PreviousGenerationID = spec.PreviousGenerationID
		record.CandidateGenerationID = spec.GenerationID
		record.ConfigApplyPhase = status.Phase
		record.ChangedDomains = append([]string(nil), status.ChangedDomains...)
		record.ActivationState = configApplyActivationState(status, false)
		completeConfigApplyInvocation(record.Invocations, liveConfigApplyInvocationID(record.OperationID), completedAt, operation.ResultSucceeded)
		if status.AcceptedApplyMode == generation.ApplyModeNextBoot {
			record.CompleteBootTrial(completedAt)
		} else {
			record.CompleteLiveGeneration(completedAt)
		}
		record.NextAction = "live configuration is active and is the persistent boot default"
		if record.BootHealthPending {
			record.NextAction = "reboot into committed config apply generation for boot health validation"
		}
		return record, nil
	})
	return updateErr
}

func persistConfigApplyRequest(root string, data []byte) (string, string, error) {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	logicalPath := "/var/lib/katl/artifacts/config-apply/sha256-" + digest + ".yaml"
	path := rootedRuntimePath(root, logicalPath)
	if existing, err := os.ReadFile(path); err == nil {
		existingSum := sha256.Sum256(existing)
		if hex.EncodeToString(existingSum[:]) == digest {
			return logicalPath, digest, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	if err := persistedrecord.WriteFileAtomic(path, data, 0o600); err != nil {
		return "", "", err
	}
	return logicalPath, digest, nil
}

func readConfigApplyRequest(root string, request operation.ConfigApplyRequest) (string, error) {
	if strings.TrimSpace(request.ConfigYAML) != "" {
		return request.ConfigYAML, nil
	}
	data, err := os.ReadFile(rootedRuntimePath(root, request.ConfigYAMLPath))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != request.ConfigYAMLSHA256 {
		return "", fmt.Errorf("config apply input sha256 %s, want %s", got, request.ConfigYAMLSHA256)
	}
	return string(data), nil
}

func configApplyEffectDiagnostics(effects []generation.ConfigApplyEffect) []string {
	out := make([]string, 0, len(effects))
	for _, effect := range effects {
		detail := strings.TrimSpace(effect.Diagnostic)
		if detail == "" {
			detail = "runtime verification failed"
		}
		out = append(out, effect.Action+" "+effect.Target+": "+detail)
	}
	return out
}

func (e *Executor) reconcileConfigApplyNoop(ctx context.Context, record operation.OperationRecord, config manifest.HostConfiguration, now time.Time) error {
	if filepath.Clean(e.Root) != "/" {
		return e.completeConfigApplyNoop(record, now)
	}
	runner := e.ConfigApplyRunner
	if runner == nil {
		runner = commandRunnerFunc(runConfigApplyCommand)
	}
	drift := configapply.InspectHostConfiguration(ctx, e.Root, config, runner)
	if len(drift) == 0 {
		return e.completeConfigApplyNoop(record, now)
	}
	if !configapply.HostConfigurationDriftIsLive(drift) {
		cause := fmt.Errorf("configuration files match, but runtime state is not current; reboot to reapply and verify the selected host configuration: %s", strings.Join(configApplyEffectDiagnostics(drift), "; "))
		_, markErr := e.failRecordPhase(record.OperationID, "config-reconcile-refused", "config-reconcile", "config-reconcile", "reboot to reapply selected host configuration", cause)
		return errorsJoin(cause, markErr)
	}
	if _, err := e.update(record.OperationID, "config-reconcile-start", "config-reconcile", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "config-reconcile"
		current.ExternalMutationStarted = true
		current.MutationScopes = appendMissing(current.MutationScopes, "config-domain:"+configapply.DomainHostConfiguration)
		current.NextAction = "reconcile detectable host configuration runtime drift"
		current.UpdatedAt = now
		return current, nil
	}); err != nil {
		return err
	}
	plan := configapply.PlanHostSysctlReconciliation(e.Root, config)
	if err := configapply.ExecuteHostConfigurationActivation(ctx, plan, runner, nil); err != nil {
		_, markErr := e.failRecordPhase(record.OperationID, "config-reconcile-failed", "config-reconcile", "config-reconcile", "inspect host configuration runtime state and retry", err)
		return errorsJoin(err, markErr)
	}
	_, err := e.update(record.OperationID, "operation-complete", "operation-complete", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.Phase = "desired-state-reconciled"
		current.CompletePhase("render-generation")
		current.CompletePhase("config-reconcile")
		current.CompletePhase("desired-state-reconciled")
		current.PhaseIndex = len(current.CompletedPhases)
		current.CandidateGenerationID = ""
		current.GenerationCommitState = operation.GenerationCommitAbandoned
		current.NextAction = "desired configuration files already matched and detectable runtime drift was reconciled"
		current.Succeed(now)
		return current, nil
	})
	return err
}

func (e *Executor) completeConfigApplyNoop(record operation.OperationRecord, now time.Time) error {
	_, err := e.update(record.OperationID, "operation-complete", "operation-complete", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = configApplyNoopPhase
		record.PhasePlan = []string{"accepted", "render-generation", configApplyNoopPhase}
		record.CompletePhase("render-generation")
		record.CompletePhase(configApplyNoopPhase)
		record.PhaseIndex = len(record.CompletedPhases)
		record.CandidateGenerationID = ""
		record.GenerationCommitState = operation.GenerationCommitAbandoned
		record.NextAction = "desired runtime configuration already matches; no generation changes were required"
		record.Succeed(now)
		return record, nil
	})
	return err
}

func (e *Executor) markLiveConfigApplyStarted(operationID string, result configapply.TrustedBundleResult, now time.Time) error {
	_, err := e.update(operationID, "config-apply-live-start", "config-apply-live-start", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.ExternalMutationStarted = true
		record.MutationScopes = appendMissing(record.MutationScopes, configApplyMutationScopes(result.Plan.Decision)...)
		record.Invocations = append(record.Invocations, operation.InvocationRecord{
			InvocationID:      liveConfigApplyInvocationID(operationID),
			AgentStartID:      e.AgentStartID,
			ExecutorAttemptID: e.AgentStartID,
			ChildProcess:      []string{"katlc-agent", "config-apply-live"},
			BootID:            currentBootID(),
			StartedAt:         now,
			Result:            "started",
		})
		record.PreviousGenerationID = result.Status.PreviousGeneration
		record.ConfigApplyPhase = generation.ConfigApplyPhaseActivating
		record.ChangedDomains = append([]string(nil), result.Status.ChangedDomains...)
		record.ActivationState = operation.ActivationStateActivating
		record.UpdatedAt = now
		return record, nil
	})
	return err
}

// runsPreviousConfiguration reports whether a failed live apply left the
// previous generation's configuration in use: it never activated, or it was
// rolled back. A result without a status is from before the apply executor ran.
func runsPreviousConfiguration(result configapply.TrustedBundleResult) bool {
	return result.Status.Phase == "" ||
		result.Outcome == configapply.OutcomeRefusedBeforeActivation ||
		result.Outcome == configapply.OutcomeRolledBack
}

func (e *Executor) failConfigApplyRecord(operationID string, result configapply.TrustedBundleResult, volumes *volumeRecovery, eventID string, eventType string, phase string, nextAction string, cause error, now time.Time) (operation.OperationRecord, error) {
	rolledBack := result.Outcome == configapply.OutcomeRolledBack
	if rolledBack {
		candidate := result.Plan.GenerationRecord.GenerationID
		if err := abandonCandidateGeneration(e.Root, candidate, operationID, "configuration apply rolled back", now); err != nil {
			cause = errorsJoin(cause, fmt.Errorf("abandon rolled-back candidate: %w", err))
			nextAction = "inspect the rolled-back candidate generation and repair its status before retrying"
			rolledBack = false
		}
	}
	// A live apply refused before activation changed nothing outside the
	// candidate, unless it changed volumes first.
	refused := result.Outcome == configapply.OutcomeRefusedBeforeActivation &&
		result.Plan.GenerationRecord.GenerationID != "" && !volumes.changed()
	if refused {
		if err := abandonCandidateGeneration(e.Root, result.Plan.GenerationRecord.GenerationID, operationID, "configuration apply refused before activation", now); err != nil {
			cause = errorsJoin(cause, fmt.Errorf("abandon refused candidate: %w", err))
			refused = false
		}
	}
	networkChanged := false
	for _, diagnostic := range result.Plan.Decision.Diagnostics {
		for _, path := range diagnostic.Paths {
			networkChanged = networkChanged || networkdconfig.IsPath(path)
		}
	}
	// A candidate this failure could not abandon refuses every later apply
	// until it is removed.
	pending := ""
	if candidate := result.Plan.GenerationRecord.GenerationID; candidate != "" && !rolledBack && !refused {
		if _, status, err := generation.ReadGeneration(e.Root, candidate); err == nil && status.CommitState == generation.CommitStateCandidate {
			pending = candidate
		}
	}
	return e.update(operationID, eventID, eventType, func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = phase
		if result.Plan.GenerationRecord.GenerationID != "" {
			record.PreviousGenerationID = result.Plan.GenerationRecord.ConfigApply.PreviousGeneration
			record.CandidateGenerationID = result.Plan.GenerationRecord.GenerationID
		}
		if result.Status.Phase != "" {
			record.ConfigApplyPhase = result.Status.Phase
			record.ChangedDomains = append([]string(nil), result.Status.ChangedDomains...)
		}
		record.ActivationState = configApplyActivationState(result.Status, true)
		reason := inventory.Redact(cause.Error())
		switch {
		case rolledBack:
			record.Phase = generation.ConfigApplyPhaseRolledBack
			record.GenerationCommitState = operation.GenerationCommitAbandoned
			target := result.Plan.GenerationRecord.ConfigApply.PreviousGeneration
			record.HostRollback = target
			switch {
			case networkChanged:
				// Native reloads restore saved inputs but can retain changed kernel devices.
				record.FailNeedsRepair(now, reason, volumes.nextAction(fmt.Sprintf("previous generation %s was restored, but running networking may differ; inspect the network and recreate affected interfaces or reboot before retrying", target)))
			case len(volumes.stopped) > 0:
				record.FailNeedsRepair(now, reason, volumes.nextAction(fmt.Sprintf("previous generation %s was restored", target)))
			default:
				record.RollBack(now, reason, fmt.Sprintf("previous generation %s and its runtime state were restored; correct the rejected configuration and retry", target))
			}
		case refused:
			record.GenerationCommitState = operation.GenerationCommitAbandoned
			record.Abort(now, reason, "the apply stopped before changing the running system; correct the configuration and retry")
		default:
			next := volumes.nextAction(nextAction)
			if pending != "" {
				next = removeCandidateFirst(e.Root, pending, next)
			}
			record.FailNeedsRepair(now, reason, next)
		}
		completeConfigApplyInvocation(record.Invocations, liveConfigApplyInvocationID(operationID), now, record.Result)
		return record, nil
	})
}

// removeCandidateFirst leads a next action with the removal of the candidate
// generation that refuses every later change until it is gone.
func removeCandidateFirst(root, candidate, next string) string {
	return fmt.Sprintf("before retrying, %s; %s", generation.CandidateRemovalSteps(root, candidate), next)
}

func configApplyRequestFromProto(req *agentapi.ConfigApplyOperationRequest) operation.ConfigApplyRequest {
	if req == nil {
		return operation.ConfigApplyRequest{}
	}
	return operation.ConfigApplyRequest{
		ApplyMode:                          strings.TrimSpace(req.ApplyMode),
		NodeName:                           strings.TrimSpace(req.NodeName),
		CandidateGenerationID:              strings.TrimSpace(req.CandidateGenerationId),
		ConfigYAML:                         req.ConfigYaml,
		DestructiveStorageAcknowledgements: append([]string(nil), req.DestructiveStorageAcknowledgements...),
		VolumeRebinds:                      append([]string(nil), req.VolumeRebinds...),
	}
}

func configApplyActivationMode(operationKind string) string {
	if operationKind == OperationKindGenerationStage {
		return operation.ActivationModeNextBoot
	}
	return operation.ActivationModeLive
}

func configApplyOperationKind(acceptedMode string) (string, error) {
	switch acceptedMode {
	case generation.ApplyModeLive:
		return OperationKindGenerationApply, nil
	case generation.ApplyModeNextBoot:
		return OperationKindGenerationStage, nil
	default:
		return "", fmt.Errorf("unsupported accepted applyMode %q", acceptedMode)
	}
}

func validateConfigApplyRequest(operationKind string, req *agentapi.ConfigApplyOperationRequest) error {
	if req == nil {
		return fmt.Errorf("configApply is required")
	}
	switch operationKind {
	case OperationKindGenerationApply:
		if req.ApplyMode != generation.ApplyModeLive && req.ApplyMode != generation.ApplyModeAuto {
			return fmt.Errorf("generation-apply requires applyMode %q or %q", generation.ApplyModeLive, generation.ApplyModeAuto)
		}
	case OperationKindGenerationStage:
		if req.ApplyMode != generation.ApplyModeNextBoot && req.ApplyMode != generation.ApplyModeAuto {
			return fmt.Errorf("generation-stage requires applyMode %q or %q", generation.ApplyModeNextBoot, generation.ApplyModeAuto)
		}
	default:
		return fmt.Errorf("operationKind %q does not accept configApply", operationKind)
	}
	if strings.TrimSpace(req.CandidateGenerationId) != "" {
		if err := cleanPublicID("candidateGenerationID", req.CandidateGenerationId); err != nil {
			return err
		}
	}
	if strings.TrimSpace(req.ConfigYaml) == "" {
		return fmt.Errorf("configYAML is required")
	}
	if err := disk.ValidateDestructiveVolumeAcknowledgementKeys(req.DestructiveStorageAcknowledgements); err != nil {
		return err
	}
	return nil
}

func requestCandidateGenerationID(req *agentapi.SubmitOperationRequest) string {
	if req.GetHostUpgrade() != nil {
		return strings.TrimSpace(req.GetHostUpgrade().GetCandidateGenerationId())
	}
	if req.GetConfigApply() != nil {
		return strings.TrimSpace(req.GetConfigApply().GetCandidateGenerationId())
	}
	return strings.TrimSpace(req.GetBootstrap().GetCandidateGenerationId())
}

func requestActivationMode(req *agentapi.SubmitOperationRequest) string {
	if req.GetHostUpgrade() != nil {
		return operation.ActivationModeNextBoot
	}
	if req.GetConfigApply() != nil {
		return strings.TrimSpace(req.GetConfigApply().GetApplyMode())
	}
	return operation.ActivationModeLive
}

func (s *Server) configApplyBase(nodeName string, generationID string) (configapply.TrustedBundleRequest, error) {
	return gatedConfigApplyBase(s.Root, nodeName, generationID, s.clock)
}

func configApplyBase(root string, nodeName string, generationID string, now func() time.Time) (configapply.TrustedBundleRequest, error) {
	currentID, err := currentGenerationID(root)
	if err != nil {
		return configapply.TrustedBundleRequest{}, err
	}
	spec, status, err := generation.ReadGeneration(root, currentID)
	if err != nil {
		return configapply.TrustedBundleRequest{}, fmt.Errorf("read current generation: %w", err)
	}
	current := generation.RecordFromSplit(spec, status)
	configuration, err := configapply.ReadGenerationConfiguration(root, currentID)
	if err != nil {
		return configapply.TrustedBundleRequest{}, err
	}
	currentManifest := configuration.Manifest
	if strings.TrimSpace(nodeName) == "" {
		nodeName = currentManifest.Node.Identity.Hostname
	}
	kubernetesVersion := currentKubernetesPayloadVersion(current)
	kubernetesActivationPath := currentKubernetesActivationPath(current)
	var endpointAdvertiserSysext *generation.ExtensionRef
	if currentManifest.Node.SystemRole == "control-plane" {
		artifact, artifactErr := installer.ReadEndpointAdvertiserArtifact(root)
		if artifactErr == nil {
			endpointAdvertiserSysext = &artifact.Extension
		} else if !errors.Is(artifactErr, os.ErrNotExist) {
			return configapply.TrustedBundleRequest{}, artifactErr
		}
	}
	if currentManifest.Node.Kubernetes.Kubeadm.ConfigRef != "" && (kubernetesVersion == "" || kubernetesActivationPath == "") {
		intent, _, err := installer.ReadClusterIntent(root)
		if err != nil {
			return configapply.TrustedBundleRequest{}, fmt.Errorf("read current cluster intent: %w", err)
		}
		if kubernetesVersion == "" {
			kubernetesVersion = strings.TrimSpace(intent.Kubernetes.PayloadVersion)
		}
		if kubernetesActivationPath == "" {
			kubernetesActivationPath = clusterIntentKubernetesActivationPath(intent)
		}
	}
	current = inheritCurrentKernelCommandLine(root, current, current.ConfiguredKernelCommandLine)
	return configapply.TrustedBundleRequest{
		Root:                            root,
		NodeName:                        strings.TrimSpace(nodeName),
		GenerationID:                    strings.TrimSpace(generationID),
		CurrentManifest:                 currentManifest,
		CurrentRecord:                   current,
		KubeadmConfigs:                  kubeadmPlans(configuration),
		RuntimeKubernetesVersion:        kubernetesVersion,
		RuntimeKubernetesActivationPath: kubernetesActivationPath,
		KubernetesInitialized:           controlPlaneKubernetesInitialized(root),
		KubeletRegistered:               kubeletRegistered(root),
		EndpointAdvertiserSysext:        endpointAdvertiserSysext,
		Chown:                           func(string, int, int) error { return nil },
		Now:                             now,
	}, nil
}

// gatedConfigApplyBase is the base of a configuration apply, which an
// unfinished live apply restricts. A host upgrade reboots out of that state, so
// it plans from configApplyBase.
func gatedConfigApplyBase(root, nodeName, generationID string, now func() time.Time) (configapply.TrustedBundleRequest, error) {
	base, err := configApplyBase(root, nodeName, generationID, now)
	if err != nil {
		return configapply.TrustedBundleRequest{}, err
	}
	base.Unfinished, err = unfinishedGeneration(root, base.CurrentRecord.GenerationID)
	if err != nil {
		return configapply.TrustedBundleRequest{}, err
	}
	return base, nil
}

func unfinishedGeneration(root, currentID string) (*configapply.UnfinishedGeneration, error) {
	id, err := generation.UnfinishedLinkedApply(root)
	if err != nil || id == "" || id == currentID {
		return nil, err
	}
	spec, status, err := generation.ReadGeneration(root, id)
	if err != nil {
		return nil, fmt.Errorf("read unfinished generation: %w", err)
	}
	configuration, err := configapply.ReadGenerationConfiguration(root, id)
	if err != nil {
		return nil, fmt.Errorf("read unfinished generation configuration: %w", err)
	}
	return &configapply.UnfinishedGeneration{
		Record:        generation.RecordFromSplit(spec, status),
		Configuration: configuration,
	}, nil
}

// kubeletRegistered reports whether kubelet holds credentials for an existing
// Node object, after which kubeadm registration input no longer applies.
func kubeletRegistered(root string) bool {
	info, err := os.Stat(rootedRuntimePath(root, "/etc/kubernetes/kubelet.conf"))
	return err == nil && info.Mode().IsRegular()
}

func controlPlaneKubernetesInitialized(root string) bool {
	for _, path := range []string{"/etc/kubernetes/admin.conf", "/etc/kubernetes/manifests/kube-apiserver.yaml"} {
		if info, err := os.Stat(rootedRuntimePath(root, path)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// kubeadmPlans is the kubeadm input an apply starts from, which inline input
// in the request may replace.
func kubeadmPlans(configuration configapply.GenerationConfiguration) map[string]kubeadmconfig.Plan {
	if configuration.Kubeadm.IsZero() {
		return nil
	}
	return map[string]kubeadmconfig.Plan{configuration.Kubeadm.Name(): configuration.Kubeadm.Plan()}
}

func clusterIntentKubernetesActivationPath(intent installer.ClusterIntent) string {
	path := strings.TrimSpace(intent.Kubernetes.SysextPath)
	if path == "" {
		if strings.TrimSpace(intent.Kubernetes.PayloadVersion) == "" {
			return ""
		}
		return "/run/extensions/katl-kubernetes.raw"
	}
	return "/run/extensions/" + filepath.Base(path)
}

func currentKubernetesPayloadVersion(record generation.Record) string {
	for _, sysext := range record.Sysexts {
		if sysext.Name == "kubernetes" {
			return strings.TrimSpace(sysext.PayloadVersion)
		}
	}
	return ""
}

func currentKubernetesActivationPath(record generation.Record) string {
	for _, sysext := range record.Sysexts {
		if sysext.Name == "kubernetes" {
			return strings.TrimSpace(sysext.ActivationPath)
		}
	}
	return ""
}

func (s *Server) validateCandidateGenerationAvailable(generationID string) error {
	if err := cleanPublicID("candidateGenerationID", generationID); err != nil {
		return err
	}
	dir, err := generation.GenerationDir(s.Root, generationID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dir); err == nil {
		return fmt.Errorf("candidateGenerationID %q already exists", generationID)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read candidate generation directory: %w", err)
	}
	baseErr := s.validateMutationBase("")
	if err := s.refuseOverUnfinishedOperation(baseErr != nil); err != nil {
		return err
	}
	return baseErr
}

// refuseOverUnfinishedOperation refuses configuration over an operation that
// startup recovery could not end. When the base is refused, any unfinished
// operation answers for it: that operation owns the state it left, so advice to
// remove its candidate would not apply.
func (s *Server) refuseOverUnfinishedOperation(baseRefused bool) error {
	inventory, err := s.Store.Inventory()
	if err != nil {
		return fmt.Errorf("read node operation history: %w", err)
	}
	node := generation.NodeName(s.Root)
	for _, id := range activeOperationIDs(inventory.Records) {
		_, unrecovered := s.unrecoveredReason(id)
		if !unrecovered && !baseRefused {
			continue
		}
		record, err := s.Store.Read(id)
		if err != nil {
			return fmt.Errorf("read operation %s: %w", id, err)
		}
		status := s.operationStatus(record, false)
		if !unrecovered {
			return fmt.Errorf("operation %s is unfinished and blocks changes; follow it with '%s'", id, operationStatusCommand(id, node))
		}
		return fmt.Errorf("operation %s is unfinished and blocks changes: %s. Next: %s. Check it with '%s'", id, status.FailureReason, status.NextAction, operationStatusCommand(id, node))
	}
	return nil
}

func operationStatusCommand(operationID, node string) string {
	return fmt.Sprintf("katlctl operations status %s --config cluster.yaml --node %s --watch", operationID, node)
}

func currentGenerationID(root string) (string, error) {
	targets, err := readNodeBootTargets(root, efiboot.Reader{})
	if err != nil {
		return "", err
	}
	if targets.Current == "" {
		return "", fmt.Errorf("current generation is not recorded")
	}
	return targets.Current, nil
}

func readNodeBootTargets(root string, efi efiboot.Reader) (generation.BootTargets, error) {
	return generation.ReadBootTargets(root, func(selection generation.BootSelectionRecord) string {
		return currentGenerationFromSelection(root, selection)
	}, efi)
}

func currentGenerationFromSelection(root string, selection generation.BootSelectionRecord) string {
	if selection.PendingHealthValidation {
		target := strings.TrimSpace(selection.TargetBootGenerationID)
		transaction := strings.TrimSpace(selection.PendingTransactionID)
		if target != "" && transaction != "" {
			store, storeErr := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
			if storeErr == nil {
				record, readErr := store.Read(transaction)
				if readErr == nil && record.Terminal && record.Result == operation.ResultSucceeded && record.ActivationState == operation.ActivationStateActiveLive && record.CandidateGenerationID == target {
					return target
				}
			}
		}
	}
	for _, candidate := range []string{selection.ActiveGenerationID, selection.BootedGenerationID, selection.TargetBootGenerationID, selection.DefaultGenerationID} {
		if strings.TrimSpace(candidate) != "" {
			return strings.TrimSpace(candidate)
		}
	}
	return ""
}

func inheritCurrentKernelCommandLine(root string, record generation.Record, replaced []string) generation.Record {
	options, err := kernelcmdline.ReadCurrent(root)
	if err != nil {
		return record
	}
	record.KernelCommandLine = kernelcmdline.MergeCurrent(record.KernelCommandLine, options, replaced)
	return record
}

func mergeKernelCommandLine(base []string, current []string) []string {
	return generation.MergeKernelCommandLine(base, current)
}

type commandRunnerFunc func(context.Context, configapply.Command) (configapply.CommandResult, error)

func (f commandRunnerFunc) Run(ctx context.Context, command configapply.Command) (configapply.CommandResult, error) {
	return f(ctx, command)
}

func runConfigApplyCommand(ctx context.Context, command configapply.Command) (configapply.CommandResult, error) {
	if len(command.Argv) == 0 {
		return configapply.CommandResult{}, fmt.Errorf("command argv is required")
	}
	runCtx := ctx
	cancel := func() {}
	if command.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, command.Timeout)
	}
	defer cancel()
	cmd := exec.CommandContext(runCtx, command.Argv[0], command.Argv[1:]...)
	stdout, err := cmd.Output()
	result := configapply.CommandResult{Stdout: string(stdout)}
	if exitErr, ok := err.(*exec.ExitError); ok {
		result.ExitStatus = exitErr.ExitCode()
		result.Stderr = string(exitErr.Stderr)
		return result, nil
	}
	if err != nil {
		result.ExitStatus = -1
		return result, err
	}
	result.ExitStatus = 0
	return result, nil
}

type generationActivator struct {
	root string
	run  ToolRunner
}

func (a generationActivator) Activate(ctx context.Context, record generation.Record) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := generation.ApplyActivation(a.root, record)
	return err
}

func (a generationActivator) Rollback(ctx context.Context, targetGenerationID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	metadataPath, err := generation.MetadataPath(a.root, targetGenerationID)
	if err != nil {
		return err
	}
	record, err := generation.ReadRecord(metadataPath)
	if err != nil {
		return err
	}
	_, err = generation.ApplyActivation(a.root, record)
	return err
}

func (a generationActivator) CheckConfextMerge(ctx context.Context, generationID string) error {
	observation, err := generation.ObserveRunningMerge(ctx, a.root, generationID, mergeRunner(a.run))
	if err != nil {
		return fmt.Errorf("check the merged extensions of generation %s: %w", generationID, err)
	}
	return observation.Check(extensionrecord.Confext)
}

// mergeRunner runs the commands of a merge observation through run.
func mergeRunner(run ToolRunner) generation.MergeRunner {
	return func(ctx context.Context, argv []string) ([]byte, error) {
		result := run(ctx, argv, nil)
		if result.Err != nil || result.ExitStatus != 0 {
			return nil, errors.New(toolFailure(result))
		}
		return result.Stdout, nil
	}
}

// refuseSkippedExtensions refuses, before anything is staged, a candidate that
// keeps an image the running generation selects and systemd does not merge: the
// candidate's boot would fail the merge check.
func refuseSkippedExtensions(ctx context.Context, root string, current, candidate generation.Record, run ToolRunner) error {
	if !slices.ContainsFunc(candidate.Sysexts, func(ref generation.ExtensionRef) bool {
		_, layer := generation.KatlLayer(ref)
		return !layer
	}) && len(candidate.BundledConfexts) == 0 {
		return nil
	}
	if run == nil {
		run = runChildProcess
	}
	observation, err := generation.ObserveRunningMerge(ctx, root, current.GenerationID, mergeRunner(run))
	if err != nil {
		return fmt.Errorf("check the merged extensions of generation %s: %w", current.GenerationID, err)
	}
	var skipped []string
	for _, image := range observation.Images {
		if image.Unmerged && observation.SelectsBundleImage(candidate, image) {
			skipped = append(skipped, fmt.Sprintf("%s image %s", image.Class, image.Name))
		}
	}
	if len(skipped) == 0 {
		return nil
	}
	return fmt.Errorf("%s: selected by running generation %s but not merged by systemd, so a generation that keeps it would fail boot health; remove its extension from systemExtensions, or select a release of it built for this KatlOS version, then apply again", strings.Join(skipped, ", "), current.GenerationID)
}

func validateApplyMode(mode string) error {
	switch strings.TrimSpace(mode) {
	case generation.ApplyModeAuto, generation.ApplyModeLive, generation.ApplyModeNextBoot:
		return nil
	default:
		return fmt.Errorf("applyMode must be %q, %q, or %q", generation.ApplyModeAuto, generation.ApplyModeLive, generation.ApplyModeNextBoot)
	}
}

func configApplyDiagnostics(decision configapply.Decision) []string {
	out := make([]string, 0, len(decision.Diagnostics))
	for _, diagnostic := range decision.Diagnostics {
		parts := []string{diagnostic.Domain, diagnostic.Decision}
		if diagnostic.Message != "" {
			parts = append(parts, diagnostic.Message)
		}
		out = append(out, strings.Join(parts, ": "))
	}
	return out
}

func configApplyMutationScopes(decision configapply.Decision) []string {
	out := []string{"generation-state", "confext-activation"}
	for _, domain := range decision.ChangedDomains {
		out = append(out, "config-domain:"+domain)
	}
	return out
}

func liveConfigApplyInvocationID(operationID string) string {
	return "config-apply-live-" + operationID
}

func completeConfigApplyInvocation(invocations []operation.InvocationRecord, id string, completedAt time.Time, result string) {
	for i := range invocations {
		if invocations[i].InvocationID == id && invocations[i].CompletedAt == nil {
			invocations[i].CompletedAt = &completedAt
			invocations[i].Result = result
			if result == operation.ResultSucceeded {
				invocations[i].ExitStatus = 0
			} else {
				invocations[i].ExitStatus = 1
			}
			return
		}
	}
}

func configApplyActivationState(status generation.ConfigApplyStatus, failed bool) string {
	switch status.Phase {
	case generation.ConfigApplyPhaseActive:
		return operation.ActivationStateActiveLive
	case generation.ConfigApplyPhaseRolledBack:
		return operation.ActivationStateRolledBack
	case generation.ConfigApplyPhaseActivating, generation.ConfigApplyPhaseRollingBack:
		return operation.ActivationStateActivating
	}
	if failed {
		return operation.ActivationStateFailed
	}
	if status.AcceptedApplyMode == generation.ApplyModeNextBoot {
		return operation.ActivationStatePending
	}
	return operation.ActivationStateActiveLive
}

func errorsJoin(errs ...error) error {
	var out error
	for _, err := range errs {
		if err != nil {
			if out == nil {
				out = err
			} else {
				out = fmt.Errorf("%w; %v", out, err)
			}
		}
	}
	return out
}

// managementAddress returns the node-local address of the management session.
func managementAddress(ctx context.Context) netip.Addr {
	client, ok := peer.FromContext(ctx)
	if !ok || client.LocalAddr == nil {
		return netip.Addr{}
	}
	address, err := netip.ParseAddrPort(client.LocalAddr.String())
	if err != nil {
		return netip.Addr{}
	}
	return address.Addr().Unmap()
}

func parseManagementAddress(value string) netip.Addr {
	address, err := netip.ParseAddr(value)
	if err != nil {
		return netip.Addr{}
	}
	return address
}

func containerdRuntimesToProto(fields []configapply.RuntimeField) []*agentapi.ContainerdRuntimeField {
	var out []*agentapi.ContainerdRuntimeField
	for _, field := range fields {
		out = append(out, &agentapi.ContainerdRuntimeField{
			Handler: field.Handler, Field: field.Field, Value: field.Value,
			Source: field.Source, OverriddenBy: field.OverriddenBy,
		})
	}
	return out
}
