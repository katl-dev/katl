package agent

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/managementidentity"
	"github.com/katl-dev/katl/internal/nodeidentity"
	"github.com/katl-dev/katl/internal/retry"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// A promotion that startup cannot recover must not take management with it:
// that is the only way to see why the node refuses changes.
func TestServeAnswersWhenPromotionRecoveryFails(t *testing.T) {
	server, id := interruptLivePromotion(t)
	mover := server.restartAgent(t)
	server.efi.defaultErr = errors.New("boot default unavailable")

	client := serveRecovered(t, ServeConfig{Root: server.Root, configure: func(restarted *Server) {
		restarted.BootMover = mover
		restarted.EnrollmentID = testEnrollmentID
		restarted.InventoryNodeName = testInventoryNodeName
	}})

	got, err := client.GetOperation(t.Context(), &agentapi.GetOperationRequest{OperationId: id})
	if err != nil {
		t.Fatal(err)
	}
	if got.Terminal || len(got.ResourceLocks) == 0 || !got.RecoveryRequired {
		t.Fatalf("unrecovered operation released its locks or needs no recovery: %+v", got)
	}
	if !strings.Contains(got.FailureReason, "boot default unavailable") || !strings.Contains(got.NextAction, "retries startup recovery") {
		t.Fatalf("reason = %q, next action = %q", got.FailureReason, got.NextAction)
	}
	if agentapi.Unrecovered(got) == nil {
		t.Fatalf("katlctl would keep waiting for %+v", got)
	}
	node, err := client.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !node.OperationLockHeld || !strings.Contains(node.BootHealthDiagnostic, id) {
		t.Fatalf("node status lock=%t diagnostic=%q", node.OperationLockHeld, node.BootHealthDiagnostic)
	}
}

// One operation the audit cannot write neither stops the agent nor keeps the
// audit from settling the others.
func TestServeAnswersWhenStartupAuditFails(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	// The audit visits operations in ID order, so the failure comes first.
	for _, id := range []string{"a-unwritable", "b-healthy"} {
		if _, err := server.Store.Create(operation.OperationRecord{OperationID: id, OperationKind: "bootstrap", RequestDigest: strings.Repeat("a", 64), Scope: "node", ResourceLocks: []string{"node"}}, "accepted", server.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// A directory in place of the operation lock stops every write to it.
	obstructOperationWrites(t, server.Store, "a-unwritable")

	client := serveRecovered(t, ServeConfig{Root: server.Root, Dispatcher: &shutdownTestDispatcher{called: make(chan struct{})}})

	failed, err := client.GetOperation(t.Context(), &agentapi.GetOperationRequest{OperationId: "a-unwritable"})
	if err != nil {
		t.Fatal(err)
	}
	if failed.Terminal || !strings.Contains(failed.FailureReason, "is a directory") || failed.NextAction == "" {
		t.Fatalf("unreconciled operation: %+v", failed)
	}
	if agentapi.Unrecovered(failed) == nil {
		t.Fatalf("katlctl would keep waiting for %+v", failed)
	}
	healthy, err := server.Store.Read("b-healthy")
	if err != nil {
		t.Fatal(err)
	}
	if healthy.Interruption == "" {
		t.Fatalf("the audit stopped before the next operation: %+v", healthy)
	}
}

// The failed EFI write clears by itself, so the agent finishes the promotion
// while it keeps serving.
func TestServeRetriesPromotionRecovery(t *testing.T) {
	server, id := interruptLivePromotion(t)
	mover := server.restartAgent(t)
	server.efi.defaultErr = errors.New("boot default unavailable")

	client := serveRecovered(t, ServeConfig{Root: server.Root, configure: func(restarted *Server) {
		restarted.BootMover = mover
		restarted.recoveryBackoff = retry.NewBackoff(time.Millisecond, 10*time.Millisecond)
	}})

	got := awaitOperation(t, client, id, func(status *agentapi.OperationStatus) bool { return status.Terminal })
	if got.Result != operation.ResultSucceeded || got.RecoveryRequired || got.FailureReason != "" {
		t.Fatalf("retried promotion: %+v", got)
	}
}

// A retry settles what the earlier agent left, never an operation this agent
// accepted, which it may still be running.
func TestStartupRecoveryRetryLeavesLaterOperations(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	create := func(id string) {
		t.Helper()
		if _, err := server.Store.Create(operation.OperationRecord{OperationID: id, OperationKind: "bootstrap", RequestDigest: strings.Repeat("a", 64), Scope: "node", ResourceLocks: []string{"node"}}, "accepted", server.Now()); err != nil {
			t.Fatal(err)
		}
	}
	create("a-unwritable")
	lock := obstructOperationWrites(t, server.Store, "a-unwritable")

	var restarted *Server
	client := serveRecovered(t, ServeConfig{Root: server.Root, Dispatcher: &shutdownTestDispatcher{called: make(chan struct{})}, configure: func(agent *Server) {
		restarted = agent
		agent.recoveryBackoff = retry.NewBackoff(time.Millisecond, 10*time.Millisecond)
	}})
	// Accepted as admission does it, between retry passes.
	restarted.submitMu.Lock()
	create("b-accepted")
	restarted.submitMu.Unlock()
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}

	awaitOperation(t, client, "a-unwritable", func(status *agentapi.OperationStatus) bool { return status.Terminal })
	accepted, err := server.Store.Read("b-accepted")
	if err != nil {
		t.Fatal(err)
	}
	if accepted.Terminal || accepted.Interruption != "" {
		t.Fatalf("the retry took over an operation accepted after startup: %+v", accepted)
	}
}

func TestStartupRecoveryWaitsForNodeMutation(t *testing.T) {
	server := newTestServer(t)
	if _, err := server.Store.Create(operation.OperationRecord{OperationID: "earlier", OperationKind: "bootstrap", RequestDigest: strings.Repeat("a", 64), Scope: "node", ResourceLocks: []string{"node"}}, "accepted", server.Now()); err != nil {
		t.Fatal(err)
	}
	lock, err := server.Store.AcquireMutationLock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	if server.recoverStartup(t.Context(), nil, []string{"earlier"}) {
		t.Fatal("recovery settled while another node mutation ran")
	}
	record, err := server.Store.Read("earlier")
	if err != nil {
		t.Fatal(err)
	}
	if record.Interruption != "" {
		t.Fatalf("recovery changed an operation under another mutation: %+v", record)
	}
}

// An interrupted operation that cannot be ended is reported like one the other
// passes leave, and is ended by a later pass once the failure clears.
func TestStartupRecoveryRetriesInterruptedOperation(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	if _, err := server.Store.Create(operation.OperationRecord{OperationID: "earlier", OperationKind: "bootstrap", RequestDigest: strings.Repeat("a", 64), Scope: "node", ResourceLocks: []string{"node"}, CandidateGenerationID: "candidate"}, "accepted", server.Now()); err != nil {
		t.Fatal(err)
	}
	mover := server.BootMover
	server.BootMover = nil

	if server.recoverStartup(t.Context(), nil, []string{"earlier"}) {
		t.Fatal("recovery settled an operation it could not end")
	}
	got, err := server.GetOperation(t.Context(), &agentapi.GetOperationRequest{OperationId: "earlier"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Terminal || !strings.Contains(got.FailureReason, "boot management is not configured") {
		t.Fatalf("unrecovered operation: %+v", got)
	}

	server.BootMover = mover
	if !server.recoverStartup(t.Context(), nil, []string{"earlier"}) {
		t.Fatal("recovery did not settle once the failure cleared")
	}
	if record, err := server.Store.Read("earlier"); err != nil || !record.Terminal {
		t.Fatalf("operation after the failure cleared: %+v, %v", record, err)
	}
}

// obstructOperationWrites stops every write to one operation until the returned
// path is removed.
func obstructOperationWrites(t *testing.T, store operation.Store, id string) string {
	t.Helper()
	lock := filepath.Join(store.Root, id, ".lock")
	if err := os.RemoveAll(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lock, 0o755); err != nil {
		t.Fatal(err)
	}
	return lock
}

func awaitOperation(t *testing.T, client agentapi.KatlcAgentClient, id string, done func(*agentapi.OperationStatus) bool) *agentapi.OperationStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	backoff := retry.NewBackoff(time.Millisecond, 50*time.Millisecond)
	got, err := retry.Await(ctx, &backoff, func(ctx context.Context) (*agentapi.OperationStatus, bool, error) {
		status, err := client.GetOperation(ctx, &agentapi.GetOperationRequest{OperationId: id})
		return status, err == nil && done(status), err
	}, nil)
	if err != nil {
		t.Fatalf("wait for operation %s: %v", id, err)
	}
	return got
}

// serveRecovered starts the agent as systemd does and returns a client once it
// reports ready.
func serveRecovered(t *testing.T, config ServeConfig) agentapi.KatlcAgentClient {
	t.Helper()
	if err := nodeidentity.WriteManagementIdentity(config.Root, "cp-1", managementidentity.NodeCredentials{Authentication: managementidentity.TrustedNetwork}); err != nil {
		t.Fatal(err)
	}
	config.Listen = "tcp://127.0.0.1:0"
	ctx, cancel := context.WithCancel(context.Background())
	addresses := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, config, func(address net.Addr) error {
			addresses <- address
			return nil
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case err := <-done:
		done <- err
		t.Fatalf("agent stopped instead of serving: %v", err)
	case address := <-addresses:
		conn, err := grpc.NewClient(address.String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return agentapi.NewKatlcAgentClient(conn)
	}
	return nil
}
