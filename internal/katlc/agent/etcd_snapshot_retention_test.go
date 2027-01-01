package agent

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/apivip"
	"github.com/katl-dev/katl/internal/installer/operation"
)

func TestPruneUpgradeSnapshots(t *testing.T) {
	root := t.TempDir()
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	directory := filepath.Join(root, "var/lib/etcd/katl-snapshots")

	// Names sort opposite to age, so ordering by name instead of time fails.
	for name, age := range map[string]time.Duration{
		"kubeadm-upgrade-a.db":         7 * time.Hour,
		"kubeadm-upgrade-b.db":         6 * time.Hour,
		"kubeadm-upgrade-c.db":         5 * time.Hour,
		"kubeadm-upgrade-prepare-d.db": 4 * time.Hour,
		"kubeadm-upgrade-prepare-e.db": 3 * time.Hour,
		"kubeadm-upgrade-y.db":         2 * time.Hour,
		"kubeadm-upgrade-z.db":         1 * time.Hour,
		"manual-20260101T000000Z.db":   48 * time.Hour,
		"kubeadm-upgrade-h.db.part":    48 * time.Hour,
		// Earlier releases saved directly in the etcd data directory.
		"../katl-upgrade-kubeadm-upgrade-old.db": 48 * time.Hour,
		"../katl-upgrade-kubeadm-upgrade-f.db":   48 * time.Hour,
		"../katl-upgrade-notes.db":               48 * time.Hour,
		// Snapshots move here, and share one bound with the older locations.
		"../../katl/etcd-snapshots/kubeadm-upgrade-n.db": 90 * time.Minute,
	} {
		path := filepath.Join(directory, name)
		writeTestFile(t, path, "snapshot")
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}

	for _, record := range []struct {
		id       string
		snapshot string
		terminal bool
		recovery bool
	}{
		{id: "active", snapshot: "kubeadm-upgrade-a.db"},
		{id: "recovery", snapshot: "kubeadm-upgrade-c.db", terminal: true, recovery: true},
		{id: "done", snapshot: "kubeadm-upgrade-b.db", terminal: true},
		{id: "legacy", snapshot: "../katl-upgrade-kubeadm-upgrade-f.db"},
	} {
		update := &operation.KubernetesSysextUpdate{TargetPayloadVersion: "v1.36.2", TargetSysextPath: "/var/lib/katl/artifacts/kubernetes.raw", TargetSysextSHA256: strings.Repeat("b", 64), TargetSysextSize: 1, CandidateGenerationID: "gen1", UpgradeRole: "apply", SourcePayloadVersion: "v1.36.1", SnapshotRef: "pre-" + record.id, SnapshotDigest: strings.Repeat("c", 64), SnapshotCreatedAt: now.Format(time.RFC3339), CapturedMemberListDigest: strings.Repeat("d", 64), SnapshotStorageLocation: path.Join("/var/lib/etcd/katl-snapshots", record.snapshot), SnapshotOperatorIdentity: "operator"}
		created := operation.OperationRecord{OperationID: record.id, OperationKind: OperationKindKubeadmUpgradePrepare, Scope: "kubeadm-state", RequestDigest: strings.Repeat("a", 64), Phase: "accepted", KubernetesSysextUpdate: update, KubeadmUpgradeEvidence: &operation.KubeadmUpgradeEvidence{TargetKubeadmAccessMode: kubeadmAccessOperationPrivate, KubeletActivationGate: kubeletGateOperationReleased, KubeletGateState: "locked", SourceKubeletPolicy: "keep-running"}}
		if record.terminal {
			created.Terminal = true
			created.RecoveryRequired = record.recovery
			created.Result = operation.ResultSucceeded
			if record.recovery {
				created.Result = operation.ResultFailedNeedsRepair
			}
			created.CompletedAt = &now
		}
		if _, err := store.Create(created, "accepted", now); err != nil {
			t.Fatal(err)
		}
	}

	executor := NewExecutor(root, store, "agent-test")
	retained, err := executor.pruneUpgradeRecoveryPoints()
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"/var/lib/etcd/katl-snapshots/kubeadm-upgrade-z.db",
		"/var/lib/katl/etcd-snapshots/kubeadm-upgrade-n.db",
		"/var/lib/etcd/katl-snapshots/kubeadm-upgrade-c.db",
		"/var/lib/etcd/katl-snapshots/kubeadm-upgrade-a.db",
		"/var/lib/etcd/katl-upgrade-kubeadm-upgrade-f.db",
	}
	if !slices.Equal(retained, want) {
		t.Fatalf("retained = %v, want %v", retained, want)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	var remaining []string
	for _, entry := range entries {
		remaining = append(remaining, entry.Name())
	}
	wantRemaining := []string{"kubeadm-upgrade-a.db", "kubeadm-upgrade-c.db", "kubeadm-upgrade-z.db", "manual-20260101T000000Z.db"}
	if !slices.Equal(remaining, wantRemaining) {
		t.Fatalf("remaining files = %v, want %v", remaining, wantRemaining)
	}
	if _, err := os.Stat(filepath.Join(root, "var/lib/etcd/katl-upgrade-notes.db")); err != nil {
		t.Fatalf("operator file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "var/lib/etcd/katl-upgrade-kubeadm-upgrade-old.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("superseded legacy snapshot: %v, want removed", err)
	}
}

func TestKubeadmUpgradeRetainsNewestSnapshots(t *testing.T) {
	for _, tc := range []struct {
		role         string
		wantRetained []string
		wantFiles    []string
	}{
		{
			role:         "apply",
			wantRetained: []string{"/var/lib/etcd/katl-snapshots/kubeadm-upgrade-prepare-new.db", "/var/lib/etcd/katl-snapshots/kubeadm-upgrade-prepare-mid.db"},
			wantFiles:    []string{"kubeadm-upgrade-prepare-mid.db", "kubeadm-upgrade-prepare-new.db"},
		},
		{
			role:      "worker",
			wantFiles: []string{"kubeadm-upgrade-prepare-mid.db", "kubeadm-upgrade-prepare-new.db", "kubeadm-upgrade-prepare-old.db"},
		},
	} {
		t.Run(tc.role, func(t *testing.T) {
			root, store, record, now := kubeadmUpgradeFixture(t, tc.role)
			writeTestFile(t, filepath.Join(root, apivip.OwnershipEnabledPath), "enabled\n")
			directory := filepath.Join(root, "var/lib/etcd/katl-snapshots")
			for name, age := range map[string]time.Duration{"kubeadm-upgrade-prepare-old.db": 3 * time.Hour, "kubeadm-upgrade-prepare-mid.db": 2 * time.Hour, "kubeadm-upgrade-prepare-new.db": time.Hour} {
				path := filepath.Join(directory, name)
				writeTestFile(t, path, "snapshot")
				if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
					t.Fatal(err)
				}
			}
			var commands [][]string
			executor := newUpgradeExecutor(root, store)
			executor.Async = false
			executor.Now = func() time.Time { return now.Add(time.Minute) }
			executor.WaitBeforeKubeadm = func(context.Context, time.Duration) error { return nil }
			executor.BootMover, _ = newBootMover(t, root, "boot-1", "gen0")
			executor.RunTool = successfulUpgradeTool(&commands)

			executor.RunTool = mountingTool(executor.RunTool)
			if err := executor.Execute(context.Background(), record); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			completed, err := store.Read(record.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			if !completed.Terminal || completed.Result != operation.ResultSucceeded {
				t.Fatalf("completed operation = %+v", completed)
			}

			var retained []string
			if etcd := completed.KubeadmUpgradeEvidence.Etcd; etcd != nil {
				retained = etcd.RetainedSnapshots
			}
			if !slices.Equal(retained, tc.wantRetained) {
				t.Fatalf("retained snapshots = %v, want %v", retained, tc.wantRetained)
			}
			entries, err := os.ReadDir(directory)
			if err != nil {
				t.Fatal(err)
			}
			var files []string
			for _, entry := range entries {
				files = append(files, entry.Name())
			}
			if !slices.Equal(files, tc.wantFiles) {
				t.Fatalf("snapshot files = %v, want %v", files, tc.wantFiles)
			}
		})
	}
}

// kubeadmBackup writes a copy of the etcd data directory as kubeadm does,
// with extra files relative to that directory. Releases before v1.38 put the
// copy in etcd/; later ones put it in the backup directory itself.
func kubeadmBackup(t *testing.T, root, name, data string, modified time.Time, extra map[string]string) {
	t.Helper()
	directory := filepath.Join(root, "etc/kubernetes/tmp", name)
	writeTestFile(t, filepath.Join(directory, data, "member/snap/db"), "database")
	for file, content := range extra {
		writeTestFile(t, filepath.Join(directory, data, file), content)
	}
	if err := os.Chtimes(directory, modified, modified); err != nil {
		t.Fatal(err)
	}
}

func TestPruneKubeadmEtcdBackups(t *testing.T) {
	root := t.TempDir()
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	ago := func(hours int) time.Time { return now.Add(-time.Duration(hours) * time.Hour) }
	tmp := filepath.Join(root, "etc/kubernetes/tmp")
	writeTestFile(t, filepath.Join(root, "var/lib/etcd/katl-snapshots/manual-kept.db"), "operator")
	writeTestFile(t, filepath.Join(root, "var/lib/etcd/katl-snapshots/manual-changed.db"), "rewritten")

	// Names sort opposite to age, so ordering by name instead of time fails.
	const (
		newest       = "kubeadm-backup-etcd-2026-01-01-00-00-00"
		previous     = "kubeadm-backup-etcd-2026-02-01-00-00-00"
		katlCopies   = "kubeadm-backup-etcd-2026-03-01-00-00-00"
		operatorCopy = "kubeadm-backup-etcd-2026-04-01-00-00-00"
		onlyCopy     = "kubeadm-backup-etcd-2026-05-01-00-00-00"
		changedCopy  = "kubeadm-backup-etcd-2026-06-01-00-00-00"
		needed       = "kubeadm-backup-etcd-2026-07-01-00-00-00"
		resolved     = "kubeadm-backup-etcd-2026-08-01-00-00-00"
		empty        = "kubeadm-backup-etcd-2026-09-01-00-00-00"
		incomplete   = "kubeadm-backup-etcd-2026-10-01-00-00-00"
		renamed      = "kubeadm-backup-etcd-2026-11-01-00-00-00-keep"
	)
	kubeadmBackup(t, root, newest, "", ago(1), nil)
	kubeadmBackup(t, root, previous, "etcd", ago(2), nil)
	kubeadmBackup(t, root, katlCopies, "", ago(3), map[string]string{
		"katl-snapshots/kubeadm-upgrade-1.db":      "gone",
		"katl-snapshots/kubeadm-upgrade-2.db.part": "gone",
		"katl-upgrade-kubeadm-upgrade-3.db":        "gone",
		"katl-snapshot-export/snapshot-4.db":       "gone",
	})
	kubeadmBackup(t, root, operatorCopy, "etcd", ago(4), map[string]string{"katl-snapshots/manual-kept.db": "operator"})
	kubeadmBackup(t, root, onlyCopy, "", ago(5), map[string]string{"katl-snapshots/manual-removed.db": "operator"})
	kubeadmBackup(t, root, changedCopy, "etcd", ago(6), map[string]string{"katl-snapshots/manual-changed.db": "operator"})
	kubeadmBackup(t, root, needed, "", ago(20), nil)
	kubeadmBackup(t, root, resolved, "etcd", ago(30), nil)
	kubeadmBackup(t, root, renamed, "etcd", ago(40), nil)
	kubeadmBackup(t, root, removingPrefix+resolved, "etcd", ago(50), nil)
	writeTestFile(t, filepath.Join(tmp, incomplete, "member/wal/0.wal"), "partial")
	writeTestFile(t, filepath.Join(tmp, "kubeadm-backup-manifests-2026-01-01-00-00-00/etcd.yaml"), "manifest")
	if err := os.Mkdir(filepath.Join(tmp, empty), 0o700); err != nil {
		t.Fatal(err)
	}

	for id, window := range map[string]struct {
		recovery bool
		hours    int
	}{"failed": {recovery: true, hours: 20}, "succeeded": {hours: 30}} {
		completed := ago(window.hours).Add(time.Minute)
		record := operation.OperationRecord{OperationID: id, OperationKind: OperationKindKubeadmUpgradePrepare, Scope: "kubeadm-state", RequestDigest: strings.Repeat("a", 64), Phase: "accepted",
			Terminal: true, Result: operation.ResultSucceeded, CompletedAt: &completed, ExternalMutationStarted: true,
			PreExecMutationMarkers: []operation.PreExecMutationMarker{{MarkerID: "kubeadm-apply", InvocationID: "kubeadm-apply", Phase: "kubeadm-apply-running", Tool: "kubeadm", ArgvDigest: strings.Repeat("b", 64), ExpectedMutationScopes: []string{"stacked-etcd"}, MarkedAt: ago(window.hours).Add(-time.Minute)}},
			MutationScopes:         []string{"stacked-etcd"}}
		if window.recovery {
			record.Result, record.RecoveryRequired = operation.ResultFailedNeedsRepair, true
		}
		if _, err := store.Create(record, "accepted", now); err != nil {
			t.Fatal(err)
		}
	}

	retained, err := NewExecutor(root, store, "agent-test").pruneUpgradeRecoveryPoints()
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, entry := range retained {
		if !strings.HasPrefix(entry, "/etc/kubernetes/tmp/") {
			continue
		}
		name, reason, _ := strings.Cut(strings.TrimPrefix(entry, "/etc/kubernetes/tmp/"), " (kept: ")
		if (reason != "") != (name == onlyCopy || name == changedCopy || name == incomplete) {
			t.Errorf("retained %q: unexpected reason %q", name, reason)
		}
		got = append(got, name)
	}
	if want := []string{newest, previous, onlyCopy, changedCopy, needed, incomplete}; !slices.Equal(got, want) {
		t.Fatalf("retained backups = %v, want %v", got, want)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	var remaining []string
	for _, entry := range entries {
		remaining = append(remaining, entry.Name())
	}
	want := []string{newest, previous, onlyCopy, changedCopy, needed, incomplete, renamed, "kubeadm-backup-manifests-2026-01-01-00-00-00"}
	slices.Sort(want)
	if !slices.Equal(remaining, want) {
		t.Fatalf("remaining = %v, want %v", remaining, want)
	}
}

func TestPruneKeepsEverythingWithoutOperations(t *testing.T) {
	root := t.TempDir()
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "var/lib/katl/operations/broken/record.json"), "not a record")
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	for hour, name := range []string{"2026-01-01-00-00-00", "2026-02-01-00-00-00", "2026-03-01-00-00-00"} {
		kubeadmBackup(t, root, "kubeadm-backup-etcd-"+name, "", now.Add(time.Duration(hour)*time.Hour), nil)
		writeTestFile(t, filepath.Join(root, "var/lib/etcd/katl-upgrade-kubeadm-upgrade-"+name+".db"), "snapshot")
	}

	retained, err := NewExecutor(root, store, "agent-test").pruneUpgradeRecoveryPoints()
	if err == nil {
		t.Fatal("pruneUpgradeRecoveryPoints() succeeded without a readable operation journal")
	}

	if len(retained) != 6 {
		t.Fatalf("retained = %v, want all six", retained)
	}
	for _, entry := range retained {
		if _, err := os.Stat(filepath.Join(root, entry)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPruneDuringInterruptedSnapshotCopy(t *testing.T) {
	root := t.TempDir()
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatal(err)
	}
	executor := &Executor{Root: root, Store: store}
	kept := filepath.Join(root, "var/lib/katl/etcd-snapshots")
	for name, age := range map[string]time.Duration{"kubeadm-upgrade-a.db": 2 * time.Hour, "kubeadm-upgrade-b.db": time.Hour} {
		file := filepath.Join(kept, name)
		writeTestFile(t, file, "snapshot")
		if err := os.Chtimes(file, time.Now().Add(-age), time.Now().Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	// A pipe holds the copy open part way, the state a killed agent leaves.
	source := filepath.Join(root, "staged")
	if err := syscall.Mkfifo(source, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- copySnapshot(source, filepath.Join(kept, "kubeadm-upgrade-c.db"), "unused")
	}()
	writer, err := os.OpenFile(source, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.WriteString("partial"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for partial := false; !partial; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("copy did not write its partial file")
		}
		entries, err := os.ReadDir(kept)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			info, err := entry.Info()
			partial = partial || (err == nil && info.Size() == int64(len("partial")))
		}
	}

	retained, err := executor.pruneUpgradeRecoveryPoints()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/var/lib/katl/etcd-snapshots/kubeadm-upgrade-b.db", "/var/lib/katl/etcd-snapshots/kubeadm-upgrade-a.db"}
	if !slices.Equal(retained, want) {
		t.Fatalf("retained = %v, want %v", retained, want)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("copy of a removed partial file succeeded")
	}
}

func TestPruneRemovesSnapshotLeftovers(t *testing.T) {
	root := t.TempDir()
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(operation.OperationRecord{OperationID: "kubeadm-upgrade-active", OperationKind: "config-apply", Scope: "node", RequestDigest: "digest"}, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	stale := []string{
		"var/lib/etcd/katl-snapshots/kubeadm-upgrade-a.db.part",
		"var/lib/etcd/katl-snapshots/kubeadm-upgrade-b.db.staged",
		"var/lib/etcd/katl-snapshots/kubeadm-upgrade-c.db.staged.part",
		"var/lib/etcd/katl-upgrade-kubeadm-upgrade-d.db.part",
		"var/lib/katl/etcd-snapshots/.kubeadm-upgrade-e.db.tmp-123",
	}
	keep := []string{
		"var/lib/etcd/katl-snapshots/kubeadm-upgrade-active.db.staged",
		"var/lib/etcd/katl-snapshots/notes.db.part",
		"var/lib/etcd/operator.part",
	}
	for _, file := range slices.Concat(stale, keep) {
		writeTestFile(t, filepath.Join(root, file), "partial")
	}

	executor := &Executor{Root: root, Store: store}
	if _, err := executor.pruneUpgradeRecoveryPoints(); err != nil {
		t.Fatal(err)
	}
	for _, file := range stale {
		if _, err := os.Stat(filepath.Join(root, file)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s remains: %v", file, err)
		}
	}
	for _, file := range keep {
		if _, err := os.Stat(filepath.Join(root, file)); err != nil {
			t.Errorf("%s: %v", file, err)
		}
	}
}
