package agent

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/managementidentity"
	"github.com/katl-dev/katl/internal/nodeidentity"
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
	if !strings.Contains(got.FailureReason, "boot default unavailable") || !strings.Contains(got.NextAction, "reboot or power-cycle") {
		t.Fatalf("reason = %q, next action = %q", got.FailureReason, got.NextAction)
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
	lock := filepath.Join(server.Store.Root, "a-unwritable", ".lock")
	if err := os.RemoveAll(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lock, 0o755); err != nil {
		t.Fatal(err)
	}

	client := serveRecovered(t, ServeConfig{Root: server.Root, Dispatcher: &shutdownTestDispatcher{called: make(chan struct{})}})

	failed, err := client.GetOperation(t.Context(), &agentapi.GetOperationRequest{OperationId: "a-unwritable"})
	if err != nil {
		t.Fatal(err)
	}
	if failed.Terminal || !strings.Contains(failed.FailureReason, "is a directory") || failed.NextAction == "" {
		t.Fatalf("unreconciled operation: %+v", failed)
	}
	healthy, err := server.Store.Read("b-healthy")
	if err != nil {
		t.Fatal(err)
	}
	if healthy.Interruption == "" {
		t.Fatalf("the audit stopped before the next operation: %+v", healthy)
	}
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
