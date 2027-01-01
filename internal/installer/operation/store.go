package operation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/persistedrecord"
	"github.com/katl-dev/katl/internal/retry"
)

const (
	APIVersion = "katl.dev/v1alpha1"

	RecordKind = "OperationRecord"
	EventKind  = "OperationJournalEvent"

	SchemaVersion = 1

	recordEnvelopeVersion = 1
	RecordTypeOperation   = "katl.operation.record"
	RecordTypeJournal     = "katl.operation.journal-event"

	ResultTimedOut          = "timed-out"
	ResultFailedRolledBack  = "failed-rolled-back"
	ResultFailedNeedsRepair = "failed-needs-repair"
	ResultSucceeded         = "succeeded"
	ResultFailed            = "failed"
	// ResultRefusedUnsupported ends a request Katl does not execute.
	ResultRefusedUnsupported = "execution-refused-unsupported"

	ActivationModeLive        = "live"
	ActivationModeNextBoot    = "next-boot"
	ActivationStatePending    = "pending"
	ActivationStateActivating = "activating"
	ActivationStateActiveLive = "active-live"
	ActivationStateFailed     = "failed"
	ActivationStateRolledBack = "rolled-back"
	GenerationCommitCandidate = "candidate"
	GenerationCommitCommitted = "committed"
	GenerationCommitAbandoned = "abandoned"
	PostKubeadmHealthNotRun   = "not-run"
	PostKubeadmHealthRunning  = "running"
	PostKubeadmHealthPassed   = "passed"
	PostKubeadmHealthFailed   = "failed"

	ResumeHostBookkeeping          = "finish-host-bookkeeping:record-operation-complete"
	HostBookkeepingCompletionPhase = "record-operation-complete"
	HostBookkeepingOperationKind   = "host-bookkeeping"
	HostBookkeepingGenerationScope = "host-generation"

	StaleTerminal     = "terminal"
	StalePreMutation  = "stale-pre-mutation"
	StaleHostOnly     = "stale-host-only"
	StalePostMutation = "stale-post-mutation"
	StaleAmbiguous    = "stale-ambiguous"
	StaleNotStale     = "not-stale"
)

type Store struct {
	Root string
}

type OperationRecord struct {
	APIVersion                  string                     `json:"apiVersion"`
	Kind                        string                     `json:"kind"`
	SchemaVersion               int                        `json:"schemaVersion"`
	OperationID                 string                     `json:"operationID"`
	OperationKind               string                     `json:"operationKind"`
	Scope                       string                     `json:"scope"`
	ParentOperationID           string                     `json:"parentOperationID,omitempty"`
	ClientRequestID             string                     `json:"clientRequestID,omitempty"`
	Actor                       string                     `json:"actor,omitempty"`
	ExpectedMachineID           string                     `json:"expectedMachineID,omitempty"`
	ExpectedCurrentGenerationID string                     `json:"expectedCurrentGenerationID,omitempty"`
	ExpectedClusterIntentDigest string                     `json:"expectedClusterIntentDigest,omitempty"`
	RequestDigest               string                     `json:"requestDigest"`
	RecordRevision              int                        `json:"recordRevision"`
	LatestJournalSeq            int                        `json:"latestJournalSeq"`
	PhasePlan                   []string                   `json:"phasePlan,omitempty"`
	PreviousGenerationID        string                     `json:"previousGenerationID,omitempty"`
	CandidateGenerationID       string                     `json:"candidateGenerationID,omitempty"`
	ConfigApplyPhase            string                     `json:"configApplyPhase,omitempty"`
	ChangedDomains              []string                   `json:"changedDomains,omitempty"`
	BootstrapRequest            *BootstrapRequest          `json:"bootstrapRequest,omitempty"`
	ConfigApplyRequest          *ConfigApplyRequest        `json:"configApplyRequest,omitempty"`
	KubeadmControlPlaneConfig   *KubeadmControlPlaneConfig `json:"kubeadmControlPlaneConfig,omitempty"`
	KubernetesSysextUpdate      *KubernetesSysextUpdate    `json:"kubernetesSysextUpdate,omitempty"`
	KubeadmUpgradeEvidence      *KubeadmUpgradeEvidence    `json:"kubeadmUpgradeEvidence,omitempty"`
	DestructiveResetRequest     *DestructiveReset          `json:"destructiveResetRequest,omitempty"`
	HostUpgradeRequest          *HostUpgrade               `json:"hostUpgradeRequest,omitempty"`
	EtcdMemberRemoveRequest     *EtcdMemberRemove          `json:"etcdMemberRemoveRequest,omitempty"`
	ActivationMode              string                     `json:"activationMode,omitempty"`
	ActivationState             string                     `json:"activationState,omitempty"`
	GenerationCommitState       string                     `json:"generationCommitState,omitempty"`
	PostKubeadmHealthState      string                     `json:"postKubeadmHealthState,omitempty"`
	BootHealthPending           bool                       `json:"bootHealthPending,omitempty"`
	Phase                       string                     `json:"phase,omitempty"`
	PhaseIndex                  int                        `json:"phaseIndex"`
	CompletedPhases             []string                   `json:"completedPhases,omitempty"`
	Terminal                    bool                       `json:"terminal"`
	ResourceLocks               []string                   `json:"resourceLocks,omitempty"`
	ExecutorPlan                *ExecutorPlan              `json:"executorPlan,omitempty"`
	Invocations                 []InvocationRecord         `json:"invocations,omitempty"`
	ExternalMutationStarted     bool                       `json:"externalMutationStarted"`
	PreExecMutationMarkers      []PreExecMutationMarker    `json:"preExecMutationMarkers,omitempty"`
	MutationScopes              []string                   `json:"mutationScopes,omitempty"`
	MutatingToolRan             bool                       `json:"mutatingToolRan"`
	MutatingToolInvocations     []string                   `json:"mutatingToolInvocations,omitempty"`
	DiagnosticArtifacts         []DiagnosticArtifact       `json:"diagnosticArtifacts,omitempty"`
	HostRollback                string                     `json:"hostRollback,omitempty"`
	PostMutationRollbackAllowed bool                       `json:"postMutationRollbackAllowed"`
	RecoveryRequired            bool                       `json:"recoveryRequired"`
	RetryHint                   string                     `json:"retryHint,omitempty"`
	Interruption                string                     `json:"interruption,omitempty"`
	Resume                      string                     `json:"resume,omitempty"`
	NextAction                  string                     `json:"nextAction,omitempty"`
	Result                      string                     `json:"result,omitempty"`
	CreatedAt                   time.Time                  `json:"createdAt"`
	UpdatedAt                   time.Time                  `json:"updatedAt"`
	CompletedAt                 *time.Time                 `json:"completedAt,omitempty"`
	FailureReason               string                     `json:"failureReason,omitempty"`
}

type ExecutorPlan struct {
	Phase          string   `json:"phase"`
	MarkerID       string   `json:"markerID,omitempty"`
	Timeout        string   `json:"timeout,omitempty"`
	MutationScopes []string `json:"mutationScopes,omitempty"`
	Argv           []string `json:"argv"`
}

type BootstrapRequest struct {
	ExternalWorker                 bool   `json:"externalWorker,omitempty"`
	ResumeOperationID              string `json:"resumeOperationID,omitempty"`
	InventoryNodeName              string `json:"inventoryNodeName"`
	SystemRole                     string `json:"systemRole"`
	KubernetesPayloadVersion       string `json:"kubernetesPayloadVersion"`
	KubernetesBundleSource         string `json:"kubernetesBundleSource,omitempty"`
	KubernetesBundleRef            string `json:"kubernetesBundleRef,omitempty"`
	KubernetesBundleManifestDigest string `json:"kubernetesBundleManifestDigest,omitempty"`
	KubernetesSysextPayloadDigest  string `json:"kubernetesSysextPayloadDigest,omitempty"`
	BootstrapProfileRef            string `json:"bootstrapProfileRef"`
	ControlPlaneEndpoint           string `json:"controlPlaneEndpoint,omitempty"`
	StableEndpoint                 string `json:"stableEndpoint,omitempty"`
	CandidateGenerationID          string `json:"candidateGenerationID,omitempty"`
	KubeadmInputDigest             string `json:"kubeadmInputDigest,omitempty"`
	JoinMaterialRef                string `json:"joinMaterialRef,omitempty"`
	JoinMaterialDigest             string `json:"joinMaterialDigest,omitempty"`
	PreviousJoinMaterialDigest     string `json:"previousJoinMaterialDigest,omitempty"`
	JoinMaterialExpiresAt          string `json:"joinMaterialExpiresAt,omitempty"`
	TemporaryJoinConfigPath        string `json:"temporaryJoinConfigPath,omitempty"`
	ExistingClusterJoin            bool   `json:"existingClusterJoin,omitempty"`
	KubernetesIdentityCluster      string `json:"kubernetesIdentityCluster,omitempty"`
	KubernetesIdentityFingerprint  string `json:"kubernetesIdentityFingerprint,omitempty"`
	KubernetesIdentityDigest       string `json:"kubernetesIdentityDigest,omitempty"`
	APIProxyConfig                 string `json:"apiProxyConfig,omitempty"`
}

type ConfigApplyRequest struct {
	ApplyMode                          string   `json:"applyMode"`
	NodeName                           string   `json:"nodeName,omitempty"`
	CandidateGenerationID              string   `json:"candidateGenerationID,omitempty"`
	ConfigYAML                         string   `json:"configYAML,omitempty"`
	ConfigYAMLPath                     string   `json:"configYAMLPath,omitempty"`
	ConfigYAMLSHA256                   string   `json:"configYAMLSHA256,omitempty"`
	DestructiveStorageAcknowledgements []string `json:"destructiveStorageAcknowledgements,omitempty"`
	VolumeRebinds                      []string `json:"volumeRebinds,omitempty"`
	// ManagementAddress is the node-local address of the management session
	// that submitted the request. Live network changes must keep it.
	ManagementAddress string `json:"managementAddress,omitempty"`
}

type KubeadmControlPlaneConfig struct {
	ExternalWorker            bool              `json:"externalWorker,omitempty"`
	Component                 string            `json:"component"`
	RolloutID                 string            `json:"rolloutID"`
	NodePosition              uint32            `json:"nodePosition"`
	NodeCount                 uint32            `json:"nodeCount"`
	CoordinatorNode           string            `json:"coordinatorNode"`
	NodeName                  string            `json:"nodeName"`
	CoordinatorUpload         bool              `json:"coordinatorUpload"`
	NodeLocalKubelet          bool              `json:"nodeLocalKubelet,omitempty"`
	DesiredGenerationID       string            `json:"desiredGenerationID"`
	ConfigName                string            `json:"configName"`
	ConfigPath                string            `json:"configPath"`
	DesiredConfigSHA256       string            `json:"desiredConfigSHA256"`
	ExpectedLiveConfigSHA256  string            `json:"expectedLiveConfigSHA256"`
	KubernetesPayloadVersion  string            `json:"kubernetesPayloadVersion"`
	KubernetesPayloadSHA256   string            `json:"kubernetesPayloadSHA256"`
	SupportedFieldDelta       []string          `json:"supportedFieldDelta"`
	SnapshotRef               string            `json:"snapshotRef"`
	SnapshotDigest            string            `json:"snapshotDigest"`
	SnapshotRevision          string            `json:"snapshotRevision"`
	CapturedMemberListDigest  string            `json:"capturedMemberListDigest"`
	SourceEtcdVersion         string            `json:"sourceEtcdVersion"`
	SnapshotCreatedAt         string            `json:"snapshotCreatedAt"`
	SnapshotStorageLocation   string            `json:"snapshotStorageLocation"`
	SnapshotOperatorIdentity  string            `json:"snapshotOperatorIdentity"`
	ConfigUploadRan           bool              `json:"configUploadRan"`
	BeforeManifestSHA256      map[string]string `json:"beforeManifestSHA256,omitempty"`
	AfterManifestSHA256       map[string]string `json:"afterManifestSHA256,omitempty"`
	BeforeKubeletConfigSHA256 string            `json:"beforeKubeletConfigSHA256,omitempty"`
	AfterKubeletConfigSHA256  string            `json:"afterKubeletConfigSHA256,omitempty"`
	ReadinessRequirement      string            `json:"readinessRequirement,omitempty"`
	OriginalNodeUnschedulable bool              `json:"originalNodeUnschedulable"`
}

type KubernetesSysextUpdate struct {
	ExternalWorker           bool   `json:"externalWorker,omitempty"`
	APIServerVersion         string `json:"apiServerVersion,omitempty"`
	PreparedOperationID      string `json:"preparedOperationID,omitempty"`
	PreviewOnly              bool   `json:"previewOnly,omitempty"`
	TargetPayloadVersion     string `json:"targetPayloadVersion"`
	TargetSysextPath         string `json:"targetSysextPath"`
	TargetSysextSHA256       string `json:"targetSysextSHA256"`
	TargetSysextSize         uint64 `json:"targetSysextSizeBytes,omitempty"`
	TargetActivationPath     string `json:"targetActivationPath,omitempty"`
	CandidateGenerationID    string `json:"candidateGenerationID,omitempty"`
	UpgradeRole              string `json:"upgradeRole,omitempty"`
	SourcePayloadVersion     string `json:"sourcePayloadVersion,omitempty"`
	SnapshotRef              string `json:"snapshotRef,omitempty"`
	SnapshotDigest           string `json:"snapshotDigest,omitempty"`
	SnapshotRevision         string `json:"snapshotRevision,omitempty"`
	SnapshotCreatedAt        string `json:"snapshotCreatedAt,omitempty"`
	CapturedMemberListDigest string `json:"capturedMemberListDigest,omitempty"`
	SourceEtcdVersion        string `json:"sourceEtcdVersion,omitempty"`
	SnapshotStorageLocation  string `json:"snapshotStorageLocation,omitempty"`
	SnapshotOperatorIdentity string `json:"snapshotOperatorIdentity,omitempty"`
	KubernetesBundleSource   string `json:"kubernetesBundleSource,omitempty"`
	KubernetesBundleRef      string `json:"kubernetesBundleRef,omitempty"`
	BundleManifestDigest     string `json:"bundleManifestDigest,omitempty"`
}

type KubeadmUpgradeEvidence struct {
	Etcd                            *EtcdUpgradeEvidence `json:"etcd,omitempty"`
	TargetKubeadmAccessMode         string               `json:"targetKubeadmAccessMode"`
	TargetKubeadmArtifactPath       string               `json:"targetKubeadmArtifactPath,omitempty"`
	TargetKubeadmArtifactDigest     string               `json:"targetKubeadmArtifactDigest,omitempty"`
	TargetKubeadmObservedVersion    string               `json:"targetKubeadmObservedVersion,omitempty"`
	KubeletActivationGate           string               `json:"kubeletActivationGate"`
	KubeletGateState                string               `json:"kubeletGateState"`
	KubeletGateTokenPath            string               `json:"kubeletGateTokenPath,omitempty"`
	KubeletGateEnforcementUnit      string               `json:"kubeletGateEnforcementUnit,omitempty"`
	SourceKubeletPolicy             string               `json:"sourceKubeletPolicy"`
	GlobalTargetActiveBeforeKubeadm bool                 `json:"globalTargetSysextActiveBeforeKubeadmMutation"`
	AlternateAPIEndpoint            string               `json:"alternateAPIEndpoint,omitempty"`
}

type EtcdUpgradeEvidence struct {
	SourceImage  string           `json:"sourceImage"`
	TargetImage  string           `json:"targetImage"`
	ImageChanges bool             `json:"imageChanges"`
	Snapshot     *EtcdSnapshot    `json:"snapshot,omitempty"`
	Before       *EtcdObservation `json:"before,omitempty"`
	PreRestart   *EtcdObservation `json:"preRestart,omitempty"`
	After        *EtcdObservation `json:"after,omitempty"`
	Failure      string           `json:"failure,omitempty"`
	// RetainedSnapshots lists the pre-upgrade snapshots and then the kubeadm
	// etcd backups left on the node after a successful upgrade pruned older
	// ones, each group newest first. A backup kept for another reason than its
	// age carries that reason after its path.
	RetainedSnapshots []string `json:"retainedSnapshots,omitempty"`
}

type EtcdSnapshot struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	Revision  uint64 `json:"revision"`
	Hash      uint64 `json:"hash"`
	TotalKeys uint64 `json:"totalKeys"`
	CreatedAt string `json:"createdAt"`
}

type EtcdObservation struct {
	LocalImage       string                  `json:"localImage"`
	LocalContainerID string                  `json:"localContainerID"`
	ObservedAt       string                  `json:"observedAt"`
	ClusterID        string                  `json:"clusterID"`
	LocalMemberID    string                  `json:"localMemberID"`
	LeaderID         string                  `json:"leaderID"`
	BarrierIndex     uint64                  `json:"barrierIndex"`
	Members          []EtcdMemberObservation `json:"members"`
}

type EtcdMemberObservation struct {
	DowngradeEnabled bool     `json:"downgradeEnabled"`
	DowngradeTarget  string   `json:"downgradeTarget,omitempty"`
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Endpoint         string   `json:"endpoint"`
	PeerURLs         []string `json:"peerURLs"`
	Learner          bool     `json:"learner"`
	Healthy          bool     `json:"healthy"`
	Version          string   `json:"version"`
	ClusterVersion   string   `json:"clusterVersion"`
	StorageVersion   string   `json:"storageVersion"`
	RaftTerm         uint64   `json:"raftTerm"`
	AppliedIndex     uint64   `json:"appliedIndex"`
	Revision         int64    `json:"revision"`
	Error            string   `json:"error,omitempty"`
}

type DestructiveReset struct {
	InventoryNodeName      string   `json:"inventoryNodeName"`
	ResetScope             string   `json:"resetScope"`
	TargetGenerationID     string   `json:"targetGenerationID,omitempty"`
	DiscardClusterIdentity bool     `json:"discardClusterIdentity"`
	WipeSurfaces           []string `json:"wipeSurfaces,omitempty"`
}

type HostUpgrade struct {
	ConfigYAML            string `json:"configYAML,omitempty"`
	ImageURL              string `json:"imageURL,omitempty"`
	ImageLocalRef         string `json:"imageLocalRef,omitempty"`
	ImageSHA256           string `json:"imageSHA256"`
	ImageSizeBytes        uint64 `json:"imageSizeBytes,omitempty"`
	CandidateGenerationID string `json:"candidateGenerationID"`
}

type EtcdMemberRemove struct {
	TargetNodeName      string `json:"targetNodeName"`
	TargetMemberID      string `json:"targetMemberID"`
	TargetPeerURL       string `json:"targetPeerURL"`
	ExpectedClusterID   string `json:"expectedClusterID"`
	ExpectedMemberCount uint32 `json:"expectedMemberCount"`
}

type InvocationRecord struct {
	InvocationID        string     `json:"invocationID"`
	SystemdInvocationID string     `json:"systemdInvocationID,omitempty"`
	UnitName            string     `json:"unitName,omitempty"`
	BootID              string     `json:"bootID,omitempty"`
	AgentStartID        string     `json:"agentStartID,omitempty"`
	ExecutorAttemptID   string     `json:"executorAttemptID,omitempty"`
	ChildProcess        []string   `json:"childProcess,omitempty"`
	PID                 int        `json:"pid,omitempty"`
	ExitStatus          int        `json:"exitStatus,omitempty"`
	StartedAt           time.Time  `json:"startedAt"`
	CompletedAt         *time.Time `json:"completedAt,omitempty"`
	Result              string     `json:"result,omitempty"`
}

type PreExecMutationMarker struct {
	MarkerID               string    `json:"markerID"`
	InvocationID           string    `json:"invocationID,omitempty"`
	Phase                  string    `json:"phase"`
	Tool                   string    `json:"tool"`
	ArgvDigest             string    `json:"argvDigest"`
	ExpectedMutationScopes []string  `json:"expectedMutationScopes,omitempty"`
	MarkedAt               time.Time `json:"markedAt"`
}

type DiagnosticArtifact struct {
	ArtifactID string    `json:"artifactID"`
	Path       string    `json:"path"`
	SHA256     string    `json:"sha256"`
	Redacted   bool      `json:"redacted"`
	CreatedAt  time.Time `json:"createdAt"`
}

type JournalEvent struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Sequence   int             `json:"sequence"`
	EventID    string          `json:"eventID"`
	EventType  string          `json:"eventType"`
	Record     OperationRecord `json:"record"`
	CreatedAt  time.Time       `json:"createdAt"`
}

type Snapshot struct {
	APIVersion    string          `json:"apiVersion"`
	Kind          string          `json:"kind"`
	OperationID   string          `json:"operationID"`
	LatestSeq     int             `json:"latestJournalSeq"`
	JournalDigest string          `json:"journalDigest"`
	Record        OperationRecord `json:"record"`
	UpdatedAt     time.Time       `json:"updatedAt"`
}

type ReconcileReport struct {
	APIVersion string                `json:"apiVersion"`
	Kind       string                `json:"kind"`
	Boot       bool                  `json:"boot"`
	Operations []ReconciledOperation `json:"operations,omitempty"`
	// Obstructed are the operations skipped because their journal cannot be
	// read. Reconciliation never appends to them.
	Obstructed []*JournalError `json:"-"`
	// Failed are the operations that could not be reconciled. They are left as
	// they were, so they keep their resource locks.
	Failed    []ReconcileFailure `json:"-"`
	UpdatedAt time.Time          `json:"updatedAt"`
}

type ReconcileFailure struct {
	OperationID string
	Err         error
}

type ReconciledOperation struct {
	OperationID      string `json:"operationID"`
	OperationKind    string `json:"operationKind"`
	Scope            string `json:"scope"`
	StaleClass       string `json:"staleClass"`
	RecoveryRequired bool   `json:"recoveryRequired"`
	NextAction       string `json:"nextAction,omitempty"`
	Result           string `json:"result,omitempty"`
}

type LiveInvocationFunc func(InvocationRecord) bool

func NewStore(root string) (Store, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return Store{}, fmt.Errorf("operation store root is required")
	}
	return Store{Root: root}, nil
}

func (s Store) Create(record OperationRecord, eventID string, now time.Time) (OperationRecord, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	record = normalizeNewRecord(record, now)
	record.RecordRevision = 1
	record.LatestJournalSeq = 1
	if err := ValidateRecord(record); err != nil {
		return OperationRecord{}, err
	}
	if err := validateOutcome(record); err != nil {
		return OperationRecord{}, err
	}
	dir, err := s.operationDir(record.OperationID)
	if err != nil {
		return OperationRecord{}, err
	}
	return withOperationLock(dir, true, func() (OperationRecord, error) {
		if hasExistingJournal(filepath.Join(dir, "journal")) {
			return OperationRecord{}, fmt.Errorf("operation %q already has a journal", record.OperationID)
		}
		if _, err := os.Stat(filepath.Join(dir, "record.json")); err == nil {
			return OperationRecord{}, fmt.Errorf("operation %q already exists", record.OperationID)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return OperationRecord{}, err
		}
		event := JournalEvent{
			APIVersion: APIVersion,
			Kind:       EventKind,
			Sequence:   1,
			EventID:    cleanEventID(eventID, "accepted"),
			EventType:  "accepted",
			Record:     record,
			CreatedAt:  now.UTC(),
		}
		if !record.Terminal {
			if err := writeFileAtomic(filepath.Join(dir, unstartedMarker), nil, 0o600); err != nil {
				return OperationRecord{}, fmt.Errorf("mark operation %q unstarted: %w", record.OperationID, err)
			}
		}
		if err := s.publish(dir, nil, event); err != nil {
			return OperationRecord{}, err
		}
		return record, nil
	})
}

// unstartedMarker is present from acceptance until the executor begins. It is
// a file of its own because released agents refuse a record with a new field.
// A record without it, as released agents wrote them, counts as begun.
const unstartedMarker = "unstarted"

// Begin records, durably, that the executor of an operation is about to run.
// It must be called before the executor changes anything.
func (s Store) Begin(operationID string) error {
	dir, err := s.operationDir(operationID)
	if err != nil {
		return err
	}
	if err := persistedrecord.RemoveFile(filepath.Join(dir, unstartedMarker)); err != nil {
		return fmt.Errorf("record the start of operation %q: %w", operationID, err)
	}
	return nil
}

// Unstarted reports whether the executor of an operation never began.
func (s Store) Unstarted(operationID string) bool {
	dir, err := s.operationDir(operationID)
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, unstartedMarker))
	return err == nil
}

func (s Store) OperationIDs() ([]string, error) {
	entries, err := os.ReadDir(filepath.Clean(s.Root))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read operation store: %w", err)
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id, err := cleanSegment("operation id", entry.Name())
		if err != nil {
			return nil, fmt.Errorf("invalid operation directory %q: %w", entry.Name(), err)
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func (s Store) ReconcileBoot(now time.Time, bootID string, live LiveInvocationFunc, deferred ...string) (ReconcileReport, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	bootID = strings.TrimSpace(bootID)
	ids, err := s.OperationIDs()
	if err != nil {
		return ReconcileReport{}, err
	}
	report := ReconcileReport{
		APIVersion: APIVersion,
		Kind:       "OperationReconcileReport",
		Boot:       true,
		UpdatedAt:  now.UTC(),
	}
	for _, id := range ids {
		if slices.Contains(deferred, id) {
			continue
		}
		reconciled, err := s.reconcileOperation(id, now, bootID, live)
		var obstruction *JournalError
		if errors.As(err, &obstruction) {
			report.Obstructed = append(report.Obstructed, obstruction)
			continue
		}
		if err != nil {
			report.Failed = append(report.Failed, ReconcileFailure{OperationID: id, Err: fmt.Errorf("reconcile operation: %w", err)})
			continue
		}
		report.Operations = append(report.Operations, reconciled)
	}
	return report, nil
}

// reconcileOperation classifies the journal head it then updates: both happen
// under the operation lock, so a writer that finishes the operation first is
// seen, never overwritten by a stale classification. A terminal record never
// changes again, so it needs no lock.
func (s Store) reconcileOperation(id string, now time.Time, bootID string, live LiveInvocationFunc) (ReconciledOperation, error) {
	dir, err := s.operationDir(id)
	if err != nil {
		return ReconciledOperation{}, err
	}
	// Boot reconciliation is the one reader that repairs a missing or stale
	// snapshot, from the verified journal under the operation lock.
	record, err := withOperationLock(dir, false, func() (OperationRecord, error) {
		events, err := readJournal(dir)
		if err != nil {
			return OperationRecord{}, err
		}
		if _, err := readSnapshot(filepath.Join(dir, "record.json"), events); err != nil {
			if err := s.writeSnapshot(dir, events); err != nil {
				return OperationRecord{}, err
			}
		}
		return events[len(events)-1].Record, nil
	})
	if err != nil {
		return ReconciledOperation{}, err
	}
	class := StaleNotStale
	if !record.Terminal {
		record, err = withOperationLock(dir, false, func() (OperationRecord, error) {
			head, err := s.readHead(dir)
			if err != nil {
				return OperationRecord{}, err
			}
			class = ClassifyStale(head)
			if class == StaleTerminal || hasLiveInvocation(head, bootID, live) {
				class = StaleNotStale
				return head, nil
			}
			return s.appendLocked(dir, head, "boot-reconcile-"+class, "boot-reconcile", func(next OperationRecord) (OperationRecord, error) {
				return reconcileStaleRecord(next, class, now), nil
			})
		})
		if err != nil {
			return ReconciledOperation{}, err
		}
	}
	return ReconciledOperation{
		OperationID:      record.OperationID,
		OperationKind:    record.OperationKind,
		Scope:            record.Scope,
		StaleClass:       class,
		RecoveryRequired: record.RecoveryRequired,
		NextAction:       record.NextAction,
		Result:           record.Result,
	}, nil
}

func reconcileStaleRecord(next OperationRecord, class string, now time.Time) OperationRecord {
	next.Interruption = class
	next.UpdatedAt = now.UTC()
	switch class {
	case StalePostMutation, StaleAmbiguous:
		next.RecoveryRequired = true
		next.Result = ResultFailedNeedsRepair
		next.NextAction = "explicit repair or retry required"
	case StaleHostOnly:
		if canCompleteHostBookkeeping(next) {
			completedAt := now.UTC()
			next.Terminal = true
			next.CompletedAt = &completedAt
			next.Result = ResultSucceeded
			next.NextAction = "idempotent host bookkeeping finalizer completed"
		} else {
			next.NextAction = "classified host-only; no automatic resume marker present"
		}
	case StalePreMutation:
		next.NextAction = "resubmit operation request"
	default:
		next.RecoveryRequired = true
		next.Result = ResultFailedNeedsRepair
		next.NextAction = "manual inspection required"
	}
	return next
}

func (s Store) Update(operationID string, eventID string, eventType string, mutate func(OperationRecord) (OperationRecord, error)) (OperationRecord, error) {
	dir, err := s.operationDir(operationID)
	if err != nil {
		return OperationRecord{}, err
	}
	return withOperationLock(dir, false, func() (OperationRecord, error) {
		current, err := s.readHead(dir)
		if err != nil {
			return OperationRecord{}, err
		}
		return s.appendLocked(dir, current, eventID, eventType, mutate)
	})
}

// appendLocked appends the event that mutate derives from head, the verified
// head of a complete journal read under the operation lock the caller holds.
// Because the chain is complete, the next sequence is unoccupied.
func (s Store) appendLocked(dir string, head OperationRecord, eventID string, eventType string, mutate func(OperationRecord) (OperationRecord, error)) (OperationRecord, error) {
	previous := cloneRecord(head)
	next, err := mutate(cloneRecord(head))
	if err != nil {
		return OperationRecord{}, err
	}
	if err := ValidateTransition(previous, next); err != nil {
		return OperationRecord{}, err
	}
	next.RecordRevision = previous.RecordRevision + 1
	next.LatestJournalSeq = previous.LatestJournalSeq + 1
	if next.UpdatedAt.IsZero() || !next.UpdatedAt.After(previous.UpdatedAt) {
		next.UpdatedAt = time.Now().UTC()
	}
	if err := ValidateRecord(next); err != nil {
		return OperationRecord{}, err
	}
	event := JournalEvent{
		APIVersion: APIVersion,
		Kind:       EventKind,
		Sequence:   next.LatestJournalSeq,
		EventID:    cleanEventID(eventID, eventType),
		EventType:  strings.TrimSpace(eventType),
		Record:     next,
		CreatedAt:  next.UpdatedAt.UTC(),
	}
	if err := s.publish(dir, &previous, event); err != nil {
		return OperationRecord{}, err
	}
	return next, nil
}

func (s Store) AddPreExecMutationMarker(operationID string, marker PreExecMutationMarker) (OperationRecord, error) {
	return s.Update(operationID, marker.MarkerID, "pre-exec-mutation", func(record OperationRecord) (OperationRecord, error) {
		if strings.TrimSpace(marker.MarkerID) == "" {
			return OperationRecord{}, fmt.Errorf("mutation marker id is required")
		}
		if strings.TrimSpace(marker.Phase) == "" {
			marker.Phase = record.Phase
		}
		if strings.TrimSpace(marker.Tool) == "" {
			return OperationRecord{}, fmt.Errorf("mutation marker tool is required")
		}
		if strings.TrimSpace(marker.ArgvDigest) == "" {
			return OperationRecord{}, fmt.Errorf("mutation marker argv digest is required")
		}
		if marker.MarkedAt.IsZero() {
			marker.MarkedAt = time.Now().UTC()
		}
		record.ExternalMutationStarted = true
		record.PreExecMutationMarkers = append(record.PreExecMutationMarkers, marker)
		record.MutationScopes = appendMissingStrings(record.MutationScopes, marker.ExpectedMutationScopes...)
		return record, nil
	})
}

func (s Store) AddDiagnosticArtifact(operationID string, artifactID string, content []byte, now time.Time) (OperationRecord, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if strings.TrimSpace(artifactID) == "" {
		return OperationRecord{}, fmt.Errorf("diagnostic artifact id is required")
	}
	var err error
	artifactID, err = cleanSegment("diagnostic artifact id", artifactID)
	if err != nil {
		return OperationRecord{}, err
	}
	current, err := s.Read(operationID)
	if err != nil {
		return OperationRecord{}, err
	}
	if current.Terminal {
		return OperationRecord{}, fmt.Errorf("terminal operation records are immutable")
	}
	for _, artifact := range current.DiagnosticArtifacts {
		if artifact.ArtifactID == artifactID {
			return OperationRecord{}, fmt.Errorf("diagnostic artifact %q already exists", artifactID)
		}
	}
	dir, err := s.operationDir(operationID)
	if err != nil {
		return OperationRecord{}, err
	}
	attachmentPath := filepath.Join(dir, "attachments", artifactID+".log")
	if err := writeFileNoReplace(attachmentPath, content, 0o600, 0o700); err != nil {
		return OperationRecord{}, fmt.Errorf("write diagnostic artifact: %w", err)
	}
	sum := sha256.Sum256(content)
	rel := filepath.ToSlash(filepath.Join("attachments", artifactID+".log"))
	artifact := DiagnosticArtifact{
		ArtifactID: artifactID,
		Path:       rel,
		SHA256:     hex.EncodeToString(sum[:]),
		Redacted:   true,
		CreatedAt:  now.UTC(),
	}
	updated, err := s.Update(operationID, artifactID, "diagnostic-artifact", func(record OperationRecord) (OperationRecord, error) {
		for _, existing := range record.DiagnosticArtifacts {
			if existing.ArtifactID == artifactID {
				return OperationRecord{}, fmt.Errorf("diagnostic artifact %q already exists", artifactID)
			}
		}
		record.DiagnosticArtifacts = append(record.DiagnosticArtifacts, artifact)
		return record, nil
	})
	if err != nil {
		_ = os.Remove(attachmentPath)
		return OperationRecord{}, err
	}
	return updated, nil
}

// Read returns the head of the complete journal. It derives the record from
// the verified journal and never writes: a missing, stale or corrupt snapshot
// is ignored here and rewritten only by writers and ReconcileBoot. A journal
// with an obstruction yields a *JournalError.
func (s Store) Read(operationID string) (OperationRecord, error) {
	dir, err := s.operationDir(operationID)
	if err != nil {
		return OperationRecord{}, err
	}
	events, err := readSettledJournal(dir)
	if err != nil {
		return OperationRecord{}, err
	}
	return events[len(events)-1].Record, nil
}

// beforeSettledReread lets a test heal a transient gap between the first read
// and the settling re-read.
var beforeSettledReread func()

// settleDeadline bounds the second lock-free read of a journal that has no
// lock file to wait on.
const settleDeadline = 300 * time.Millisecond

// readSettledJournal is the one read of a journal for callers that report an
// obstruction. A writer publishes sequence N+1 and N+2 in turn, and a large
// directory is listed over several reads, so a reader can see N+2 without
// N+1 on a healthy journal. An obstruction is therefore reported only when a
// re-read with no append in flight fails too. Reads never write: the re-read
// waits on an existing lock file opened read-only, and without one it reads
// again until a short deadline. It creates no file and changes no mode.
func readSettledJournal(dir string) ([]JournalEvent, error) {
	events, err := readJournal(dir)
	var obstruction *JournalError
	if !errors.As(err, &obstruction) {
		return events, err
	}
	if beforeSettledReread != nil {
		beforeSettledReread()
	}
	if lock, openErr := os.Open(filepath.Join(dir, ".lock")); openErr == nil {
		defer lock.Close()
		if syscall.Flock(int(lock.Fd()), syscall.LOCK_SH) == nil {
			defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
			return readJournal(dir)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), settleDeadline)
	defer cancel()
	backoff := retry.NewBackoff(10*time.Millisecond, 100*time.Millisecond)
	var settled []JournalEvent
	lastErr := err
	_ = backoff.Do(ctx, func(context.Context) error {
		settled, lastErr = readJournal(dir)
		return lastErr
	}, func(err error) bool {
		var journalErr *JournalError
		return errors.As(err, &journalErr)
	})
	if lastErr != nil {
		return nil, lastErr
	}
	return settled, nil
}

// readHead returns the head of the complete journal without touching the
// snapshot. Writers call it under the operation lock.
func (s Store) readHead(dir string) (OperationRecord, error) {
	events, err := readJournal(dir)
	if err != nil {
		return OperationRecord{}, err
	}
	return events[len(events)-1].Record, nil
}

// Inventory is every operation in the store, split by whether its journal can
// be read. It is the one place that classifies an unreadable operation: a
// journal obstruction belongs to its operation and never fails the others.
type Inventory struct {
	// Records are the readable operations, most recently updated first.
	Records []OperationRecord
	// Obstructed are the operations whose journal has an obstruction, by operation ID.
	Obstructed []*JournalError
}

// Inventory reads every operation. A *JournalError is reported in Obstructed;
// any other failure to read an operation fails the call.
func (s Store) Inventory() (Inventory, error) {
	entries, err := os.ReadDir(s.Root)
	if errors.Is(err, os.ErrNotExist) {
		return Inventory{}, nil
	}
	if err != nil {
		return Inventory{}, fmt.Errorf("read operation store: %w", err)
	}
	var inventory Inventory
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		record, err := s.Read(entry.Name())
		var obstruction *JournalError
		if errors.As(err, &obstruction) {
			inventory.Obstructed = append(inventory.Obstructed, obstruction)
			continue
		}
		if err != nil {
			return Inventory{}, fmt.Errorf("read operation %q: %w", entry.Name(), err)
		}
		inventory.Records = append(inventory.Records, record)
	}
	sort.Slice(inventory.Records, func(i, j int) bool {
		records := inventory.Records
		if records[i].UpdatedAt.Equal(records[j].UpdatedAt) {
			return records[i].OperationID < records[j].OperationID
		}
		return records[i].UpdatedAt.After(records[j].UpdatedAt)
	})
	sort.Slice(inventory.Obstructed, func(i, j int) bool {
		return inventory.Obstructed[i].OperationID < inventory.Obstructed[j].OperationID
	})
	return inventory, nil
}

// Blocking are the obstructed operations that may have changed the node, which
// therefore cannot be proven finished.
func (i Inventory) Blocking() []*JournalError {
	return slices.DeleteFunc(slices.Clone(i.Obstructed), func(obstruction *JournalError) bool { return obstruction.Unaccepted })
}

// List returns every operation record, most recently updated first, and fails
// with the first blocking *JournalError. Callers that must keep working past
// an obstructed operation use Inventory.
func (s Store) List() ([]OperationRecord, error) {
	inventory, err := s.Inventory()
	if err != nil {
		return nil, err
	}
	if blocking := inventory.Blocking(); len(blocking) > 0 {
		return nil, blocking[0]
	}
	return inventory.Records, nil
}

func (s Store) EventsAfter(operationID string, afterSeq int) ([]JournalEvent, error) {
	dir, err := s.operationDir(operationID)
	if err != nil {
		return nil, err
	}
	events, err := readSettledJournal(dir)
	if err != nil {
		return nil, err
	}
	var out []JournalEvent
	for _, event := range events {
		if event.Sequence > afterSeq {
			out = append(out, event)
		}
	}
	return out, nil
}

// ErrStateNotDurable reports that the barrier failed, so the claim was not written.
var ErrStateNotDurable = errors.New("node state could not be made durable")

// StateNotDurableError is the error publish returns when the barrier fails.
// Phase is the first phase the refused update would have completed, or empty
// when the claim was a success without a new phase.
type StateNotDurableError struct {
	Phase string
	Err   error
}

func (e *StateNotDurableError) Error() string {
	return fmt.Sprintf("%v: %v", ErrStateNotDurable, e.Err)
}

func (e *StateNotDurableError) Unwrap() []error { return []error{ErrStateNotDurable, e.Err} }

// publish is the one path that writes a journal event. previous is nil for
// Create. A claim is published only after everything written to the state
// filesystem, including by kubeadm, kubelet and etcdctl, is durable; the
// operation directory lives on that filesystem and exists under the lock.
func (s Store) publish(dir string, previous *OperationRecord, event JournalEvent) error {
	if publishesClaim(previous, event.Record) {
		if err := persistedrecord.SyncFilesystem(dir); err != nil {
			return &StateNotDurableError{Phase: firstNewPhase(previous, event.Record), Err: err}
		}
	}
	return s.writeEventAndSnapshot(dir, event)
}

// publishesClaim reports whether next claims something about node state
// that previous did not: a newly completed phase or a success. Creating a
// record is a claim only when it succeeds outright or carries completed
// phases beyond acceptance, as a continuation does. A failure never is.
func publishesClaim(previous *OperationRecord, next OperationRecord) bool {
	if next.Terminal && next.Result != ResultSucceeded {
		return false
	}
	if previous == nil {
		return next.Terminal || slices.ContainsFunc(next.CompletedPhases, func(phase string) bool { return phase != "accepted" })
	}
	if next.Terminal && !previous.Terminal {
		return true
	}
	return len(next.CompletedPhases) > len(previous.CompletedPhases)
}

func firstNewPhase(previous *OperationRecord, next OperationRecord) string {
	for _, phase := range next.CompletedPhases {
		if previous == nil || !slices.Contains(previous.CompletedPhases, phase) {
			if previous == nil && phase == "accepted" {
				continue
			}
			return phase
		}
	}
	return ""
}

func (s Store) writeEventAndSnapshot(dir string, event JournalEvent) error {
	if err := ValidateEvent(event); err != nil {
		return err
	}
	journalDir := filepath.Join(dir, "journal")
	data, err := marshalEnvelope(RecordTypeJournal, event)
	if err != nil {
		return err
	}
	if err := ensureDirMode(journalDir, 0o700); err != nil {
		return err
	}
	// The name carries only the sequence, so two writers cannot both link it.
	// A file published under another name, as shipped writers did, still
	// claims its sequence by content and blocks this one, because readers
	// refuse two files for one sequence.
	scan, err := scanJournal(journalDir)
	if err != nil {
		return err
	}
	for _, published := range scan.events {
		if published.event.Sequence == event.Sequence {
			return fmt.Errorf("write operation journal event: sequence %d is already claimed by %s", event.Sequence, published.name)
		}
	}
	if err := writeFileNoReplace(filepath.Join(journalDir, journalFileName(event.Sequence)), data, 0o600, 0o700); err != nil {
		return fmt.Errorf("write operation journal event: %w", err)
	}
	events, err := readJournal(dir)
	if err != nil {
		return err
	}
	return s.writeSnapshot(dir, events)
}

func (s Store) writeSnapshot(dir string, events []JournalEvent) error {
	if len(events) == 0 {
		return fmt.Errorf("operation snapshot requires journal events")
	}
	record := events[len(events)-1].Record
	digest, err := journalDigest(events)
	if err != nil {
		return err
	}
	snapshot := Snapshot{
		APIVersion:    APIVersion,
		Kind:          "OperationRecordSnapshot",
		OperationID:   record.OperationID,
		LatestSeq:     events[len(events)-1].Sequence,
		JournalDigest: digest,
		Record:        record,
		UpdatedAt:     time.Now().UTC(),
	}
	data, err := marshalEnvelope(RecordTypeOperation, snapshot)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, "record.json"), data, 0o600); err != nil {
		return fmt.Errorf("write operation snapshot: %w", err)
	}
	return nil
}

func (s Store) operationDir(operationID string) (string, error) {
	operationID, err := cleanSegment("operation id", operationID)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Clean(s.Root), operationID), nil
}

func ValidateEvent(event JournalEvent) error {
	if event.APIVersion != APIVersion {
		return fmt.Errorf("operation journal event apiVersion must be %q", APIVersion)
	}
	if event.Kind != EventKind {
		return fmt.Errorf("operation journal event kind must be %q", EventKind)
	}
	if event.Sequence < 1 {
		return fmt.Errorf("operation journal event sequence must be positive")
	}
	if _, err := cleanSegment("event id", event.EventID); err != nil {
		return err
	}
	if strings.TrimSpace(event.EventType) == "" {
		return fmt.Errorf("operation journal event type is required")
	}
	if err := ValidateRecord(event.Record); err != nil {
		return err
	}
	if event.Record.LatestJournalSeq != event.Sequence {
		return fmt.Errorf("operation journal event sequence does not match record latestJournalSeq")
	}
	if event.CreatedAt.IsZero() {
		return fmt.Errorf("operation journal event createdAt is required")
	}
	return nil
}

func ValidateRecord(record OperationRecord) error {
	if record.APIVersion != APIVersion {
		return fmt.Errorf("operation record apiVersion must be %q", APIVersion)
	}
	if record.Kind != RecordKind {
		return fmt.Errorf("operation record kind must be %q", RecordKind)
	}
	if record.SchemaVersion != SchemaVersion {
		return fmt.Errorf("operation record schemaVersion must be %d", SchemaVersion)
	}
	if _, err := cleanSegment("operation id", record.OperationID); err != nil {
		return err
	}
	if strings.TrimSpace(record.OperationKind) == "" {
		return fmt.Errorf("operation kind is required")
	}
	if strings.TrimSpace(record.Scope) == "" {
		return fmt.Errorf("operation scope is required")
	}
	if strings.TrimSpace(record.RequestDigest) == "" {
		return fmt.Errorf("operation requestDigest is required")
	}
	if record.RecordRevision < 1 {
		return fmt.Errorf("operation recordRevision must be positive")
	}
	if record.LatestJournalSeq < 1 {
		return fmt.Errorf("operation latestJournalSeq must be positive")
	}
	if record.PhaseIndex < 0 {
		return fmt.Errorf("operation phaseIndex must not be negative")
	}
	if record.Terminal && strings.TrimSpace(record.Result) == "" {
		return fmt.Errorf("terminal operation result is required")
	}
	if record.Terminal && record.CompletedAt == nil {
		return fmt.Errorf("terminal operation completedAt is required")
	}
	if record.CreatedAt.IsZero() || record.UpdatedAt.IsZero() {
		return fmt.Errorf("operation createdAt and updatedAt are required")
	}
	if record.BootstrapRequest != nil {
		if err := validateBootstrapRequest(*record.BootstrapRequest); err != nil {
			return err
		}
		if strings.TrimSpace(record.BootstrapRequest.JoinMaterialDigest) != "" {
			if err := validateSHA256Hex("bootstrapRequest joinMaterialDigest", record.BootstrapRequest.JoinMaterialDigest); err != nil {
				return err
			}
		}
		if previous := record.BootstrapRequest.PreviousJoinMaterialDigest; previous != "" {
			if !record.BootstrapRequest.ExternalWorker || record.BootstrapRequest.ResumeOperationID == "" {
				return fmt.Errorf("previousJoinMaterialDigest requires an external worker continuation")
			}
			if err := validateSHA256Hex("bootstrapRequest previousJoinMaterialDigest", previous); err != nil {
				return err
			}
		}
	}
	if record.ConfigApplyRequest != nil {
		if err := validateConfigApplyRequest(*record.ConfigApplyRequest); err != nil {
			return err
		}
	}
	if record.KubernetesSysextUpdate != nil {
		if err := validateKubernetesSysextUpdate(*record.KubernetesSysextUpdate); err != nil {
			return err
		}
		if strings.TrimSpace(record.KubernetesSysextUpdate.UpgradeRole) != "" {
			if err := validateKubeadmUpgradeEvidence(record.KubeadmUpgradeEvidence); err != nil {
				return err
			}
		}
	}
	if record.KubeadmControlPlaneConfig != nil {
		if err := validateKubeadmControlPlaneConfig(*record.KubeadmControlPlaneConfig); err != nil {
			return err
		}
	}
	if record.DestructiveResetRequest != nil {
		if err := ValidateDestructiveReset(*record.DestructiveResetRequest); err != nil {
			return err
		}
	}
	if record.HostUpgradeRequest != nil {
		if err := ValidateHostUpgrade(*record.HostUpgradeRequest); err != nil {
			return err
		}
	}
	if record.EtcdMemberRemoveRequest != nil {
		if err := ValidateEtcdMemberRemove(*record.EtcdMemberRemoveRequest); err != nil {
			return err
		}
	}
	if err := validateRequestBodyConsistency(record); err != nil {
		return err
	}
	if err := validateOptionalEnum("activationMode", record.ActivationMode, ActivationModeLive, ActivationModeNextBoot); err != nil {
		return err
	}
	if err := validateOptionalEnum("activationState", record.ActivationState, ActivationStatePending, ActivationStateActivating, ActivationStateActiveLive, ActivationStateFailed, ActivationStateRolledBack); err != nil {
		return err
	}
	if err := validateOptionalEnum("generationCommitState", record.GenerationCommitState, GenerationCommitCandidate, GenerationCommitCommitted, GenerationCommitAbandoned); err != nil {
		return err
	}
	if err := validateOptionalEnum("postKubeadmHealthState", record.PostKubeadmHealthState, PostKubeadmHealthNotRun, PostKubeadmHealthRunning, PostKubeadmHealthPassed, PostKubeadmHealthFailed); err != nil {
		return err
	}
	if record.ExecutorPlan != nil {
		if strings.TrimSpace(record.ExecutorPlan.Phase) == "" {
			return fmt.Errorf("operation executorPlan phase is required")
		}
		if len(record.ExecutorPlan.Argv) == 0 || strings.TrimSpace(record.ExecutorPlan.Argv[0]) == "" {
			return fmt.Errorf("operation executorPlan argv is required")
		}
	}
	for _, marker := range record.PreExecMutationMarkers {
		if strings.TrimSpace(marker.MarkerID) == "" || strings.TrimSpace(marker.Tool) == "" || strings.TrimSpace(marker.ArgvDigest) == "" || marker.MarkedAt.IsZero() {
			return fmt.Errorf("pre-exec mutation marker is incomplete")
		}
	}
	for _, artifact := range record.DiagnosticArtifacts {
		if strings.TrimSpace(artifact.ArtifactID) == "" || strings.TrimSpace(artifact.Path) == "" || strings.TrimSpace(artifact.SHA256) == "" || !artifact.Redacted {
			return fmt.Errorf("diagnostic artifact must be redacted and complete")
		}
		if err := validateArtifactPath(artifact.Path); err != nil {
			return err
		}
		if err := validateSHA256Hex("diagnostic artifact", artifact.SHA256); err != nil {
			return err
		}
	}
	return nil
}

func validateRequestBodyConsistency(record OperationRecord) error {
	bodyCount := 0
	if record.BootstrapRequest != nil {
		bodyCount++
	}
	if record.ConfigApplyRequest != nil {
		bodyCount++
	}
	if record.KubernetesSysextUpdate != nil {
		bodyCount++
	}
	if record.KubeadmControlPlaneConfig != nil {
		bodyCount++
	}
	if record.DestructiveResetRequest != nil {
		bodyCount++
	}
	if record.HostUpgradeRequest != nil {
		bodyCount++
	}
	if record.EtcdMemberRemoveRequest != nil {
		bodyCount++
	}
	if bodyCount > 1 {
		return fmt.Errorf("operation record has multiple request bodies")
	}
	if record.KubernetesSysextUpdate != nil && record.OperationKind != "kubeadm-upgrade" && record.OperationKind != "kubeadm-upgrade-prepare" {
		return fmt.Errorf("operation kind %q cannot include kubernetesSysextUpdate", record.OperationKind)
	}
	if record.OperationKind == "kubeadm-upgrade" && record.KubernetesSysextUpdate == nil {
		return fmt.Errorf("kubeadm-upgrade operation requires kubernetesSysextUpdate")
	}
	if record.KubeadmControlPlaneConfig != nil && record.OperationKind != "kubeadm-control-plane-config" {
		return fmt.Errorf("operation kind %q cannot include kubeadmControlPlaneConfig", record.OperationKind)
	}
	if record.OperationKind == "kubeadm-control-plane-config" && record.KubeadmControlPlaneConfig == nil {
		return fmt.Errorf("kubeadm-control-plane-config operation requires kubeadmControlPlaneConfig")
	}
	if record.DestructiveResetRequest != nil && record.OperationKind != "destructive-reset" {
		return fmt.Errorf("operation kind %q cannot include destructiveResetRequest", record.OperationKind)
	}
	if record.OperationKind == "destructive-reset" && record.DestructiveResetRequest == nil {
		return fmt.Errorf("destructive-reset operation requires destructiveResetRequest")
	}
	if record.HostUpgradeRequest != nil && record.OperationKind != "host-upgrade" && record.OperationKind != "host-upgrade-handoff" {
		return fmt.Errorf("operation kind %q cannot include hostUpgradeRequest", record.OperationKind)
	}
	if (record.OperationKind == "host-upgrade" || record.OperationKind == "host-upgrade-handoff") && record.HostUpgradeRequest == nil {
		return fmt.Errorf("host-upgrade operation requires hostUpgradeRequest")
	}
	if record.EtcdMemberRemoveRequest != nil && record.OperationKind != "etcd-member-remove" {
		return fmt.Errorf("operation kind %q cannot include etcdMemberRemoveRequest", record.OperationKind)
	}
	if record.OperationKind == "etcd-member-remove" && record.EtcdMemberRemoveRequest == nil {
		return fmt.Errorf("etcd-member-remove operation requires etcdMemberRemoveRequest")
	}
	return nil
}

// ValidateTransition validates a claim a writer is about to issue: the
// invariants every journal entry obeys, plus the rules that bind new claims.
func ValidateTransition(previous OperationRecord, next OperationRecord) error {
	// A record that already holds a contradiction stays updatable.
	if err := validateOutcome(next); err != nil && validateOutcome(previous) == nil {
		return err
	}
	if err := validateTransition(previous, next); err != nil {
		return err
	}
	completesPhase := len(next.CompletedPhases) > len(previous.CompletedPhases)
	if completesPhase && next.Terminal && next.Result != ResultSucceeded {
		return fmt.Errorf("a failed operation cannot complete a phase; record the completion before the failure")
	}
	if !completesPhase && outputEvidenceChanged(previous, next) {
		return fmt.Errorf("operation output evidence changes only with a completed phase; record it with CompletePhase")
	}
	return nil
}

// validateTransition holds the invariants that every journal entry, shipped or
// new, satisfies: identity, immutable request fields, monotonic mutation
// evidence and terminal immutability. Reading history applies only these;
// earlier writers issued claims that the rules in ValidateTransition reject.
func validateTransition(previous OperationRecord, next OperationRecord) error {
	if previous.OperationID != next.OperationID {
		return fmt.Errorf("operation transition cannot change operationID")
	}
	if previous.Terminal {
		return fmt.Errorf("terminal operation records are immutable")
	}
	if next.RecordRevision != previous.RecordRevision && next.RecordRevision != previous.RecordRevision+1 {
		return fmt.Errorf("operation recordRevision must advance by one")
	}
	if next.LatestJournalSeq != previous.LatestJournalSeq && next.LatestJournalSeq != previous.LatestJournalSeq+1 {
		return fmt.Errorf("operation latestJournalSeq must advance by one")
	}
	if next.ExpectedMachineID != previous.ExpectedMachineID {
		return fmt.Errorf("operation expectedMachineID is immutable")
	}
	if next.ExpectedCurrentGenerationID != previous.ExpectedCurrentGenerationID {
		return fmt.Errorf("operation expectedCurrentGenerationID is immutable")
	}
	if next.ExpectedClusterIntentDigest != previous.ExpectedClusterIntentDigest {
		return fmt.Errorf("operation expectedClusterIntentDigest is immutable")
	}
	if next.PhaseIndex < previous.PhaseIndex {
		return fmt.Errorf("operation phaseIndex must not decrease")
	}
	if !hasPrefix(next.CompletedPhases, previous.CompletedPhases) {
		return fmt.Errorf("operation completedPhases must be append-only")
	}
	if previous.ExternalMutationStarted && !next.ExternalMutationStarted {
		return fmt.Errorf("operation externalMutationStarted cannot be cleared")
	}
	if !hasPrefixMarkers(next.PreExecMutationMarkers, previous.PreExecMutationMarkers) {
		return fmt.Errorf("operation pre-exec mutation markers must be append-only")
	}
	if !hasPrefix(next.MutationScopes, previous.MutationScopes) {
		return fmt.Errorf("operation mutationScopes must be append-only")
	}
	if previous.MutatingToolRan && !next.MutatingToolRan {
		return fmt.Errorf("operation mutatingToolRan cannot be cleared")
	}
	if !hasPrefix(next.MutatingToolInvocations, previous.MutatingToolInvocations) {
		return fmt.Errorf("operation mutatingToolInvocations must be append-only")
	}
	if !hasPrefixArtifacts(next.DiagnosticArtifacts, previous.DiagnosticArtifacts) {
		return fmt.Errorf("operation diagnosticArtifacts must be append-only")
	}
	if !bootstrapRequestTransitionAllowed(previous.BootstrapRequest, next.BootstrapRequest) {
		return fmt.Errorf("operation bootstrapRequest is immutable")
	}
	if !reflect.DeepEqual(next.ConfigApplyRequest, previous.ConfigApplyRequest) {
		return fmt.Errorf("operation configApplyRequest is immutable")
	}
	if !kubernetesSysextUpdateTransitionAllowed(previous.KubernetesSysextUpdate, next.KubernetesSysextUpdate) {
		return fmt.Errorf("operation kubernetesSysextUpdate is immutable")
	}
	if !kubeadmControlPlaneConfigTransitionAllowed(previous.KubeadmControlPlaneConfig, next.KubeadmControlPlaneConfig) {
		return fmt.Errorf("operation kubeadmControlPlaneConfig request fields are immutable")
	}
	if next.KubeadmControlPlaneConfig != nil && next.ExternalMutationStarted &&
		previous.KubeadmControlPlaneConfig.ReadinessRequirement == "" && next.KubeadmControlPlaneConfig.ReadinessRequirement == "cni-uninitialized" {
		return fmt.Errorf("operation pre-CNI readiness requirement must be recorded before external mutation")
	}
	if previous.KubeadmUpgradeEvidence != nil {
		if next.KubeadmUpgradeEvidence == nil || next.KubeadmUpgradeEvidence.TargetKubeadmAccessMode != previous.KubeadmUpgradeEvidence.TargetKubeadmAccessMode || next.KubeadmUpgradeEvidence.KubeletActivationGate != previous.KubeadmUpgradeEvidence.KubeletActivationGate || next.KubeadmUpgradeEvidence.SourceKubeletPolicy != previous.KubeadmUpgradeEvidence.SourceKubeletPolicy || (previous.KubeadmUpgradeEvidence.GlobalTargetActiveBeforeKubeadm && !next.KubeadmUpgradeEvidence.GlobalTargetActiveBeforeKubeadm) {
			return fmt.Errorf("operation kubeadmUpgradeEvidence safety policy is immutable")
		}
	}
	if !reflect.DeepEqual(next.DestructiveResetRequest, previous.DestructiveResetRequest) {
		return fmt.Errorf("operation destructiveResetRequest is immutable")
	}
	if !hostUpgradeTransitionAllowed(previous.HostUpgradeRequest, next.HostUpgradeRequest) {
		return fmt.Errorf("operation hostUpgradeRequest is immutable")
	}
	if !reflect.DeepEqual(next.EtcdMemberRemoveRequest, previous.EtcdMemberRemoveRequest) {
		return fmt.Errorf("operation etcdMemberRemoveRequest is immutable")
	}
	return nil
}

func hostUpgradeTransitionAllowed(previous *HostUpgrade, next *HostUpgrade) bool {
	if previous == nil || next == nil {
		return previous == nil && next == nil
	}
	previousComparable := *previous
	nextComparable := *next
	previousComparable.ImageSHA256 = ""
	nextComparable.ImageSHA256 = ""
	previousComparable.ImageSizeBytes = 0
	nextComparable.ImageSizeBytes = 0
	return reflect.DeepEqual(previousComparable, nextComparable) &&
		resolvedDigestTransitionAllowed(previous.ImageSHA256, next.ImageSHA256) &&
		(previous.ImageSizeBytes == next.ImageSizeBytes || previous.ImageSizeBytes == 0 && next.ImageSizeBytes > 0)
}

func bootstrapRequestTransitionAllowed(previous *BootstrapRequest, next *BootstrapRequest) bool {
	if previous == nil || next == nil {
		return previous == nil && next == nil
	}
	previousComparable := *previous
	nextComparable := *next
	previousComparable.KubernetesBundleManifestDigest = ""
	nextComparable.KubernetesBundleManifestDigest = ""
	previousComparable.KubernetesSysextPayloadDigest = ""
	nextComparable.KubernetesSysextPayloadDigest = ""
	if !reflect.DeepEqual(previousComparable, nextComparable) {
		return false
	}
	return resolvedDigestTransitionAllowed(previous.KubernetesBundleManifestDigest, next.KubernetesBundleManifestDigest) &&
		resolvedDigestTransitionAllowed(previous.KubernetesSysextPayloadDigest, next.KubernetesSysextPayloadDigest)
}

func kubernetesSysextUpdateTransitionAllowed(previous *KubernetesSysextUpdate, next *KubernetesSysextUpdate) bool {
	if previous == nil || next == nil {
		return previous == nil && next == nil
	}
	previousComparable := *previous
	nextComparable := *next
	for _, clear := range []func(*KubernetesSysextUpdate){
		func(v *KubernetesSysextUpdate) { v.TargetSysextPath = "" },
		func(v *KubernetesSysextUpdate) { v.TargetSysextSHA256 = "" },
		func(v *KubernetesSysextUpdate) { v.TargetSysextSize = 0 },
		func(v *KubernetesSysextUpdate) { v.BundleManifestDigest = "" },
		func(v *KubernetesSysextUpdate) { v.SnapshotRef = "" },
		func(v *KubernetesSysextUpdate) { v.SnapshotDigest = "" },
		func(v *KubernetesSysextUpdate) { v.SnapshotRevision = "" },
		func(v *KubernetesSysextUpdate) { v.SnapshotCreatedAt = "" },
		func(v *KubernetesSysextUpdate) { v.CapturedMemberListDigest = "" },
		func(v *KubernetesSysextUpdate) { v.SourceEtcdVersion = "" },
		func(v *KubernetesSysextUpdate) { v.SnapshotStorageLocation = "" },
		func(v *KubernetesSysextUpdate) { v.SnapshotOperatorIdentity = "" },
	} {
		clear(&previousComparable)
		clear(&nextComparable)
	}
	return reflect.DeepEqual(previousComparable, nextComparable) &&
		resolvedDigestTransitionAllowed(previous.TargetSysextPath, next.TargetSysextPath) &&
		resolvedDigestTransitionAllowed(previous.TargetSysextSHA256, next.TargetSysextSHA256) &&
		(previous.TargetSysextSize == next.TargetSysextSize || previous.TargetSysextSize == 0 && next.TargetSysextSize > 0) &&
		resolvedDigestTransitionAllowed(previous.BundleManifestDigest, next.BundleManifestDigest) &&
		resolvedDigestTransitionAllowed(previous.SnapshotRef, next.SnapshotRef) &&
		resolvedDigestTransitionAllowed(previous.SnapshotDigest, next.SnapshotDigest) &&
		resolvedDigestTransitionAllowed(previous.SnapshotRevision, next.SnapshotRevision) &&
		resolvedDigestTransitionAllowed(previous.SnapshotCreatedAt, next.SnapshotCreatedAt) &&
		resolvedDigestTransitionAllowed(previous.CapturedMemberListDigest, next.CapturedMemberListDigest) &&
		resolvedDigestTransitionAllowed(previous.SourceEtcdVersion, next.SourceEtcdVersion) &&
		resolvedDigestTransitionAllowed(previous.SnapshotStorageLocation, next.SnapshotStorageLocation) &&
		resolvedDigestTransitionAllowed(previous.SnapshotOperatorIdentity, next.SnapshotOperatorIdentity)
}

func kubeadmControlPlaneConfigTransitionAllowed(previous *KubeadmControlPlaneConfig, next *KubeadmControlPlaneConfig) bool {
	if previous == nil || next == nil {
		return previous == nil && next == nil
	}
	previousComparable := *previous
	nextComparable := *next
	previousComparable.ConfigUploadRan = false
	nextComparable.ConfigUploadRan = false
	previousComparable.BeforeManifestSHA256 = nil
	nextComparable.BeforeManifestSHA256 = nil
	previousComparable.AfterManifestSHA256 = nil
	nextComparable.AfterManifestSHA256 = nil
	previousComparable.BeforeKubeletConfigSHA256 = ""
	nextComparable.BeforeKubeletConfigSHA256 = ""
	previousComparable.AfterKubeletConfigSHA256 = ""
	nextComparable.AfterKubeletConfigSHA256 = ""
	previousComparable.ReadinessRequirement = ""
	nextComparable.ReadinessRequirement = ""
	previousComparable.OriginalNodeUnschedulable = false
	nextComparable.OriginalNodeUnschedulable = false
	previousComparable.ExpectedLiveConfigSHA256 = ""
	nextComparable.ExpectedLiveConfigSHA256 = ""
	previousComparable.SupportedFieldDelta = nil
	nextComparable.SupportedFieldDelta = nil
	return reflect.DeepEqual(previousComparable, nextComparable) &&
		resolvedDigestTransitionAllowed(previous.ExpectedLiveConfigSHA256, next.ExpectedLiveConfigSHA256) &&
		(previous.ReadinessRequirement == next.ReadinessRequirement || previous.ReadinessRequirement == "" || next.ReadinessRequirement == "ready") &&
		(previous.SupportedFieldDelta == nil || reflect.DeepEqual(previous.SupportedFieldDelta, next.SupportedFieldDelta))
}

func resolvedDigestTransitionAllowed(previous string, next string) bool {
	previous = strings.TrimSpace(previous)
	next = strings.TrimSpace(next)
	return previous == next || previous == "" && next != ""
}

func ClassifyStale(record OperationRecord) string {
	if record.Terminal {
		return StaleTerminal
	}
	if record.NodeChange() == NodeMutated {
		return StalePostMutation
	}
	if mutatingPhase(record.Phase) {
		return StalePostMutation
	}
	switch record.Scope {
	case "host-generation", "install-state":
		if record.PhaseIndex > 0 || len(record.CompletedPhases) > 0 {
			return StaleHostOnly
		}
	}
	if mutatingOperationKind(record.OperationKind) {
		return StaleAmbiguous
	}
	if record.PhaseIndex == 0 && len(record.CompletedPhases) == 0 {
		return StalePreMutation
	}
	return StaleAmbiguous
}

func normalizeNewRecord(record OperationRecord, now time.Time) OperationRecord {
	record.APIVersion = APIVersion
	record.Kind = RecordKind
	record.SchemaVersion = SchemaVersion
	record.OperationID = strings.TrimSpace(record.OperationID)
	record.OperationKind = strings.TrimSpace(record.OperationKind)
	record.Scope = strings.TrimSpace(record.Scope)
	record.RequestDigest = strings.TrimSpace(record.RequestDigest)
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now.UTC()
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	return record
}

func cloneRecord(record OperationRecord) OperationRecord {
	record.PhasePlan = cloneStrings(record.PhasePlan)
	record.CompletedPhases = cloneStrings(record.CompletedPhases)
	record.ResourceLocks = cloneStrings(record.ResourceLocks)
	if record.BootstrapRequest != nil {
		request := *record.BootstrapRequest
		record.BootstrapRequest = &request
	}
	if record.ConfigApplyRequest != nil {
		request := *record.ConfigApplyRequest
		request.DestructiveStorageAcknowledgements = cloneStrings(request.DestructiveStorageAcknowledgements)
		request.VolumeRebinds = cloneStrings(request.VolumeRebinds)
		record.ConfigApplyRequest = &request
	}
	if record.KubernetesSysextUpdate != nil {
		request := *record.KubernetesSysextUpdate
		record.KubernetesSysextUpdate = &request
	}
	if record.KubeadmControlPlaneConfig != nil {
		request := *record.KubeadmControlPlaneConfig
		request.SupportedFieldDelta = cloneStrings(request.SupportedFieldDelta)
		request.BeforeManifestSHA256 = cloneStringMap(request.BeforeManifestSHA256)
		request.AfterManifestSHA256 = cloneStringMap(request.AfterManifestSHA256)
		record.KubeadmControlPlaneConfig = &request
	}
	if record.KubeadmUpgradeEvidence != nil {
		evidence := *record.KubeadmUpgradeEvidence
		if evidence.Etcd != nil {
			etcd := *evidence.Etcd
			etcd.RetainedSnapshots = cloneStrings(etcd.RetainedSnapshots)
			if etcd.Snapshot != nil {
				snapshot := *etcd.Snapshot
				etcd.Snapshot = &snapshot
			}
			for _, slot := range []**EtcdObservation{&etcd.Before, &etcd.PreRestart, &etcd.After} {
				if *slot == nil {
					continue
				}
				observed := **slot
				observed.Members = append([]EtcdMemberObservation(nil), observed.Members...)
				for i := range observed.Members {
					observed.Members[i].PeerURLs = cloneStrings(observed.Members[i].PeerURLs)
				}
				*slot = &observed
			}
			evidence.Etcd = &etcd
		}
		record.KubeadmUpgradeEvidence = &evidence
	}
	if record.DestructiveResetRequest != nil {
		request := *record.DestructiveResetRequest
		request.WipeSurfaces = cloneStrings(request.WipeSurfaces)
		record.DestructiveResetRequest = &request
	}
	if record.HostUpgradeRequest != nil {
		request := *record.HostUpgradeRequest
		record.HostUpgradeRequest = &request
	}
	if record.EtcdMemberRemoveRequest != nil {
		request := *record.EtcdMemberRemoveRequest
		record.EtcdMemberRemoveRequest = &request
	}
	if record.ExecutorPlan != nil {
		plan := *record.ExecutorPlan
		plan.MutationScopes = cloneStrings(plan.MutationScopes)
		plan.Argv = cloneStrings(plan.Argv)
		record.ExecutorPlan = &plan
	}
	record.Invocations = cloneInvocations(record.Invocations)
	record.PreExecMutationMarkers = cloneMarkers(record.PreExecMutationMarkers)
	record.MutationScopes = cloneStrings(record.MutationScopes)
	record.MutatingToolInvocations = cloneStrings(record.MutatingToolInvocations)
	record.DiagnosticArtifacts = slices.Clone(record.DiagnosticArtifacts)
	if record.CompletedAt != nil {
		completedAt := *record.CompletedAt
		record.CompletedAt = &completedAt
	}
	return record
}

func cloneInvocations(values []InvocationRecord) []InvocationRecord {
	out := slices.Clone(values)
	for i := range out {
		out[i].ChildProcess = cloneStrings(out[i].ChildProcess)
		if out[i].CompletedAt != nil {
			completedAt := *out[i].CompletedAt
			out[i].CompletedAt = &completedAt
		}
	}
	return out
}

func cloneMarkers(values []PreExecMutationMarker) []PreExecMutationMarker {
	out := slices.Clone(values)
	for i := range out {
		out[i].ExpectedMutationScopes = cloneStrings(out[i].ExpectedMutationScopes)
	}
	return out
}

func cloneStrings(values []string) []string {
	return slices.Clone(values)
}

func cloneStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func hasLiveInvocation(record OperationRecord, bootID string, live LiveInvocationFunc) bool {
	if live == nil {
		return false
	}
	for _, invocation := range record.Invocations {
		if invocation.CompletedAt == nil && strings.TrimSpace(bootID) != "" && invocation.BootID == bootID && strings.TrimSpace(invocation.AgentStartID) != "" && invocation.PID > 0 && live(invocation) {
			return true
		}
		if strings.TrimSpace(bootID) == "" {
			continue
		}
		if invocation.CompletedAt == nil && strings.TrimSpace(invocation.SystemdInvocationID) != "" && invocation.BootID == bootID && live(invocation) {
			return true
		}
	}
	return false
}

func canCompleteHostBookkeeping(record OperationRecord) bool {
	return record.Resume == ResumeHostBookkeeping &&
		record.OperationKind == HostBookkeepingOperationKind &&
		record.Scope == HostBookkeepingGenerationScope &&
		record.Phase == HostBookkeepingCompletionPhase &&
		!record.ExternalMutationStarted &&
		!record.MutatingToolRan &&
		len(record.MutatingToolInvocations) == 0 &&
		len(record.PreExecMutationMarkers) == 0 &&
		len(record.MutationScopes) == 0
}

func readSnapshot(path string, events []JournalEvent) (Snapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Snapshot{}, err
	}
	snapshot, err := decodeSnapshot(data)
	if err != nil {
		return Snapshot{}, err
	}
	if len(events) == 0 {
		return Snapshot{}, fmt.Errorf("snapshot validation requires journal events")
	}
	digest, err := journalDigest(events)
	if err != nil {
		return Snapshot{}, err
	}
	latest := events[len(events)-1]
	if snapshot.APIVersion != APIVersion || snapshot.OperationID != latest.Record.OperationID || snapshot.LatestSeq != latest.Sequence || snapshot.JournalDigest != digest {
		return Snapshot{}, fmt.Errorf("operation snapshot is stale or digest-invalid")
	}
	if snapshot.Record.LatestJournalSeq != latest.Record.LatestJournalSeq || snapshot.Record.RecordRevision != latest.Record.RecordRevision {
		return Snapshot{}, fmt.Errorf("operation snapshot record is stale")
	}
	if !reflect.DeepEqual(snapshot.Record, latest.Record) {
		return Snapshot{}, fmt.Errorf("operation snapshot record differs from journal")
	}
	if err := ValidateRecord(snapshot.Record); err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

// JournalError reports that the published journal is not one contiguous,
// valid chain from sequence 1. Nothing has been written: the files stay as
// found for diagnosis.
type JournalError struct {
	OperationID string
	// OperationKind is the kind recorded by the first journal event, empty when
	// that event is not readable.
	OperationKind string
	// VerifiedSeq is the last sequence of the valid chain before the obstruction.
	VerifiedSeq int
	// Files are the published files at the first obstruction: the files claiming
	// the obstructed sequence, or the undecodable ones; none for a gap.
	Files []string
	Cause error
	// Unaccepted marks a directory that never held an operation: no journal
	// entry and no record were published, as an interrupted Create leaves it.
	// Nothing ran for it, so it blocks no other operation.
	Unaccepted bool
}

// Unaccepted reports whether err is that of a directory that never held an
// operation.
func Unaccepted(err error) bool {
	var obstruction *JournalError
	return errors.As(err, &obstruction) && obstruction.Unaccepted
}

func (e *JournalError) Error() string {
	files := "no file"
	if len(e.Files) > 0 {
		files = strings.Join(e.Files, ", ")
	}
	return fmt.Sprintf("operation %s journal is incomplete: verified through sequence %d, then sequence %d (%s): %v", e.OperationID, e.VerifiedSeq, e.VerifiedSeq+1, files, e.Cause)
}

func (e *JournalError) Unwrap() error { return e.Cause }

// journalFileName is the name a journal event is published under. Readers
// never parse it: identity comes from the event's own content, so the shipped
// <seq>.<eventID>.json names read the same.
func journalFileName(seq int) string {
	return fmt.Sprintf("%020d.json", seq)
}

type publishedEvent struct {
	name  string
	event JournalEvent
}

type undecodableFile struct {
	name  string
	cause error
}

type journalScan struct {
	events      []publishedEvent
	undecodable []undecodableFile
}

// scanJournal decodes every published journal file. Unpublished temporary
// files begin with a dot and are ignored.
func scanJournal(dir string) (journalScan, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return journalScan{}, fmt.Errorf("read operation journal: %w", err)
	}
	var scan journalScan
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			scan.undecodable = append(scan.undecodable, undecodableFile{name, err})
			continue
		}
		event, err := DecodeJournalEvent(data)
		if err == nil && event.Sequence < 1 {
			err = fmt.Errorf("event sequence %d is not positive", event.Sequence)
		}
		if err != nil {
			scan.undecodable = append(scan.undecodable, undecodableFile{name, err})
			continue
		}
		scan.events = append(scan.events, publishedEvent{name, event})
	}
	return scan, nil
}

// readJournal returns the complete chain of the operation's published journal
// files, from sequence 1 through the highest sequence any file claims. A file
// claims the sequence in its content, whatever its name. Every claim takes
// part, so a gap, two files for one sequence, an undecodable file or a
// rejected transition ends in a *JournalError rather than a shorter journal.
// Entries are checked as history, with validateTransition, because shipped
// writers issued claims that the current ValidateTransition refuses.
func readJournal(operationDir string) ([]JournalEvent, error) {
	scan, err := scanJournal(filepath.Join(operationDir, "journal"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(scan.events) == 0 && len(scan.undecodable) == 0 {
		return nil, emptyJournalError(operationDir, err)
	}
	return verifyChain(filepath.Base(operationDir), scan)
}

// emptyJournalError classifies a journal that is missing or publishes nothing.
// A directory that does not exist is no operation and keeps its read error.
func emptyJournalError(operationDir string, readErr error) error {
	if _, err := os.Stat(operationDir); err != nil {
		return fmt.Errorf("read operation: %w", err)
	}
	cause := readErr
	if cause == nil {
		cause = errors.New("no journal events")
	}
	_, err := os.Lstat(filepath.Join(operationDir, "record.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return &JournalError{OperationID: filepath.Base(operationDir), Cause: cause, Unaccepted: err != nil}
}

// verifyChain is the one chain reader: readJournal applies it to what is
// published, and journal repair applies it to what would remain once a
// candidate entry is omitted.
func verifyChain(operationID string, scan journalScan) ([]JournalEvent, error) {
	claimed := map[int][]publishedEvent{}
	highest := 0
	for _, published := range scan.events {
		claimed[published.event.Sequence] = append(claimed[published.event.Sequence], published)
		highest = max(highest, published.event.Sequence)
	}
	if highest == 0 && len(scan.undecodable) == 0 {
		return nil, &JournalError{OperationID: operationID, Cause: errors.New("no journal events")}
	}
	events := make([]JournalEvent, 0, highest)
	for seq := 1; seq <= highest; seq++ {
		published := claimed[seq]
		names := make([]string, 0, len(published))
		for _, p := range published {
			names = append(names, p.name)
		}
		sort.Strings(names)
		fail := func(cause error) ([]JournalEvent, error) {
			return nil, &JournalError{OperationID: operationID, OperationKind: firstEventKind(events), VerifiedSeq: seq - 1, Files: names, Cause: cause}
		}
		switch len(published) {
		case 0:
			return fail(fmt.Errorf("missing, but sequence %d exists", highest))
		case 1:
		default:
			return fail(fmt.Errorf("duplicate journal sequence %d", seq))
		}
		event := published[0].event
		if err := ValidateEvent(event); err != nil {
			return fail(err)
		}
		if seq > 1 {
			if err := validateTransition(events[seq-2].Record, event.Record); err != nil {
				return fail(err)
			}
		}
		events = append(events, event)
	}
	if len(scan.undecodable) > 0 {
		sort.Slice(scan.undecodable, func(i, j int) bool { return scan.undecodable[i].name < scan.undecodable[j].name })
		names := make([]string, 0, len(scan.undecodable))
		for _, u := range scan.undecodable {
			names = append(names, u.name)
		}
		return nil, &JournalError{OperationID: operationID, OperationKind: firstEventKind(events), VerifiedSeq: len(events), Files: names, Cause: scan.undecodable[0].cause}
	}
	return events, nil
}

func firstEventKind(verified []JournalEvent) string {
	if len(verified) == 0 {
		return ""
	}
	return verified[0].Record.OperationKind
}

func journalDigest(events []JournalEvent) (string, error) {
	hash := sha256.New()
	for _, event := range events {
		data, err := marshalJSON(event)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

func marshalJSON(value any) ([]byte, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func marshalEnvelope(recordType string, payload any) ([]byte, error) {
	payloadData, err := marshalJSON(payload)
	if err != nil {
		return nil, err
	}
	return persistedrecord.MarshalEnvelope(persistedrecord.Envelope{
		RecordType:    recordType,
		RecordVersion: recordEnvelopeVersion,
		Payload:       payloadData,
	})
}

func decodeSnapshot(data []byte) (Snapshot, error) {
	if snapshot, ok, err := decodeEnvelope[Snapshot](data, RecordTypeOperation); ok {
		return snapshot, err
	}
	var snapshot Snapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

// DecodeJournalEvent decodes one published journal file. An event's identity
// and sequence come from its content; the file name carries only the sequence.
func DecodeJournalEvent(data []byte) (JournalEvent, error) {
	if event, ok, err := decodeEnvelope[JournalEvent](data, RecordTypeJournal); ok {
		return event, err
	}
	var event JournalEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return JournalEvent{}, err
	}
	return event, nil
}

func decodeEnvelope[T any](data []byte, recordType string) (T, bool, error) {
	var zero T
	if !looksLikeEnvelope(data) {
		return zero, false, nil
	}
	envelope, err := persistedrecord.DecodeEnvelope(data)
	if err != nil {
		return zero, true, err
	}
	if envelope.RecordType != recordType {
		return zero, true, fmt.Errorf("%w: got %s/v%d, want %s/v%d", persistedrecord.ErrUnsupportedRecord, envelope.RecordType, envelope.RecordVersion, recordType, recordEnvelopeVersion)
	}
	if envelope.RecordVersion != recordEnvelopeVersion {
		return zero, true, fmt.Errorf("%w: %s/v%d", persistedrecord.ErrUnsupportedRecord, envelope.RecordType, envelope.RecordVersion)
	}
	payload, err := persistedrecord.DecodePayload[T](envelope)
	return payload, true, err
}

func looksLikeEnvelope(data []byte) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return false
	}
	if _, ok := fields["recordType"]; ok {
		return true
	}
	if _, ok := fields["recordVersion"]; ok {
		return true
	}
	if _, ok := fields["payload"]; ok {
		return true
	}
	return false
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := ensureDirMode(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	dirHandle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer dirHandle.Close()
	return dirHandle.Sync()
}

func writeFileNoReplace(path string, data []byte, mode os.FileMode, dirMode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := ensureDirMode(dir, dirMode); err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists", path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Link(tmpPath, path); err != nil {
		return err
	}
	if err := fsyncDir(dir); err != nil {
		return err
	}
	cleanup = false
	_ = os.Remove(tmpPath)
	return nil
}

func ensureDir(dir string) error {
	return ensureDirMode(dir, 0o755)
}

func ensureDirMode(dir string, mode os.FileMode) error {
	dir = filepath.Clean(dir)
	existing := dir
	for {
		info, err := os.Stat(existing)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("%s exists and is not a directory", existing)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return err
		}
		existing = parent
	}
	if err := os.MkdirAll(dir, mode); err != nil {
		return err
	}
	if err := os.Chmod(dir, mode); err != nil {
		return err
	}
	for current := dir; ; current = filepath.Dir(current) {
		if err := fsyncDir(current); err != nil {
			return err
		}
		if current == existing {
			break
		}
	}
	return nil
}

func withOperationLock(dir string, create bool, fn func() (OperationRecord, error)) (OperationRecord, error) {
	if create {
		if err := ensureDirMode(filepath.Dir(dir), 0o750); err != nil {
			return OperationRecord{}, err
		}
		if err := ensureDirMode(dir, 0o700); err != nil {
			return OperationRecord{}, err
		}
	} else {
		info, err := os.Stat(dir)
		if err != nil {
			return OperationRecord{}, err
		}
		if !info.IsDir() {
			return OperationRecord{}, fmt.Errorf("%s exists and is not a directory", dir)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return OperationRecord{}, err
		}
	}
	lockPath := filepath.Join(dir, ".lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return OperationRecord{}, fmt.Errorf("open operation lock: %w", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return OperationRecord{}, fmt.Errorf("lock operation: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	return fn()
}

func fsyncDir(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}

func cleanSegment(name string, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	if strings.Contains(value, "/") || strings.Contains(value, "\\") || value == "." || value == ".." || strings.Contains(value, "..") {
		return "", fmt.Errorf("%s must be a clean path segment", name)
	}
	return value, nil
}

func cleanEventID(value string, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		value = fallback
	}
	value = strings.ReplaceAll(value, " ", "-")
	value = strings.ReplaceAll(value, "_", "-")
	return value
}

func appendMissingStrings(values []string, additions ...string) []string {
	seen := make(map[string]struct{}, len(values)+len(additions))
	for _, value := range values {
		seen[value] = struct{}{}
	}
	for _, value := range additions {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		values = append(values, value)
		seen[value] = struct{}{}
	}
	return values
}

func hasPrefix(values []string, prefix []string) bool {
	if len(values) < len(prefix) {
		return false
	}
	for i := range prefix {
		if values[i] != prefix[i] {
			return false
		}
	}
	return true
}

func hasPrefixMarkers(values []PreExecMutationMarker, prefix []PreExecMutationMarker) bool {
	if len(values) < len(prefix) {
		return false
	}
	for i := range prefix {
		if !reflect.DeepEqual(values[i], prefix[i]) {
			return false
		}
	}
	return true
}

func hasPrefixArtifacts(values []DiagnosticArtifact, prefix []DiagnosticArtifact) bool {
	if len(values) < len(prefix) {
		return false
	}
	for i := range prefix {
		if !reflect.DeepEqual(values[i], prefix[i]) {
			return false
		}
	}
	return true
}

func hasExistingJournal(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") && !strings.HasPrefix(entry.Name(), ".") {
			return true
		}
	}
	return false
}

func validateArtifactPath(path string) error {
	path = strings.TrimSpace(path)
	if filepath.IsAbs(path) {
		return fmt.Errorf("diagnostic artifact path must be relative")
	}
	cleaned := filepath.ToSlash(filepath.Clean(path))
	if cleaned != path || !strings.HasPrefix(cleaned, "attachments/") || strings.Contains(cleaned, "..") {
		return fmt.Errorf("diagnostic artifact path must be under attachments")
	}
	return nil
}

func validateBootstrapRequest(request BootstrapRequest) error {
	if request.ExternalWorker && request.SystemRole != "worker" {
		return fmt.Errorf("external bootstrap requires worker systemRole")
	}
	if strings.TrimSpace(request.InventoryNodeName) == "" {
		return fmt.Errorf("bootstrapRequest inventoryNodeName is required")
	}
	switch strings.TrimSpace(request.SystemRole) {
	case "control-plane", "worker":
	default:
		return fmt.Errorf("bootstrapRequest systemRole must be control-plane or worker")
	}
	if strings.TrimSpace(request.KubernetesPayloadVersion) == "" {
		return fmt.Errorf("bootstrapRequest kubernetesPayloadVersion is required")
	}
	if (strings.TrimSpace(request.KubernetesBundleSource) == "") != (strings.TrimSpace(request.KubernetesBundleRef) == "") {
		return fmt.Errorf("bootstrapRequest kubernetesBundleSource and kubernetesBundleRef must be set together")
	}
	if strings.TrimSpace(request.KubernetesBundleManifestDigest) != "" {
		if err := validateSHA256Digest("bootstrapRequest kubernetesBundleManifestDigest", request.KubernetesBundleManifestDigest); err != nil {
			return err
		}
	}
	if strings.TrimSpace(request.KubernetesSysextPayloadDigest) != "" {
		if err := validateSHA256Digest("bootstrapRequest kubernetesSysextPayloadDigest", request.KubernetesSysextPayloadDigest); err != nil {
			return err
		}
	}
	if strings.TrimSpace(request.BootstrapProfileRef) == "" {
		return fmt.Errorf("bootstrapRequest bootstrapProfileRef is required")
	}
	identityFields := 0
	for _, value := range []string{request.KubernetesIdentityCluster, request.KubernetesIdentityFingerprint, request.KubernetesIdentityDigest} {
		if strings.TrimSpace(value) != "" {
			identityFields++
		}
	}
	if identityFields != 0 && identityFields != 3 {
		return fmt.Errorf("bootstrapRequest Kubernetes identity cluster, fingerprint, and digest must be set together")
	}
	if identityFields == 3 {
		if request.SystemRole != "control-plane" {
			return fmt.Errorf("bootstrapRequest Kubernetes identity is only valid for a control-plane node")
		}
		if err := validateSHA256Digest("bootstrapRequest kubernetesIdentityFingerprint", request.KubernetesIdentityFingerprint); err != nil {
			return err
		}
		if err := validateSHA256Digest("bootstrapRequest kubernetesIdentityDigest", request.KubernetesIdentityDigest); err != nil {
			return err
		}
	}
	return nil
}

func validateConfigApplyRequest(request ConfigApplyRequest) error {
	switch strings.TrimSpace(request.ApplyMode) {
	case "auto", "live", "next-boot":
	default:
		return fmt.Errorf("configApplyRequest applyMode must be auto, live, or next-boot")
	}
	if strings.TrimSpace(request.CandidateGenerationID) != "" {
		if _, err := cleanSegment("configApplyRequest candidateGenerationID", request.CandidateGenerationID); err != nil {
			return err
		}
	}
	inline := strings.TrimSpace(request.ConfigYAML) != ""
	persisted := strings.TrimSpace(request.ConfigYAMLPath) != "" || strings.TrimSpace(request.ConfigYAMLSHA256) != ""
	if inline == persisted {
		return fmt.Errorf("configApplyRequest must contain exactly one of configYAML or persisted configYAML metadata")
	}
	if persisted {
		path := strings.TrimSpace(request.ConfigYAMLPath)
		cleanPath := filepath.Clean(path)
		if cleanPath != path || filepath.Dir(cleanPath) != "/var/lib/katl/artifacts/config-apply" {
			return fmt.Errorf("configApplyRequest configYAMLPath must be under /var/lib/katl/artifacts/config-apply")
		}
		if err := validateSHA256Hex("configApplyRequest configYAMLSHA256", request.ConfigYAMLSHA256); err != nil {
			return err
		}
	}
	if err := disk.ValidateDestructiveVolumeAcknowledgementKeys(request.DestructiveStorageAcknowledgements); err != nil {
		return fmt.Errorf("configApplyRequest: %w", err)
	}
	if err := disk.ValidateVolumeRebindKeys(request.VolumeRebinds); err != nil {
		return fmt.Errorf("configApplyRequest: %w", err)
	}
	return nil
}

func validateKubeadmControlPlaneConfig(request KubeadmControlPlaneConfig) error {
	if request.Component != "control-plane" && request.Component != "kubelet" && request.Component != "kube-proxy" {
		return fmt.Errorf("kubeadmControlPlaneConfig component must be control-plane, kubelet, or kube-proxy")
	}
	switch request.ReadinessRequirement {
	case "", "ready", "cni-uninitialized":
	default:
		return fmt.Errorf("kubeadmControlPlaneConfig readiness requirement is invalid")
	}
	required := map[string]string{
		"rolloutID": request.RolloutID,
		"nodeName":  request.NodeName, "desiredGenerationID": request.DesiredGenerationID,
		"configName": request.ConfigName, "configPath": request.ConfigPath,
		"kubernetesPayloadVersion": request.KubernetesPayloadVersion,
	}
	if request.ExternalWorker {
		if request.Component != "kubelet" || request.CoordinatorUpload || request.CoordinatorNode != "" {
			return fmt.Errorf("external worker configuration must remain local to kubelet")
		}
	} else {
		required["coordinatorNode"] = request.CoordinatorNode
	}
	for name, value := range required {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("kubeadmControlPlaneConfig %s is required", name)
		}
	}
	if request.NodeCount < 1 || request.NodePosition < 1 || request.NodePosition > request.NodeCount {
		return fmt.Errorf("kubeadmControlPlaneConfig node position must identify one node in the rollout")
	}
	if filepath.Base(request.ConfigName) != request.ConfigName || request.ConfigPath != kubeadmconfig.ConfigPath(request.ConfigName) {
		return fmt.Errorf("kubeadmControlPlaneConfig config path is invalid")
	}
	for name, value := range map[string]string{
		"desired config":     request.DesiredConfigSHA256,
		"kubernetes payload": request.KubernetesPayloadSHA256,
	} {
		if err := validateSHA256Hex("kubeadmControlPlaneConfig "+name, value); err != nil {
			return err
		}
	}
	for name, value := range map[string]string{
		"expected live config": request.ExpectedLiveConfigSHA256,
		"snapshot":             request.SnapshotDigest,
		"captured member list": request.CapturedMemberListDigest,
	} {
		if strings.TrimSpace(value) != "" {
			if err := validateSHA256Hex("kubeadmControlPlaneConfig "+name, value); err != nil {
				return err
			}
		}
	}
	if strings.TrimSpace(request.SnapshotCreatedAt) != "" {
		if _, err := time.Parse(time.RFC3339, request.SnapshotCreatedAt); err != nil {
			return fmt.Errorf("kubeadmControlPlaneConfig snapshotCreatedAt must be RFC3339: %w", err)
		}
	}
	for name, digest := range request.BeforeManifestSHA256 {
		if err := validateSHA256Hex("kubeadmControlPlaneConfig before manifest "+name, digest); err != nil {
			return err
		}
	}
	for name, digest := range request.AfterManifestSHA256 {
		if err := validateSHA256Hex("kubeadmControlPlaneConfig after manifest "+name, digest); err != nil {
			return err
		}
	}
	for name, digest := range map[string]string{
		"before kubelet config": request.BeforeKubeletConfigSHA256,
		"after kubelet config":  request.AfterKubeletConfigSHA256,
	} {
		if strings.TrimSpace(digest) != "" {
			if err := validateSHA256Hex("kubeadmControlPlaneConfig "+name, digest); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateKubernetesSysextUpdate(request KubernetesSysextUpdate) error {
	if request.ExternalWorker && (request.UpgradeRole != "worker" || request.APIServerVersion == "") {
		return fmt.Errorf("external Kubernetes upgrade requires a worker role and observed API server version")
	}
	if strings.TrimSpace(request.TargetPayloadVersion) == "" {
		return fmt.Errorf("kubernetesSysextUpdate targetPayloadVersion is required")
	}
	hasBundleSource := strings.TrimSpace(request.KubernetesBundleSource) != ""
	hasBundleRef := strings.TrimSpace(request.KubernetesBundleRef) != ""
	if hasBundleSource != hasBundleRef {
		return fmt.Errorf("kubernetesSysextUpdate bundle source and ref must be provided together")
	}
	if hasBundleSource {
		parsed, err := url.Parse(request.KubernetesBundleSource)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return fmt.Errorf("kubernetesSysextUpdate bundle source must be an HTTPS URL")
		}
	}
	hasTargetPath := strings.TrimSpace(request.TargetSysextPath) != ""
	hasTargetDigest := strings.TrimSpace(request.TargetSysextSHA256) != ""
	if hasTargetPath != hasTargetDigest || !hasBundleSource && !hasTargetPath {
		return fmt.Errorf("kubernetesSysextUpdate requires a bundle reference or a target sysext path and digest")
	}
	if hasTargetDigest {
		if err := validateSHA256Hex("kubernetesSysextUpdate targetSysext", strings.TrimSpace(request.TargetSysextSHA256)); err != nil {
			return err
		}
	}
	if strings.TrimSpace(request.BundleManifestDigest) != "" {
		if err := validateSHA256Digest("kubernetesSysextUpdate bundle manifest", request.BundleManifestDigest); err != nil {
			return err
		}
	}
	if strings.TrimSpace(request.UpgradeRole) == "" {
		return nil
	}
	if _, err := cleanSegment("kubernetesSysextUpdate candidateGenerationID", request.CandidateGenerationID); err != nil {
		return err
	}
	switch request.UpgradeRole {
	case "apply", "control-plane", "worker":
	default:
		return fmt.Errorf("kubernetesSysextUpdate upgradeRole must be apply, control-plane, or worker")
	}
	required := map[string]string{"sourcePayloadVersion": request.SourcePayloadVersion}
	for name, value := range required {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("kubernetesSysextUpdate %s is required", name)
		}
	}
	hasSnapshot := strings.TrimSpace(request.SnapshotRef) != "" || strings.TrimSpace(request.SnapshotDigest) != "" || strings.TrimSpace(request.SnapshotStorageLocation) != ""
	if hasSnapshot {
		if strings.TrimSpace(request.SnapshotRef) == "" || strings.TrimSpace(request.SnapshotDigest) == "" {
			return fmt.Errorf("kubernetesSysextUpdate snapshot ref and digest must be provided together")
		}
		if err := validateSHA256Hex("kubernetesSysextUpdate snapshot", request.SnapshotDigest); err != nil {
			return err
		}
	}
	if request.UpgradeRole != "worker" && hasSnapshot {
		for name, value := range map[string]string{"snapshotCreatedAt": request.SnapshotCreatedAt, "capturedMemberListDigest": request.CapturedMemberListDigest, "snapshotStorageLocation": request.SnapshotStorageLocation, "snapshotOperatorIdentity": request.SnapshotOperatorIdentity} {
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("kubernetesSysextUpdate %s is required with snapshot evidence", name)
			}
		}
		if err := validateSHA256Hex("kubernetesSysextUpdate member list", request.CapturedMemberListDigest); err != nil {
			return err
		}
		if _, err := time.Parse(time.RFC3339, request.SnapshotCreatedAt); err != nil {
			return fmt.Errorf("kubernetesSysextUpdate snapshotCreatedAt must be RFC3339: %w", err)
		}
	}
	return nil
}

func validateKubeadmUpgradeEvidence(evidence *KubeadmUpgradeEvidence) error {
	if evidence == nil {
		return fmt.Errorf("executable kubeadm-upgrade operation requires kubeadmUpgradeEvidence")
	}
	if evidence.TargetKubeadmAccessMode != "operation-private-sysext" {
		return fmt.Errorf("kubeadmUpgradeEvidence targetKubeadmAccessMode must be operation-private-sysext")
	}
	if evidence.KubeletActivationGate != "operation-released-target-kubelet" {
		return fmt.Errorf("kubeadmUpgradeEvidence kubeletActivationGate must be operation-released-target-kubelet")
	}
	if evidence.SourceKubeletPolicy != "keep-running" {
		return fmt.Errorf("kubeadmUpgradeEvidence sourceKubeletPolicy must be keep-running")
	}
	if evidence.GlobalTargetActiveBeforeKubeadm {
		return fmt.Errorf("kubeadmUpgradeEvidence cannot globally activate target sysext before kubeadm")
	}
	return nil
}

func ValidateDestructiveReset(request DestructiveReset) error {
	if strings.TrimSpace(request.InventoryNodeName) == "" {
		return fmt.Errorf("destructiveResetRequest inventoryNodeName is required")
	}
	switch strings.TrimSpace(request.ResetScope) {
	case "cluster", "node":
	default:
		return fmt.Errorf("destructiveResetRequest resetScope must be cluster or node")
	}
	if strings.TrimSpace(request.TargetGenerationID) != "" {
		if _, err := cleanSegment("destructiveResetRequest targetGenerationID", request.TargetGenerationID); err != nil {
			return err
		}
	}
	if !request.DiscardClusterIdentity {
		return fmt.Errorf("destructiveResetRequest discardClusterIdentity must be true")
	}
	for i, surface := range request.WipeSurfaces {
		if strings.TrimSpace(surface) == "" {
			return fmt.Errorf("destructiveResetRequest wipeSurfaces[%d] is empty", i)
		}
	}
	return nil
}

func ValidateHostUpgrade(request HostUpgrade) error {
	if (strings.TrimSpace(request.ImageURL) == "") == (strings.TrimSpace(request.ImageLocalRef) == "") {
		return fmt.Errorf("hostUpgradeRequest requires exactly one imageURL or imageLocalRef")
	}
	if strings.TrimSpace(request.ImageURL) != "" {
		parsed, err := url.Parse(request.ImageURL)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return fmt.Errorf("hostUpgradeRequest imageURL must be an HTTPS URL without credentials, query, or fragment")
		}
	}
	if strings.TrimSpace(request.ImageLocalRef) != "" {
		ref := filepath.ToSlash(filepath.Clean(request.ImageLocalRef))
		if filepath.IsAbs(request.ImageLocalRef) || ref != request.ImageLocalRef || ref == "." || ref == ".." || strings.HasPrefix(ref, "../") {
			return fmt.Errorf("hostUpgradeRequest imageLocalRef must be a clean relative path")
		}
	}
	if strings.TrimSpace(request.ImageSHA256) != "" {
		if err := validateSHA256Hex("hostUpgradeRequest image", strings.TrimSpace(request.ImageSHA256)); err != nil {
			return err
		}
	}
	if _, err := cleanSegment("hostUpgradeRequest candidateGenerationID", request.CandidateGenerationID); err != nil {
		return err
	}
	return nil
}

func ValidateEtcdMemberRemove(request EtcdMemberRemove) error {
	if strings.TrimSpace(request.TargetNodeName) == "" {
		return fmt.Errorf("etcdMemberRemoveRequest targetNodeName is required")
	}
	for name, value := range map[string]string{
		"targetMemberID":    request.TargetMemberID,
		"expectedClusterID": request.ExpectedClusterID,
	} {
		value = strings.TrimSpace(value)
		if value == "" {
			return fmt.Errorf("etcdMemberRemoveRequest %s is required", name)
		}
		if _, err := strconv.ParseUint(value, 16, 64); err != nil {
			return fmt.Errorf("etcdMemberRemoveRequest %s must be a hexadecimal etcd ID", name)
		}
	}
	peer, err := url.Parse(strings.TrimSpace(request.TargetPeerURL))
	if err != nil || peer.Scheme != "https" || peer.Host == "" || peer.Path != "" || peer.RawQuery != "" || peer.Fragment != "" {
		return fmt.Errorf("etcdMemberRemoveRequest targetPeerURL must be an HTTPS origin")
	}
	if request.ExpectedMemberCount < 2 {
		return fmt.Errorf("etcdMemberRemoveRequest expectedMemberCount must be at least 2")
	}
	return nil
}

func validateOptionalEnum(name string, value string, allowed ...string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	for _, candidate := range allowed {
		if value == candidate {
			return nil
		}
	}
	return fmt.Errorf("unsupported operation %s %q", name, value)
}

func validateSHA256Hex(name string, value string) error {
	if len(value) != sha256.Size*2 {
		return fmt.Errorf("%s SHA-256 must be %d lowercase hex characters", name, sha256.Size*2)
	}
	if value != strings.ToLower(value) {
		return fmt.Errorf("%s SHA-256 must be lowercase hex", name)
	}
	if _, err := hex.DecodeString(value); err != nil {
		return fmt.Errorf("%s SHA-256 is invalid: %w", name, err)
	}
	return nil
}

func validateSHA256Digest(name string, value string) error {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "sha256:") {
		return fmt.Errorf("%s must start with sha256:", name)
	}
	return validateSHA256Hex(name, strings.TrimPrefix(value, "sha256:"))
}

func mutatingPhase(phase string) bool {
	phase = strings.ToLower(strings.TrimSpace(phase))
	return strings.Contains(phase, "kubeadm") || strings.Contains(phase, "kubectl") || strings.Contains(phase, "etcd-running")
}

func mutatingOperationKind(kind string) bool {
	kind = strings.ToLower(strings.TrimSpace(kind))
	return strings.Contains(kind, "bootstrap") || strings.Contains(kind, "join") || strings.Contains(kind, "kubeadm") || strings.Contains(kind, "etcd") || strings.Contains(kind, "destructive-reset")
}
