package agent

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/protobuf/proto"
)

// The store proves that a failed barrier leaves the claim unwritten (see
// internal/persistedrecord/store_barrier_test.go). These cases prove that
// the executor handles an unwritten claim resumably: the operation ends as a
// terminal failure that names the unrecorded phase, kubeadm never runs twice,
// and where the kubeadm invocation was recorded the same command finishes it.
func TestBootstrapStateNotDurable(t *testing.T) {
	for _, tt := range []struct {
		name string
		// event is the claim whose barrier fails.
		event      string
		phase      string
		resumable  bool
		promotedAt bool // the candidate is the boot default when the claim fails
	}{
		{name: "kubeadm phase record", event: "child-process-complete", phase: "kubeadm-init"},
		{name: "local API access", event: "local-api-access", phase: "configure-local-api-access", resumable: true},
		{name: "success after promotion", event: "operation-complete", phase: "post-kubeadm-health", resumable: true, promotedAt: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := newTestServer(t)
			server.seedBootstrapRuntime(t, "control-plane")
			executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
			executor.Async, executor.Now = false, server.Now
			source, ref := configureExecutorBundle(t, executor, "v1.35.0", "barrier runtime")
			server.Dispatcher = executor
			kubeadmRuns := 0
			executor.RunReadiness = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
			executor.RunTool = func(_ context.Context, argv []string, started func(int)) ToolResult {
				if argv[0] == "/usr/bin/kubectl" || argv[1] == "is-active" {
					return ToolResult{}
				}
				kubeadmRuns++
				started(123)
				writeTestFile(t, filepath.Join(server.Root, "etc/kubernetes/kubelet.conf"), "kubelet identity")
				return ToolResult{}
			}
			executor.ConfigureLocalAPI = func(context.Context, string, operation.BootstrapRequest, ToolRunner) error { return nil }
			executor.RunPostHealth = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
			diskError := errors.New("syncfs: input/output error")
			failing := true
			executor.updateRecord = func(id, eventID, eventType string, mutate func(operation.OperationRecord) (operation.OperationRecord, error)) (operation.OperationRecord, error) {
				if !failing || eventType != tt.event {
					return server.Store.Update(id, eventID, eventType, mutate)
				}
				failing = false
				// The claim the store would refuse: compute the phase it names
				// from the real transition, and write nothing.
				current, err := server.Store.Read(id)
				if err != nil {
					return operation.OperationRecord{}, err
				}
				next, err := mutate(current)
				if err != nil {
					return operation.OperationRecord{}, err
				}
				phase := ""
				for _, completed := range next.CompletedPhases {
					if !slices.Contains(current.CompletedPhases, completed) {
						phase = completed
						break
					}
				}
				return operation.OperationRecord{}, &operation.StateNotDurableError{Phase: phase, Err: diskError}
			}
			req := submitRequest("bootstrap-barrier")
			setSubmitRequestBundle(req, source, ref)

			accepted, err := server.SubmitOperation(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}

			status, err := server.GetOperation(context.Background(), &agentapi.GetOperationRequest{OperationId: accepted.OperationId})
			if err != nil {
				t.Fatal(err)
			}
			if !status.Terminal || status.Result != operation.ResultFailedNeedsRepair || status.Phase != tt.phase {
				t.Fatalf("operation = terminal %v result %q phase %q, want a failure that needs repair at %s", status.Terminal, status.Result, status.Phase, tt.phase)
			}
			if slices.Contains(status.CompletedPhases, tt.phase) {
				t.Fatalf("completed phases %v include %s, whose completion was not durable", status.CompletedPhases, tt.phase)
			}
			if status.NextAction != stateNotDurableNextAction || !strings.Contains(status.FailureReason, diskError.Error()) {
				t.Fatalf("failure = %q, next %q; want the disk error and its next step", status.FailureReason, status.NextAction)
			}
			failed, err := server.Store.Read(accepted.OperationId)
			if err != nil {
				t.Fatal(err)
			}
			if got := bootstrapContinuationEligible(failed); got != tt.resumable {
				t.Fatalf("continuation eligible = %v, want %v", got, tt.resumable)
			}
			if selection, err := generation.ReadBootSelection(server.Root); err != nil || (selection.DefaultGenerationID == failed.CandidateGenerationID) != tt.promotedAt {
				t.Fatalf("boot default %q (%v), candidate %s; want candidate as default %v", selection.DefaultGenerationID, err, failed.CandidateGenerationID, tt.promotedAt)
			}

			continuation := proto.Clone(req).(*agentapi.SubmitOperationRequest)
			continuation.RequestDigest, continuation.ClientRequestId = "", "bootstrap-barrier-retry"
			continuation.Bootstrap.ResumeOperationId = accepted.OperationId
			if tt.promotedAt {
				// katlctl submits against the node's current generation, which
				// the published promotion already made the candidate.
				continuation.ExpectedCurrentGenerationId = failed.CandidateGenerationID
			}
			finished, err := server.SubmitOperation(context.Background(), continuation)
			if !tt.resumable {
				if err == nil {
					t.Fatal("resumed an operation whose kubeadm phase was never recorded")
				}
				fresh := proto.Clone(req).(*agentapi.SubmitOperationRequest)
				fresh.RequestDigest, fresh.ClientRequestId = "", "bootstrap-barrier-fresh"
				if accepted, err := server.SubmitOperation(context.Background(), fresh); err == nil {
					if again, readErr := server.Store.Read(accepted.OperationId); readErr != nil || again.Result == operation.ResultSucceeded {
						t.Fatalf("a fresh bootstrap over unrecorded kubeadm state = %+v, %v", again, readErr)
					}
				}
				if kubeadmRuns != 1 {
					t.Fatalf("kubeadm ran %d times, want once", kubeadmRuns)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			completed, err := server.Store.Read(finished.OperationId)
			if err != nil || completed.Result != operation.ResultSucceeded || completed.CandidateGenerationID != failed.CandidateGenerationID {
				t.Fatalf("continuation = %+v, %v; want success for the same candidate", completed, err)
			}
			if kubeadmRuns != 1 {
				t.Fatalf("kubeadm ran %d times, want once", kubeadmRuns)
			}
			if selection, err := generation.ReadBootSelection(server.Root); err != nil || selection.DefaultGenerationID != failed.CandidateGenerationID {
				t.Fatalf("boot default %q (%v), want candidate %s", selection.DefaultGenerationID, err, failed.CandidateGenerationID)
			}
		})
	}
}
