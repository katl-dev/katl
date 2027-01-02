package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"time"

	"github.com/katl-dev/katl/internal/boothealth"
	"github.com/katl-dev/katl/internal/efiboot"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *Server) SelectGeneration(ctx context.Context, req *agentapi.GenerationMutationRequest) (*agentapi.GenerationMutationResult, error) {
	if err := s.awaitBootHealth(ctx); err != nil {
		return nil, err
	}
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	if err := s.validateGenerationMutation(ctx, req, s.validateSelectionBase); err != nil {
		return nil, err
	}
	// An unreadable boot selection admits only the selection of the running
	// generation, which rebuilds the record.
	targets, targetsErr := readNodeBootTargets(s.Root, efiboot.Reader{})
	var unreadable *generation.SelectionUnreadableError
	rebuilding := errors.As(targetsErr, &unreadable)
	if rebuilding && req.GenerationId != targets.Current {
		return nil, status.Errorf(codes.FailedPrecondition, "select generation: %v", targetsErr)
	}
	selectsCurrent := (targetsErr == nil || rebuilding) && targets.Current == req.GenerationId
	if err := s.validateEtcdGeneration(req.GenerationId); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "select generation: %v", err)
	}
	// Selecting the running generation, as when cancelling a pending trial,
	// changes neither its runtime nor its mounts, so only another generation
	// is checked against the state volume and the attached disks.
	if !selectsCurrent {
		if _, _, err := generation.ReadSelectable(s.Root, req.GenerationId); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "select generation: %v", err)
		}
		run := s.RunVolumeDiscovery
		if run == nil {
			run = runChildProcess
		}
		if err := refuseIncapableRuntime(s.volumeDevices, s.readStateVolume, s.Root, req.GenerationId); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "select generation: %v", err)
		}
		if err := refuseLabelMountedSystemDisk(ctx, s.volumeDevices, run, s.Root, req.GenerationId); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "select generation: %v", err)
		}
		if err := refuseUnresolvedVolumes(ctx, s.volumeDevices, run, s.Root, req.GenerationId); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "select generation: %v", err)
		}
	}
	if err := s.mountGenerationBootRoot(ctx); err != nil {
		return nil, err
	}
	// Selecting a configuration with encrypted volumes commits the node to
	// them, so the offer is settled for the target before it is chosen.
	encrypted, err := encryptedVolumes(s.Root, req.GenerationId)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "select generation: %v", err)
	}
	var unbootable []string
	if !selectsCurrent {
		unbootable, err = s.unbootableWarnings(encrypted)
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "select generation: %v", err)
		}
		if err := s.offerBootGenerations(encrypted); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "select generation: %v", err)
		}
	}
	err = s.BootMover.Select(ctx, generation.SelectRequest{GenerationID: req.GenerationId, OneShot: req.OneShot})
	if offerErr := s.offerBootGenerations(nil); offerErr != nil {
		log.Printf("update bootable generations after selecting %s: %v", req.GenerationId, offerErr)
	}
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "select generation: %v", err)
	}
	warnings := append(unbootable, s.obstructionWarnings()...)
	if rebuilding {
		warnings = append(warnings, "rebuilt the boot selection record from the running generation; any pending boot trial was discarded")
	}
	return &agentapi.GenerationMutationResult{GenerationId: req.GenerationId, OneShot: req.OneShot, Warnings: warnings}, nil
}

// Persistent etcd manifests and data outlive host generations. A boot fallback
// does not supply the evidence needed to authorize older Kubernetes tooling.
func (s *Server) validateEtcdGeneration(generationID string) error {
	inventory, err := s.Store.Inventory()
	if err != nil {
		return err
	}
	// An operation whose journal cannot be read may be an upgrade that migrated
	// etcd data, so only a known unrelated kind lets the rollback proceed.
	for _, obstruction := range inventory.Blocking() {
		if obstruction.OperationKind == "" || obstruction.OperationKind == OperationKindKubeadmUpgrade {
			return fmt.Errorf("the journal of operation %s is unreadable, so a kubeadm upgrade cannot be ruled out: %v; %s", obstruction.OperationID, obstruction.Cause, journalRepairNextStep)
		}
	}
	var latest operation.OperationRecord
	for _, record := range inventory.Records {
		if record.OperationKind == OperationKindKubeadmUpgrade && record.ExternalMutationStarted && record.KubernetesSysextUpdate != nil && record.KubernetesSysextUpdate.UpgradeRole != "worker" && (latest.OperationID == "" || record.CreatedAt.After(latest.CreatedAt)) {
			latest = record
		}
	}
	if latest.OperationID == "" {
		return nil
	}
	spec, _, err := generation.ReadGeneration(s.Root, generationID)
	if err != nil {
		return err
	}
	ref, ok := kubernetesRef(spec.Sysexts)
	if !ok || ref.PayloadVersion != latest.KubernetesSysextUpdate.TargetPayloadVersion {
		return fmt.Errorf("host generation fallback cannot authorize older Kubernetes or etcd against potentially migrated data; inspect upgrade %s and repair or replace the affected member", latest.OperationID)
	}
	return nil
}

func (s *Server) RemoveGeneration(ctx context.Context, req *agentapi.GenerationMutationRequest) (*agentapi.GenerationMutationResult, error) {
	if err := s.awaitBootHealth(ctx); err != nil {
		return nil, err
	}
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	if err := s.validateGenerationMutation(ctx, req, s.validateExpectedCurrentGeneration); err != nil {
		return nil, err
	}
	if req.OneShot {
		return nil, status.Error(codes.InvalidArgument, "oneShot is only valid for boot selection")
	}
	if err := s.mountGenerationBootRoot(ctx); err != nil {
		return nil, err
	}
	if err := s.BootMover.Remove(req.GenerationId); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "remove generation: %v", err)
	}
	return &agentapi.GenerationMutationResult{GenerationId: req.GenerationId}, nil
}

// validateSelectionBase also accepts the running generation as current while
// the boot selection record is unreadable.
func (s *Server) validateSelectionBase(expected string) error {
	targets, err := readNodeBootTargets(s.Root, efiboot.Reader{})
	var unreadable *generation.SelectionUnreadableError
	if errors.As(err, &unreadable) && expected == targets.Current {
		return nil
	}
	return s.validateExpectedCurrentGeneration(expected)
}

func (s *Server) validateGenerationMutation(ctx context.Context, req *agentapi.GenerationMutationRequest, validateBase func(string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if req == nil {
		return status.Error(codes.InvalidArgument, "request is required")
	}
	if err := cleanPublicID("generationID", req.GenerationId); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.validateMutationTargetAt(req.ExpectedEnrollmentId, req.ExpectedInventoryNodeName, req.ExpectedMachineId, req.ExpectedCurrentGenerationId, validateBase); err != nil {
		return err
	}
	ids, err := s.activeOperationIDs()
	if err != nil {
		return status.Errorf(codes.Internal, "read active operations: %v", err)
	}
	if len(ids) > 0 {
		return status.Error(codes.FailedPrecondition, "wait for the active operation to finish before managing generations")
	}
	return nil
}

func (s *Server) mountGenerationBootRoot(ctx context.Context) error {
	if s.MountBootRoot == nil || s.BootMover == nil {
		return fmt.Errorf("boot management is not configured")
	}
	return s.MountBootRoot(ctx, filepath.Join(runtimeRoot(s.Root), "efi"))
}

func (s *Server) generationRetention() (generation.Retention, error) {
	current, err := currentGenerationID(s.Root)
	if err != nil {
		return generation.Retention{}, err
	}
	manifest, _, err := configapply.ReadEffectiveGenerationManifest(s.Root, current)
	if err != nil {
		return generation.Retention{}, err
	}
	if manifest.Node.GenerationRetention == nil {
		return generation.Retention{}, nil
	}
	return *manifest.Node.GenerationRetention, nil
}

func (s *Server) pruneGenerations(ctx context.Context) (bool, error) {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	if err := s.requireNoObstruction(); err != nil {
		// Pruning is background work; an unreadable operation may own a generation.
		return false, nil
	}
	ids, err := s.activeOperationIDs()
	if err != nil {
		return false, err
	}
	if len(ids) > 0 {
		return false, nil
	}
	if err := cleanupHostUpgradeStorage(ctx, s.Root, "", runChildProcess, s.clock()); err != nil {
		return false, fmt.Errorf("clean host upgrade workspace: %w", err)
	}
	selection, err := generation.ReadBootSelection(s.Root)
	if err != nil {
		return false, err
	}
	if selection.PendingHealthValidation || selection.RecoveryRequired {
		return false, nil
	}
	if s.nodeBootHealth(ctx).State != boothealth.Healthy {
		return false, nil
	}
	policy, err := s.generationRetention()
	if err != nil {
		return false, err
	}
	if err := s.mountGenerationBootRoot(ctx); err != nil {
		return false, err
	}
	// This also settles the offer after a boot that changed the node's
	// configuration, and after an interrupted apply.
	if err := s.offerBootGenerations(nil); err != nil {
		log.Printf("update bootable generations: %v", err)
	}
	removed, err := s.BootMover.Prune(policy, s.clock())
	if len(removed) > 0 {
		log.Printf("generation cleanup removed %v", removed)
	}
	if errors.Is(err, generation.ErrBootMoveBlocked) {
		// A boot move outstanding from this boot defers cleanup to a later cycle.
		return false, nil
	}
	return err == nil, err
}

func (s *Server) maintainGenerations(ctx context.Context, retryInterval time.Duration) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		runCtx, cancel := context.WithTimeout(ctx, time.Minute)
		complete, err := s.pruneGenerations(runCtx)
		if err != nil && ctx.Err() == nil {
			log.Printf("generation cleanup: %v", err)
		}
		cancel()
		// Retry until boot health and active operations permit cleanup. Once it
		// succeeds, periodic evaluation ages out retained generations.
		interval := retryInterval
		if complete {
			interval = time.Hour
		}
		timer.Reset(interval)
	}
}
