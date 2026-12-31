package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

func TestNodeStatusEnrollmentReadsReceiptsAfterProbingHealth(t *testing.T) {
	server := newTestServer(t)
	writeTestFile(t, filepath.Join(server.Root, "etc/hostname"), "node-a\n")
	writeTestFile(t, filepath.Join(server.Root, "etc/kubernetes/kubelet.conf"), "kubelet config")
	const operationID = "failed-join"
	written := false
	server.RunKubernetesStatus = func(context.Context, []string, func(int)) ToolResult {
		if !written {
			now := server.clock()
			_, err := server.Store.Create(operation.OperationRecord{
				OperationID: operationID, OperationKind: "bootstrap-join-worker", Scope: "node", RequestDigest: "digest",
				ExternalMutationStarted: true, Terminal: true, Result: operation.ResultFailedNeedsRepair, RecoveryRequired: true, CompletedAt: &now,
			}, "", now)
			if err != nil {
				t.Fatal(err)
			}
			written = true
		}
		return ToolResult{Stdout: []byte("True")}
	}

	status, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	kubernetes := status.GetKubernetes()
	if kubernetes.GetState() != "ready" {
		t.Fatalf("expected healthy Kubernetes from the probe, got %v", kubernetes)
	}
	got := kubernetes.GetEnrollment()
	if got.GetState() != "interrupted" || got.GetOperationId() != operationID {
		t.Fatalf("expected the failed receipt observed during the probe, got %v", got)
	}
}

func TestNodeStatusEnrollment(t *testing.T) {
	for _, test := range []struct {
		name, kind, role, result, want string
		started, resumable, external   bool
		laterOperations                int
		configApply, earlierSuccess    bool
	}{
		{name: "no bootstrap", want: "none"},
		{name: "failed before mutation", kind: "bootstrap-init", role: "control-plane", result: operation.ResultFailedNeedsRepair, want: "none"},
		{name: "mutating", kind: "bootstrap-join-worker", role: "worker", started: true, want: "in-progress"},
		{name: "resumable", kind: "bootstrap-join-control-plane", role: "control-plane", started: true, result: operation.ResultFailedNeedsRepair, resumable: true, want: "resumable"},
		{name: "external certificate pending", kind: "bootstrap-join-worker", role: "worker", started: true, result: operation.ResultFailedNeedsRepair, resumable: true, external: true, want: "resumable"},
		{name: "interrupted supersedes earlier success", kind: "bootstrap-join-worker", role: "worker", started: true, result: operation.ResultFailedNeedsRepair, earlierSuccess: true, want: "interrupted"},
		{name: "succeeded", kind: "bootstrap-init", role: "control-plane", result: operation.ResultSucceeded, want: "enrolled"},
		{name: "older than the last 100 operations", kind: "bootstrap-join-worker", role: "worker", started: true, result: operation.ResultSucceeded, laterOperations: 101, want: "enrolled"},
		{name: "after config apply", kind: "bootstrap-join-worker", role: "worker", started: true, result: operation.ResultSucceeded, configApply: true, want: "enrolled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newTestServer(t)
			now := server.clock()
			const id, candidate = "bootstrap-attempt", "bootstrap-join-example-candidate"
			create := func(record operation.OperationRecord, at time.Time) {
				t.Helper()
				record.Scope, record.RequestDigest = "node", "digest"
				if record.Result != "" {
					record.Terminal, record.CompletedAt = true, &at
				}
				if _, err := server.Store.Create(record, "", at); err != nil {
					t.Fatal(err)
				}
			}
			if test.earlierSuccess {
				create(operation.OperationRecord{
					OperationID: "earlier-bootstrap", OperationKind: test.kind,
					CandidateGenerationID: "earlier-candidate", Result: operation.ResultSucceeded,
					ExternalMutationStarted: true, CreatedAt: now.Add(-2 * time.Second), UpdatedAt: now.Add(time.Second),
				}, now.Add(time.Second))
			}
			if test.kind != "" {
				record := operation.OperationRecord{
					OperationID: id, OperationKind: test.kind, CandidateGenerationID: candidate,
					Result: test.result, RecoveryRequired: test.result == operation.ResultFailedNeedsRepair, Phase: "post-kubeadm-health", ExternalMutationStarted: test.started,
					BootstrapRequest: &operation.BootstrapRequest{
						InventoryNodeName: "node-a", SystemRole: test.role, KubernetesPayloadVersion: "v1.35.0",
						BootstrapProfileRef: "default", ExternalWorker: test.external,
					},
					ExecutorPlan: &operation.ExecutorPlan{Phase: "kubeadm", Argv: []string{"kubeadm"}},
				}
				if test.external {
					record.ExecutorPlan = &operation.ExecutorPlan{Phase: "start-external-kubelet", Argv: []string{"systemctl", "start", "kubelet"}}
					record.FailureReason = "waiting for the kubelet client certificate"
				}
				if test.resumable {
					record.CompletedPhases = []string{record.ExecutorPlan.Phase}
				}
				create(record, now)
			}
			for i := 1; i <= test.laterOperations; i++ {
				create(operation.OperationRecord{
					OperationID: fmt.Sprintf("later-%03d", i), OperationKind: "generation-apply",
					Result: operation.ResultSucceeded, ExternalMutationStarted: true,
				}, now.Add(time.Duration(i)*time.Second))
			}
			const laterGeneration = "0"
			if test.configApply {
				server.seedBootstrapRuntime(t, "worker")
				create(operation.OperationRecord{
					OperationID: "config-apply", OperationKind: "generation-apply",
					PreviousGenerationID: candidate, CandidateGenerationID: laterGeneration,
					Result: operation.ResultSucceeded, ExternalMutationStarted: true,
				}, now.Add(time.Second))
			}

			status, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if test.configApply && status.GetCurrentGenerationId() != laterGeneration {
				t.Fatalf("expected the later generation to be current, got %q", status.GetCurrentGenerationId())
			}
			got := status.GetKubernetes().GetEnrollment()
			if got.GetState() != test.want {
				t.Fatalf("enrollment = %v, want state %q", got, test.want)
			}
			if test.want == "none" {
				if got.GetOperationId() != "" {
					t.Fatalf("no enrollment should reference a receipt, got %v", got)
				}
			} else if got.GetOperationId() != id || got.GetOperationKind() != test.kind ||
				got.GetRole() != test.role || got.GetCandidateGenerationId() != candidate {
				t.Fatalf("enrollment identity = %v, want %s, %s, %s, %s", got, id, test.kind, test.role, candidate)
			}
		})
	}
}
