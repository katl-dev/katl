package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/katl-dev/katl/internal/boothealth"
	"github.com/katl-dev/katl/internal/bootid"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/bootstrapplan"
	"github.com/katl-dev/katl/internal/installer/bootstrapruntime"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/kernelcmdline"
	"github.com/katl-dev/katl/internal/kubernetesidentity"
	"github.com/katl-dev/katl/internal/redact"
)

const (
	defaultToolTimeout       = 25 * time.Minute
	maxToolTimeout           = 25 * time.Minute
	readinessTimeout         = 2 * time.Minute
	postKubeadmHealthTimeout = 2 * time.Minute
	// kubeadmUpgradeHealthTimeout bounds each convergence wait after an upgrade.
	kubeadmUpgradeHealthTimeout = 5 * time.Minute
	bootRootMountTimeout        = 10 * time.Second
)

type ToolResult struct {
	Stdout     []byte
	Stderr     []byte
	ExitStatus int
	PID        int
	Err        error
}

type ToolRunner func(context.Context, []string, func(int)) ToolResult

type (
	BootRootMounter            func(context.Context, string) error
	HostUpgradeResolver        func(context.Context, operation.HostUpgrade) (katlosimage.Payload, error)
	ContextWaiter              func(context.Context, time.Duration) error
	LocalAPIAccessConfigurator func(context.Context, string, operation.BootstrapRequest, ToolRunner) error
)

type Executor struct {
	nodeBootHealth       func(context.Context) boothealth.Status
	observeUpgradeEtcd   func(context.Context, *operation.EtcdObservation) (*operation.EtcdObservation, error)
	inspectUpgradeEtcd   func(context.Context, operation.OperationRecord, string) (*operation.EtcdUpgradeEvidence, error)
	Root                 string
	Store                operation.Store
	AgentStartID         string
	Now                  func() time.Time
	RunTool              ToolRunner
	RunReadiness         ToolRunner
	RunPostHealth        ToolRunner
	RunEndpointLifecycle ToolRunner
	RunPoweroff          ToolRunner
	MountBootRoot        BootRootMounter
	// BootMover is the only writer of boot targets; nil disables boot moves.
	BootMover              *generation.BootMover
	ConfigApplyRunner      configapply.CommandRunner
	ConfigApplyActivator   configapply.ConfextActivator
	BundleClient           *http.Client
	ResolveHostUpgrade     HostUpgradeResolver
	AvailableStorage       availableStorageFunc
	ResolveSystemExtension func(context.Context, systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error)
	WaitBeforeKubeadm      ContextWaiter
	ConfigureLocalAPI      LocalAPIAccessConfigurator
	volumeDevices          volumeDevices
	readStateVolume        stateVolumeReader
	recoveryKeys           *recoveryKeyStage
	Async                  bool
	workerMu               sync.Mutex
	workerWG               sync.WaitGroup
	workerCtx              context.Context
	workerCancel           context.CancelFunc
	stopped                bool
	// unrecovered is told why startup recovery deferred a live promotion.
	unrecovered func(operationID string, err error)
	// finishPromotionLater retries a decided promotion that failed while this
	// agent executed it. Without it the next start finishes the promotion.
	finishPromotionLater func(operation.OperationRecord, error)
	// readDecision replaces BootMover.PromotionDecided in tests that make one
	// read fail.
	readDecision func(generationID, operationID string) (bool, error)
	// updateRecord replaces Store.Update in tests that make one update fail.
	updateRecord func(operationID, eventID, eventType string, mutate func(operation.OperationRecord) (operation.OperationRecord, error)) (operation.OperationRecord, error)
}

type toolPlan = operation.ExecutorPlan

func NewExecutor(root string, store operation.Store, agentStartID string) *Executor {
	workerCtx, workerCancel := context.WithCancel(context.Background())
	executor := &Executor{
		Root:                 strings.TrimSpace(root),
		Store:                store,
		AgentStartID:         strings.TrimSpace(agentStartID),
		Now:                  func() time.Time { return time.Now().UTC() },
		RunTool:              runChildProcess,
		RunReadiness:         runReadinessCommand,
		RunPostHealth:        runPostKubeadmHealthCommand,
		RunEndpointLifecycle: runChildProcess,
		RunPoweroff:          runChildProcess,
		MountBootRoot:        runtimeBootRootMounter(root),
		BundleClient:         http.DefaultClient,
		AvailableStorage:     filesystemAvailable,
		WaitBeforeKubeadm:    waitForContext,
		ConfigureLocalAPI:    configureLocalAPIAccess,
		Async:                true,
		workerCtx:            workerCtx,
		workerCancel:         workerCancel,
	}
	if runtimeRoot(executor.Root) == "/" {
		executor.BootMover = productionBootMover(root)
	}
	return executor
}

func waitForContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func AuditStartup(store operation.Store, now time.Time, deferred ...string) (operation.ReconcileReport, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	report, err := store.ReconcileBoot(now, currentBootID(), liveAgentInvocation, deferred...)
	if err != nil {
		return operation.ReconcileReport{}, err
	}
	for _, obstruction := range report.Obstructed {
		logObstruction(obstruction)
	}
	for _, interrupted := range report.Operations {
		if interrupted.StaleClass != operation.StalePostMutation && interrupted.StaleClass != operation.StaleAmbiguous {
			continue
		}
		record, err := store.Read(interrupted.OperationID)
		if err != nil {
			report.Failed = append(report.Failed, operation.ReconcileFailure{OperationID: interrupted.OperationID, Err: err})
			continue
		}
		if !record.Terminal && bootstrapInvocationComplete(record) {
			// Startup has proved the executor is gone, and bootstrap already
			// recorded its native invocation. Finish the attempt so retry can
			// validate its receipt and finish the attempt without reenrollment.
			// Unlike other interrupted operations, which
			// recoverInterruptedOperations ends, the candidate generation must
			// survive for that retry.
			_, err := store.Update(record.OperationID, "bootstrap-wait-interrupted", "bootstrap-wait-interrupted", func(next operation.OperationRecord) (operation.OperationRecord, error) {
				next.Fail(now, "the agent stopped after kubeadm finished and before the bootstrap completed", "rerun the unchanged cluster bootstrap or node join command to finish without rerunning kubeadm")
				return next, nil
			})
			if err != nil {
				report.Failed = append(report.Failed, operation.ReconcileFailure{OperationID: record.OperationID, Err: fmt.Errorf("finish interrupted bootstrap wait: %w", err)})
			}
		}
	}
	return report, nil
}

func (e *Executor) Dispatch(ctx context.Context, record operation.OperationRecord) error {
	e.workerMu.Lock()
	if e.stopped {
		e.workerMu.Unlock()
		return fmt.Errorf("agent executor is shutting down")
	}
	if e.Async {
		workerCtx := e.workerCtx
		e.workerWG.Add(1)
		e.workerMu.Unlock()
		go func() {
			defer e.workerWG.Done()
			e.finishExecution(record.OperationID, e.Execute(workerCtx, record), true)
		}()
		return nil
	}
	e.workerMu.Unlock()
	e.finishExecution(record.OperationID, e.Execute(ctx, record), false)
	return nil
}

// stateNotDurableNextAction is the operator step after the barrier failed.
const stateNotDurableNextAction = "the state disk reported a write error; check the node's kernel log and disk, then retry the same command"

// finishExecution is the one exit of an execution. A claim the store refused
// because the node state could not be made durable becomes a terminal
// failure that needs repair. Writing it is not a claim, so it does not need
// the failing barrier. The record names the phase whose completion was not
// recorded, so a resumable bootstrap resumes at that phase, and a kubeadm
// phase that was not recorded is never run again. Other errors are recorded
// as unhandled only by the asynchronous worker, whose caller has already
// returned.
func (e *Executor) finishExecution(operationID string, err error, async bool) {
	if err == nil {
		return
	}
	if !errors.Is(err, operation.ErrStateNotDurable) {
		if async {
			e.recordUnhandledExecutionFailure(operationID, err)
		}
		return
	}
	current, readErr := e.Store.Read(operationID)
	if readErr != nil || current.Terminal {
		return
	}
	phase := current.Phase
	var notDurable *operation.StateNotDurableError
	if errors.As(err, &notDurable) && notDurable.Phase != "" {
		phase = notDurable.Phase
	}
	now := e.clock()
	// If this write fails too, the record stays non-terminal and boot
	// reconciliation classifies it after a restart.
	_, _ = e.update(operationID, "state-not-durable", "state-not-durable", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = phase
		record.FailNeedsRepair(now, inventory.Redact(err.Error()), stateNotDurableNextAction)
		return record, nil
	})
}

func (e *Executor) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	e.workerMu.Lock()
	if !e.stopped {
		e.stopped = true
		if e.workerCancel != nil {
			e.workerCancel()
		}
	}
	e.workerMu.Unlock()

	done := make(chan struct{})
	go func() {
		e.workerWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for agent executor shutdown: %w", ctx.Err())
	}
}

func (e *Executor) recordUnhandledExecutionFailure(operationID string, cause error) {
	current, err := e.Store.Read(operationID)
	if err != nil || current.Terminal {
		return
	}
	_, _ = e.failRecordPhase(operationID, "executor-unhandled-failure", "executor-unhandled-failure", "executor-unhandled-failure", "inspect the recorded executor failure, correct it, and submit a new operation", cause)
}

func (e *Executor) Execute(ctx context.Context, record operation.OperationRecord) error {
	// Recovery keys the operation claimed last no longer than it does.
	defer e.recoveryKeys.release(record.OperationID)

	// The durable operation record excludes new submissions; this process lock
	// also excludes overlapping executors across agent restarts.
	lock, err := e.Store.AcquireMutationLock()
	if err != nil {
		e.recordUnhandledExecutionFailure(record.OperationID, err)
		return err
	}
	defer lock.Close()

	// Recovery treats an operation as never run until this is recorded, so it
	// precedes every executor.
	if err := e.Store.Begin(record.OperationID); err != nil {
		e.recordUnhandledExecutionFailure(record.OperationID, err)
		return err
	}

	if record.KubeadmControlPlaneConfig != nil {
		return e.executeKubeadmControlPlaneConfig(ctx, record)
	}
	if record.ConfigApplyRequest != nil {
		return e.executeConfigApply(ctx, record)
	}
	if record.DestructiveResetRequest != nil {
		return e.executeDestructiveReset(ctx, record)
	}
	if record.HostUpgradeRequest != nil {
		runCtx, cancel := context.WithTimeout(ctx, hostUpgradeOperationTimeout)
		defer cancel()
		if record.OperationKind == operationKindHostUpgradeHandoff {
			return e.executeHostUpgradeHandoff(runCtx, record, e.resolveHostUpgradeOpaque,
				func(ctx context.Context, payload katlosimage.Payload, handoff generation.UpgradeHandoff, config string) (preparedUpgrade, error) {
					return e.prepareUpgradeInNamespace(ctx, payload, handoff, config, false)
				})
		}
		return e.executeHostUpgrade(runCtx, record)
	}
	if record.KubernetesSysextUpdate != nil {
		if record.OperationKind == OperationKindKubeadmUpgradePrepare {
			return e.executeKubeadmUpgradePrepare(ctx, record)
		}
		return e.executeKubeadmUpgrade(ctx, record)
	}
	if record.EtcdMemberRemoveRequest != nil {
		return e.executeEtcdMemberRemove(ctx, record)
	}
	if record.BootstrapRequest != nil && record.BootstrapRequest.ResumeOperationID != "" {
		return e.finishBootstrap(ctx, record)
	}
	plan, err := executorPlan(record)
	if err != nil {
		_, markErr := e.failRecord(record.OperationID, "executor-plan-refused", "executor-plan-refused", "agent executor could not read operation tool plan", err)
		return errors.Join(err, markErr)
	}
	if err := validateToolPlan(plan); err != nil {
		_, markErr := e.failRecord(record.OperationID, "executor-plan-invalid", "executor-plan-invalid", "agent executor rejected operation tool plan", err)
		return errors.Join(err, markErr)
	}
	if err := validateBootstrapInitPlan(record, plan); err != nil {
		_, markErr := e.failRecord(record.OperationID, "executor-plan-refused", "executor-plan-invalid", "agent executor rejected bootstrap init plan", err)
		return errors.Join(err, markErr)
	}
	timeout := defaultToolTimeout
	if strings.TrimSpace(plan.Timeout) != "" {
		parsed, err := time.ParseDuration(plan.Timeout)
		if err != nil || parsed <= 0 {
			_, markErr := e.failRecord(record.OperationID, "executor-timeout-invalid", "executor-plan-invalid", "agent executor rejected operation timeout", fmt.Errorf("timeout must be a positive Go duration"))
			return errors.Join(err, markErr)
		}
		timeout = parsed
	}
	if timeout > maxToolTimeout {
		_, markErr := e.failRecord(record.OperationID, "executor-timeout-too-large", "executor-plan-invalid", "agent executor rejected operation timeout", fmt.Errorf("timeout must not exceed %s", maxToolTimeout))
		return markErr
	}
	prepared, err := e.prepareBootstrapRuntime(ctx, record)
	if err != nil {
		return err
	}
	record = prepared
	ready, err := e.gateBootstrapReadiness(ctx, record, plan)
	if err != nil {
		return err
	}
	record = ready
	if record.BootstrapRequest != nil && record.BootstrapRequest.ExternalWorker {
		if err := e.prepareExternalWorker(record); err != nil {
			return err
		}
	}
	if expired := expiredJoinMaterial(record, e.clock()); expired != "" {
		_, markErr := e.failRecordPhase(record.OperationID, "join-material-expired", "bootstrap-runtime-ready", "bootstrap-runtime-ready", "submit a new worker join operation with unexpired join material", fmt.Errorf("%s", expired))
		return markErr
	}
	useManagedEndpoint := false
	if record.OperationKind == bootstrapplan.OperationKindJoinControlPlane && record.BootstrapRequest != nil && record.BootstrapRequest.ExistingClusterJoin {
		_, useManagedEndpoint, err = managedJoinEndpointConfig(e.Root)
		if err != nil {
			_, markErr := e.failRecordPhase(record.OperationID, "managed-endpoint-join-path-failed", "managed-endpoint-lifecycle", "prepare-managed-endpoint", "repair the managed endpoint configuration before retrying the control-plane join", err)
			return errors.Join(err, markErr)
		}
	}
	var managedRoute *managedJoinRoute
	var directPath *directAPIPath
	if useManagedEndpoint {
		lifecycleCtx, lifecycleCancel := context.WithTimeout(context.Background(), 30*time.Second)
		managedRoute, err = pinManagedEndpointForJoin(lifecycleCtx, e.Root, joinDiscoveryConfigPath(record), e.endpointLifecycleRunner())
		lifecycleCancel()
		if err != nil {
			_, markErr := e.failRecordPhase(record.OperationID, "managed-endpoint-join-path-failed", "managed-endpoint-lifecycle", "prepare-managed-endpoint", "repair the managed endpoint join path before retrying the control-plane join", err)
			return errors.Join(err, markErr)
		}
	} else if record.OperationKind == bootstrapplan.OperationKindJoinControlPlane && record.BootstrapRequest != nil {
		lifecycleCtx, lifecycleCancel := context.WithTimeout(context.Background(), 30*time.Second)
		directPath, err = installDirectControlPlaneJoinPath(lifecycleCtx, e.Root, record.BootstrapRequest.ControlPlaneEndpoint, joinDiscoveryConfigPath(record), e.endpointLifecycleRunner())
		lifecycleCancel()
		if err != nil {
			_, markErr := e.failRecordPhase(record.OperationID, "direct-control-plane-join-path-failed", "bootstrap-runtime-ready", "bootstrap-runtime-ready", "repair direct access to the init control plane before retrying the control-plane join", err)
			return errors.Join(err, markErr)
		}
	} else if record.OperationKind == bootstrapplan.OperationKindInit && record.BootstrapRequest != nil && !record.BootstrapRequest.ExternalWorker {
		lifecycleCtx, lifecycleCancel := context.WithTimeout(context.Background(), 30*time.Second)
		directPath, err = installDirectControlPlaneInitPath(lifecycleCtx, e.Root, record.BootstrapRequest.ControlPlaneEndpoint, record.OperationID, e.endpointLifecycleRunner())
		lifecycleCancel()
		if err != nil {
			_, markErr := e.failRecordPhase(record.OperationID, "direct-control-plane-init-path-failed", "bootstrap-runtime-ready", "bootstrap-runtime-ready", "repair the control-plane endpoint or node address before retrying bootstrap", err)
			return errors.Join(err, markErr)
		}
	}
	markerID := strings.TrimSpace(plan.MarkerID)
	if markerID == "" {
		markerID = generatedMarkerID(plan.Phase, plan.Argv)
	}
	attemptID, err := randomID("executor")
	if err != nil {
		return err
	}
	startedAt := e.clock()
	argvDigest := digestArgv(plan.Argv)
	marker := operation.PreExecMutationMarker{
		MarkerID:               markerID,
		InvocationID:           attemptID,
		Phase:                  plan.Phase,
		Tool:                   filepath.Base(plan.Argv[0]),
		ArgvDigest:             argvDigest,
		ExpectedMutationScopes: slices.Clone(plan.MutationScopes),
		MarkedAt:               startedAt,
	}
	if _, err := e.update(record.OperationID, markerID+"-start", "pre-exec-mutation", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.ExternalMutationStarted = true
		record.PreExecMutationMarkers = append(record.PreExecMutationMarkers, marker)
		record.MutationScopes = appendMissing(record.MutationScopes, plan.MutationScopes...)
		record.Invocations = append(record.Invocations, operation.InvocationRecord{
			InvocationID:      markerID,
			AgentStartID:      e.AgentStartID,
			ExecutorAttemptID: attemptID,
			ChildProcess:      redactArgv(plan.Argv),
			BootID:            currentBootID(),
			StartedAt:         startedAt,
			Result:            "started",
		})
		record.Phase = plan.Phase
		record.UpdatedAt = startedAt
		return record, nil
	}); err != nil {
		return err
	}

	toolCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var startUpdateErr error
	var startMu sync.Mutex
	result := e.toolRunner()(toolCtx, plan.Argv, func(pid int) {
		if pid <= 0 {
			return
		}
		_, err := e.update(record.OperationID, markerID+"-child-started", "child-process-started", func(record operation.OperationRecord) (operation.OperationRecord, error) {
			for i := range record.Invocations {
				if record.Invocations[i].InvocationID == markerID {
					record.Invocations[i].PID = pid
					break
				}
			}
			record.UpdatedAt = e.clock()
			return record, nil
		})
		if err != nil {
			startMu.Lock()
			startUpdateErr = err
			startMu.Unlock()
		}
	})
	if managedRoute != nil {
		lifecycleCtx, lifecycleCancel := context.WithTimeout(context.Background(), 30*time.Second)
		routeErr := removeManagedJoinRoute(lifecycleCtx, managedRoute, e.endpointLifecycleRunner())
		lifecycleCancel()
		if routeErr != nil {
			result.Err = errors.Join(result.Err, routeErr)
			if result.ExitStatus == 0 {
				result.ExitStatus = -1
			}
		}
	}
	if directPath != nil {
		lifecycleCtx, lifecycleCancel := context.WithTimeout(context.Background(), 30*time.Second)
		pathErr := directPath.cleanup(lifecycleCtx, e.Root, e.endpointLifecycleRunner())
		lifecycleCancel()
		if pathErr != nil {
			result.Err = errors.Join(result.Err, pathErr)
			if result.ExitStatus == 0 {
				result.ExitStatus = -1
			}
		}
	}
	if errors.Is(toolCtx.Err(), context.DeadlineExceeded) && result.Err == nil {
		result.Err = toolCtx.Err()
		result.ExitStatus = -1
	}
	completedAt := e.clock()
	cleanupTemporaryJoinConfig(e.Root, record)
	timedOut := errors.Is(toolCtx.Err(), context.DeadlineExceeded) || errors.Is(result.Err, context.DeadlineExceeded)
	var artifactErr error
	if len(result.Stdout) > 0 {
		if _, err := e.Store.AddDiagnosticArtifact(record.OperationID, markerID+"-stdout", []byte(inventory.Redact(string(result.Stdout))), completedAt); err != nil {
			artifactErr = errors.Join(artifactErr, err)
		}
	}
	if len(result.Stderr) > 0 {
		if _, err := e.Store.AddDiagnosticArtifact(record.OperationID, markerID+"-stderr", []byte(inventory.Redact(string(result.Stderr))), completedAt); err != nil {
			artifactErr = errors.Join(artifactErr, err)
		}
	}
	if result.Err != nil {
		if _, err := e.Store.AddDiagnosticArtifact(record.OperationID, markerID+"-error", []byte(inventory.Redact(toolFailure(result))), completedAt); err != nil {
			artifactErr = errors.Join(artifactErr, err)
		}
	}
	startMu.Lock()
	startErr := startUpdateErr
	startMu.Unlock()
	resultText := exitResult(result)
	if timedOut {
		resultText = operation.ResultTimedOut
	}
	_, updateErr := e.update(record.OperationID, markerID+"-complete", "child-process-complete", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		completeInvocation(record.Invocations, markerID, completedAt, resultText, result)
		record.MutatingToolRan = true
		record.MutatingToolInvocations = appendMissing(record.MutatingToolInvocations, inventory.Redact(strings.Join(plan.Argv, " ")))
		record.Phase = plan.Phase
		record.UpdatedAt = completedAt
		if timedOut {
			record.Interruption = operation.ResultTimedOut
			record.FailNeedsRepair(completedAt, inventory.Redact(toolFailure(result)), "explicit repair required after operation timeout")
			return record, nil
		}
		if result.Err == nil && result.ExitStatus == 0 {
			if startErr != nil || artifactErr != nil {
				record.FailNeedsRepair(completedAt, inventory.Redact(errors.Join(startErr, artifactErr).Error()), "explicit repair required after executor bookkeeping failure")
				return record, nil
			}
			record.CompletePhase(plan.Phase)
			if len(record.CompletedPhases) > record.PhaseIndex {
				record.PhaseIndex = len(record.CompletedPhases)
			}
			record.NextAction = "run bounded Kubernetes health checks"
			return record, nil
		}
		record.FailNeedsRepair(completedAt, inventory.Redact(toolFailure(result)), "explicit repair required after child process failure")
		return record, nil
	})
	if updateErr != nil {
		return updateErr
	}
	if result.Err != nil {
		return fmt.Errorf("run %s: %s", plan.Argv[0], inventory.Redact(result.Err.Error()))
	}
	if result.ExitStatus != 0 {
		return fmt.Errorf("run %s: exit status %d", plan.Argv[0], result.ExitStatus)
	}
	return e.finishBootstrap(ctx, record)
}

func (e *Executor) finishBootstrap(ctx context.Context, record operation.OperationRecord) error {
	if record.BootstrapRequest != nil && record.BootstrapRequest.ResumeOperationID != "" {
		if err := e.restoreBootstrapRuntime(ctx, record); err != nil {
			_, markErr := e.failRecordPhase(record.OperationID, "bootstrap-resume-failed", "configure-local-api-access", "configure-local-api-access", "correct the failure, then rerun the unchanged cluster bootstrap or node join command to finish without rerunning kubeadm", err)
			return errors.Join(err, markErr)
		}
	}
	if record.BootstrapRequest != nil && record.BootstrapRequest.ExternalWorker {
		if err := e.waitExternalWorkerCertificate(ctx, record); err != nil {
			return err
		}
	} else if record.BootstrapRequest != nil {
		if err := e.localAPIAccessConfigurator()(ctx, e.Root, *record.BootstrapRequest, e.toolRunner()); err != nil {
			_, markErr := e.failRecordPhase(record.OperationID, "local-api-access-failed", "local-api-access", "configure-local-api-access", "correct the local API access failure, then rerun the unchanged cluster bootstrap command to finish without rerunning kubeadm", err)
			return errors.Join(err, markErr)
		}
		updatedAt := e.clock()
		if _, err := e.update(record.OperationID, "local-api-access-complete", "local-api-access", func(record operation.OperationRecord) (operation.OperationRecord, error) {
			record.Phase = "configure-local-api-access"
			record.CompletePhase("configure-local-api-access")
			record.PhaseIndex = len(record.CompletedPhases)
			record.NextAction = "run bounded post-kubeadm health checks through the node-local API proxy"
			record.UpdatedAt = updatedAt
			return record, nil
		}); err != nil {
			return err
		}
	}
	if err := e.finalizeSuccessfulOperation(ctx, record.OperationID); err != nil {
		return err
	}
	return nil
}

// restoreBootstrapRuntime brings the prepared runtime back for a resumed
// bootstrap. A reboot before the candidate was committed boots the previous
// generation, which runs neither the kubelet nor the API that finishing needs.
// It writes nothing kubeadm or the kubelet own.
func (e *Executor) restoreBootstrapRuntime(ctx context.Context, record operation.OperationRecord) error {
	running, err := e.bootstrapRuntimeRunning(ctx, record.CandidateGenerationID)
	if err != nil {
		return err
	}
	// Activation is refused while an interrupted promotion is pending, and that
	// promotion started from a running runtime.
	if !running {
		// kubeadm does not run again, so its config, which may not have
		// survived the reboot, is not required.
		result := e.runReadiness(ctx, []string{record.CandidateGenerationID, ""})
		if result.Err != nil || result.ExitStatus != 0 {
			return fmt.Errorf("restore bootstrap runtime: %s", toolFailure(result))
		}
	}
	switch {
	case record.BootstrapRequest.ExternalWorker:
		return e.refreshExternalBootstrap(ctx, record)
	case requiresLocalControlPlaneHealth(record.OperationKind):
		// The static pods may have only just been started.
		return waitLocalAPIAccess(ctx, e.Root, *record.BootstrapRequest, e.toolRunner())
	}
	return nil
}

// bootstrapRuntimeRunning reports whether this boot already runs the candidate's
// runtime. The target is the last unit readiness starts, so activation alone
// does not count.
func (e *Executor) bootstrapRuntimeRunning(ctx context.Context, candidate string) (bool, error) {
	activated, err := generation.ActivatedGeneration(e.Root, "")
	if err != nil || activated != candidate {
		return false, err
	}
	result := e.toolRunner()(ctx, []string{"/usr/bin/systemctl", "is-active", "--quiet", "katl-kubeadm-ready.target"}, func(int) {})
	return result.Err == nil && result.ExitStatus == 0, nil
}

// runReadiness runs the readiness commands, reporting an elapsed deadline as a
// failure.
func (e *Executor) runReadiness(ctx context.Context, args []string) ToolResult {
	readyCtx, cancel := context.WithTimeout(ctx, readinessTimeout)
	defer cancel()
	result := e.readinessRunner()(readyCtx, args, func(int) {})
	if errors.Is(readyCtx.Err(), context.DeadlineExceeded) && result.Err == nil {
		result.Err = readyCtx.Err()
		result.ExitStatus = -1
	}
	return result
}

func (e *Executor) prepareBootstrapRuntime(ctx context.Context, record operation.OperationRecord) (operation.OperationRecord, error) {
	if ctx.Err() != nil {
		return operation.OperationRecord{}, ctx.Err()
	}
	if !requiresBootstrapRuntime(record) {
		return record, nil
	}
	plan, err := bootstrapplan.FromOperationWithBundleClient(e.Root, record, e.BundleClient)
	if err != nil {
		updated, markErr := e.failRecordPhase(record.OperationID, "bootstrap-runtime-plan-refused", "prepare-bootstrap-runtime", "prepare-bootstrap-runtime", "bootstrap runtime planning failed before kubeadm mutation", err)
		return updated, errors.Join(err, markErr)
	}
	startedAt := e.clock()
	if _, err := e.update(record.OperationID, "prepare-bootstrap-runtime-start", "prepare-bootstrap-runtime", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = "prepare-bootstrap-runtime"
		record.NextAction = "prepare operation-scoped Kubernetes runtime"
		record.UpdatedAt = startedAt
		return record, nil
	}); err != nil {
		return operation.OperationRecord{}, err
	}
	result, err := bootstrapruntime.Prepare(ctx, e.Root, plan, startedAt)
	if err != nil {
		failedAt := e.clock()
		_, artifactErr := e.Store.AddDiagnosticArtifact(record.OperationID, "prepare-bootstrap-runtime-error", []byte(inventory.Redact(err.Error())), failedAt)
		updated, markErr := e.failRecordPhase(record.OperationID, "prepare-bootstrap-runtime-failed", "prepare-bootstrap-runtime", "prepare-bootstrap-runtime", "bootstrap runtime preparation failed before kubeadm mutation", errors.Join(err, artifactErr))
		return updated, errors.Join(err, artifactErr, markErr)
	}
	if err := e.prepareKubernetesIdentity(record); err != nil {
		failedAt := e.clock()
		_, artifactErr := e.Store.AddDiagnosticArtifact(record.OperationID, "prepare-kubernetes-identity-error", []byte(inventory.Redact(err.Error())), failedAt)
		updated, markErr := e.failRecordPhase(record.OperationID, "prepare-kubernetes-identity-failed", "prepare-kubernetes-identity", "prepare-bootstrap-runtime", "Kubernetes identity preparation failed before kubeadm mutation; correct the identity or node state and resubmit bootstrap", errors.Join(err, artifactErr))
		return updated, errors.Join(err, artifactErr, markErr)
	}
	updatedAt := e.clock()
	updated, err := e.update(record.OperationID, "prepare-bootstrap-runtime-complete", "prepare-bootstrap-runtime", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = "prepare-bootstrap-runtime"
		record.CompletePhase("accepted")
		record.CompletePhase("prepare-bootstrap-runtime")
		record.PhaseIndex = len(record.CompletedPhases)
		record.ActivationState = operation.ActivationStateActiveLive
		record.GenerationCommitState = operation.GenerationCommitCandidate
		record.CandidateGenerationID = result.Record.GenerationID
		if record.BootstrapRequest != nil {
			record.BootstrapRequest.KubernetesBundleManifestDigest = plan.RuntimeInputs.SelectedKubernetesSysext.BundleManifestDigest
			record.BootstrapRequest.KubernetesSysextPayloadDigest = plan.RuntimeInputs.SelectedKubernetesSysext.SysextPayloadDigest
		}
		record.NextAction = "run bootstrap runtime readiness checks before kubeadm"
		record.UpdatedAt = updatedAt
		return record, nil
	})
	if err != nil {
		return operation.OperationRecord{}, err
	}
	return updated, nil
}

func (e *Executor) prepareKubernetesIdentity(record operation.OperationRecord) error {
	request := record.BootstrapRequest
	if request == nil || strings.TrimSpace(request.KubernetesIdentityFingerprint) == "" {
		return nil
	}
	path := kubernetesIdentityStagingPath(e.Store.Root, record.OperationID)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return e.verifyInstalledKubernetesIdentity(*request)
		}
		return fmt.Errorf("read staged Kubernetes identity: %w", err)
	}
	if digest := kubernetesidentity.Digest(data); digest != request.KubernetesIdentityDigest {
		return fmt.Errorf("staged Kubernetes identity digest %s does not match accepted digest %s", digest, request.KubernetesIdentityDigest)
	}
	bundle, err := kubernetesidentity.Parse(data)
	if err != nil {
		return fmt.Errorf("parse staged Kubernetes identity: %w", err)
	}
	info, err := kubernetesidentity.Validate(bundle, e.clock())
	if err != nil {
		return fmt.Errorf("validate staged Kubernetes identity: %w", err)
	}
	if info.ClusterName != request.KubernetesIdentityCluster || info.Fingerprint != request.KubernetesIdentityFingerprint {
		return fmt.Errorf("staged Kubernetes identity metadata does not match the accepted operation")
	}
	if err := kubernetesidentity.Install(runtimeRoot(e.Root), bundle); err != nil {
		return err
	}
	if err := kubernetesidentity.RemoveStaged(path); err != nil {
		return err
	}
	return nil
}

func (e *Executor) verifyInstalledKubernetesIdentity(request operation.BootstrapRequest) error {
	bundle, err := kubernetesidentity.Import(kubernetesidentity.ImportOptions{
		ClusterName: request.KubernetesIdentityCluster,
		CreatedAt:   e.clock(),
		PKIDir:      filepath.Join(runtimeRoot(e.Root), "etc/kubernetes/pki"),
	})
	if err != nil {
		return fmt.Errorf("staged Kubernetes identity is absent and installed shared PKI could not be verified: %w", err)
	}
	info, err := kubernetesidentity.Validate(bundle, e.clock())
	if err != nil {
		return fmt.Errorf("validate installed shared Kubernetes identity: %w", err)
	}
	if info.Fingerprint != request.KubernetesIdentityFingerprint {
		return fmt.Errorf("installed shared Kubernetes identity fingerprint %s does not match accepted fingerprint %s", info.Fingerprint, request.KubernetesIdentityFingerprint)
	}
	return nil
}

func (e *Executor) failRecord(operationID string, eventID string, eventType string, nextAction string, cause error) (operation.OperationRecord, error) {
	return e.failRecordPhase(operationID, eventID, eventType, "dispatch-failed", nextAction, cause)
}

func (e *Executor) failRecordPhase(operationID string, eventID string, eventType string, phase string, nextAction string, cause error) (operation.OperationRecord, error) {
	now := e.clock()
	cleanupErr := removeOperationKubernetesIdentity(e.Store, operationID)
	if cleanupErr != nil {
		cause = errors.Join(cause, cleanupErr)
		nextAction += "; remove the operation-scoped Kubernetes identity from node storage"
	}
	updated, updateErr := e.update(operationID, eventID, eventType, func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = phase
		next := nextAction + e.pendingBootstrapCandidate(record)
		if cleanupErr != nil {
			record.FailNeedsRepair(now, inventory.Redact(cause.Error()), next)
		} else {
			record.Fail(now, inventory.Redact(cause.Error()), next)
		}
		return record, nil
	})
	return updated, errors.Join(cleanupErr, updateErr)
}

// pendingBootstrapCandidate is what the next action of a bootstrap or join that
// failed before kubeadm adds about the candidate generation it leaves. After
// kubeadm the candidate is what a rerun completes, so it must not be removed.
func (e *Executor) pendingBootstrapCandidate(record operation.OperationRecord) string {
	if record.BootstrapRequest == nil || record.ExternalMutationStarted {
		return ""
	}
	id := cmp.Or(record.CandidateGenerationID, record.BootstrapRequest.CandidateGenerationID)
	if id == "" {
		return ""
	}
	if _, status, err := generation.ReadGeneration(e.Root, id); err != nil || status.CommitState != generation.CommitStateCandidate {
		return ""
	}
	return fmt.Sprintf(". Candidate generation %q is left pending, which refuses configuration apply and upgrades until it is removed; running the same command again is still possible. To remove it, %s", id, generation.CandidateRemovalSteps(e.Root, id, false))
}

func (e *Executor) gateBootstrapReadiness(ctx context.Context, record operation.OperationRecord, plan toolPlan) (operation.OperationRecord, error) {
	if ctx.Err() != nil {
		return operation.OperationRecord{}, ctx.Err()
	}
	if !requiresBootstrapRuntime(record) {
		return record, nil
	}
	startedAt := e.clock()
	if _, err := e.update(record.OperationID, "bootstrap-runtime-ready-start", "bootstrap-runtime-ready", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = "bootstrap-runtime-ready"
		record.NextAction = "run bootstrap runtime readiness checks before kubeadm"
		record.UpdatedAt = startedAt
		return record, nil
	}); err != nil {
		return operation.OperationRecord{}, err
	}
	result := e.runReadiness(ctx, bootstrapReadinessArgs(record, plan))
	completedAt := e.clock()
	if result.Err != nil || result.ExitStatus != 0 {
		var artifactErr error
		if len(result.Stdout) > 0 {
			if _, err := e.Store.AddDiagnosticArtifact(record.OperationID, "bootstrap-runtime-ready-stdout", []byte(inventory.Redact(string(result.Stdout))), completedAt); err != nil {
				artifactErr = errors.Join(artifactErr, err)
			}
		}
		if len(result.Stderr) > 0 {
			if _, err := e.Store.AddDiagnosticArtifact(record.OperationID, "bootstrap-runtime-ready-stderr", []byte(inventory.Redact(string(result.Stderr))), completedAt); err != nil {
				artifactErr = errors.Join(artifactErr, err)
			}
		}
		cause := fmt.Errorf("bootstrap runtime readiness gate failed: %s", toolFailure(result))
		updated, markErr := e.failRecordPhase(record.OperationID, "bootstrap-runtime-ready-failed", "bootstrap-runtime-ready", "bootstrap-runtime-ready", "bootstrap runtime readiness failed before kubeadm mutation", errors.Join(cause, artifactErr))
		return updated, errors.Join(cause, artifactErr, markErr)
	}
	updated, err := e.update(record.OperationID, "bootstrap-runtime-ready-complete", "bootstrap-runtime-ready", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = "bootstrap-runtime-ready"
		record.CompletePhase("bootstrap-runtime-ready")
		record.PhaseIndex = len(record.CompletedPhases)
		record.NextAction = "run kubeadm through katlc agent executor"
		record.UpdatedAt = completedAt
		return record, nil
	})
	if err != nil {
		return operation.OperationRecord{}, err
	}
	return updated, nil
}

func (e *Executor) finalizeSuccessfulOperation(ctx context.Context, operationID string) error {
	record, err := e.Store.Read(operationID)
	if err != nil {
		return err
	}
	if !requiresBootstrapGenerationCommit(record) {
		now := e.clock()
		_, err := e.update(operationID, "operation-complete", "operation-complete", func(record operation.OperationRecord) (operation.OperationRecord, error) {
			record.NextAction = "operation completed by katlc agent executor"
			record.Succeed(now)
			return record, nil
		})
		return err
	}
	startedAt := e.clock()
	if _, err := e.update(operationID, "post-kubeadm-health-start", "post-kubeadm-health", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = "post-kubeadm-health"
		record.PostKubeadmHealthState = operation.PostKubeadmHealthRunning
		record.NextAction = "validate local kubeadm health before committing generation"
		record.UpdatedAt = startedAt
		return record, nil
	}); err != nil {
		return err
	}
	healthCtx, cancel := context.WithTimeout(ctx, postKubeadmHealthTimeout)
	defer cancel()
	result := e.postHealthRunner()(healthCtx, postKubeadmHealthArgs(record), func(int) {})
	if errors.Is(healthCtx.Err(), context.DeadlineExceeded) && result.Err == nil {
		result.Err = healthCtx.Err()
		result.ExitStatus = -1
	}
	completedAt := e.clock()
	var artifactErr error
	if len(result.Stdout) > 0 {
		if _, err := e.Store.AddDiagnosticArtifact(operationID, "post-kubeadm-health-stdout", []byte(inventory.Redact(string(result.Stdout))), completedAt); err != nil {
			artifactErr = errors.Join(artifactErr, err)
		}
	}
	if len(result.Stderr) > 0 {
		if _, err := e.Store.AddDiagnosticArtifact(operationID, "post-kubeadm-health-stderr", []byte(inventory.Redact(string(result.Stderr))), completedAt); err != nil {
			artifactErr = errors.Join(artifactErr, err)
		}
	}
	evidence := postKubeadmEvidence(e.Root, record, result, completedAt)
	evidenceData, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		artifactErr = errors.Join(artifactErr, err)
	} else if _, err := e.Store.AddDiagnosticArtifact(operationID, "post-kubeadm-health-evidence", append(evidenceData, '\n'), completedAt); err != nil {
		artifactErr = errors.Join(artifactErr, err)
	}
	if result.Err != nil || result.ExitStatus != 0 {
		cause := fmt.Errorf("post-kubeadm health checks failed: %s", toolFailure(result))
		_, markErr := e.update(operationID, "post-kubeadm-health-failed", "post-kubeadm-health", func(record operation.OperationRecord) (operation.OperationRecord, error) {
			record.Phase = "post-kubeadm-health"
			record.PostKubeadmHealthState = operation.PostKubeadmHealthFailed
			record.FailNeedsRepair(completedAt, inventory.Redact(errors.Join(cause, artifactErr).Error()), "operator inspection required after kubeadm mutated Kubernetes state")
			return record, nil
		})
		return errors.Join(cause, artifactErr, markErr)
	}
	if artifactErr != nil {
		_, markErr := e.update(operationID, "post-kubeadm-health-bookkeeping-failed", "post-kubeadm-health", func(record operation.OperationRecord) (operation.OperationRecord, error) {
			record.Phase = "post-kubeadm-health"
			record.PostKubeadmHealthState = operation.PostKubeadmHealthPassed
			record.FailNeedsRepair(completedAt, inventory.Redact(artifactErr.Error()), "explicit repair required after post-kubeadm health evidence bookkeeping failure")
			return record, nil
		})
		return errors.Join(artifactErr, markErr)
	}
	record, err = e.Store.Read(operationID)
	if err != nil {
		return err
	}
	if err := e.promoteLiveGeneration(ctx, record, completedAt, "bootstrap runtime activated live and post-kubeadm health checks passed"); err != nil {
		_, markErr := e.update(operationID, "bootstrap-generation-commit-failed", "bootstrap-generation-commit", func(record operation.OperationRecord) (operation.OperationRecord, error) {
			record.Phase = "post-kubeadm-health"
			record.PostKubeadmHealthState = operation.PostKubeadmHealthPassed
			record.FailNeedsRepair(completedAt, inventory.Redact(errors.Join(err, artifactErr).Error()), "explicit repair required after generation commit bookkeeping failure")
			return record, nil
		})
		return errors.Join(err, artifactErr, markErr)
	}
	_, err = e.update(operationID, "operation-complete", "operation-complete", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = "record-operation-complete"
		record.CompletePhase("post-kubeadm-health")
		record.CompletePhase("record-operation-complete")
		record.PostKubeadmHealthState = operation.PostKubeadmHealthPassed
		record.ActivationState = operation.ActivationStateActiveLive
		record.NextAction = "bootstrap generation is active and is the persistent boot default"
		record.CompleteLiveGeneration(completedAt)
		return record, nil
	})
	return errors.Join(err, artifactErr)
}

// Both live configuration and Kubernetes transitions use the same durable
// promotion after their operation-specific activation checks have passed.
func (e *Executor) promoteLiveGeneration(ctx context.Context, record operation.OperationRecord, now time.Time, reason string) error {
	_, state, err := generation.ReadGeneration(e.Root, record.CandidateGenerationID)
	if err != nil {
		return err
	}
	if state.CommitState == generation.CommitStateCandidate {
		if _, _, _, err := e.writeCandidateLoaderEntry(ctx, record.CandidateGenerationID); err != nil {
			return err
		}
	}
	promotionID := record.OperationID
	if state.CommitState == generation.CommitStateCommitted && record.BootstrapRequest != nil && record.BootstrapRequest.ResumeOperationID != "" {
		// Continuation validation proves this committed candidate belongs to the
		// receipt chain. Keep its owner while replaying incomplete EFI writes.
		promotionID = state.CommittedByOperation
	}
	mover, err := e.bootMover()
	if err != nil {
		return err
	}
	return mover.PromoteLive(generation.LivePromotionRequest{
		GenerationID: record.CandidateGenerationID,
		OperationID:  promotionID,
		Reason:       reason,
		Now:          now,
	})
}

func (e *Executor) bootMover() (*generation.BootMover, error) {
	return configuredBootMover(e.BootMover)
}

func configuredBootMover(mover *generation.BootMover) (*generation.BootMover, error) {
	if mover == nil {
		return nil, fmt.Errorf("boot management is not configured")
	}
	return mover, nil
}

func (e *Executor) validateMutationBase(expected string) error {
	mover, err := e.bootMover()
	if err != nil {
		return err
	}
	return mover.ValidateMutationBase(expected)
}

func (s *Server) validateMutationBase(expected string) error {
	mover, err := configuredBootMover(s.BootMover)
	if err != nil {
		return err
	}
	return mover.ValidateMutationBase(expected)
}

func (e *Executor) commitTrialGeneration(ctx context.Context, record operation.OperationRecord, now time.Time, reason string) error {
	candidate := strings.TrimSpace(record.CandidateGenerationID)
	if candidate == "" {
		return fmt.Errorf("candidate generation id is required")
	}
	mover, err := e.bootMover()
	if err != nil {
		return err
	}
	if _, _, _, err := e.writeCandidateLoaderEntry(ctx, candidate); err != nil {
		return err
	}
	if _, err := mover.ArmTrial(generation.TrialRequest{OperationID: record.OperationID, GenerationID: candidate, Reason: reason, Now: now}); err != nil {
		return fmt.Errorf("arm boot health validation: %w", err)
	}
	return nil
}

func (e *Executor) writeCandidateLoaderEntry(ctx context.Context, candidate string) (generation.GenerationSpec, generation.GenerationStatus, string, error) {
	spec, status, err := generation.ReadGeneration(e.Root, candidate)
	if err != nil {
		return generation.GenerationSpec{}, generation.GenerationStatus{}, "", fmt.Errorf("read candidate generation: %w", err)
	}
	if status.CommitState != generation.CommitStateCandidate {
		return generation.GenerationSpec{}, generation.GenerationStatus{}, "", fmt.Errorf("candidate generation %s commitState is %s, want candidate", candidate, status.CommitState)
	}
	entry := strings.TrimSpace(spec.Boot.LoaderEntryPath)
	if entry == "" {
		return generation.GenerationSpec{}, generation.GenerationStatus{}, "", fmt.Errorf("candidate generation %s loader entry path is required", candidate)
	}
	machineID, err := runtimeMachineID(e.Root)
	if err != nil {
		return generation.GenerationSpec{}, generation.GenerationStatus{}, "", err
	}
	bootRoot := filepath.Join(runtimeRoot(e.Root), "efi")
	entryPath, err := generation.WriteEntry(bootRoot, generation.LoaderRequest{Record: generation.RecordFromSplit(spec, status), MachineID: machineID})
	if err != nil && errors.Is(err, syscall.EROFS) {
		if e.MountBootRoot == nil {
			return generation.GenerationSpec{}, generation.GenerationStatus{}, "", fmt.Errorf("write candidate loader entry: %w", err)
		}
		if mountErr := e.MountBootRoot(ctx, bootRoot); mountErr != nil {
			return generation.GenerationSpec{}, generation.GenerationStatus{}, "", fmt.Errorf("write candidate loader entry: %w; mount boot root: %v", err, mountErr)
		}
		entryPath, err = generation.WriteEntry(bootRoot, generation.LoaderRequest{Record: generation.RecordFromSplit(spec, status), MachineID: machineID})
	}
	if err != nil {
		return generation.GenerationSpec{}, generation.GenerationStatus{}, "", fmt.Errorf("write candidate loader entry: %w", err)
	}
	relativeEntry, err := bootRelativePath(bootRoot, entryPath)
	if err != nil {
		return generation.GenerationSpec{}, generation.GenerationStatus{}, "", err
	}
	if relativeEntry != entry {
		return generation.GenerationSpec{}, generation.GenerationStatus{}, "", fmt.Errorf("candidate loader entry %s does not match generation metadata %s", relativeEntry, entry)
	}
	return spec, status, entry, nil
}

func (e *Executor) operationStoreRoot() string {
	if strings.TrimSpace(e.Store.Root) != "" {
		return e.Store.Root
	}
	root := strings.TrimSpace(e.Root)
	if root == "" {
		root = "/"
	}
	return filepath.Join(root, "var/lib/katl/operations")
}

func (e *Executor) clock() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e *Executor) toolRunner() ToolRunner {
	if e.RunTool != nil {
		return e.RunTool
	}
	return runChildProcess
}

func (e *Executor) readinessRunner() ToolRunner {
	if e.RunReadiness != nil {
		return e.RunReadiness
	}
	return runReadinessCommand
}

func (e *Executor) postHealthRunner() ToolRunner {
	if e.RunPostHealth != nil {
		return e.RunPostHealth
	}
	return runPostKubeadmHealthCommand
}

func (e *Executor) endpointLifecycleRunner() ToolRunner {
	if e.RunEndpointLifecycle != nil {
		return e.RunEndpointLifecycle
	}
	return runChildProcess
}

func (e *Executor) poweroffRunner() ToolRunner {
	if e.RunPoweroff != nil {
		return e.RunPoweroff
	}
	return runChildProcess
}

func (e *Executor) localAPIAccessConfigurator() LocalAPIAccessConfigurator {
	if e.ConfigureLocalAPI != nil {
		return e.ConfigureLocalAPI
	}
	return configureLocalAPIAccess
}

func requiresBootstrapRuntime(record operation.OperationRecord) bool {
	if record.BootstrapRequest == nil {
		return false
	}
	switch record.OperationKind {
	case bootstrapplan.OperationKindInit, bootstrapplan.OperationKindJoinWorker, bootstrapplan.OperationKindJoinControlPlane:
		return true
	default:
		return false
	}
}

func requiresBootstrapGenerationCommit(record operation.OperationRecord) bool {
	if record.BootstrapRequest == nil {
		return false
	}
	switch record.OperationKind {
	case bootstrapplan.OperationKindInit, bootstrapplan.OperationKindJoinWorker, bootstrapplan.OperationKindJoinControlPlane:
		return true
	default:
		return false
	}
}

func postKubeadmHealthArgs(record operation.OperationRecord) []string {
	return []string{record.OperationKind}
}

func bootstrapReadinessArgs(record operation.OperationRecord, plan toolPlan) []string {
	return []string{record.CandidateGenerationID, kubeadmConfigPath(plan.Argv)}
}

// validateBootstrapInitPlan refuses an init record that predates the separate
// init config: its --config names the kubeadm input path, which no longer
// holds the rendered init config, so kubeadm would initialise the wrong
// cluster. Nothing has been prepared or run when it is refused.
func validateBootstrapInitPlan(record operation.OperationRecord, plan toolPlan) error {
	if record.BootstrapRequest == nil || record.OperationKind != bootstrapplan.OperationKindInit || record.BootstrapRequest.ExternalWorker {
		return nil
	}
	if got := kubeadmConfigPath(plan.Argv); got != kubeadmconfig.BootstrapInitConfigPath {
		return fmt.Errorf("bootstrap init plan reads kubeadm config %q instead of %s; resubmit the bootstrap so the node renders its init config", got, kubeadmconfig.BootstrapInitConfigPath)
	}
	return nil
}

func kubeadmConfigPath(argv []string) string {
	for i := 0; i < len(argv)-1; i++ {
		if argv[i] == "--config" {
			return argv[i+1]
		}
	}
	return ""
}

func runReadinessCommand(ctx context.Context, argv []string, started func(int)) ToolResult {
	candidate := ""
	configPath := ""
	if len(argv) > 0 {
		candidate = strings.TrimSpace(argv[0])
	}
	if len(argv) > 1 {
		configPath = strings.TrimSpace(argv[1])
	}
	commands := bootstrapReadinessCommands(candidate, configPath)
	var stdout, stderr bytes.Buffer
	for _, argv := range commands {
		result := runChildProcess(ctx, argv, started)
		stdout.Write(result.Stdout)
		stderr.Write(result.Stderr)
		if result.Err != nil || result.ExitStatus != 0 {
			result.Stdout = stdout.Bytes()
			result.Stderr = stderr.Bytes()
			return result
		}
	}
	return ToolResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitStatus: 0}
}

func bootstrapReadinessCommands(candidate, configPath string) [][]string {
	var commands [][]string
	// The payload is mounted, so readiness leaves the sysext merge alone.
	if candidate != "" {
		commands = append(
			commands,
			[]string{"/usr/lib/katl/runtime/katl-generation-activate", "--root=/", "--generation", candidate},
			[]string{"/usr/bin/katlc", "extensions", "mount", "--root=/", "--generation", candidate},
			[]string{"/usr/bin/systemd-confext", "refresh"},
			[]string{"/usr/lib/katl/runtime/katl-generation-activate", "--root=/", "--generation", candidate, "--observe-merge"},
		)
	} else {
		commands = append(
			commands,
			[]string{"/usr/bin/katlc", "extensions", "mount", "--root=/"},
			[]string{"/usr/bin/systemctl", "restart", "systemd-confext.service"},
		)
	}
	commands = append(
		commands,
		[]string{"/usr/bin/systemctl", "daemon-reload"},
		[]string{"/usr/bin/test", "-x", "/usr/bin/kubelet"},
		[]string{"/usr/bin/systemctl", "start", "etc-kubernetes.mount"},
		[]string{"/usr/bin/systemctl", "start", "containerd.service"},
		[]string{"/usr/bin/systemctl", "start", "katl-api-proxy.service"},
		[]string{"/usr/bin/systemctl", "start", "katl-state-projection-check.service"},
		[]string{"/usr/bin/systemctl", "start", "katl-kubeadm-ready.target"},
		[]string{"/usr/bin/systemctl", "is-active", "--quiet", "katl-kubeadm-ready.target"},
		[]string{"/usr/bin/systemctl", "is-active", "--quiet", "containerd.service"},
		[]string{"/usr/bin/test", "-x", "/usr/bin/kubeadm"},
		[]string{"/usr/bin/test", "-x", "/usr/bin/crictl"},
	)
	if configPath != "" {
		commands = append(commands, []string{"/usr/bin/test", "-s", configPath})
	}
	return commands
}

func runPostKubeadmHealthCommand(ctx context.Context, argv []string, started func(int)) ToolResult {
	commands := postKubeadmHealthCommands(argv...)
	if len(argv) > 0 && requiresLocalControlPlaneHealth(argv[0]) {
		node, err := kubernetesNodeName("/")
		if err != nil {
			return ToolResult{Err: err, ExitStatus: 1}
		}
		health, err := localControlPlaneHealthCommands("/", node, postKubeadmHealthTimeout)
		if err != nil {
			return ToolResult{Err: err, ExitStatus: 1}
		}
		commands = append(commands, health...)
	}
	retryKubectl := len(argv) > 0 && requiresLocalControlPlaneHealth(argv[0])
	var stdout, stderr bytes.Buffer
	for _, argv := range commands {
		result := runChildProcess(ctx, argv, started)
		for retryKubectl && len(argv) > 0 && argv[0] == "/usr/bin/kubectl" && (result.Err != nil || result.ExitStatus != 0) {
			select {
			case <-ctx.Done():
				result.Err = errors.Join(result.Err, ctx.Err())
			case <-time.After(time.Second):
				result = runChildProcess(ctx, argv, started)
				continue
			}
			break
		}
		stdout.Write(result.Stdout)
		stderr.Write(result.Stderr)
		if result.Err != nil || result.ExitStatus != 0 {
			result.Stdout = stdout.Bytes()
			result.Stderr = stderr.Bytes()
			return result
		}
	}
	return ToolResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitStatus: 0}
}

func requiresLocalControlPlaneHealth(kind string) bool {
	switch kind {
	case bootstrapplan.OperationKindInit,
		bootstrapplan.OperationKindJoinControlPlane:
		return true
	default:
		return false
	}
}

func postKubeadmHealthCommands(args ...string) [][]string {
	kind := ""
	if len(args) > 0 {
		kind = args[0]
	}
	if kind == bootstrapplan.OperationKindJoinWorker {
		return [][]string{
			{"/usr/bin/test", "-s", "/etc/kubernetes/kubelet.conf"},
			{"/usr/bin/test", "-s", "/var/lib/kubelet/config.yaml"},
			{"/usr/bin/test", "!", "-e", "/etc/kubernetes/admin.conf"},
			{"/usr/bin/test", "!", "-e", "/etc/kubernetes/manifests/kube-apiserver.yaml"},
			{"/usr/bin/systemctl", "is-active", "--quiet", "kubelet.service"},
		}
	}
	return [][]string{
		{"/usr/bin/test", "-s", "/etc/kubernetes/admin.conf"},
		{"/usr/bin/test", "-s", "/etc/kubernetes/manifests/kube-apiserver.yaml"},
		{"/usr/bin/test", "-s", "/etc/kubernetes/manifests/etcd.yaml"},
		{"/usr/bin/systemctl", "is-active", "--quiet", "kubelet.service"},
	}
}

func cleanupTemporaryJoinConfig(root string, record operation.OperationRecord) {
	if record.BootstrapRequest == nil {
		return
	}
	path := strings.TrimSpace(record.BootstrapRequest.TemporaryJoinConfigPath)
	if path == "" {
		return
	}
	if !strings.HasPrefix(path, "/run/katl/bootstrap-join/") || strings.Contains(path, "\x00") {
		return
	}
	root = strings.TrimSpace(root)
	if root == "" {
		root = "/"
	}
	target := filepath.Join(filepath.Clean(root), strings.TrimPrefix(path, "/"))
	_ = os.Remove(filepath.Join(filepath.Dir(target), "discovery.conf"))
	_ = os.Remove(target)
	_ = os.Remove(filepath.Dir(target))
}

func joinDiscoveryConfigPath(record operation.OperationRecord) string {
	if record.BootstrapRequest == nil {
		return ""
	}
	path := strings.TrimSpace(record.BootstrapRequest.TemporaryJoinConfigPath)
	if !strings.HasPrefix(path, "/run/katl/bootstrap-join/") || strings.Contains(path, "\x00") {
		return ""
	}
	return filepath.Join(filepath.Dir(path), "discovery.conf")
}

func expiredJoinMaterial(record operation.OperationRecord, now time.Time) string {
	if record.BootstrapRequest != nil && record.BootstrapRequest.ExternalWorker {
		// The external API authenticates and expires this opaque credential.
		return ""
	}
	if !bootstrapJoinOperation(record.OperationKind) || record.BootstrapRequest == nil {
		return ""
	}
	expiresAt := strings.TrimSpace(record.BootstrapRequest.JoinMaterialExpiresAt)
	if expiresAt == "" {
		return "join material expiry is not recorded"
	}
	parsed, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		return "join material expiry is invalid"
	}
	if !parsed.After(now.UTC()) {
		return "join material is expired"
	}
	return ""
}

func bootstrapOperation(kind string) bool {
	return kind == bootstrapplan.OperationKindInit || bootstrapJoinOperation(kind)
}

func bootstrapJoinOperation(kind string) bool {
	return kind == bootstrapplan.OperationKindJoinWorker || kind == bootstrapplan.OperationKindJoinControlPlane
}

// runtimeBootRootMounter mounts the ESP of the runtime beneath root, choosing
// how from that runtime's kernel command line.
func runtimeBootRootMounter(root string) BootRootMounter {
	return func(ctx context.Context, bootRoot string) error {
		options, err := kernelcmdline.ReadCurrent(root)
		if err != nil {
			return fmt.Errorf("read kernel command line: %w", err)
		}
		return bootRootMounter{installed: installedCommandLine(strings.Join(options, " ")), run: func(ctx context.Context, argv []string) ToolResult {
			return runChildProcess(ctx, argv, nil)
		}}.mount(ctx, bootRoot)
	}
}

// installedCommandLine reports whether the kernel booted an installed root
// slot, which selects its root by PARTUUID.
func installedCommandLine(cmdline string) bool {
	return strings.Contains(" "+cmdline, " root=PARTUUID=")
}

type bootRootMounter struct {
	installed bool
	run       func(context.Context, []string) ToolResult
}

func (m bootRootMounter) mount(ctx context.Context, bootRoot string) error {
	bootRoot = strings.TrimSpace(bootRoot)
	if bootRoot == "" {
		return fmt.Errorf("boot root is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if mounted, err := m.isMountpoint(ctx, bootRoot); err != nil {
		return err
	} else if mounted {
		return nil
	}
	// An installed node mounts its ESP only through the generated efi.mount,
	// which is bound to the disk holding the running root.
	if m.installed {
		if bootRoot != "/efi" {
			return fmt.Errorf("boot root %s is not the installed ESP mount /efi", bootRoot)
		}
		result := m.runBounded(ctx, []string{"/usr/bin/systemctl", "start", "efi.mount"})
		if result.Err == nil && result.ExitStatus == 0 {
			return nil
		}
		return fmt.Errorf("start efi.mount: %s; check systemctl status efi.mount katl-system-disk.service", toolFailure(result))
	}
	var errs []error
	for _, source := range runtimeBootRootSources() {
		result := m.runBounded(ctx, []string{"/usr/bin/mount", source, bootRoot})
		if result.Err == nil && result.ExitStatus == 0 {
			return nil
		}
		errs = append(errs, fmt.Errorf("mount %s on %s: %s", source, bootRoot, toolFailure(result)))
	}
	return errors.Join(errs...)
}

// runtimeBootRootSources are the ESP images of directly booted development
// runtimes, which have no installed system disk.
func runtimeBootRootSources() []string {
	return []string{
		"/dev/disk/by-label/KATLEFI",
		"/dev/disk/by-id/virtio-katl-efi",
		"/dev/disk/by-id/virtio-katl-efi-part1",
	}
}

func (m bootRootMounter) runBounded(ctx context.Context, argv []string) ToolResult {
	ctx, cancel := context.WithTimeout(ctx, bootRootMountTimeout)
	defer cancel()
	return m.run(ctx, argv)
}

func (m bootRootMounter) isMountpoint(ctx context.Context, bootRoot string) (bool, error) {
	result := m.runBounded(ctx, []string{"/usr/bin/mountpoint", "-q", bootRoot})
	if result.Err == nil && result.ExitStatus == 0 {
		return true, nil
	}
	if errors.Is(result.Err, os.ErrNotExist) {
		return false, nil
	}
	if result.ExitStatus == 1 || result.ExitStatus == 32 {
		return false, nil
	}
	return false, fmt.Errorf("check boot root mountpoint %s: %s", bootRoot, toolFailure(result))
}

// productionBootMover owns boot state for the running boot, or is nil when
// the running boot cannot be observed, which disables boot moves.
func productionBootMover(root string) *generation.BootMover {
	mover, err := generation.NewBootMover(runtimeRoot(root), generation.BootMoverOptions{})
	if err != nil {
		log.Printf("boot management is disabled: %v", err)
		return nil
	}
	return mover
}

func runChildProcess(ctx context.Context, argv []string, started func(int)) ToolResult {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return ToolResult{Err: err, ExitStatus: -1}
	}
	pid := cmd.Process.Pid
	if started != nil {
		started(pid)
	}
	err := cmd.Wait()
	status := 0
	if err != nil {
		status = -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			status = exitErr.ExitCode()
		}
	}
	return ToolResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitStatus: status, PID: pid, Err: err}
}

func liveAgentInvocation(invocation operation.InvocationRecord) bool {
	if invocation.PID <= 0 || invocation.CompletedAt != nil {
		return false
	}
	process, err := os.FindProcess(invocation.PID)
	if err != nil {
		return false
	}
	return process.Signal(syscall.Signal(0)) == nil
}

func removeOperationKubernetesIdentity(store operation.Store, operationID string) error {
	if err := kubernetesidentity.RemoveStaged(kubernetesIdentityStagingPath(store.Root, operationID)); err != nil {
		return fmt.Errorf("clean up staged Kubernetes identity: %w", err)
	}
	return nil
}

func currentBootID() string {
	id, _ := bootid.Read("/")
	return id
}

func executorPlan(record operation.OperationRecord) (toolPlan, error) {
	if record.ExecutorPlan == nil {
		return toolPlan{}, fmt.Errorf("operation executor plan is required")
	}
	plan := *record.ExecutorPlan
	plan.MutationScopes = slices.Clone(plan.MutationScopes)
	plan.Argv = slices.Clone(plan.Argv)
	return plan, validateToolPlan(plan)
}

func validateToolPlan(plan toolPlan) error {
	if strings.TrimSpace(plan.Phase) == "" {
		return fmt.Errorf("operation tool plan phase is required")
	}
	if len(plan.Argv) == 0 {
		return fmt.Errorf("operation tool plan argv is required")
	}
	if strings.TrimSpace(plan.Argv[0]) == "" {
		return fmt.Errorf("operation tool plan argv[0] is required")
	}
	return nil
}

func digestArgv(argv []string) string {
	data, _ := json.Marshal(argv)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func generatedMarkerID(phase string, argv []string) string {
	sum := sha256.Sum256([]byte(strings.Join(append([]string{phase}, argv...), "\x00")))
	return "pre-exec-" + cleanID(phase) + "-" + hex.EncodeToString(sum[:8])
}

func cleanID(value string) string {
	value = strings.Trim(strings.ToLower(value), " \t\n\r")
	value = strings.NewReplacer("_", "-", " ", "-").Replace(value)
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "phase"
	}
	return b.String()
}

func completeInvocation(invocations []operation.InvocationRecord, id string, completedAt time.Time, resultText string, result ToolResult) {
	for i := range invocations {
		if invocations[i].InvocationID == id {
			invocations[i].CompletedAt = &completedAt
			invocations[i].Result = resultText
			invocations[i].PID = result.PID
			invocations[i].ExitStatus = result.ExitStatus
			return
		}
	}
}

func exitResult(result ToolResult) string {
	return fmt.Sprintf("exit-%d", result.ExitStatus)
}

func toolFailure(result ToolResult) string {
	parts := []string{exitResult(result)}
	if len(result.Stderr) > 0 {
		parts = append(parts, strings.TrimSpace(string(result.Stderr)))
	}
	if result.Err != nil {
		parts = append(parts, result.Err.Error())
	}
	return strings.Join(parts, ": ")
}

func appendMissing(values []string, additions ...string) []string {
	seen := make(map[string]struct{}, len(values)+len(additions))
	for _, value := range values {
		seen[value] = struct{}{}
	}
	for _, addition := range additions {
		if strings.TrimSpace(addition) == "" {
			continue
		}
		if _, ok := seen[addition]; ok {
			continue
		}
		values = append(values, addition)
		seen[addition] = struct{}{}
	}
	return values
}

func redactArgv(argv []string) []string {
	out := make([]string, 0, len(argv))
	for i, arg := range argv {
		if i > 0 && argv[i-1] == redact.DiscoveryHashFlag {
			out = append(out, redact.DiscoveryHashMarker)
			continue
		}
		out = append(out, inventory.Redact(arg))
	}
	return out
}

type postHealthEvidence struct {
	CollectedAt        time.Time       `json:"collectedAt"`
	HealthExitStatus   int             `json:"healthExitStatus"`
	HealthStdoutBytes  int             `json:"healthStdoutBytes,omitempty"`
	HealthStdoutSHA256 string          `json:"healthStdoutSHA256,omitempty"`
	HealthStderrBytes  int             `json:"healthStderrBytes,omitempty"`
	HealthStderrSHA256 string          `json:"healthStderrSHA256,omitempty"`
	NodeIdentity       nodeEvidence    `json:"nodeIdentityEvidence"`
	Kubeadm            kubeadmEvidence `json:"kubeadmEvidence"`
	JoinMaterial       joinEvidence    `json:"joinMaterialEvidence,omitempty"`
	APIEvidence        []fileEvidence  `json:"apiEvidence,omitempty"`
	StaticPods         []fileEvidence  `json:"staticPodManifestEvidence,omitempty"`
	EtcdEvidence       []fileEvidence  `json:"etcdMemberEvidence,omitempty"`
	BootstrapMaterial  []fileEvidence  `json:"bootstrapMaterialEvidence,omitempty"`
}

type nodeEvidence struct {
	InventoryNodeName   string `json:"inventoryNodeName,omitempty"`
	SystemRole          string `json:"systemRole,omitempty"`
	CandidateGeneration string `json:"candidateGenerationID,omitempty"`
	ExpectedMachineID   string `json:"expectedMachineID,omitempty"`
}

type kubeadmEvidence struct {
	OperationKind      string `json:"operationKind"`
	Phase              string `json:"phase"`
	RequestDigest      string `json:"requestDigest,omitempty"`
	KubeadmInputDigest string `json:"kubeadmInputDigest,omitempty"`
	ArgvDigest         string `json:"argvDigest,omitempty"`
	ExitStatus         int    `json:"exitStatus"`
}

type joinEvidence struct {
	Present        bool   `json:"present,omitempty"`
	RefDigest      string `json:"refDigest,omitempty"`
	MaterialDigest string `json:"materialDigest,omitempty"`
	ExpiresAt      string `json:"expiresAt,omitempty"`
	ConfigPath     string `json:"configPath,omitempty"`
}

type fileEvidence struct {
	Path      string `json:"path"`
	Exists    bool   `json:"exists"`
	IsDir     bool   `json:"isDir,omitempty"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Error     string `json:"error,omitempty"`
}

func postKubeadmEvidence(root string, record operation.OperationRecord, result ToolResult, collectedAt time.Time) postHealthEvidence {
	var node nodeEvidence
	var join joinEvidence
	inputDigest := ""
	if record.BootstrapRequest != nil {
		node.InventoryNodeName = record.BootstrapRequest.InventoryNodeName
		node.SystemRole = record.BootstrapRequest.SystemRole
		node.CandidateGeneration = record.CandidateGenerationID
		if strings.TrimSpace(record.BootstrapRequest.JoinMaterialRef) != "" {
			join.Present = true
			join.RefDigest = digestEvidenceBytes([]byte(record.BootstrapRequest.JoinMaterialRef))
		}
		if strings.TrimSpace(record.BootstrapRequest.JoinMaterialDigest) != "" {
			join.Present = true
			join.MaterialDigest = record.BootstrapRequest.JoinMaterialDigest
		}
		join.ExpiresAt = strings.TrimSpace(record.BootstrapRequest.JoinMaterialExpiresAt)
		join.ConfigPath = strings.TrimSpace(record.BootstrapRequest.TemporaryJoinConfigPath)
		inputDigest = record.BootstrapRequest.KubeadmInputDigest
	}
	node.ExpectedMachineID = record.ExpectedMachineID
	argvDigest := ""
	if record.ExecutorPlan != nil {
		argvDigest = digestArgv(record.ExecutorPlan.Argv)
	}
	evidence := postHealthEvidence{
		CollectedAt:      collectedAt.UTC(),
		HealthExitStatus: result.ExitStatus,
		NodeIdentity:     node,
		Kubeadm: kubeadmEvidence{
			OperationKind:      record.OperationKind,
			Phase:              record.Phase,
			RequestDigest:      record.RequestDigest,
			KubeadmInputDigest: inputDigest,
			ArgvDigest:         argvDigest,
			ExitStatus:         result.ExitStatus,
		},
		JoinMaterial: join,
		APIEvidence: []fileEvidence{
			evidenceForPath(root, "/etc/kubernetes/admin.conf"),
		},
		StaticPods: []fileEvidence{
			evidenceForPath(root, "/etc/kubernetes/manifests/kube-apiserver.yaml"),
			evidenceForPath(root, "/etc/kubernetes/manifests/kube-controller-manager.yaml"),
			evidenceForPath(root, "/etc/kubernetes/manifests/kube-scheduler.yaml"),
			evidenceForPath(root, "/etc/kubernetes/manifests/etcd.yaml"),
		},
		EtcdEvidence: []fileEvidence{
			evidenceForPath(root, "/var/lib/etcd/member"),
		},
		BootstrapMaterial: []fileEvidence{
			evidenceForPath(root, "/etc/kubernetes/kubelet.conf"),
			evidenceForPath(root, "/etc/kubernetes/pki/ca.crt"),
			evidenceForPath(root, "/etc/kubernetes/admin.conf"),
		},
	}
	if len(result.Stdout) > 0 {
		evidence.HealthStdoutBytes = len(result.Stdout)
		evidence.HealthStdoutSHA256 = digestEvidenceBytes(result.Stdout)
	}
	if len(result.Stderr) > 0 {
		evidence.HealthStderrBytes = len(result.Stderr)
		evidence.HealthStderrSHA256 = digestEvidenceBytes(result.Stderr)
	}
	return evidence
}

func evidenceForPath(root string, runtimePath string) fileEvidence {
	path := filepath.ToSlash(filepath.Clean(runtimePath))
	evidence := fileEvidence{Path: path}
	hostPath := filepath.Join(runtimeRoot(root), strings.TrimPrefix(path, "/"))
	info, err := os.Stat(hostPath)
	if errors.Is(err, os.ErrNotExist) {
		return evidence
	}
	if err != nil {
		evidence.Error = inventory.Redact(err.Error())
		return evidence
	}
	evidence.Exists = true
	evidence.IsDir = info.IsDir()
	evidence.SizeBytes = info.Size()
	if info.Mode().IsRegular() {
		data, err := os.ReadFile(hostPath)
		if err != nil {
			evidence.Error = inventory.Redact(err.Error())
		} else {
			evidence.SHA256 = digestEvidenceBytes(data)
		}
	}
	return evidence
}

func digestEvidenceBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func runtimeMachineID(root string) (string, error) {
	for _, path := range []string{
		filepath.Join(runtimeRoot(root), "var/lib/katl/identity/machine-id"),
		filepath.Join(runtimeRoot(root), "etc/machine-id"),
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

func bootRelativePath(bootRoot string, entryPath string) (string, error) {
	rel, err := filepath.Rel(bootRoot, entryPath)
	if err != nil {
		return "", fmt.Errorf("make loader entry path boot-relative: %w", err)
	}
	if strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("loader entry %s is outside boot root %s", entryPath, bootRoot)
	}
	return filepath.ToSlash(rel), nil
}

func runtimeRoot(root string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return string(filepath.Separator)
	}
	return filepath.Clean(root)
}

// update applies one durable record transition through the store.
func (e *Executor) update(operationID, eventID, eventType string, mutate func(operation.OperationRecord) (operation.OperationRecord, error)) (operation.OperationRecord, error) {
	if e.updateRecord != nil {
		return e.updateRecord(operationID, eventID, eventType, mutate)
	}
	return e.Store.Update(operationID, eventID, eventType, mutate)
}
