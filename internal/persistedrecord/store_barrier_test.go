package persistedrecord_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

var storeTime = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

// barrierProbe records each barrier call and the journal events that existed
// when it ran, so a test can tell a barrier before the event from one after.
type barrierProbe struct {
	store  operation.Store
	id     string
	err    error
	calls  int
	events []int
}

func probeBarrier(t *testing.T, store operation.Store, id string) *barrierProbe {
	t.Helper()
	probe := &barrierProbe{store: store, id: id}
	persistedrecord.InterceptSyncFilesystem(t, func(path string) error {
		probe.calls++
		entries, err := os.ReadDir(filepath.Join(store.Root, id, "journal"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("read journal during the barrier: %v", err)
		}
		probe.events = append(probe.events, len(entries))
		if !strings.HasPrefix(path, store.Root) {
			t.Errorf("barrier on %s, want a path on the operation store's filesystem", path)
		}
		return probe.err
	})
	return probe
}

func newStore(t *testing.T) operation.Store {
	t.Helper()
	store, err := operation.NewStore(filepath.Join(t.TempDir(), "var/lib/katl/operations"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func bootstrapRecord(id string) operation.OperationRecord {
	return operation.OperationRecord{
		OperationID: id, OperationKind: "bootstrap-join-worker", Scope: "kubeadm-state", Actor: "test",
		RequestDigest: "sha256:" + strings.Repeat("1", 64), Phase: "accepted",
		PhasePlan:     []string{"accepted", "kubeadm-join", "configure-local-api-access", "post-kubeadm-health", "record-operation-complete"},
		ResourceLocks: []string{"generation-state.lock", "kubeadm-state.lock"}, PreviousGenerationID: "0", CandidateGenerationID: "1",
	}
}

func controlPlaneConfigRecord(id string) operation.OperationRecord {
	record := bootstrapRecord(id)
	record.OperationKind = "kubeadm-control-plane-config"
	record.KubeadmControlPlaneConfig = &operation.KubeadmControlPlaneConfig{
		Component: "control-plane", RolloutID: "rollout-1", NodePosition: 1, NodeCount: 3, CoordinatorNode: "cp-3", NodeName: "cp-1",
		DesiredGenerationID: "generation-1", ConfigName: "control-plane", ConfigPath: "/etc/katl/kubeadm/control-plane/config.yaml",
		DesiredConfigSHA256: strings.Repeat("a", 64), ExpectedLiveConfigSHA256: strings.Repeat("b", 64),
		KubernetesPayloadVersion: "v1.36.0", KubernetesPayloadSHA256: strings.Repeat("c", 64),
		SupportedFieldDelta: []string{"ClusterConfiguration.apiServer.extraArgs.profiling=false"},
		SnapshotRef:         "snapshot-1", SnapshotDigest: strings.Repeat("d", 64), SnapshotRevision: "42",
		CapturedMemberListDigest: strings.Repeat("e", 64), SourceEtcdVersion: "3.6.5", SnapshotCreatedAt: "2026-07-11T12:00:00Z",
		SnapshotStorageLocation: "/var/lib/katl/etcd-snapshots/snapshot-1.db", SnapshotOperatorIdentity: "operator-a",
	}
	return record
}

func create(t *testing.T, store operation.Store, record operation.OperationRecord) operation.OperationRecord {
	t.Helper()
	created, err := store.Create(record, "accepted", storeTime)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	return created
}

// A completed phase is published only after the barrier, and the published
// claim is then readable through the store.
func TestStoreBarrierBeforeCompletedPhase(t *testing.T) {
	store := newStore(t)
	created := create(t, store, bootstrapRecord("join-1"))
	probe := probeBarrier(t, store, created.OperationID)

	if _, err := store.Update(created.OperationID, "kubeadm-join-complete", "child-process-complete", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = "kubeadm-join"
		record.CompletePhase("kubeadm-join")
		return record, nil
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	if probe.calls == 0 {
		t.Fatal("the barrier did not run before a completed phase was published")
	}
	for _, events := range probe.events {
		if events != 1 {
			t.Fatalf("the barrier ran with %d journal events, want only the accepted event", events)
		}
	}
	read, err := store.Read(created.OperationID)
	if err != nil || !reflect.DeepEqual(read.CompletedPhases, []string{"kubeadm-join"}) {
		t.Fatalf("Read() = %v, %v; want the completed phase", read.CompletedPhases, err)
	}
	events, err := store.EventsAfter(created.OperationID, 1)
	if err != nil || len(events) != 1 || events[0].EventType != "child-process-complete" {
		t.Fatalf("EventsAfter() = %d events, %v; want the completion event", len(events), err)
	}
}

func TestStoreBarrierCells(t *testing.T) {
	for _, tt := range []struct {
		name    string
		record  func() operation.OperationRecord
		create  bool // the cell is the Create itself
		mutate  func(*operation.OperationRecord)
		barrier bool
	}{
		{
			name:   "evidence-only completion",
			record: func() operation.OperationRecord { return controlPlaneConfigRecord("config-1") },
			mutate: func(r *operation.OperationRecord) {
				r.KubeadmControlPlaneConfig.BeforeManifestSHA256 = map[string]string{"etcd.yaml": strings.Repeat("f", 64)}
				r.Phase = "manifest-backup-complete"
				r.CompletePhase("manifest-backup-complete")
			},
			barrier: true,
		},
		{
			name:   "terminal success without a phase append",
			record: func() operation.OperationRecord { return bootstrapRecord("success-1") },
			mutate: func(r *operation.OperationRecord) {
				completed := storeTime
				r.CompletedAt, r.Terminal, r.Result = &completed, true, operation.ResultSucceeded
			},
			barrier: true,
		},
		{
			name:    "phase start without completion",
			record:  func() operation.OperationRecord { return bootstrapRecord("progress-1") },
			mutate:  func(r *operation.OperationRecord) { r.Phase, r.NextAction = "post-kubeadm-health", "validate" },
			barrier: false,
		},
		{
			name: "continuation create with inherited phases",
			record: func() operation.OperationRecord {
				record := bootstrapRecord("continue-1")
				record.Phase = "configure-local-api-access"
				record.CompletedPhases = []string{"accepted", "prepare-bootstrap-runtime", "kubeadm-join"}
				return record
			},
			create:  true,
			barrier: true,
		},
		{
			name:    "ordinary acceptance create",
			record:  func() operation.OperationRecord { return bootstrapRecord("accept-1") },
			create:  true,
			barrier: false,
		},
		{
			name: "acceptance create carrying only the accepted phase",
			record: func() operation.OperationRecord {
				record := bootstrapRecord("accept-2")
				record.CompletedPhases = []string{"accepted"}
				return record
			},
			create:  true,
			barrier: false,
		},
		{
			name: "refusal create",
			record: func() operation.OperationRecord {
				record := bootstrapRecord("refused-1")
				completed := storeTime
				record.Phase = "kubeadm-upgrade-refused"
				record.CompletedPhases = []string{"accepted", "kubeadm-upgrade-refused"}
				record.Terminal, record.Result, record.CompletedAt = true, "kubeadm-upgrade-refused", &completed
				return record
			},
			create:  true,
			barrier: false,
		},
		{
			name: "no-op success create",
			record: func() operation.OperationRecord {
				record := bootstrapRecord("noop-1")
				completed := storeTime
				record.CompletedPhases = []string{"accepted", "kubeadm-upgrade-noop"}
				record.Terminal, record.Result, record.CompletedAt = true, operation.ResultSucceeded, &completed
				return record
			},
			create:  true,
			barrier: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newStore(t)
			record := tt.record()
			if !tt.create {
				record = create(t, store, record)
			}
			probe := probeBarrier(t, store, record.OperationID)

			var err error
			if tt.create {
				_, err = store.Create(record, "accepted", storeTime)
			} else {
				_, err = store.Update(record.OperationID, "cell", "cell", func(next operation.OperationRecord) (operation.OperationRecord, error) {
					tt.mutate(&next)
					return next, nil
				})
			}
			if err != nil {
				t.Fatalf("write error = %v", err)
			}
			if got := probe.calls > 0; got != tt.barrier {
				t.Fatalf("barrier ran = %v, want %v", got, tt.barrier)
			}
		})
	}
}

// A failure is not a claim: it is written while the barrier is failing, so a
// broken disk cannot strand the operation in a non-terminal state.
func TestStoreWritesFailureWithoutBarrier(t *testing.T) {
	store := newStore(t)
	created := create(t, store, bootstrapRecord("failure-1"))
	probe := probeBarrier(t, store, created.OperationID)
	probe.err = errors.New("syncfs: input/output error")

	failed, err := store.Update(created.OperationID, "failed", "failed", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.ExternalMutationStarted = true
		record.Fail(storeTime, "the state disk reported a write error", "retry")
		return record, nil
	})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if probe.calls != 0 {
		t.Fatalf("a failure ran the barrier %d times", probe.calls)
	}
	if !failed.Terminal || failed.Result != operation.ResultFailedNeedsRepair {
		t.Fatalf("failure record = terminal %v result %q", failed.Terminal, failed.Result)
	}
}

// When the barrier fails, the claim is not written anywhere: not as a
// journal event, not as a snapshot, and not in a rebuild from the journal.
func TestStoreRefusesClaimWhenBarrierFails(t *testing.T) {
	store := newStore(t)
	created := create(t, store, bootstrapRecord("refused-claim-1"))
	dir := filepath.Join(store.Root, created.OperationID)
	snapshotBefore, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	probe := probeBarrier(t, store, created.OperationID)
	probe.err = errors.New("syncfs: input/output error")

	_, err = store.Update(created.OperationID, "kubeadm-join-complete", "child-process-complete", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.CompletePhase("kubeadm-join")
		return record, nil
	})

	if !errors.Is(err, operation.ErrStateNotDurable) {
		t.Fatalf("Update() error = %v, want ErrStateNotDurable", err)
	}
	var notDurable *operation.StateNotDurableError
	if !errors.As(err, &notDurable) || notDurable.Phase != "kubeadm-join" {
		t.Fatalf("Update() error = %#v, want the unrecorded phase kubeadm-join", err)
	}
	journal, err := os.ReadDir(filepath.Join(dir, "journal"))
	if err != nil || len(journal) != 1 {
		t.Fatalf("journal holds %d events (%v), want only the accepted event", len(journal), err)
	}
	snapshotAfter, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if err != nil || string(snapshotAfter) != string(snapshotBefore) {
		t.Fatalf("record.json changed after a refused claim (%v)", err)
	}
	if err := os.Remove(filepath.Join(dir, "record.json")); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := store.Read(created.OperationID)
	if err != nil || !reflect.DeepEqual(rebuilt, created) {
		t.Fatalf("rebuild from the journal = %+v, %v; want the previous record %+v", rebuilt, err, created)
	}
}
