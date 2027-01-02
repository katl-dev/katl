package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/retry"
)

type promotingUpgrade struct {
	root     string
	store    operation.Store
	record   operation.OperationRecord
	executor *Executor
	mover    *generation.BootMover
	efi      *fakeEFI
	// beforePromotion runs after the upgrade's last health check.
	beforePromotion func()
}

func newPromotingUpgrade(t *testing.T, role string) *promotingUpgrade {
	t.Helper()
	root, store, record, now := kubeadmUpgradeFixture(t, role)
	u := &promotingUpgrade{root: root, store: store, record: record, executor: newUpgradeExecutor(root, store)}
	u.executor.Async = false
	u.executor.Now = func() time.Time { return now.Add(time.Minute) }
	u.executor.WaitBeforeKubeadm = func(context.Context, time.Duration) error { return nil }
	u.efi = &fakeEFI{root: root}
	u.mover = upgradeBootMover(t, root, "boot-1", u.efi)
	u.executor.BootMover = u.mover
	var commands [][]string
	tool, restarted := successfulUpgradeTool(&commands), false
	u.executor.RunTool = mountingTool(func(ctx context.Context, argv []string, started func(int)) ToolResult {
		switch strings.Join(argv, " ") {
		case "systemctl restart kubelet.service":
			restarted = true
		case "systemctl daemon-reload":
			if restarted && u.beforePromotion != nil {
				u.beforePromotion()
				u.beforePromotion = nil
			}
		}
		if role == "external-worker" && slices.Contains(argv, "--raw=/version") {
			return ToolResult{Stdout: []byte(`{"gitVersion":"v1.36.1"}`)}
		}
		return tool(ctx, argv, started)
	})
	source, _, err := generation.ReadGeneration(root, "gen0")
	if err != nil {
		t.Fatal(err)
	}
	if err := u.executor.mountKubernetes(t.Context(), source.Sysexts[0]); err != nil {
		t.Fatal(err)
	}
	return u
}

// upgradeBootMover is the owner in a boot of the upgrade's source generation.
func upgradeBootMover(t *testing.T, root, bootID string, efi *fakeEFI) *generation.BootMover {
	t.Helper()
	spec, _, err := generation.ReadGeneration(root, "gen0")
	if err != nil {
		t.Fatal(err)
	}
	return newBootMoverCommandLine(t, root, bootID, bootCommandLine(spec.Root.PartitionUUID, "gen0"), efi)
}

// restartedAgent returns the executor of a new agent in boot bootID, which the
// upgrade's own boot calls "".
func (u *promotingUpgrade) restartedAgent(t *testing.T, bootID string) *Executor {
	t.Helper()
	if bootID == "" {
		bootID = "boot-1"
	}
	return newExecutorFor(upgradeBootMover(t, u.root, bootID, u.efi), u.root, u.store, "restarted-agent")
}

func (u *promotingUpgrade) assertPromoted(t *testing.T) {
	t.Helper()
	record, err := u.store.Read(u.record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || record.Result != operation.ResultSucceeded || record.RecoveryRequired || record.GenerationCommitState != operation.GenerationCommitCommitted {
		t.Fatalf("operation = result %q commit %q reason %q", record.Result, record.GenerationCommitState, record.FailureReason)
	}
	selection, err := generation.ReadBootSelection(u.root)
	if err != nil {
		t.Fatal(err)
	}
	if selection.DefaultGenerationID != "gen1" || u.efi.observed().Default != "katl-gen1.conf" {
		t.Fatalf("boot default = %q, firmware %q", selection.DefaultGenerationID, u.efi.observed().Default)
	}
}

// Rejects recording a failure, and restoring the source payload, when the boot
// move that already names the candidate fails part way.
func TestKubernetesUpgradeFinishesPromotionThatFailsAfterItsIntent(t *testing.T) {
	for _, role := range []string{"worker", "apply"} {
		t.Run(role, func(t *testing.T) {
			u := newPromotingUpgrade(t, role)
			writes := 0
			u.efi.defaultHook = func(string) error {
				writes++
				if writes == 1 {
					return errors.New("EFI write failed")
				}
				// The retry finds the upgrade still active on its target payload.
				active, err := u.store.Read(u.record.OperationID)
				if err != nil || active.Terminal {
					t.Errorf("operation before its promotion finished = %+v, %v", active, err)
				}
				return nil
			}
			server := NewServer(u.root, u.store)
			server.recoveryBackoff = retry.NewBackoff(time.Millisecond, time.Millisecond)
			var retries sync.WaitGroup
			server.finishPromotionsLater(t.Context(), u.executor, &retries)

			if err := u.executor.Execute(t.Context(), u.record); err != nil {
				t.Fatal(err)
			}
			retries.Wait()

			if writes < 2 {
				t.Fatalf("EFI default writes = %d, want the failed one and its retry", writes)
			}
			u.assertPromoted(t)
			assertKubernetesPayload(t, u.root, u.record.KubernetesSysextUpdate.TargetSysextSHA256)
		})
	}
}

// Rejects recording a failure when the record write after a completed
// promotion fails.
func TestKubernetesUpgradeRetriesRecordOfCompletedPromotion(t *testing.T) {
	u := newPromotingUpgrade(t, "worker")
	refused := false
	u.executor.updateRecord = func(id, eventID, eventType string, mutate func(operation.OperationRecord) (operation.OperationRecord, error)) (operation.OperationRecord, error) {
		if eventType == "healthy" && !refused {
			refused = true
			return operation.OperationRecord{}, errors.New("state write failed")
		}
		return u.store.Update(id, eventID, eventType, mutate)
	}
	server := NewServer(u.root, u.store)
	server.recoveryBackoff = retry.NewBackoff(time.Millisecond, time.Millisecond)
	var retries sync.WaitGroup
	server.finishPromotionsLater(t.Context(), u.executor, &retries)

	if err := u.executor.Execute(t.Context(), u.record); err != nil {
		t.Fatal(err)
	}
	retries.Wait()

	if !refused {
		t.Fatal("healthy record write was not reached")
	}
	u.assertPromoted(t)
}

// Rejects promoting an upgrade that wrote no intent because its promotion
// decision could not be read once.
func TestRecoverDefersUpgradeWhoseDecisionCannotBeRead(t *testing.T) {
	u := newPromotingUpgrade(t, "apply")
	u.beforePromotion = func() { panic("process lost") }
	func() {
		defer func() {
			if recovered := recover(); recovered != "process lost" {
				t.Fatalf("unexpected interruption: %v", recovered)
			}
		}()
		_ = u.executor.Execute(t.Context(), u.record)
		t.Fatal("interruption was not reached")
	}()
	restarted := u.restartedAgent(t, "")
	restarted.readDecision = func(string, string) (bool, error) {
		return false, errors.New("boot state lock unavailable")
	}

	deferred, err := restarted.recoverLivePromotions(t.Context(), currentBootID())
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(deferred, []string{u.record.OperationID}) {
		t.Fatalf("deferred = %v", deferred)
	}
	record, err := u.store.Read(u.record.OperationID)
	if err != nil || record.Terminal {
		t.Fatalf("operation = %q terminal %v, %v", record.Result, record.Terminal, err)
	}
	_, status, err := generation.ReadGeneration(u.root, "gen1")
	if err != nil || status.CommitState != generation.CommitStateCandidate {
		t.Fatalf("candidate = %+v, %v", status, err)
	}
}

// stopAfterIntent leaves an upgrade whose agent stopped between the boot move
// intent and the committed generation status.
func stopAfterIntent(t *testing.T, role string) *promotingUpgrade {
	t.Helper()
	u := newPromotingUpgrade(t, role)
	dir := filepath.Join(u.root, "var/lib/katl/generations/gen1")
	u.beforePromotion = func() {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := u.executor.Execute(t.Context(), u.record); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, status, err := generation.ReadGeneration(u.root, "gen1")
	if err != nil || status.CommitState != generation.CommitStateCandidate {
		t.Fatalf("interrupted candidate = %+v, %v", status, err)
	}
	return u
}

func TestRecoverUpgradeStoppedBetweenIntentAndStatus(t *testing.T) {
	u := stopAfterIntent(t, "apply")

	if _, err := u.restartedAgent(t, "").recoverLivePromotions(t.Context(), currentBootID()); err != nil {
		t.Fatal(err)
	}

	u.assertPromoted(t)
}

// Rejects calling a promoted upgrade interrupted when the node has since
// rebooted into the source generation.
func TestRecoverPromotedUpgradeNotRunningAfterReboot(t *testing.T) {
	u := stopAfterIntent(t, "apply")
	restarted := u.restartedAgent(t, "boot-2")

	deferred, err := restarted.recoverLivePromotions(t.Context(), "boot-2")
	if err != nil {
		t.Fatal(err)
	}
	now := u.executor.Now()
	if _, err := AuditStartup(u.store, now, deferred...); err != nil {
		t.Fatal(err)
	}
	if err := recoverInterruptedOperations(restarted.BootMover, u.store, now, nil, deferred...); err != nil {
		t.Fatal(err)
	}

	u.assertPromoted(t)
	record, err := u.store.Read(u.record.OperationID)
	if err != nil || !strings.Contains(record.NextAction, "katlctl node reboot") {
		t.Fatalf("next action = %q, %v", record.NextAction, err)
	}
}

// Rejects requiring a kubeadm invocation to know which boot activated an
// external worker's payload.
func TestRecoverExternalWorkerUpgradeStoppedAfterCommit(t *testing.T) {
	u := newPromotingUpgrade(t, "external-worker")
	u.efi.defaultHook = func(string) error { panic("process lost") }
	func() {
		defer func() {
			if recovered := recover(); recovered != "process lost" {
				t.Fatalf("unexpected interruption: %v", recovered)
			}
		}()
		if err := u.executor.Execute(t.Context(), u.record); err != nil {
			t.Fatal(err)
		}
		t.Fatal("promotion interruption was not reached")
	}()
	u.efi.defaultHook = nil

	if _, err := u.restartedAgent(t, "").recoverLivePromotions(t.Context(), currentBootID()); err != nil {
		t.Fatal(err)
	}

	u.assertPromoted(t)
}
