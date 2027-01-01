package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
)

// Power loss in Store.Create leaves an operation directory that publishes no
// journal. A wrong implementation fails startup on it, or lists it and then
// refuses every later mutation for a journal that cannot be repaired.
func TestOperationWithoutAJournalDoesNotStopTheNode(t *testing.T) {
	for _, test := range []struct {
		name  string
		files []string
	}{
		{name: "no journal directory", files: []string{".lock", "unstarted"}},
		{name: "empty journal directory", files: []string{".lock", "unstarted", "journal/"}},
		{name: "unpublished event", files: []string{".lock", "journal/.00000000000000000001.json.tmp-1"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newTestServer(t)
			server.seedBootstrapRuntime(t, "control-plane")
			server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })
			interrupted := filepath.Join(server.Store.Root, "interrupted")
			installOperationFiles(t, interrupted, test.files)
			createFinishedOperation(t, server.Store, "healthy-operation")

			report, err := AuditStartup(server.Store, server.Now())
			if err != nil || len(report.Operations) != 1 {
				t.Fatalf("AuditStartup() = %+v, %v, want the healthy operation reconciled", report.Operations, err)
			}
			if _, err := readableOperations(server.Store); err != nil {
				t.Fatalf("readableOperations() = %v", err)
			}
			list, err := server.ListOperations(t.Context(), &agentapi.ListOperationsRequest{})
			if err != nil || len(list.Operations) != 2 {
				t.Fatalf("ListOperations() = %v, %v, want both operations", list, err)
			}
			listed := list.Operations[1]
			if listed.OperationId != "interrupted" || listed.OperationKind != unknownOperationKind || listed.Result != resultJournalObstructed || listed.NextAction != resubmitNextStep || listed.RecoveryRequired {
				t.Fatalf("listed = %+v, want an unknown obstructed operation that needs no repair", listed)
			}

			if _, err := server.Store.List(); err != nil {
				t.Fatalf("List() = %v", err)
			}
			if err := server.validateEtcdGeneration("generation-0"); err != nil {
				t.Fatalf("validateEtcdGeneration() = %v", err)
			}
			if _, err := server.SubmitOperation(t.Context(), submitRequest("client-request")); err != nil {
				t.Fatalf("SubmitOperation() = %v, want the mutation accepted", err)
			}
		})
	}
}

// A record proves that the operation was accepted, so its lost journal leaves
// what it changed unknown.
func TestOperationThatLostItsJournalStillBlocks(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })
	createFinishedOperation(t, server.Store, "lost")
	if err := os.RemoveAll(filepath.Join(server.Store.Root, "lost", "journal")); err != nil {
		t.Fatal(err)
	}

	if _, err := AuditStartup(server.Store, server.Now()); err != nil {
		t.Fatalf("AuditStartup() = %v", err)
	}
	_, err := server.SubmitOperation(t.Context(), submitRequest("client-request"))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("SubmitOperation() = %v, want a refusal", err)
	}
}

func installOperationFiles(t *testing.T, dir string, names []string) {
	t.Helper()
	for _, name := range names {
		path := filepath.Join(dir, name)
		if name[len(name)-1] == '/' {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
