package agent

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/katl-dev/katl/internal/nodeidentity"
	"github.com/katl-dev/katl/internal/retry"

	"github.com/katl-dev/katl/internal/installer/payloadbundle"

	"github.com/katl-dev/katl/internal/apiproxy"
	"github.com/katl-dev/katl/internal/boothealth"
	"github.com/katl-dev/katl/internal/bootstrap/cluster"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/efiboot"
	"github.com/katl-dev/katl/internal/externalworker"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer"
	"github.com/katl-dev/katl/internal/installer/bootstrapplan"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/kubernetesbundle"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/kubernetesidentity"
	"github.com/katl-dev/katl/internal/managementnetwork"
	"github.com/katl-dev/katl/internal/targetfacts"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"
)

const (
	APIVersion = operation.APIVersion

	RequestKind                   = "SubmitOperationRequest"
	RebootRequestKind             = "RebootRequest"
	ShutdownRequestKind           = "ShutdownRequest"
	WorkerJoinMaterialRequestKind = "CreateWorkerJoinMaterialRequest"

	defaultWorkerJoinMaterialTTL     = 30 * time.Minute
	maxWorkerJoinMaterialTTL         = 24 * time.Hour
	workerJoinMaterialCommandTimeout = 30 * time.Second
)

// DefaultListen listens on every address at the management port that
// workstations dial.
var DefaultListen = "tcp://0.0.0.0:" + strconv.Itoa(inventory.ManagementPort)

var bootstrapOperationKinds = []string{
	"bootstrap-init",
	"bootstrap-join-control-plane",
	"bootstrap-join-worker",
	"generation-apply",
	"generation-stage",
	"kubeadm-upgrade",
	"kubeadm-upgrade-prepare",
	OperationKindKubeadmControlPlaneConfig,
	OperationKindDestructiveReset,
	OperationKindHostUpgrade,
	operationKindHostUpgradeV2,
	operationKindHostUpgradeHandoff,
	OperationKindEtcdMemberRemove,
	configapply.OperationKindExtensionAdmission,
	configapply.OperationKindEncryptedVolumes,
	configapply.OperationKindTimeSyncProvider,
}

type Dispatcher interface {
	Dispatch(ctx context.Context, record operation.OperationRecord) error
}

type Server struct {
	MountBootRoot func(context.Context, string) error
	// BootMover is the only writer of boot targets; nil disables boot management.
	BootMover *generation.BootMover
	agentapi.UnimplementedKatlcAgentServer

	Root                     string
	Store                    operation.Store
	MachineID                string
	EnrollmentID             string
	InventoryNodeName        string
	AgentStartID             string
	StartedAt                time.Time
	SupportedOperationKinds  []string
	Dispatcher               Dispatcher
	RunJoinMaterial          ToolRunner
	RunEndpointLifecycle     ToolRunner
	RunKubernetesStatus      ToolRunner
	readAPIServerVersion     func(context.Context, []byte) (string, error)
	RunSystemExtensionStatus ToolRunner
	RunVolumeDiscovery       ToolRunner
	volumeDevices            volumeDevices
	readStateVolume          stateVolumeReader
	// encryptionCommands changes the unlock credentials of encrypted volumes.
	encryptionCommands disk.CredentialRunner
	stateTPM           stateTPMObservation
	// unrecovered holds why startup recovery left an operation active.
	unrecoveredMu   sync.Mutex
	unrecovered     map[string]string
	recoveryBackoff retry.Backoff
	// recoveryKeys is shared with the executor that runs the applies.
	recoveryKeys          *recoveryKeyStage
	RunEtcd               ToolRunner
	RunReboot             ToolRunner
	runBootctl            ToolRunner
	efiStatfs             func(int, *unix.Statfs_t) error
	RunShutdown           ToolRunner
	RunBootHealthStatus   ToolRunner
	readManagementNetwork func(context.Context) ([]byte, error)
	RunManagementTrial    ToolRunner
	ManagementTrialClock  nodeidentity.TrialClock
	Now                   func() time.Time
	OperationID           func(string, time.Time) (string, error)
	AvailableStorage      availableStorageFunc
	submitMu              sync.Mutex
	etcdMaintenanceMu     sync.Mutex
	// management owns which credentials this process's listener serves.
	management managementListener
	// managementTrialPoll bounds how long a served trial's deadline can pass
	// unnoticed, such as across a suspend; zero uses the default.
	managementTrialPoll time.Duration
}

func NewServer(root string, store operation.Store) *Server {
	now := time.Now().UTC()
	startID, _ := randomID("agent")
	return &Server{
		MountBootRoot:            runtimeBootRootMounter(root),
		BootMover:                productionBootMover(root),
		Root:                     strings.TrimSpace(root),
		Store:                    store,
		AgentStartID:             startID,
		StartedAt:                now,
		SupportedOperationKinds:  slices.Clone(bootstrapOperationKinds),
		encryptionCommands:       installer.NewExecCommandRunner(),
		recoveryKeys:             &recoveryKeyStage{},
		recoveryBackoff:          retry.NewBackoff(5*time.Second, time.Minute),
		RunJoinMaterial:          runChildProcess,
		RunEndpointLifecycle:     runChildProcess,
		RunKubernetesStatus:      runChildProcess,
		readAPIServerVersion:     readAPIServerVersion,
		RunSystemExtensionStatus: runChildProcess,
		RunVolumeDiscovery:       runChildProcess,
		RunEtcd:                  runChildProcess,
		RunReboot:                runChildProcess,
		runBootctl:               runChildProcess,
		efiStatfs:                unix.Fstatfs,
		RunShutdown:              runChildProcess,
		RunBootHealthStatus:      runChildProcess,
		readManagementNetwork:    managementnetwork.ReadState,
		RunManagementTrial:       runChildProcess,
		Now:                      func() time.Time { return time.Now().UTC() },
		OperationID:              defaultOperationID,
		AvailableStorage:         filesystemAvailable,
	}
}

func (s *Server) Reboot(ctx context.Context, req *agentapi.RebootRequest) (*agentapi.RebootAccepted, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if req.ApiVersion != APIVersion {
		return nil, status.Errorf(codes.InvalidArgument, "apiVersion must be %q", APIVersion)
	}
	if req.Kind != RebootRequestKind {
		return nil, status.Errorf(codes.InvalidArgument, "kind must be %q", RebootRequestKind)
	}
	if strings.TrimSpace(req.Actor) == "" {
		return nil, status.Error(codes.InvalidArgument, "actor is required")
	}
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	if err := s.validateMutationTarget(req.ExpectedEnrollmentId, req.ExpectedInventoryNodeName, req.ExpectedMachineId, req.ExpectedCurrentGenerationId); err != nil {
		return nil, err
	}
	target := strings.TrimSpace(req.TargetGenerationId)
	if err := cleanPublicID("targetGenerationID", target); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	active, err := s.activeOperationIDs()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read operation locks: %v", err)
	}
	if len(active) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "cannot reboot while another operation is active")
	}
	if s.BootMover == nil {
		return nil, status.Error(codes.FailedPrecondition, "boot management is not configured")
	}
	err = s.BootMover.CheckNextBoot(efiboot.Reader{Statfs: s.efiStatfs}, func(selection generation.BootSelectionRecord, efiEntries efiboot.Entries, efiErr error) error {
		if err := s.checkRebootTarget(ctx, selection, target, efiEntries, efiErr); err != nil {
			return fmt.Errorf("%w. Check 'katlctl node generations list' and restore the boot target before retrying", err)
		}
		return nil
	})
	// A failed trial that stopped before spending its reboot completes on the
	// next boot of any recorded target, so the operator's reboot is the way on.
	if err != nil && !errors.Is(err, generation.ErrTrialResolving) {
		return nil, status.Errorf(codes.FailedPrecondition, "refuse reboot: %v", err)
	}
	if s.RunReboot == nil {
		return nil, status.Error(codes.FailedPrecondition, "node reboot runner is not configured")
	}
	result := s.RunReboot(ctx, []string{"systemd-run", "--unit=katl-reboot", "--collect", "--on-active=2s", "systemctl", "reboot"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return nil, status.Errorf(codes.Internal, "schedule reboot: %s", inventory.Redact(toolFailure(result)))
	}
	return &agentapi.RebootAccepted{Scheduled: true, TargetGenerationId: target, Warnings: s.obstructionWarnings()}, nil
}

func (s *Server) checkRebootTarget(ctx context.Context, selection generation.BootSelectionRecord, target string, efiEntries efiboot.Entries, efiErr error) error {
	if next := selection.NextBootGenerationID(); next != target {
		if efiErr != nil {
			return fmt.Errorf("next systemd-boot entry is indeterminate: %w", efiErr)
		}
		return fmt.Errorf("generation %q is selected for next boot, requested %q", next, target)
	}
	spec, state, err := generation.ReadGeneration(s.Root, target)
	if err != nil {
		return err
	}
	if state.CommitState != generation.CommitStateCommitted && !generation.IsKnownGood(state) {
		return fmt.Errorf("target generation %q is not committed", target)
	}
	if err := generation.CheckBootability(s.Root, spec, state); err != nil {
		return fmt.Errorf("target generation %s %w", target, err)
	}
	if selection.IsPendingBootTarget(target) && (spec.PreviousGenerationID != "" || selection.PreviousKnownGoodGenerationID != "") {
		if err := generation.CheckTrialReboot(s.Root, selection); err != nil {
			return err
		}
	}
	if s.runBootctl == nil {
		return fmt.Errorf("boot entry inspection is not configured")
	}
	if efiErr != nil {
		return fmt.Errorf("next systemd-boot entry is indeterminate: %w", efiErr)
	}
	espPath := filepath.Join(runtimeRoot(s.Root), "efi")
	loaderConf := filepath.Join(espPath, "loader", "loader.conf")
	config, err := os.ReadFile(loaderConf)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("next systemd-boot entry is indeterminate: %w", err)
	}
	// Firmware considers preferred before LoaderEntryDefault, while bootctl
	// can report the EFI default. KatlOS does not write preferred.
	for i, line := range strings.Split(string(config), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "preferred" {
			return fmt.Errorf("next systemd-boot entry is indeterminate: %s:%d sets preferred. Remove that line and use 'katlctl node generations select' if you need to change the boot target", loaderConf, i+1)
		}
	}
	// systemd-boot owns entry matching and precedence.
	bootCtx, cancel := context.WithTimeout(ctx, bootRootMountTimeout)
	defer cancel()
	result := s.runBootctl(bootCtx, []string{"bootctl", "--esp-path=" + espPath, "--json=short", "list"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("inspect next systemd-boot entry: %s", toolFailure(result))
	}
	// bootctl can warn and continue when it cannot read a loader variable.
	if diagnostic := strings.TrimSpace(string(result.Stderr)); diagnostic != "" {
		return fmt.Errorf("next systemd-boot entry is indeterminate: %s", diagnostic)
	}
	var entries []struct {
		ID        string `json:"id"`
		IsDefault bool   `json:"isDefault"`
	}
	if err := json.Unmarshal(result.Stdout, &entries); err != nil {
		return fmt.Errorf("decode systemd-boot entries: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDefault {
			want := filepath.Base(spec.Boot.LoaderEntryPath)
			if entry.ID != want {
				return fmt.Errorf("systemd-boot will use entry %q ahead of %q for generation %s", entry.ID, want, target)
			}
			// A one-shot overrides the persistent variable. When both are
			// absent on efivarfs, bootctl can report the loader.conf default.
			if efiEntry := cmp.Or(efiEntries.OneShot, efiEntries.Default); efiEntry != "" && !strings.EqualFold(entry.ID, efiEntry) {
				return fmt.Errorf("next systemd-boot entry is indeterminate: EFI names entry %q but bootctl reports %q. Select generation %s with 'katlctl node generations select' before retrying", efiEntry, entry.ID, target)
			}
			return nil
		}
	}
	return fmt.Errorf("systemd-boot did not report a next boot entry")
}

func (s *Server) Shutdown(ctx context.Context, req *agentapi.ShutdownRequest) (*agentapi.ShutdownAccepted, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if req.ApiVersion != APIVersion {
		return nil, status.Errorf(codes.InvalidArgument, "apiVersion must be %q", APIVersion)
	}
	if req.Kind != ShutdownRequestKind {
		return nil, status.Errorf(codes.InvalidArgument, "kind must be %q", ShutdownRequestKind)
	}
	if strings.TrimSpace(req.Actor) == "" {
		return nil, status.Error(codes.InvalidArgument, "actor is required")
	}
	if err := s.validateMutationTarget(req.ExpectedEnrollmentId, req.ExpectedInventoryNodeName, req.ExpectedMachineId, req.ExpectedCurrentGenerationId); err != nil {
		return nil, err
	}
	active, err := s.activeOperationIDs()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read operation locks: %v", err)
	}
	if len(active) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "cannot shut down while another operation is active")
	}
	if s.RunShutdown == nil {
		return nil, status.Error(codes.FailedPrecondition, "node shutdown runner is not configured")
	}
	result := s.RunShutdown(ctx, []string{"systemd-run", "--unit=katl-shutdown", "--collect", "--on-active=2s", "systemctl", "poweroff"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return nil, status.Errorf(codes.Internal, "schedule shutdown: %s", inventory.Redact(toolFailure(result)))
	}
	return &agentapi.ShutdownAccepted{Scheduled: true}, nil
}

func (s *Server) GetNodeStatus(ctx context.Context, _ *agentapi.GetNodeStatusRequest) (*agentapi.NodeStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	machineID, err := s.machineID()
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "read machine id: %v", err)
	}
	enrollment, err := s.enrollment()
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "read enrollment identity: %v", err)
	}
	targets, targetErr := readNodeBootTargets(s.Root, efiboot.Reader{Statfs: s.efiStatfs})
	currentGenerationID, bootTargetGenerationID := targets.Current, targets.Next
	// An unreadable boot selection reports no current generation, so that
	// multi-node commands refuse the node before their first side effect. Only
	// generation commands bind to the selected generation instead.
	if unreadable := (*generation.SelectionUnreadableError)(nil); errors.As(targetErr, &unreadable) {
		currentGenerationID = ""
	}
	bootHealth := s.nodeBootHealth(ctx)
	if errors.Is(targetErr, generation.ErrBootMoveBlocked) {
		// The blocked move leads because it refuses changes. The boot health
		// text stays because the console sends the reader here for all of it.
		bootHealth.Diagnostic = boothealth.AppendSentence(targetErr.Error(), bootHealth.Diagnostic)
	}
	endpointStatus, err := controlPlaneEndpointStatus(s.Root)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read control-plane endpoint status: %v", err)
	}
	apiProxyStatus, err := nodeAPIProxyStatus(s.Root)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read API proxy status: %v", err)
	}
	kubernetesStatus, err := nodeKubernetesStatus(ctx, s.Root, s.RunKubernetesStatus, bootHealth.ActivationFailure)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read Kubernetes status: %v", err)
	}
	// Every node command reads status first, so an unreadable next boot
	// generation is reported rather than failing the request that leads out.
	desiredGenerationID := bootTargetGenerationID
	if desiredGenerationID != "" && desiredGenerationID != currentGenerationID {
		if _, err := generationManifest(s.Root, desiredGenerationID); err != nil && !errors.Is(err, os.ErrNotExist) {
			bootHealth.Diagnostic = boothealth.AppendSentence(bootHealth.Diagnostic, unreadableCommittedGeneration(s.Root, currentGenerationID, desiredGenerationID, err).Error())
			desiredGenerationID = ""
		}
	}
	facts, err := targetfacts.Read(s.Root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, status.Errorf(codes.Internal, "read running target facts: %v", err)
	}
	// The extensions and volumes of a generation whose record cannot be read
	// are unknown. Status still answers, so that another generation can be
	// selected.
	var systemExtensions []*agentapi.SystemExtensionStatus
	currentRecordErr := generationRecordError(s.Root, currentGenerationID)
	recordErr := currentRecordErr
	if recordErr == nil && desiredGenerationID != currentGenerationID {
		recordErr = generationRecordError(s.Root, desiredGenerationID)
	}
	if recordErr != nil {
		bootHealth.Diagnostic = boothealth.AppendSentence(bootHealth.Diagnostic, recordErr.Error())
	} else if systemExtensions, err = nodeSystemExtensionStatus(ctx, s.Root, currentGenerationID, desiredGenerationID, facts.Policy, s.RunSystemExtensionStatus); err != nil {
		return nil, status.Errorf(codes.Internal, "read system extension status: %v", err)
	}
	volumeRun := s.RunVolumeDiscovery
	if volumeRun == nil {
		volumeRun = runChildProcess
	}
	var volumes []*agentapi.VolumeStatus
	if currentRecordErr == nil {
		if volumes, err = nodeVolumeStatus(ctx, s.Root, currentGenerationID, s.RunSystemExtensionStatus, s.volumeDevices, volumeRun); err != nil {
			return nil, status.Errorf(codes.Internal, "read volume status: %v", err)
		}
	}
	management, err := nodeManagementStatus(s.Root)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read management status: %v", err)
	}
	management.NodeTime = formatTime(s.trialClock().Now())

	// Read on both sides of the operation records, so that an apply which
	// finishes meanwhile is not taken for an unfinished one.
	linkedBefore, linkErr := generation.UnfinishedLinkedApply(s.Root)

	// A join can start during the health probes. Read receipts after those
	// probes so reported Kubernetes health cannot outrun its enrollment evidence.
	inventory, err := s.Store.Inventory()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read node operation history: %v", err)
	}
	records := inventory.Records
	ids := activeOperationIDs(records)
	for _, record := range records {
		_, unrecovered := s.unrecoveredReason(record.OperationID)
		if !record.Terminal && (record.Interruption != "" || unrecovered) && len(record.ResourceLocks) > 0 {
			bootHealth.Diagnostic = boothealth.AppendSentence(bootHealth.Diagnostic, fmt.Sprintf("Operation %s was interrupted and still blocks changes; see '%s'", record.OperationID, operationStatusCommand(record.OperationID, generation.NodeName(s.Root))))
		}
	}
	kubernetesStatus.Enrollment = kubernetesEnrollment(records)
	// A damaged generation is already reported.
	if recordErr == nil {
		bootHealth = s.reportUnfinishedApply(bootHealth, currentGenerationID, linkedBefore, linkErr, records)
	}
	return &agentapi.NodeStatus{
		ApiVersion:                    APIVersion,
		MachineId:                     machineID,
		AgentStartId:                  s.AgentStartID,
		AgentStartedAt:                formatTime(s.StartedAt),
		SupportedApiVersions:          []string{APIVersion},
		SupportedOperationKinds:       slices.Clone(s.supportedOperationKinds()),
		OperationLockHeld:             len(ids) > 0,
		ActiveOperationIds:            ids,
		CurrentGenerationId:           currentGenerationID,
		BootTargetGenerationId:        bootTargetGenerationID,
		ControlPlaneEndpoint:          endpointStatus,
		ApiProxy:                      apiProxyStatus,
		Kubernetes:                    kubernetesStatus,
		SystemExtensions:              systemExtensions,
		LegacyExtensionAcceptanceRule: facts.Policy.LegacyAcceptanceRule,
		Volumes:                       volumes,
		StateEncryption:               stateEncryptionStatus(ctx, bootHealth.StateEncryption, volumeRun),
		SelectedGenerationId:          bootHealth.SelectedGenerationID,
		BootHealthState:               bootHealth.State,
		BootHealthDiagnostic:          bootHealth.Diagnostic,
		EnrollmentId:                  enrollment.ID,
		InventoryNodeName:             enrollment.InventoryNodeName,
		Management:                    management,
		GenerationActivationFailed:    bootHealth.ActivationFailure != "",
	}, nil
}

func (s *Server) SubmitOperation(ctx context.Context, req *agentapi.SubmitOperationRequest) (*agentapi.OperationAccepted, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if !req.DryRun {
		if err := s.awaitBootHealth(ctx); err != nil {
			return nil, err
		}
	}
	if err := s.validateSubmit(req); err != nil {
		return nil, err
	}
	digest, err := RequestDigest(req)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "request digest: %v", err)
	}
	if strings.TrimSpace(req.RequestDigest) != "" && req.RequestDigest != digest {
		return nil, status.Error(codes.InvalidArgument, "requestDigest does not match normalized request")
	}
	req.RequestDigest = digest
	if !req.DryRun && s.Dispatcher == nil {
		return nil, status.Error(codes.FailedPrecondition, "agent executor is not configured")
	}
	created, dryRun, err := s.acceptOperation(ctx, req, digest)
	if err != nil {
		return nil, err
	}
	if dryRun != nil {
		return dryRun, nil
	}
	if created.Terminal {
		return s.acceptedFromRecord(created), nil
	}
	if err := s.Dispatcher.Dispatch(context.Background(), created); err != nil {
		updated, updateErr := s.markDispatchFailed(created.OperationID, err)
		if updateErr != nil {
			return nil, status.Errorf(codes.Internal, "dispatch failed and status update failed: %v; %v", err, updateErr)
		}
		created = updated
	}
	return s.acceptedFromRecord(created), nil
}

func (s *Server) CreateWorkerJoinMaterial(ctx context.Context, req *agentapi.CreateWorkerJoinMaterialRequest) (*agentapi.CreateWorkerJoinMaterialResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if req.ApiVersion != APIVersion {
		return nil, status.Errorf(codes.InvalidArgument, "apiVersion must be %q", APIVersion)
	}
	if req.Kind != WorkerJoinMaterialRequestKind {
		return nil, status.Errorf(codes.InvalidArgument, "kind must be %q", WorkerJoinMaterialRequestKind)
	}
	if strings.TrimSpace(req.Actor) == "" {
		return nil, status.Error(codes.InvalidArgument, "actor is required")
	}
	if strings.TrimSpace(req.RequestRef) != "" && inventory.Redact(req.RequestRef) != req.RequestRef {
		return nil, status.Error(codes.InvalidArgument, "requestRef must be an opaque reference, not raw join material")
	}
	if err := s.validateMutationTarget(req.ExpectedEnrollmentId, req.ExpectedInventoryNodeName, req.ExpectedMachineId, req.ExpectedCurrentGenerationId); err != nil {
		return nil, err
	}
	ttl, err := workerJoinTTL(req.Ttl)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "ttl: %v", err)
	}
	if s.RunJoinMaterial == nil {
		return nil, status.Error(codes.FailedPrecondition, "worker join material runner is not configured")
	}
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	if err := s.requireNoObstruction(); err != nil {
		return nil, err
	}
	active, err := s.activeOperationIDs()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read operation locks: %v", err)
	}
	if len(active) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "operation locks conflict with active operation %s", strings.Join(active, ","))
	}
	startedAt := s.clock()
	controlPlane := joinMaterialRequestRole(req.RequestRef) == "control-plane"
	runCtx, cancel := context.WithTimeout(ctx, workerJoinMaterialCommandTimeout)
	defer cancel()
	var material cluster.JoinMaterial
	if controlPlane {
		keyResult := s.RunJoinMaterial(runCtx, []string{"/usr/bin/kubeadm", "init", "phase", "upload-certs", "--upload-certs", "--kubeconfig", "/etc/kubernetes/admin.conf"}, func(int) {})
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && keyResult.Err == nil {
			keyResult.Err = runCtx.Err()
			keyResult.ExitStatus = -1
		}
		if keyResult.Err != nil || keyResult.ExitStatus != 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "create control-plane certificate key: %s", inventory.Redact(toolFailure(keyResult)))
		}
		certificateKey := cluster.CertificateKey(string(keyResult.Stdout) + "\n" + string(keyResult.Stderr))
		if certificateKey == "" {
			return nil, status.Error(codes.FailedPrecondition, "create control-plane certificate key: kubeadm did not print a certificate key")
		}
		result := s.RunJoinMaterial(runCtx, []string{"/usr/bin/kubeadm", "token", "create", "--print-join-command", "--ttl", ttl.String(), "--certificate-key", certificateKey, "--kubeconfig", "/etc/kubernetes/admin.conf"}, func(int) {})
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && result.Err == nil {
			result.Err = runCtx.Err()
			result.ExitStatus = -1
		}
		if result.Err != nil || result.ExitStatus != 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "create control-plane join material: %s", inventory.Redact(toolFailure(result)))
		}
		parsed, err := cluster.ControlPlaneJoinMaterial(string(result.Stdout), certificateKey)
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "parse control-plane join material: %v", err)
		}
		material = parsed
	} else {
		result := s.RunJoinMaterial(runCtx, []string{"/usr/bin/kubeadm", "token", "create", "--print-join-command", "--ttl", ttl.String(), "--kubeconfig", "/etc/kubernetes/admin.conf"}, func(int) {})
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && result.Err == nil {
			result.Err = runCtx.Err()
			result.ExitStatus = -1
		}
		if result.Err != nil || result.ExitStatus != 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "create worker join material: %s", inventory.Redact(toolFailure(result)))
		}
		parsed, err := cluster.ParseJoinMaterial(string(result.Stdout))
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "parse worker join material: %v", err)
		}
		if err := validateWorkerJoinMaterial(parsed); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "parse worker join material: %v", err)
		}
		material = parsed
	}
	expiresAt := startedAt.Add(ttl).UTC()
	discoveryKubeconfig, err := s.joinDiscoveryKubeconfig(material)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "create join discovery kubeconfig: %v", err)
	}
	response := &agentapi.CreateWorkerJoinMaterialResponse{
		MaterialRef: workerJoinMaterialRef(req.RequestRef, material, expiresAt),
		WorkerJoinMaterial: &agentapi.WorkerJoinMaterial{
			JoinArgv:            slices.Clone(material.Argv),
			ExpiresAt:           expiresAt.Format(time.RFC3339),
			DiscoveryKubeconfig: discoveryKubeconfig,
		},
		CreatedAt: formatTime(startedAt),
	}
	return response, nil
}

func (s *Server) joinDiscoveryKubeconfig(material cluster.JoinMaterial) ([]byte, error) {
	root := strings.TrimSpace(s.Root)
	if root == "" {
		root = "/"
	}
	data, err := os.ReadFile(filepath.Join(root, "etc/kubernetes/admin.conf"))
	if err != nil {
		return nil, fmt.Errorf("read admin kubeconfig: %w", err)
	}
	var config struct {
		Clusters []struct {
			Cluster struct {
				CertificateAuthorityData string `yaml:"certificate-authority-data"`
			} `yaml:"cluster"`
		} `yaml:"clusters"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("parse admin kubeconfig: %w", err)
	}
	if len(config.Clusters) != 1 {
		return nil, errors.New("admin kubeconfig must contain exactly one cluster")
	}
	return cluster.RenderJoinDiscoveryKubeconfig(material, material.Argv[2], config.Clusters[0].Cluster.CertificateAuthorityData)
}

func (s *Server) acceptOperation(ctx context.Context, req *agentapi.SubmitOperationRequest, digest string) (operation.OperationRecord, *agentapi.OperationAccepted, error) {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	// Checked again under submitMu, which a management transition holds while
	// it begins, so an operation validated just before cannot start during it.
	if err := s.refuseDuringManagementTrial(); err != nil {
		return operation.OperationRecord{}, nil, err
	}
	if existing, ok, err := s.findClientRequest(req.ClientRequestId); err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.Internal, "read idempotency state: %v", err)
	} else if ok {
		if existing.RequestDigest != digest {
			return operation.OperationRecord{}, nil, status.Error(codes.AlreadyExists, "clientRequestID already used with a different requestDigest")
		}
		return operation.OperationRecord{}, s.acceptedFromRecord(existing), nil
	}
	if err := s.requireNoObstruction(); err != nil {
		return operation.OperationRecord{}, nil, err
	}
	locks := resourceLocks(req.OperationKind)
	if conflict, err := s.conflictingOperation(locks); err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.Internal, "check operation locks: %v", err)
	} else if conflict != "" {
		return operation.OperationRecord{}, nil, status.Errorf(codes.FailedPrecondition, "operation locks conflict with active operation %s", conflict)
	}
	if req.GetHostUpgrade() != nil || req.GetConfigApply() != nil {
		if err := s.validateMutationBase(req.ExpectedCurrentGenerationId); err != nil {
			return operation.OperationRecord{}, nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	if err := s.refuseAfterFailedActivation(ctx, req); err != nil {
		return operation.OperationRecord{}, nil, err
	}
	now := s.clock()
	var preview *agentapi.HostUpgradePreview
	if req.GetHostUpgrade() != nil && (req.OperationKind == operationKindHostUpgradeV2 || req.OperationKind == operationKindHostUpgradeHandoff || req.Kind == hostUpgradeRequestKind) {
		var err error
		preview, err = s.previewHostUpgrade(ctx, req)
		if err != nil {
			return operation.OperationRecord{}, nil, status.Errorf(codes.FailedPrecondition, "host upgrade preflight: %v", err)
		}
		req.HostUpgrade.ImageSha256 = preview.ImageSha256
		req.HostUpgrade.ImageSizeBytes = preview.ImageSizeBytes
		if !req.DryRun && preview.NoChanges {
			return operation.OperationRecord{}, nil, status.Error(codes.FailedPrecondition, "target KatlOS image is already installed")
		}
	}
	if req.DryRun {
		if req.GetKubeadmControlPlaneConfig() != nil {
			if _, err := s.validateKubeadmControlPlaneConfigState(req); err != nil {
				return operation.OperationRecord{}, nil, status.Errorf(codes.FailedPrecondition, "kubeadm control-plane config preflight: %v", err)
			}
			return operation.OperationRecord{}, &agentapi.OperationAccepted{OperationKind: req.OperationKind, RequestDigest: digest, AcceptedAt: formatTime(now), InitialStatus: &agentapi.OperationStatus{OperationKind: req.OperationKind, RequestDigest: digest, Phase: "dry-run", UpdatedAt: formatTime(now), ResourceLocks: locks, NextAction: "all node dry-runs must pass before serial rollout execution"}}, nil
		}
		if req.GetKubernetesSysextUpdate() != nil {
			accepted, err := s.dryRunKubernetesSysextUpdateOperation(req, digest, locks, now)
			if err != nil {
				return operation.OperationRecord{}, nil, err
			}
			return operation.OperationRecord{}, accepted, nil
		}
		if req.GetHostUpgrade() != nil {
			if err := s.validateHostUpgradePlan(ctx, req.GetHostUpgrade(), true); err != nil {
				return operation.OperationRecord{}, nil, status.Errorf(codes.FailedPrecondition, "host upgrade preflight: %v", err)
			}
		}
		candidateID := requestCandidateGenerationID(req)
		return operation.OperationRecord{}, &agentapi.OperationAccepted{
			HostUpgradePreview: preview,
			OperationKind:      req.OperationKind,
			RequestDigest:      digest,
			AcceptedAt:         formatTime(now),
			InitialStatus: &agentapi.OperationStatus{
				OperationKind:          req.OperationKind,
				RequestDigest:          digest,
				CandidateGenerationId:  candidateID,
				ActivationMode:         requestActivationMode(req),
				ActivationState:        operation.ActivationStatePending,
				GenerationCommitState:  operation.GenerationCommitCandidate,
				PostKubeadmHealthState: operation.PostKubeadmHealthNotRun,
				Phase:                  "dry-run",
				UpdatedAt:              formatTime(now),
				ResourceLocks:          locks,
				NextAction:             "submit with dryRun=false to create an operation record",
			},
		}, nil
	}
	id, err := s.operationID(req.OperationKind, now)
	if err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.Internal, "generate operation id: %v", err)
	}
	if req.GetBootstrap().GetResumeOperationId() != "" {
		return s.acceptBootstrapContinuation(req, digest, id, now)
	}
	if req.GetBootstrap() != nil {
		if _, err := os.Stat(rootedRuntimePath(s.Root, "/etc/kubernetes/kubelet.conf")); err == nil {
			return operation.OperationRecord{}, nil, status.Error(codes.FailedPrecondition, "node already has Kubernetes state; rerun the original bootstrap command to resume a completed kubeadm phase, or inspect the failed operation before repair")
		} else if !errors.Is(err, os.ErrNotExist) {
			return operation.OperationRecord{}, nil, status.Errorf(codes.FailedPrecondition, "inspect existing Kubernetes state: %v", err)
		}
	}
	if req.GetConfigApply() != nil {
		return s.acceptConfigApplyOperation(ctx, req, digest, id, locks, now)
	}
	if req.GetKubeadmControlPlaneConfig() != nil {
		return s.acceptKubeadmControlPlaneConfigOperation(req, digest, id, locks, now)
	}
	if req.GetKubernetesSysextUpdate() != nil {
		return s.acceptKubernetesSysextUpdateOperation(req, digest, id, locks, now)
	}
	if req.GetDestructiveReset() != nil {
		return s.acceptDestructiveResetOperation(req, digest, id, locks, now)
	}
	if req.GetHostUpgrade() != nil {
		return s.acceptHostUpgradeOperation(ctx, req, digest, id, locks, now)
	}
	if req.GetEtcdMemberRemove() != nil {
		return s.acceptEtcdMemberRemoveOperation(req, digest, id, locks, now)
	}
	bootstrapRequest := bootstrapRequestFromProto(req.GetBootstrap())
	if data := req.GetBootstrap().GetKubernetesIdentity(); len(data) > 0 {
		bundle, err := kubernetesidentity.Parse(data)
		if err != nil {
			return operation.OperationRecord{}, nil, status.Errorf(codes.InvalidArgument, "Kubernetes identity: %v", err)
		}
		info, err := kubernetesidentity.Validate(bundle, now)
		if err != nil {
			return operation.OperationRecord{}, nil, status.Errorf(codes.InvalidArgument, "Kubernetes identity: %v", err)
		}
		bootstrapRequest.KubernetesIdentityCluster = info.ClusterName
		bootstrapRequest.KubernetesIdentityFingerprint = info.Fingerprint
		bootstrapRequest.KubernetesIdentityDigest = kubernetesidentity.Digest(data)
	}
	candidateID := strings.TrimSpace(bootstrapRequest.CandidateGenerationID)
	if candidateID == "" {
		candidateID = id + "-candidate"
	}
	bootstrapRequest.CandidateGenerationID = candidateID
	temporaryJoinConfig := ""
	if isJoinOperation(req.OperationKind) {
		temporaryJoinConfig = temporaryJoinConfigPath(id)
		bootstrapRequest.JoinMaterialDigest = workerJoinMaterialDigest(req.GetBootstrap().GetWorkerJoinMaterial())
		bootstrapRequest.JoinMaterialExpiresAt = strings.TrimSpace(req.GetBootstrap().GetWorkerJoinMaterial().GetExpiresAt())
		if bootstrapRequest.ExternalWorker {
			bootstrapRequest.JoinMaterialDigest = sha256Bytes(req.GetBootstrap().GetBootstrapKubeconfig())
		}
		bootstrapRequest.TemporaryJoinConfigPath = temporaryJoinConfig
		if bootstrapRequest.JoinMaterialRef == "" {
			bootstrapRequest.JoinMaterialRef = "request:" + bootstrapRequest.JoinMaterialDigest[:12]
		}
	}
	installed, _, err := installer.ReadClusterIntent(s.Root)
	if err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.FailedPrecondition, "read installed bootstrap identity: %v", err)
	}
	selection, err := bootstrapplan.SelectInput(s.Root, req.ExpectedCurrentGenerationId, installed, bootstrapRequest)
	if err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.FailedPrecondition, "select bootstrap input: %v", err)
	}
	bootstrapRequest.KubeadmInputDigest = selection.Input.Digest
	// Input selection has matched the requested version to the installed one.
	if isJoinOperation(req.OperationKind) {
		if err := s.checkJoinSkew(ctx, req.GetBootstrap()); err != nil {
			return operation.OperationRecord{}, nil, status.Errorf(codes.FailedPrecondition, "join refused: %s", inventory.Redact(err.Error()))
		}
	}
	plan, err := kubeadmPlanFromSubmit(req, id, temporaryJoinConfig)
	if err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.InvalidArgument, "operation request: %v", err)
	}
	plan.Timeout = strings.TrimSpace(req.OperationTimeout)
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
		PhasePlan:                   []string{"accepted", "prepare-bootstrap-runtime", "bootstrap-runtime-ready", plan.Phase, "post-kubeadm-health", operation.HostBookkeepingCompletionPhase},
		PreviousGenerationID:        req.ExpectedCurrentGenerationId,
		CandidateGenerationID:       candidateID,
		BootstrapRequest:            &bootstrapRequest,
		ActivationMode:              operation.ActivationModeLive,
		ActivationState:             operation.ActivationStatePending,
		GenerationCommitState:       operation.GenerationCommitCandidate,
		PostKubeadmHealthState:      operation.PostKubeadmHealthNotRun,
		ResourceLocks:               locks,
		HostRollback:                req.ExpectedCurrentGenerationId,
		ExecutorPlan:                &plan,
		NextAction:                  "queued for katlc agent executor",
	}
	created, err := s.Store.Create(record, "accepted", now)
	if err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.Internal, "create operation record: %v", err)
	}
	if data := req.GetBootstrap().GetKubernetesIdentity(); len(data) > 0 {
		if err := kubernetesidentity.Stage(kubernetesIdentityStagingPath(s.Store.Root, id), data); err != nil {
			updated, updateErr := s.markMaterializationFailed(id, fmt.Errorf("stage Kubernetes identity: %w", err))
			if updateErr != nil {
				return operation.OperationRecord{}, nil, status.Errorf(codes.Internal, "stage Kubernetes identity failed and status update failed: %v; %v", err, updateErr)
			}
			return updated, nil, nil
		}
	}
	if isJoinOperation(req.OperationKind) {
		metadata, err := s.materializeJoinConfig(req, id, selection.Configuration.Kubeadm.Plan())
		if err != nil {
			updated, updateErr := s.markMaterializationFailed(id, err)
			if updateErr != nil {
				return operation.OperationRecord{}, nil, status.Errorf(codes.Internal, "materialize join config failed and status update failed: %v; %v", err, updateErr)
			}
			return updated, nil, nil
		}
		created, err = s.Store.Update(id, "join-material-ready", "join-material-ready", func(record operation.OperationRecord) (operation.OperationRecord, error) {
			if record.BootstrapRequest == nil {
				return record, fmt.Errorf("operation bootstrapRequest is required")
			}
			record.BootstrapRequest.JoinMaterialDigest = metadata.digest
			record.BootstrapRequest.JoinMaterialExpiresAt = metadata.expiresAt
			record.BootstrapRequest.TemporaryJoinConfigPath = metadata.configPath
			record.UpdatedAt = s.clock()
			return record, nil
		})
		if err != nil {
			cleanupTemporaryJoinConfig(s.Root, operation.OperationRecord{BootstrapRequest: &operation.BootstrapRequest{TemporaryJoinConfigPath: metadata.configPath}})
			return operation.OperationRecord{}, nil, status.Errorf(codes.Internal, "record join material: %v", err)
		}
	}
	return created, nil, nil
}

func (s *Server) acceptDestructiveResetOperation(req *agentapi.SubmitOperationRequest, digest, id string, locks []string, now time.Time) (operation.OperationRecord, *agentapi.OperationAccepted, error) {
	resetRequest := destructiveResetFromProto(req.GetDestructiveReset())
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
		PhasePlan:                   []string{"accepted", "preflight-destructive-reset", "destructive-reset", "schedule-poweroff", operation.HostBookkeepingCompletionPhase},
		DestructiveResetRequest:     &resetRequest,
		ResourceLocks:               locks,
		NextAction:                  "queued for katlc agent executor",
	}
	created, err := s.Store.Create(record, "accepted", now)
	if err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.Internal, "create operation record: %v", err)
	}
	return created, nil, nil
}

func (s *Server) acceptEtcdMemberRemoveOperation(req *agentapi.SubmitOperationRequest, digest, id string, locks []string, now time.Time) (operation.OperationRecord, *agentapi.OperationAccepted, error) {
	remove := etcdMemberRemoveFromProto(req.GetEtcdMemberRemove())
	record := operation.OperationRecord{
		OperationID:             id,
		OperationKind:           req.OperationKind,
		Scope:                   operationScope(req.OperationKind),
		ClientRequestID:         req.ClientRequestId,
		Actor:                   req.Actor,
		ExpectedMachineID:       req.ExpectedMachineId,
		RequestDigest:           digest,
		Phase:                   "accepted",
		PhasePlan:               []string{"accepted", "preflight-etcd-member-remove", "remove-etcd-member", "verify-etcd-member-remove", operation.HostBookkeepingCompletionPhase},
		EtcdMemberRemoveRequest: &remove,
		ResourceLocks:           locks,
		NextAction:              "queued for katlc agent executor",
	}
	created, err := s.Store.Create(record, "accepted", now)
	if err != nil {
		return operation.OperationRecord{}, nil, status.Errorf(codes.Internal, "create operation record: %v", err)
	}
	return created, nil, nil
}

func (s *Server) GetOperation(ctx context.Context, req *agentapi.GetOperationRequest) (*agentapi.OperationStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req == nil || strings.TrimSpace(req.OperationId) == "" {
		return nil, status.Error(codes.InvalidArgument, "operationID is required")
	}
	record, err := s.Store.Read(req.OperationId)
	if err != nil {
		return nil, readOperationError(err)
	}
	if strings.TrimSpace(req.ExpectedRequestDigest) != "" && record.RequestDigest != req.ExpectedRequestDigest {
		return nil, status.Error(codes.FailedPrecondition, "operation requestDigest does not match expectedRequestDigest")
	}
	options, err := responseOptions(req.IncludeDiagnostics)
	if err != nil {
		return nil, err
	}
	status := s.operationStatus(record, options.Diagnostics)
	if options.BootstrapOutput {
		kubeconfig, err := s.adminKubeconfigOutput(record)
		if err != nil {
			return nil, err
		}
		status.AdminKubeconfig = kubeconfig
	}
	return status, nil
}

func (s *Server) ListOperations(ctx context.Context, req *agentapi.ListOperationsRequest) (*agentapi.ListOperationsResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req == nil {
		req = &agentapi.ListOperationsRequest{}
	}
	if req.Limit < 0 || req.Limit > 100 {
		return nil, status.Error(codes.InvalidArgument, "limit must be between 0 and 100")
	}
	options, err := responseOptions(req.IncludeDiagnostics)
	if err != nil {
		return nil, err
	}
	inventory, err := s.Store.Inventory()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list operations: %v", err)
	}
	records := inventory.Records
	limit := int(req.Limit)
	if limit == 0 {
		limit = 20
	}
	response := &agentapi.ListOperationsResponse{}
	for _, record := range records {
		if req.ActiveOnly && record.Terminal {
			continue
		}
		response.Operations = append(response.Operations, s.operationStatus(record, options.Diagnostics))
		if len(response.Operations) == limit {
			break
		}
	}
	// An unreadable operation has no record to filter or order by, so it is
	// listed after the readable ones, within the limit, unless only active
	// operations were asked for.
	for _, obstruction := range inventory.Obstructed {
		if req.ActiveOnly || len(response.Operations) == limit {
			break
		}
		response.Operations = append(response.Operations, obstructedOperationStatus(obstruction))
	}
	return response, nil
}

func (s *Server) WatchOperation(req *agentapi.WatchOperationRequest, stream agentapi.KatlcAgent_WatchOperationServer) error {
	if req == nil || strings.TrimSpace(req.OperationId) == "" {
		return status.Error(codes.InvalidArgument, "operationID is required")
	}
	record, err := s.Store.Read(req.OperationId)
	if err != nil {
		return readOperationError(err)
	}
	if strings.TrimSpace(req.ExpectedRequestDigest) != "" && record.RequestDigest != req.ExpectedRequestDigest {
		return status.Error(codes.FailedPrecondition, "operation requestDigest does not match expectedRequestDigest")
	}
	options, err := responseOptions(req.IncludeDiagnostics)
	if err != nil {
		return err
	}
	if record.Terminal && int(record.LatestJournalSeq) <= int(req.AfterJournalSeq) {
		return nil
	}
	timeout, err := watchTimeout(req.WatchTimeout)
	if err != nil {
		return err
	}
	ctx := stream.Context()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	afterSeq := int(req.AfterJournalSeq)
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		events, err := s.Store.EventsAfter(req.OperationId, afterSeq)
		if err != nil {
			return readOperationError(err)
		}
		for _, event := range events {
			if err := stream.Send(s.operationEvent(event, options.Diagnostics)); err != nil {
				return err
			}
			afterSeq = event.Sequence
			if event.Record.Terminal {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil
			}
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Server) validateSubmit(req *agentapi.SubmitOperationRequest) error {
	if req.ApiVersion != APIVersion {
		return status.Errorf(codes.InvalidArgument, "apiVersion must be %q", APIVersion)
	}
	betaHostUpgrade := req.Kind == hostUpgradeRequestKind && req.OperationKind == OperationKindHostUpgrade && req.GetHostUpgrade() != nil
	if req.Kind != RequestKind && !betaHostUpgrade {
		return status.Errorf(codes.InvalidArgument, "kind must be %q", RequestKind)
	}
	if req.GetHostUpgrade().GetConfigYaml() != "" && req.OperationKind != operationKindHostUpgradeV2 && req.OperationKind != operationKindHostUpgradeHandoff && !betaHostUpgrade {
		return status.Error(codes.InvalidArgument, "combined upgrade requires HostUpgradeRequestV2")
	}
	if req.GetHostUpgrade().GetResolveTargetOnly() && (!req.DryRun || (req.OperationKind != operationKindHostUpgradeV2 && !betaHostUpgrade)) {
		return status.Error(codes.InvalidArgument, "target discovery is only valid for a versioned upgrade dry-run")
	}
	if strings.TrimSpace(req.ClientRequestId) == "" {
		return status.Error(codes.InvalidArgument, "clientRequestID is required")
	}
	if !contains(s.supportedOperationKinds(), req.OperationKind) {
		return status.Errorf(codes.InvalidArgument, "operationKind %q is unsupported", req.OperationKind)
	}
	if strings.TrimSpace(req.Actor) == "" {
		return status.Error(codes.InvalidArgument, "actor is required")
	}
	if err := s.validateMutationTarget(req.ExpectedEnrollmentId, req.ExpectedInventoryNodeName, req.ExpectedMachineId, req.ExpectedCurrentGenerationId); err != nil {
		return err
	}
	bodyCount := 0
	if req.GetBootstrap() != nil {
		bodyCount++
	}
	if req.GetConfigApply() != nil {
		bodyCount++
	}
	if req.GetKubernetesSysextUpdate() != nil {
		bodyCount++
	}
	if req.GetDestructiveReset() != nil {
		bodyCount++
	}
	if req.GetHostUpgrade() != nil {
		bodyCount++
	}
	if req.GetKubeadmControlPlaneConfig() != nil {
		bodyCount++
	}
	if req.GetEtcdMemberRemove() != nil {
		bodyCount++
	}
	if bodyCount != 1 {
		return status.Error(codes.InvalidArgument, "exactly one operation request body is required")
	}
	if err := validateRequestedInventoryNode(req); err != nil {
		return err
	}
	if req.GetConfigApply() != nil {
		if err := validateConfigApplyRequest(req.OperationKind, req.GetConfigApply()); err != nil {
			return status.Errorf(codes.InvalidArgument, "config apply request: %v", err)
		}
	} else if req.GetKubeadmControlPlaneConfig() != nil {
		if err := validateKubeadmControlPlaneConfigRequest(req.OperationKind, req.GetKubeadmControlPlaneConfig()); err != nil {
			return status.Errorf(codes.InvalidArgument, "kubeadm control-plane config request: %v", err)
		}
	} else if req.GetKubernetesSysextUpdate() != nil {
		if err := validateKubernetesSysextUpdateRequest(req.OperationKind, req.GetKubernetesSysextUpdate()); err != nil {
			return status.Errorf(codes.InvalidArgument, "kubernetes sysext update request: %v", err)
		}
	} else if req.GetDestructiveReset() != nil {
		if err := validateDestructiveResetRequest(req.OperationKind, req.GetDestructiveReset()); err != nil {
			return status.Errorf(codes.InvalidArgument, "destructive reset request: %v", err)
		}
	} else if req.GetHostUpgrade() != nil {
		if err := validateHostUpgradeRequest(req.OperationKind, req.GetHostUpgrade()); err != nil {
			return status.Errorf(codes.InvalidArgument, "host upgrade request: %v", err)
		}
	} else if req.GetEtcdMemberRemove() != nil {
		if err := validateEtcdMemberRemoveRequest(req.OperationKind, req.GetEtcdMemberRemove()); err != nil {
			return status.Errorf(codes.InvalidArgument, "etcd member remove request: %v", err)
		}
	} else {
		if err := validateBootstrapRequest(req.OperationKind, req.GetBootstrap()); err != nil {
			return status.Errorf(codes.InvalidArgument, "bootstrap request: %v", err)
		}
		if err := s.validateJoinMaterial(req.OperationKind, req.GetBootstrap()); err != nil {
			return err
		}
	}
	if strings.TrimSpace(req.ExpectedCurrentGenerationId) != "" {
		if err := cleanPublicID("expectedCurrentGenerationID", req.ExpectedCurrentGenerationId); err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
	}
	if strings.TrimSpace(req.ExpectedClusterIntentDigest) != "" {
		if err := validateDigestValue("expectedClusterIntentDigest", req.ExpectedClusterIntentDigest); err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
	}
	if strings.TrimSpace(req.OperationTimeout) != "" {
		timeout, err := time.ParseDuration(req.OperationTimeout)
		if err != nil || timeout <= 0 {
			return status.Error(codes.InvalidArgument, "operationTimeout must be a positive Go duration")
		}
		if timeout > maxToolTimeout {
			return status.Errorf(codes.InvalidArgument, "operationTimeout must not exceed %s", maxToolTimeout)
		}
	}
	if strings.TrimSpace(req.ExpectedClusterIntentDigest) != "" {
		if err := s.validateExpectedClusterIntentDigest(req.ExpectedClusterIntentDigest); err != nil {
			return err
		}
	}
	return nil
}

func validateRequestedInventoryNode(req *agentapi.SubmitOperationRequest) error {
	expected := strings.TrimSpace(req.GetExpectedInventoryNodeName())
	requested := ""
	switch {
	case req.GetBootstrap() != nil:
		requested = strings.TrimSpace(req.GetBootstrap().GetInventoryNodeName())
	case req.GetConfigApply() != nil:
		requested = strings.TrimSpace(req.GetConfigApply().GetNodeName())
	case req.GetDestructiveReset() != nil:
		requested = strings.TrimSpace(req.GetDestructiveReset().GetInventoryNodeName())
	case req.GetKubeadmControlPlaneConfig() != nil:
		requested = strings.TrimSpace(req.GetKubeadmControlPlaneConfig().GetNodeName())
	}
	if requested != "" && requested != expected {
		return status.Errorf(codes.FailedPrecondition, "requested inventory node %q does not match enrolled request target %q", requested, expected)
	}
	return nil
}

type workerJoinMetadata struct {
	digest     string
	expiresAt  string
	configPath string
}

func (s *Server) validateJoinMaterial(operationKind string, request *agentapi.BootstrapOperationRequest) error {
	if request == nil || request.GetResumeOperationId() != "" {
		// Continuations validate the stored successful kubeadm receipt instead;
		// credentials for a completed join are no longer needed.
		return nil
	}
	material := request.GetWorkerJoinMaterial()
	if request.GetExternalWorker() {
		if operationKind != "bootstrap-join-worker" || material != nil {
			return status.Error(codes.InvalidArgument, "external worker enrollment requires a worker join without kubeadm join material")
		}
		endpoint, err := inventory.ParseHostPort(request.GetControlPlaneEndpoint())
		if err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
		if _, err := externalworker.Bootstrap(request.GetBootstrapKubeconfig(), endpoint); err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
		return nil
	}
	if len(request.GetBootstrapKubeconfig()) != 0 {
		return status.Error(codes.InvalidArgument, "bootstrapKubeconfig is only valid for external workers")
	}
	if !isJoinOperation(operationKind) {
		if material != nil {
			return status.Error(codes.InvalidArgument, "bootstrap request: workerJoinMaterial is only valid for bootstrap join operations")
		}
		return nil
	}
	if material == nil || len(material.GetJoinArgv()) == 0 {
		return status.Errorf(codes.InvalidArgument, "bootstrap request: workerJoinMaterial is required for %s", operationKind)
	}
	parsed, err := joinMaterial(material)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "bootstrap request: workerJoinMaterial: %v", err)
	}
	if operationKind == "bootstrap-join-control-plane" {
		if err := validateControlPlaneJoinMaterial(parsed); err != nil {
			return status.Errorf(codes.InvalidArgument, "bootstrap request: workerJoinMaterial: %v", err)
		}
	} else if err := validateWorkerJoinMaterial(parsed); err != nil {
		return status.Errorf(codes.InvalidArgument, "bootstrap request: workerJoinMaterial: %v", err)
	}
	expiresAt, err := parseJoinMaterialExpiry(material.GetExpiresAt())
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "bootstrap request: workerJoinMaterial expiresAt: %v", err)
	}
	if !expiresAt.After(s.clock()) {
		return status.Error(codes.InvalidArgument, "bootstrap request: workerJoinMaterial is expired")
	}
	return nil
}

func (s *Server) acceptedFromRecord(record operation.OperationRecord) *agentapi.OperationAccepted {
	return &agentapi.OperationAccepted{
		OperationId:   record.OperationID,
		OperationKind: record.OperationKind,
		RequestDigest: record.RequestDigest,
		RecordPath:    filepath.ToSlash(filepath.Join(s.operationStoreRoot(), record.OperationID, "record.json")),
		AcceptedAt:    formatTime(record.CreatedAt),
		InitialStatus: s.operationStatus(record, false),
	}
}

func (s *Server) markDispatchFailed(operationID string, err error) (operation.OperationRecord, error) {
	now := s.clock()
	cleanupErr := removeOperationKubernetesIdentity(s.Store, operationID)
	nextAction := "agent executor dispatch failed"
	if cleanupErr != nil {
		err = errors.Join(err, cleanupErr)
		nextAction += "; remove the operation-scoped Kubernetes identity from node storage"
	}
	updated, updateErr := s.Store.Update(operationID, "dispatch-failed", "dispatch-failed", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = "dispatch-failed"
		record.FailNeedsRepair(now, inventory.Redact(err.Error()), nextAction)
		return record, nil
	})
	return updated, errors.Join(cleanupErr, updateErr)
}

func (s *Server) markMaterializationFailed(operationID string, err error) (operation.OperationRecord, error) {
	now := s.clock()
	cleanupErr := removeOperationKubernetesIdentity(s.Store, operationID)
	if cleanupErr != nil {
		err = errors.Join(err, cleanupErr)
	}
	updated, updateErr := s.Store.Update(operationID, "join-material-failed", "join-material-failed", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = "prepare-bootstrap-runtime"
		var nextAction string
		switch record.OperationKind {
		case "bootstrap-init":
			nextAction = "correct the Kubernetes identity or node PKI state and resubmit bootstrap"
		case "bootstrap-join-control-plane":
			nextAction = "submit a new control-plane join operation with valid join material"
		default:
			nextAction = "submit a new worker join operation with valid join material"
		}
		if cleanupErr != nil {
			nextAction += "; remove the operation-scoped Kubernetes identity from node storage"
		}
		record.FailNeedsRepair(now, inventory.Redact(err.Error()), nextAction)
		return record, nil
	})
	return updated, errors.Join(cleanupErr, updateErr)
}

func (s *Server) findClientRequest(clientRequestID string) (operation.OperationRecord, bool, error) {
	clientRequestID = strings.TrimSpace(clientRequestID)
	if clientRequestID == "" {
		return operation.OperationRecord{}, false, nil
	}
	ids, err := s.Store.OperationIDs()
	if err != nil {
		return operation.OperationRecord{}, false, err
	}
	for _, id := range ids {
		record, err := s.Store.Read(id)
		var obstruction *operation.JournalError
		if errors.As(err, &obstruction) {
			continue
		}
		if err != nil {
			return operation.OperationRecord{}, false, err
		}
		if record.ClientRequestID == clientRequestID {
			return record, true, nil
		}
	}
	return operation.OperationRecord{}, false, nil
}

// readOperationError maps a failed read of one operation: an obstructed journal
// exists and needs repair, anything else is treated as not found.
func readOperationError(err error) error {
	var obstruction *operation.JournalError
	if errors.As(err, &obstruction) {
		return obstructionError(obstruction)
	}
	return status.Errorf(codes.NotFound, "read operation: %v", err)
}

func (s *Server) conflictingOperation(locks []string) (string, error) {
	if len(locks) == 0 {
		return "", nil
	}
	ids, err := s.Store.OperationIDs()
	if err != nil {
		return "", err
	}
	for _, id := range ids {
		record, err := s.Store.Read(id)
		if operation.Unaccepted(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if record.Terminal {
			continue
		}
		for _, held := range record.ResourceLocks {
			if contains(locks, held) {
				return record.OperationID, nil
			}
		}
	}
	return "", nil
}

// activeOperationIDs names the readable operations that hold locks. An
// obstructed operation is not one of them, so recovery actions that do not
// need exclusivity, such as reboot and rollback, still work; mutations that do
// call requireNoObstruction.
func (s *Server) activeOperationIDs() ([]string, error) {
	inventory, err := s.Store.Inventory()
	if err != nil {
		return nil, err
	}
	return activeOperationIDs(inventory.Records), nil
}

// reportUnfinishedApply keeps a node from reading as healthy while it uses the
// generation of a live apply that did not finish. A running apply uses its
// candidate by design. linked and linkErr are what UnfinishedLinkedApply
// returned before records were read.
func (s *Server) reportUnfinishedApply(health boothealth.Status, current, linked string, linkErr error, records []operation.OperationRecord) boothealth.Status {
	if current == "" || linkErr == nil && (linked == "" || linked == current) {
		return health
	}
	for _, record := range records {
		_, unrecovered := s.unrecoveredReason(record.OperationID)
		if !record.Terminal && len(record.ResourceLocks) > 0 && record.Interruption == "" && !unrecovered {
			return health
		}
	}
	var sentence string
	if linkErr != nil {
		sentence = fmt.Sprintf("cannot tell whether an unfinished live apply is in use: %v", linkErr)
	} else {
		if now, err := generation.UnfinishedLinkedApply(s.Root); err != nil || now != linked {
			return health
		}
		unfinished := configapply.UnfinishedApplyError{NodeName: generation.NodeName(s.Root), Generation: linked, Previous: current}
		sentence = unfinished.State()
		for _, record := range records {
			if record.Terminal && record.CandidateGenerationID == linked {
				sentence += fmt.Sprintf(". See 'katlctl operations status %s %s' for what stopped it", record.OperationID, unfinished.NodeName)
			}
		}
	}
	health.Diagnostic = boothealth.AppendSentence(health.Diagnostic, sentence)
	if health.State == boothealth.Healthy {
		health.State = boothealth.Unhealthy
	}
	return health
}

func activeOperationIDs(records []operation.OperationRecord) []string {
	var active []string
	for _, record := range records {
		if !record.Terminal && len(record.ResourceLocks) > 0 {
			active = append(active, record.OperationID)
		}
	}
	sort.Strings(active)
	return active
}

func (s *Server) machineID() (string, error) {
	if strings.TrimSpace(s.MachineID) != "" {
		return strings.TrimSpace(s.MachineID), nil
	}
	root := s.Root
	if strings.TrimSpace(root) == "" {
		root = "/"
	}
	for _, path := range []string{
		filepath.Join(root, "var/lib/katl/identity/machine-id"),
		filepath.Join(root, "etc/machine-id"),
	} {
		data, err := os.ReadFile(path)
		if err == nil {
			value := strings.TrimSpace(string(data))
			if value != "" {
				return value, nil
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("machine identity is not initialized")
}

func (s *Server) enrollment() (nodeidentity.Enrollment, error) {
	if strings.TrimSpace(s.EnrollmentID) != "" || strings.TrimSpace(s.InventoryNodeName) != "" {
		machineID, err := s.machineID()
		if err != nil {
			return nodeidentity.Enrollment{}, err
		}
		return nodeidentity.Enrollment{ID: strings.TrimSpace(s.EnrollmentID), InventoryNodeName: strings.TrimSpace(s.InventoryNodeName), MachineID: machineID}, nil
	}
	root := strings.TrimSpace(s.Root)
	if root == "" {
		root = "/"
	}
	return nodeidentity.ReadEnrollment(root)
}

func (s *Server) validateMutationTarget(enrollmentID, nodeName, machineID, currentGenerationID string) error {
	return s.validateMutationTargetAt(enrollmentID, nodeName, machineID, currentGenerationID, s.validateExpectedCurrentGeneration)
}

// validateMutationTargetAt is validateMutationTarget with the caller's rule for
// the current generation.
func (s *Server) validateMutationTargetAt(enrollmentID, nodeName, machineID, currentGenerationID string, validateBase func(string) error) error {
	if err := s.validateEnrolledTarget(enrollmentID, nodeName, machineID); err != nil {
		return err
	}
	// Not under submitMu, which a beginning trial holds: a reboot or shutdown
	// validated just before a trial begins only ends that trial, which reverts
	// at boot. Submitted operations are checked again under submitMu in
	// acceptOperation.
	if err := s.refuseDuringManagementTrial(); err != nil {
		return err
	}
	if strings.TrimSpace(currentGenerationID) == "" {
		return status.Error(codes.InvalidArgument, "expectedCurrentGenerationID is required for mutating requests")
	}
	if err := cleanPublicID("expectedCurrentGenerationID", currentGenerationID); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return validateBase(currentGenerationID)
}

// validateEnrolledTarget binds a mutating request to the installation the
// client observed.
func (s *Server) validateEnrolledTarget(enrollmentID, nodeName, machineID string) error {
	for _, required := range []struct {
		field string
		value string
	}{
		{field: "expectedEnrollmentID", value: enrollmentID},
		{field: "expectedInventoryNodeName", value: nodeName},
		{field: "expectedMachineID", value: machineID},
	} {
		if strings.TrimSpace(required.value) == "" {
			return status.Errorf(codes.InvalidArgument, "%s is required for mutating requests", required.field)
		}
	}
	enrollment, err := s.enrollment()
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "read enrollment identity: %v", err)
	}
	if enrollmentID != enrollment.ID {
		return status.Error(codes.FailedPrecondition, "expectedEnrollmentID does not match node enrollment")
	}
	if nodeName != enrollment.InventoryNodeName {
		return status.Errorf(codes.FailedPrecondition, "requested inventory node %q does not match enrolled node %q", nodeName, enrollment.InventoryNodeName)
	}
	if machineID != enrollment.MachineID {
		return status.Error(codes.FailedPrecondition, "expectedMachineID does not match enrolled machine id")
	}
	return nil
}

func (s *Server) operationStoreRoot() string {
	if strings.TrimSpace(s.Store.Root) != "" {
		return s.Store.Root
	}
	root := s.Root
	if strings.TrimSpace(root) == "" {
		root = "/"
	}
	return filepath.Join(root, "var/lib/katl/operations")
}

func (s *Server) supportedOperationKinds() []string {
	kinds := bootstrapOperationKinds
	if len(s.SupportedOperationKinds) > 0 {
		kinds = s.SupportedOperationKinds
	}
	return slices.Clone(kinds)
}

func (s *Server) clock() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) operationID(kind string, now time.Time) (string, error) {
	if s.OperationID != nil {
		return s.OperationID(kind, now)
	}
	return defaultOperationID(kind, now)
}

func (s *Server) validateExpectedCurrentGeneration(expected string) error {
	current, err := currentGenerationID(s.Root)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "read current generation for expectedCurrentGenerationID: %v", err)
	}
	if expected != current {
		return status.Errorf(codes.FailedPrecondition, "expectedCurrentGenerationID %q does not match current generation %q", expected, current)
	}
	return nil
}

func (s *Server) validateExpectedClusterIntentDigest(expected string) error {
	root := strings.TrimSpace(s.Root)
	if root == "" {
		root = "/"
	}
	path := filepath.Join(root, "var/lib/katl/cluster/intent.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "read cluster intent for expectedClusterIntentDigest: %v", err)
	}
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if normalizeDigest(expected) != got {
		return status.Errorf(codes.FailedPrecondition, "expectedClusterIntentDigest does not match stored cluster intent")
	}
	return nil
}

func (s *Server) adminKubeconfigOutput(record operation.OperationRecord) (string, error) {
	if record.OperationKind != "bootstrap-init" {
		return "", status.Error(codes.FailedPrecondition, "admin kubeconfig output is only available for bootstrap-init operations")
	}
	if !record.Terminal || record.Result != operation.ResultSucceeded {
		return "", status.Error(codes.FailedPrecondition, "admin kubeconfig output requires a successful terminal bootstrap-init operation")
	}
	data, err := s.readAdminKubeconfig()
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (s *Server) operationStatus(record operation.OperationRecord, includeDiagnostics bool) *agentapi.OperationStatus {
	diagnostics := make([]*agentapi.DiagnosticArtifact, 0, len(record.DiagnosticArtifacts))
	if includeDiagnostics {
		diagnostics = diagnosticArtifacts(record)
	}
	invocations := make([]*agentapi.OperationInvocation, 0, len(record.Invocations))
	for _, invocation := range record.Invocations {
		invocations = append(invocations, &agentapi.OperationInvocation{
			InvocationId:      invocation.InvocationID,
			AgentStartId:      invocation.AgentStartID,
			ExecutorAttemptId: invocation.ExecutorAttemptID,
			ChildProcess:      redactArgv(invocation.ChildProcess),
			Pid:               int32(invocation.PID),
			ExitStatus:        int32(invocation.ExitStatus),
			StartedAt:         formatTime(invocation.StartedAt),
			CompletedAt:       formatTimePtr(invocation.CompletedAt),
			Result:            invocation.Result,
		})
	}
	out := &agentapi.OperationStatus{
		OperationId:             record.OperationID,
		OperationKind:           record.OperationKind,
		ClientRequestId:         record.ClientRequestID,
		RequestDigest:           record.RequestDigest,
		Phase:                   record.Phase,
		PhaseIndex:              int32(record.PhaseIndex),
		CompletedPhases:         slices.Clone(record.CompletedPhases),
		Terminal:                record.Terminal,
		Result:                  record.Result,
		PreviousGenerationId:    record.PreviousGenerationID,
		CandidateGenerationId:   record.CandidateGenerationID,
		ExternalMutationStarted: record.ExternalMutationStarted,
		MutationScopes:          slices.Clone(record.MutationScopes),
		ResourceLocks:           slices.Clone(record.ResourceLocks),
		LatestJournalSeq:        int32(record.LatestJournalSeq),
		UpdatedAt:               formatTime(record.UpdatedAt),
		NextAction:              record.NextAction,
		Diagnostics:             diagnostics,
		RecoveryRequired:        record.RecoveryRequired,
		FailureReason:           inventory.Redact(record.FailureReason),
		Invocations:             invocations,
		ActivationMode:          record.ActivationMode,
		ActivationState:         record.ActivationState,
		GenerationCommitState:   record.GenerationCommitState,
		PostKubeadmHealthState:  record.PostKubeadmHealthState,
		BootHealthPending:       record.BootHealthPending,
		ConfigApplyPhase:        record.ConfigApplyPhase,
		ResumeSupported:         bootstrapContinuationEligible(record),
		ChangedDomains:          slices.Clone(record.ChangedDomains),
		EncryptedVolumes:        encryptedVolumesToProto(s.Store.EncryptedVolumes(record.OperationID)),
	}
	if record.KubeadmUpgradeEvidence != nil {
		out.EtcdUpgrade = etcdEvidenceProto(record.KubeadmUpgradeEvidence.Etcd)
	}
	if reason, ok := s.unrecoveredReason(record.OperationID); ok && !record.Terminal {
		out.RecoveryRequired = true
		out.FailureReason = inventory.Redact("startup recovery failed: " + reason)
		out.NextAction = unrecoveredNextAction
	}
	// Released agents left the flag on some failed operations.
	if record.Terminal && record.Result != operation.ResultSucceeded {
		out.BootHealthPending = false
	}
	if strings.TrimSpace(record.CandidateGenerationID) == "" {
		return out
	}
	// The receipt records what remained at operation completion. Generation
	// health owns the later boot result, including after it is superseded.
	var trial generation.Trial
	if out.BootHealthPending && record.Terminal && record.Result == operation.ResultSucceeded {
		var err error
		trial, err = generation.ReadTrialOutcome(s.Root, record.CandidateGenerationID, record.OperationID)
		switch trial.Outcome {
		case generation.TrialRetired:
			out.BootHealthPending = false
			out.NextAction = "generation is no longer bootable; list generations to choose an available boot target"
		case generation.TrialPassed:
			out.BootHealthPending = false
			out.NextAction = "boot health completed; continue managing the node through its active generation"
		case generation.TrialFailed:
			out.BootHealthPending = false
			out.ActivationState = operation.ActivationStateFailed
			out.NextAction = failedTrialReason(record.CandidateGenerationID) + "; " + failedTrialNextAction(record, trial)
		case generation.TrialPending:
			if err == nil {
				targets, selectionErr := readNodeBootTargets(s.Root, efiboot.Reader{Statfs: s.efiStatfs})
				switch {
				case selectionErr != nil:
					err = selectionErr
				case targets.Next != trial.Spec.GenerationID:
					err = fmt.Errorf("is pending health validation and the next boot is %q", targets.Next)
				default:
					err = generation.CheckBootability(s.Root, trial.Spec, trial.Status)
				}
			}
			if err != nil {
				out.NextAction = fmt.Sprintf("generation %s %v. Check 'katlctl node generations list' before rebooting", record.CandidateGenerationID, err)
			}
		}
	}
	statusPath, err := generation.ConfigApplyStatusPath(s.Root, record.CandidateGenerationID)
	if err != nil {
		return out
	}
	statusRecord, err := generation.ReadConfigApplyStatus(statusPath)
	if err != nil {
		return out
	}
	out.ConfigApply = configApplyStatusToProto(statusRecord)
	// Only a healthy boot moves the stored apply status on from next-boot.
	if trial.Outcome == generation.TrialFailed && statusRecord.Phase == generation.ConfigApplyPhaseNextBoot {
		out.ConfigApplyPhase = generation.ConfigApplyPhaseFailed
		out.ConfigApply.Phase = generation.ConfigApplyPhaseFailed
	}
	if record.ConfigApplyPhase == generation.ConfigApplyPhaseNextBoot && statusRecord.Phase == generation.ConfigApplyPhaseActive {
		out.ConfigApplyPhase = generation.ConfigApplyPhaseActive
		out.ActivationState = operation.ActivationStateActiveLive
		out.BootHealthPending = false
		out.NextAction = "continue managing the node through its active generation"
	}
	return out
}

func RequestDigest(req *agentapi.SubmitOperationRequest) (string, error) {
	if req == nil {
		return "", fmt.Errorf("request is required")
	}
	clone := proto.Clone(req).(*agentapi.SubmitOperationRequest)
	clone.RequestDigest = ""
	// The reference names keys held in the agent's memory, not part of the
	// change, so validating a change and applying it give the same digest.
	if clone.ConfigApply != nil {
		clone.ConfigApply.RecoveryKeysReference = ""
	}
	data, err := protojson.MarshalOptions{EmitUnpopulated: false}.Marshal(clone)
	if err != nil {
		return "", err
	}
	var normalized any
	if err := json.Unmarshal(data, &normalized); err != nil {
		return "", err
	}
	canonical, err := json.Marshal(normalized)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

func resourceLocks(kind string) []string {
	switch kind {
	case "bootstrap-init", "bootstrap-join-control-plane", "bootstrap-join-worker":
		return []string{"generation-state.lock", "kubeadm-state.lock"}
	case "kubeadm-upgrade", "kubeadm-upgrade-prepare":
		return []string{"generation-state.lock", "kubeadm-state.lock"}
	case OperationKindKubeadmControlPlaneConfig:
		return []string{"generation-state.lock", "kubeadm-state.lock"}
	case "generation-apply", "generation-stage":
		return []string{"generation-state.lock", "config-apply.lock"}
	case OperationKindDestructiveReset:
		return []string{"generation-state.lock", "kubeadm-state.lock", "destructive-reset.lock"}
	case OperationKindHostUpgrade, operationKindHostUpgradeV2, operationKindHostUpgradeHandoff:
		return []string{"generation-state.lock", "sysupdate.lock"}
	case OperationKindEtcdMemberRemove:
		return []string{"generation-state.lock", "etcd-state.lock"}
	default:
		return nil
	}
}

func operationScope(kind string) string {
	switch kind {
	case "bootstrap-init", "bootstrap-join-control-plane", "bootstrap-join-worker":
		return "kubeadm-state"
	case "kubeadm-upgrade", "kubeadm-upgrade-prepare":
		return "kubeadm-state"
	case OperationKindKubeadmControlPlaneConfig:
		return "kubeadm-state"
	case "generation-apply", "generation-stage":
		return "host-generation"
	case OperationKindDestructiveReset:
		return "destructive-reset"
	case OperationKindHostUpgrade, operationKindHostUpgradeV2, operationKindHostUpgradeHandoff:
		return "host-generation"
	case OperationKindEtcdMemberRemove:
		return "etcd-state"
	default:
		return "host-generation"
	}
}

func kubeadmPlanFromSubmit(req *agentapi.SubmitOperationRequest, operationID string, temporaryJoinConfigPath string) (toolPlan, error) {
	if req == nil || req.Bootstrap == nil {
		return toolPlan{}, fmt.Errorf("bootstrap request is required")
	}
	if err := cleanPublicID("operationID", operationID); err != nil {
		return toolPlan{}, err
	}
	ref := strings.TrimSpace(req.Bootstrap.BootstrapProfileRef)
	if err := cleanPublicID("bootstrapProfileRef", ref); err != nil {
		return toolPlan{}, err
	}
	plan := toolPlan{
		MutationScopes: []string{"etc-kubernetes", "kubelet-state", "etcd-state", "cluster-objects"},
	}
	if req.Bootstrap.GetExternalWorker() {
		return toolPlan{Phase: "start-external-kubelet", MarkerID: "start-external-kubelet", Argv: []string{"/usr/bin/systemctl", "start", "--no-block", "kubelet.service"}, MutationScopes: []string{"etc-kubernetes", "kubelet-state", "cluster-objects"}}, nil
	}
	switch req.OperationKind {
	case "bootstrap-init":
		plan.Phase = "kubeadm-init"
		plan.MarkerID = "kubeadm-init"
		plan.Argv = []string{"/usr/bin/kubeadm", "init", "--config", kubeadmconfig.BootstrapInitConfigPath}
	case "bootstrap-join-worker":
		configPath := strings.TrimSpace(temporaryJoinConfigPath)
		if configPath == "" {
			return toolPlan{}, fmt.Errorf("temporary join config path is required")
		}
		plan.Phase = "kubeadm-join-worker"
		plan.MarkerID = "kubeadm-join-worker"
		plan.Argv = []string{"/usr/bin/kubeadm", "join", "--config", configPath}
	case "bootstrap-join-control-plane":
		configPath := strings.TrimSpace(temporaryJoinConfigPath)
		if configPath == "" {
			return toolPlan{}, fmt.Errorf("temporary join config path is required")
		}
		plan.Phase = "kubeadm-join-control-plane"
		plan.MarkerID = "kubeadm-join-control-plane"
		plan.Argv = []string{"/usr/bin/kubeadm", "join", "--config", configPath}
	default:
		return toolPlan{}, fmt.Errorf("operationKind %q has no executor plan", req.OperationKind)
	}
	return plan, nil
}

func validateBootstrapRequest(operationKind string, request *agentapi.BootstrapOperationRequest) error {
	if request == nil {
		return fmt.Errorf("typed bootstrap request is required")
	}
	if request.ResumeOperationId != "" {
		if err := cleanPublicID("resumeOperationID", request.ResumeOperationId); err != nil {
			return err
		}
	}
	if err := cleanPublicID("inventoryNodeName", request.InventoryNodeName); err != nil {
		return err
	}
	switch strings.TrimSpace(request.SystemRole) {
	case "control-plane":
		if operationKind == "bootstrap-join-worker" {
			return fmt.Errorf("systemRole control-plane does not match operationKind %s", operationKind)
		}
	case "worker":
		if operationKind != "bootstrap-join-worker" {
			return fmt.Errorf("systemRole worker does not match operationKind %s", operationKind)
		}
	default:
		return fmt.Errorf("systemRole must be control-plane or worker")
	}
	if strings.TrimSpace(request.KubernetesPayloadVersion) == "" {
		return fmt.Errorf("kubernetesPayloadVersion is required")
	}
	if (strings.TrimSpace(request.KubernetesBundleSource) == "") != (strings.TrimSpace(request.KubernetesBundleRef) == "") {
		return fmt.Errorf("kubernetesBundleSource and kubernetesBundleRef must be set together")
	}
	if strings.TrimSpace(request.KubernetesBundleSource) != "" {
		parsed, err := url.Parse(strings.TrimSpace(request.KubernetesBundleSource))
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return fmt.Errorf("kubernetesBundleSource must be an absolute HTTPS URL")
		}
	}
	if strings.TrimSpace(request.KubernetesBundleRef) != "" {
		image, err := kubernetesbundle.ParseImageReference(request.KubernetesBundleRef)
		if err == nil {
			if payloadbundle.ManifestDigest(image) == "" {
				return fmt.Errorf("kubernetesBundleRef requires an immutable OCI manifest digest")
			}
		} else {
			version, err := kubernetesbundle.PayloadVersionFromRef(request.KubernetesBundleRef)
			if err != nil || version != strings.TrimSpace(request.KubernetesPayloadVersion) {
				return fmt.Errorf("kubernetesBundleRef must select kubernetesPayloadVersion")
			}
		}
	}
	if strings.TrimSpace(request.BootstrapProfileRef) == "" {
		return fmt.Errorf("bootstrapProfileRef is required")
	}
	if strings.TrimSpace(request.GetApiProxyConfig()) != "" {
		var proxy apiproxy.Config
		if err := json.Unmarshal([]byte(request.GetApiProxyConfig()), &proxy); err != nil {
			return fmt.Errorf("apiProxyConfig: %w", err)
		}
		if _, err := apiproxy.Normalize(proxy); err != nil {
			return fmt.Errorf("apiProxyConfig: %w", err)
		}
	}
	if strings.TrimSpace(request.CandidateGenerationId) != "" {
		if err := cleanPublicID("candidateGenerationID", request.CandidateGenerationId); err != nil {
			return err
		}
	}
	if strings.HasPrefix(strings.TrimSpace(request.ControlPlaneEndpoint), "/") || strings.Contains(request.ControlPlaneEndpoint, "\x00") {
		return fmt.Errorf("controlPlaneEndpoint must be a network endpoint, not a path")
	}
	if strings.HasPrefix(strings.TrimSpace(request.StableEndpoint), "/") || strings.Contains(request.StableEndpoint, "\x00") {
		return fmt.Errorf("stableEndpoint must be a network endpoint, not a path")
	}
	if strings.TrimSpace(request.KubeadmInputDigest) != "" {
		if err := validateDigestValue("kubeadmInputDigest", request.KubeadmInputDigest); err != nil {
			return err
		}
	}
	if strings.TrimSpace(request.JoinMaterialRef) != "" && inventory.Redact(request.JoinMaterialRef) != request.JoinMaterialRef {
		return fmt.Errorf("joinMaterialRef must be an opaque reference, not raw join material")
	}
	identity := request.GetKubernetesIdentity()
	identityFingerprint := strings.TrimSpace(request.GetKubernetesIdentityFingerprint())
	if len(identity) == 0 && identityFingerprint != "" {
		return fmt.Errorf("kubernetesIdentityFingerprint requires kubernetesIdentity")
	}
	if len(identity) > 0 {
		if operationKind != "bootstrap-init" {
			return fmt.Errorf("kubernetesIdentity is only accepted for bootstrap-init")
		}
		bundle, err := kubernetesidentity.Parse(identity)
		if err != nil {
			return fmt.Errorf("kubernetesIdentity: %w", err)
		}
		info, err := kubernetesidentity.Validate(bundle, time.Now().UTC())
		if err != nil {
			return fmt.Errorf("kubernetesIdentity: %w", err)
		}
		if identityFingerprint == "" || identityFingerprint != info.Fingerprint {
			return fmt.Errorf("kubernetesIdentityFingerprint must match the supplied identity")
		}
	}
	return nil
}

func bootstrapRequestFromProto(request *agentapi.BootstrapOperationRequest) operation.BootstrapRequest {
	if request == nil {
		return operation.BootstrapRequest{}
	}
	return operation.BootstrapRequest{
		ExternalWorker:           request.GetExternalWorker(),
		InventoryNodeName:        strings.TrimSpace(request.InventoryNodeName),
		SystemRole:               strings.TrimSpace(request.SystemRole),
		KubernetesPayloadVersion: strings.TrimSpace(request.KubernetesPayloadVersion),
		KubernetesBundleSource:   strings.TrimSpace(request.KubernetesBundleSource),
		KubernetesBundleRef:      strings.TrimSpace(request.KubernetesBundleRef),
		BootstrapProfileRef:      strings.TrimSpace(request.BootstrapProfileRef),
		ControlPlaneEndpoint:     strings.TrimSpace(request.ControlPlaneEndpoint),
		StableEndpoint:           strings.TrimSpace(request.StableEndpoint),
		CandidateGenerationID:    strings.TrimSpace(request.CandidateGenerationId),
		KubeadmInputDigest:       strings.TrimSpace(request.KubeadmInputDigest),
		JoinMaterialRef:          strings.TrimSpace(request.JoinMaterialRef),
		ExistingClusterJoin:      request.GetExistingClusterJoin(),
		APIProxyConfig:           strings.TrimSpace(request.GetApiProxyConfig()),
	}
}

func kubernetesIdentityStagingPath(storeRoot, operationID string) string {
	return filepath.Join(filepath.Clean(storeRoot), operationID, "kubernetes-identity.katlkey")
}

func (s *Server) materializeJoinConfig(req *agentapi.SubmitOperationRequest, operationID string, selected kubeadmconfig.Plan) (workerJoinMetadata, error) {
	bootstrap := req.GetBootstrap()
	if bootstrap.GetExternalWorker() {
		path := temporaryJoinConfigPath(operationID)
		target := rootedRuntimePath(s.Root, path)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return workerJoinMetadata{}, err
		}
		if err := os.WriteFile(target, bootstrap.GetBootstrapKubeconfig(), 0o600); err != nil {
			return workerJoinMetadata{}, err
		}
		return workerJoinMetadata{digest: sha256Bytes(bootstrap.GetBootstrapKubeconfig()), configPath: path}, nil
	}
	material, err := joinMaterial(bootstrap.GetWorkerJoinMaterial())
	if err != nil {
		return workerJoinMetadata{}, err
	}
	base := selected.Config.Content
	runtimePath := temporaryJoinConfigPath(operationID)
	discoveryPath := ""
	if len(material.DiscoveryKubeconfig) > 0 {
		discoveryPath = temporaryJoinDiscoveryPath(operationID)
	}
	var rendered []byte
	switch req.OperationKind {
	case "bootstrap-join-control-plane":
		rendered, err = cluster.RenderControlPlaneJoinConfig(base, material, discoveryPath)
	case "bootstrap-join-worker":
		rendered, err = cluster.RenderWorkerJoinConfig(base, material, discoveryPath)
	default:
		return workerJoinMetadata{}, fmt.Errorf("operationKind %q is not a join operation", req.OperationKind)
	}
	if err != nil {
		return workerJoinMetadata{}, err
	}
	target := filepath.Join(filepath.Clean(s.Root), strings.TrimPrefix(runtimePath, "/"))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return workerJoinMetadata{}, fmt.Errorf("create temporary join config directory: %w", err)
	}
	if discoveryPath != "" {
		discoveryTarget := filepath.Join(filepath.Clean(s.Root), strings.TrimPrefix(discoveryPath, "/"))
		if err := os.WriteFile(discoveryTarget, material.DiscoveryKubeconfig, 0o600); err != nil {
			cleanupTemporaryJoinConfig(s.Root, operation.OperationRecord{BootstrapRequest: &operation.BootstrapRequest{TemporaryJoinConfigPath: runtimePath}})
			return workerJoinMetadata{}, fmt.Errorf("write temporary join discovery kubeconfig: %w", err)
		}
	}
	if err := os.WriteFile(target, rendered, 0o600); err != nil {
		cleanupTemporaryJoinConfig(s.Root, operation.OperationRecord{BootstrapRequest: &operation.BootstrapRequest{TemporaryJoinConfigPath: runtimePath}})
		return workerJoinMetadata{}, fmt.Errorf("write temporary join config: %w", err)
	}
	return workerJoinMetadata{
		digest:     workerJoinMaterialDigest(bootstrap.GetWorkerJoinMaterial()),
		expiresAt:  strings.TrimSpace(bootstrap.GetWorkerJoinMaterial().GetExpiresAt()),
		configPath: runtimePath,
	}, nil
}

func temporaryJoinConfigPath(operationID string) string {
	return "/run/katl/bootstrap-join/" + operationID + "/config.yaml"
}

func temporaryJoinDiscoveryPath(operationID string) string {
	return "/run/katl/bootstrap-join/" + operationID + "/discovery.conf"
}

func joinMaterial(material *agentapi.WorkerJoinMaterial) (cluster.JoinMaterial, error) {
	if material == nil {
		return cluster.JoinMaterial{}, fmt.Errorf("is required")
	}
	argv := make([]string, 0, len(material.GetJoinArgv()))
	for _, arg := range material.GetJoinArgv() {
		arg = strings.TrimSpace(arg)
		if arg == "" {
			return cluster.JoinMaterial{}, fmt.Errorf("join argv contains an empty argument")
		}
		argv = append(argv, arg)
	}
	parsed, err := cluster.ParseJoinMaterial(strings.Join(argv, " "))
	if err != nil {
		return cluster.JoinMaterial{}, err
	}
	parsed.DiscoveryKubeconfig = slices.Clone(material.GetDiscoveryKubeconfig())
	return parsed, nil
}

func validateWorkerJoinMaterial(material cluster.JoinMaterial) error {
	if len(material.Argv) == 0 {
		return fmt.Errorf("is required")
	}
	for _, arg := range material.Argv {
		if arg == "--control-plane" {
			return fmt.Errorf("must not include --control-plane")
		}
	}
	for i := 0; i < len(material.Argv); i++ {
		arg := material.Argv[i]
		if arg == "--certificate-key" || strings.HasPrefix(arg, "--certificate-key=") {
			return fmt.Errorf("must not include --certificate-key")
		}
	}
	return nil
}

func validateControlPlaneJoinMaterial(material cluster.JoinMaterial) error {
	if len(material.Argv) == 0 {
		return fmt.Errorf("is required")
	}
	hasControlPlane := false
	certificateKey := ""
	for i := 0; i < len(material.Argv); i++ {
		arg := material.Argv[i]
		if arg == "--control-plane" {
			hasControlPlane = true
		}
		if arg == "--certificate-key" {
			if i+1 < len(material.Argv) {
				certificateKey = strings.TrimSpace(material.Argv[i+1])
			}
		}
		if value, ok := strings.CutPrefix(arg, "--certificate-key="); ok {
			certificateKey = strings.TrimSpace(value)
		}
	}
	if !hasControlPlane {
		return fmt.Errorf("must include --control-plane")
	}
	if certificateKey == "" {
		return fmt.Errorf("must include --certificate-key value")
	}
	if !validCertificateKey(certificateKey) {
		return fmt.Errorf("must include a 64-character hex --certificate-key value")
	}
	return nil
}

func validCertificateKey(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

func isJoinOperation(kind string) bool {
	return kind == "bootstrap-join-worker" || kind == "bootstrap-join-control-plane"
}

func joinMaterialRequestRole(ref string) string {
	for _, part := range strings.Split(strings.TrimSpace(ref), "/") {
		if strings.HasPrefix(part, "control-plane:") {
			return "control-plane"
		}
	}
	return "worker"
}

func parseJoinMaterialExpiry(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, fmt.Errorf("is required")
	}
	expiresAt, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("must be RFC3339")
	}
	return expiresAt.UTC(), nil
}

func workerJoinTTL(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return defaultWorkerJoinMaterialTTL, nil
	}
	ttl, err := time.ParseDuration(value)
	if err != nil || ttl <= 0 {
		return 0, fmt.Errorf("must be a positive Go duration")
	}
	if ttl > maxWorkerJoinMaterialTTL {
		return 0, fmt.Errorf("must not exceed %s", maxWorkerJoinMaterialTTL)
	}
	return ttl, nil
}

func workerJoinMaterialDigest(material *agentapi.WorkerJoinMaterial) string {
	discoveryDigest := ""
	if len(material.GetDiscoveryKubeconfig()) > 0 {
		sum := sha256.Sum256(material.GetDiscoveryKubeconfig())
		discoveryDigest = hex.EncodeToString(sum[:])
	}
	payload := struct {
		JoinArgv              []string `json:"joinArgv"`
		ExpiresAt             string   `json:"expiresAt"`
		DiscoveryConfigSHA256 string   `json:"discoveryConfigSHA256,omitempty"`
	}{
		JoinArgv:              slices.Clone(material.GetJoinArgv()),
		ExpiresAt:             strings.TrimSpace(material.GetExpiresAt()),
		DiscoveryConfigSHA256: discoveryDigest,
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func workerJoinMaterialRef(requestRef string, material cluster.JoinMaterial, expiresAt time.Time) string {
	requestRef = strings.TrimSpace(requestRef)
	if requestRef != "" {
		return requestRef
	}
	payload := agentapi.WorkerJoinMaterial{
		JoinArgv:  slices.Clone(material.Argv),
		ExpiresAt: expiresAt.UTC().Format(time.RFC3339),
	}
	return "worker-join:" + workerJoinMaterialDigest(&payload)[:12]
}

func (s *Server) operationEvent(event operation.JournalEvent, includeDiagnostics bool) *agentapi.OperationEvent {
	return &agentapi.OperationEvent{
		OperationId: event.Record.OperationID,
		JournalSeq:  int32(event.Sequence),
		EventType:   event.EventType,
		Phase:       event.Record.Phase,
		Terminal:    event.Record.Terminal,
		Status:      s.operationStatus(event.Record, false),
		Diagnostics: diagnosticArtifactsIf(event.Record, includeDiagnostics),
	}
}

func diagnosticArtifactsIf(record operation.OperationRecord, include bool) []*agentapi.DiagnosticArtifact {
	if !include {
		return nil
	}
	return diagnosticArtifacts(record)
}

func diagnosticArtifacts(record operation.OperationRecord) []*agentapi.DiagnosticArtifact {
	diagnostics := make([]*agentapi.DiagnosticArtifact, 0, len(record.DiagnosticArtifacts))
	for _, artifact := range record.DiagnosticArtifacts {
		diagnostics = append(diagnostics, &agentapi.DiagnosticArtifact{
			ArtifactId: artifact.ArtifactID,
			Path:       inventory.Redact(artifact.Path),
			Sha256:     artifact.SHA256,
			Redacted:   artifact.Redacted,
			CreatedAt:  formatTime(artifact.CreatedAt),
		})
	}
	return diagnostics
}

type operationResponseOptions struct {
	Diagnostics     bool
	BootstrapOutput bool
}

func responseOptions(value string) (operationResponseOptions, error) {
	switch strings.TrimSpace(value) {
	case "", "normal":
		return operationResponseOptions{}, nil
	case "verbose":
		return operationResponseOptions{Diagnostics: true}, nil
	case "bootstrap-output":
		return operationResponseOptions{BootstrapOutput: true}, nil
	default:
		return operationResponseOptions{}, status.Error(codes.InvalidArgument, "includeDiagnostics must be normal, verbose, or bootstrap-output")
	}
}

func watchTimeout(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 30 * time.Second, nil
	}
	timeout, err := time.ParseDuration(value)
	if err != nil || timeout <= 0 {
		return 0, status.Error(codes.InvalidArgument, "watchTimeout must be a positive Go duration")
	}
	return timeout, nil
}

func cleanPublicID(name string, value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf("%s is required", name)
	}
	if strings.Contains(value, "/") || strings.Contains(value, "\\") || strings.Contains(value, "..") || strings.ContainsAny(value, " \t\r\n") {
		return fmt.Errorf("%s must be a clean identifier", name)
	}
	return nil
}

func validateDigestValue(name string, value string) error {
	value = normalizeDigest(value)
	if value == "" {
		return fmt.Errorf("%s is required", name)
	}
	if len(value) != sha256.Size*2 {
		return fmt.Errorf("%s must be a SHA-256 digest", name)
	}
	if _, err := hex.DecodeString(value); err != nil {
		return fmt.Errorf("%s must be a SHA-256 digest", name)
	}
	return nil
}

func normalizeDigest(value string) string {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "sha256:")
	return strings.ToLower(value)
}

func defaultOperationID(kind string, now time.Time) (string, error) {
	suffix, err := randomID("")
	if err != nil {
		return "", err
	}
	cleanKind := strings.NewReplacer("_", "-", ".", "-", "/", "-").Replace(strings.TrimSpace(kind))
	if cleanKind == "" {
		cleanKind = "operation"
	}
	return fmt.Sprintf("%s-%s-%s", cleanKind, now.UTC().Format("20060102T150405Z"), suffix), nil
}

func randomID(prefix string) (string, error) {
	var data [6]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(data[:])
	if strings.TrimSpace(prefix) == "" {
		return id, nil
	}
	return prefix + "-" + id, nil
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func formatTimePtr(value *time.Time) string {
	if value == nil {
		return ""
	}
	return formatTime(*value)
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
