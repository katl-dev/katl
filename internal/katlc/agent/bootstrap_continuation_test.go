package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/protobuf/proto"
)

func TestBootstrapContinuation(t *testing.T) {
	for _, scenario := range []struct{ kind, failure string }{
		{"bootstrap-init", "local-api"},
		{"bootstrap-init", "post-health"},
		{"bootstrap-join-worker", "post-health"},
		{"bootstrap-init", "intervening"},
		{"bootstrap-init", "legacy-health"},
		{"bootstrap-init", "legacy-explicit"},
		{"bootstrap-init", "source-changed"},
		{"bootstrap-init", "legacy-source-changed"},
		{"bootstrap-init", "legacy-candidate-missing"},
		{"bootstrap-init", "legacy-candidate-changed"},
		{"bootstrap-init", "legacy-candidate-corrupt"},
	} {
		t.Run(scenario.kind+"/"+scenario.failure, func(t *testing.T) {
			failure := scenario.failure
			server := newTestServer(t)
			role := "control-plane"
			if scenario.kind == "bootstrap-join-worker" {
				role = "worker"
			}
			server.seedBootstrapRuntime(t, role)
			executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
			executor.Async = false
			executor.Now = server.Now
			source, ref := configureExecutorBundle(t, executor, "v1.35.0", "continuation runtime")
			server.Dispatcher = executor
			kubeadmRuns := 0
			executor.RunReadiness = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
			executor.RunTool = func(_ context.Context, argv []string, started func(int)) ToolResult {
				if argv[0] == "/usr/bin/kubectl" || argv[1] == "is-active" {
					return ToolResult{}
				}
				kubeadmRuns++
				started(123)
				writeTestFile(t, filepath.Join(server.Root, "etc/kubernetes/kubelet.conf"), "original kubelet identity")
				return ToolResult{}
			}
			broken := true
			executor.ConfigureLocalAPI = func(context.Context, string, operation.BootstrapRequest, ToolRunner) error {
				if broken && (failure == "local-api" || failure == "intervening") {
					return errors.New("API configuration unavailable")
				}
				return nil
			}
			executor.RunPostHealth = func(context.Context, []string, func(int)) ToolResult {
				if broken && (failure == "post-health" || failure == "source-changed" || strings.HasPrefix(failure, "legacy-")) {
					return ToolResult{ExitStatus: 1}
				}
				return ToolResult{}
			}
			req := submitRequest("bootstrap-first")
			req.OperationKind = scenario.kind
			req.Bootstrap.SystemRole = role
			if role == "worker" {
				req.Bootstrap.WorkerJoinMaterial = validWorkerJoinMaterial()
			}
			setSubmitRequestBundle(req, source, ref)
			accepted, err := server.SubmitOperation(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			original, err := server.Store.Read(accepted.OperationId)
			if err != nil {
				t.Fatal(err)
			}
			if !bootstrapContinuationEligible(original) {
				t.Fatalf("not resumable: %+v", original)
			}
			// A rerun completes this candidate, so nothing may advise removing it.
			if strings.Contains(original.NextAction, "generations remove") {
				t.Fatalf("next action = %q, want the resumable candidate kept", original.NextAction)
			}
			pinnedInput := original.BootstrapRequest.KubeadmInputDigest
			if strings.HasPrefix(failure, "legacy-") {
				// Recreate the persisted receipt shape from before input pinning;
				// terminal records remain immutable through the product API.
				if err := os.RemoveAll(filepath.Join(server.Store.Root, original.OperationID)); err != nil {
					t.Fatal(err)
				}
				original.BootstrapRequest.KubeadmInputDigest = ""
				original, err = server.Store.Create(original, "legacy-receipt-fixture", original.CreatedAt)
				if err != nil {
					t.Fatal(err)
				}
			}

			continuation := proto.Clone(req).(*agentapi.SubmitOperationRequest)
			continuation.RequestDigest = ""
			continuation.ClientRequestId = "bootstrap-retry"
			continuation.Bootstrap.ResumeOperationId = original.OperationID
			continuation.Bootstrap.WorkerJoinMaterial = nil
			if failure == "legacy-explicit" {
				continuation.Bootstrap.KubeadmInputDigest = pinnedInput
			}
			if failure == "source-changed" || failure == "legacy-source-changed" || failure == "legacy-candidate-changed" || failure == "legacy-candidate-missing" || failure == "legacy-candidate-corrupt" {
				if failure == "legacy-source-changed" || failure == "source-changed" {
					writeTestFile(t, filepath.Join(server.Root, "var/lib/katl/cluster/kubeadm/default/config.yaml"), "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\nnodeRegistration:\n  name: changed-source\n")
				} else if failure == "legacy-candidate-missing" {
					if err := os.RemoveAll(filepath.Join(server.Root, "var/lib/katl/generations", original.CandidateGenerationID, "kubeadm-input")); err != nil {
						t.Fatal(err)
					}
				} else if failure == "legacy-candidate-corrupt" {
					writeTestFile(t, filepath.Join(server.Root, "var/lib/katl/generations", original.CandidateGenerationID, "kubeadm-input/default/config.yaml"), "invalid: [")
				} else {
					writeTestFile(t, filepath.Join(server.Root, "var/lib/katl/generations", original.CandidateGenerationID, "kubeadm-input/default/config.yaml"), "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\nnodeRegistration:\n  name: changed-candidate\n")
				}
				if _, err := server.SubmitOperation(context.Background(), continuation); err == nil || kubeadmRuns != 1 {
					t.Fatalf("unproven legacy continuation accepted: %v; native invocations %d", err, kubeadmRuns)
				}
				return
			}
			if failure == "intervening" {
				other := original
				other.OperationID = "another-mutation"
				other.ClientRequestID = "another-request"
				if _, err := server.Store.Create(other, "accepted", original.CreatedAt); err != nil {
					t.Fatal(err)
				}
				if _, err := server.SubmitOperation(context.Background(), continuation); err == nil || !strings.Contains(err.Error(), "changed node state") {
					t.Fatalf("intervening mutation accepted: %v", err)
				}
				if kubeadmRuns != 1 {
					t.Fatalf("kubeadm ran %d times", kubeadmRuns)
				}
				return
			}
			for _, scenario := range []struct {
				name   string
				change func(*operation.OperationRecord)
			}{
				{"no invocation", func(record *operation.OperationRecord) { record.Invocations = nil }},
				{"failed kubeadm", func(record *operation.OperationRecord) { record.Invocations[0].Result = "exit-1" }},
				{"missing candidate", func(record *operation.OperationRecord) { record.CandidateGenerationID = "missing-candidate" }},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					unproven, err := server.Store.Read(original.OperationID)
					if err != nil {
						t.Fatal(err)
					}
					scenario.change(&unproven)
					if err := server.validateBootstrapContinuation(unproven, continuation); err == nil {
						t.Fatal("accepted unsafe continuation")
					}
				})
			}
			changed := proto.Clone(continuation).(*agentapi.SubmitOperationRequest)
			changed.Bootstrap.KubeadmInputDigest = strings.Repeat("f", 64)
			if _, err := server.SubmitOperation(context.Background(), changed); err == nil {
				t.Fatal("accepted a different input digest for continuation")
			}
			changed = proto.Clone(continuation).(*agentapi.SubmitOperationRequest)
			changed.Bootstrap.ControlPlaneEndpoint = "another.example:6443"
			if _, err := server.SubmitOperation(context.Background(), changed); err == nil {
				t.Fatal("accepted changed bootstrap configuration")
			}
			if kubeadmRuns != 1 {
				t.Fatal("ran kubeadm while rejecting changed intent")
			}

			// A failed continuation must also remain resumable without replacing
			// the original operation or preparing a new Kubernetes identity.
			again, err := server.SubmitOperation(context.Background(), continuation)
			if err != nil {
				t.Fatal(err)
			}
			retried, err := server.Store.Read(again.OperationId)
			if err != nil || retried.Result != operation.ResultFailedNeedsRepair {
				t.Fatalf("second attempt = %+v, %v", retried, err)
			}
			broken = false
			continuation.ClientRequestId = "bootstrap-retry-2"
			continuation.RequestDigest = ""
			continuation.Bootstrap.ResumeOperationId = again.OperationId
			finished, err := server.SubmitOperation(context.Background(), continuation)
			if err != nil {
				t.Fatal(err)
			}
			completed, err := server.Store.Read(finished.OperationId)
			if err != nil || completed.Result != operation.ResultSucceeded || completed.CandidateGenerationID != original.CandidateGenerationID {
				t.Fatalf("completion = %+v, %v", completed, err)
			}
			if kubeadmRuns != 1 {
				t.Fatalf("kubeadm ran %d times", kubeadmRuns)
			}
			unchanged, err := server.Store.Read(original.OperationID)
			if err != nil || !reflect.DeepEqual(original, unchanged) {
				t.Fatalf("original failure changed: %v", err)
			}
			identity, err := os.ReadFile(filepath.Join(server.Root, "etc/kubernetes/kubelet.conf"))
			if err != nil || string(identity) != "original kubelet identity" {
				t.Fatalf("identity changed: %q %v", identity, err)
			}
		})
	}
}
func TestBootstrapPromotionRecovery(t *testing.T) {
	for _, kind := range []string{"bootstrap-init", "bootstrap-join-worker", "external-worker"} {
		t.Run(kind, func(t *testing.T) {
			server := newTestServer(t)
			executor := newExecutorFor(server.BootMover, server.Root, server.Store, "before-interruption")
			executor.Async, executor.Now = false, server.Now
			var req *agentapi.SubmitOperationRequest
			if kind == "external-worker" {
				req = externalWorkerRequest(t, server, executor)
			} else {
				role := "control-plane"
				if kind == "bootstrap-join-worker" {
					role = "worker"
				}
				server.seedBootstrapRuntime(t, role)
				source, ref := configureExecutorBundle(t, executor, "v1.35.0", "promotion recovery runtime")
				req = submitRequest("interrupted-bootstrap-promotion")
				req.OperationKind, req.Bootstrap.SystemRole = kind, role
				if role == "worker" {
					req.Bootstrap.WorkerJoinMaterial = validWorkerJoinMaterial()
				}
				setSubmitRequestBundle(req, source, ref)
			}
			originalSelection, err := generation.ReadBootSelection(server.Root)
			if err != nil {
				t.Fatal(err)
			}
			executor.RunReadiness = func(_ context.Context, argv []string, _ func(int)) ToolResult {
				if argv[0] != "" {
					writeTestFile(t, filepath.Join(server.Root, "run/katl/activated-generation"), argv[0]+"\n")
				}
				return ToolResult{}
			}
			starts := 0
			executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
				if kind == "external-worker" && argv[0] == "/usr/bin/kubectl" {
					return ToolResult{Stdout: []byte("True")}
				}
				if kind == "external-worker" && len(argv) > 1 && argv[1] == "is-active" {
					return ToolResult{}
				}
				starts++
				if kind == "external-worker" {
					writeExternalWorkerCertificate(t, server.Root, executor.clock())
				} else {
					writeTestFile(t, filepath.Join(server.Root, "etc/kubernetes/kubelet.conf"), "original kubelet identity")
				}
				return ToolResult{}
			}
			executor.ConfigureLocalAPI = func(context.Context, string, operation.BootstrapRequest, ToolRunner) error { return nil }
			executor.RunPostHealth = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
			// Interrupt after durable promotion, before updating the EFI default.
			executor.BootMover = server.BootMover
			efi := server.efi
			efi.defaultHook = func(string) error { panic("process lost") }
			server.Dispatcher = executor
			func() {
				defer func() {
					if recovered := recover(); recovered != "process lost" {
						t.Fatalf("unexpected interruption: %v", recovered)
					}
				}()
				if _, err := server.SubmitOperation(context.Background(), req); err != nil {
					t.Fatal(err)
				}
			}()
			recordActivation(t, server.Root, originalSelection.DefaultGenerationID)
			if _, err := AuditStartup(server.Store, server.Now()); err != nil {
				t.Fatal(err)
			}
			ids, err := server.Store.OperationIDs()
			if err != nil || len(ids) != 1 {
				t.Fatalf("interrupted operations: %v: %v", ids, err)
			}
			previous, err := server.Store.Read(ids[0])
			if err != nil || !bootstrapContinuationEligible(previous) {
				t.Fatalf("promotion is not resumable: %+v: %v", previous, err)
			}
			restarted := newExecutorFor(server.BootMover, server.Root, server.Store, "after-interruption")
			restarted.Async, restarted.Now = false, server.Now
			// Activation is refused while the promotion is pending.
			restarted.RunReadiness = func(context.Context, []string, func(int)) ToolResult {
				return ToolResult{ExitStatus: 1, Stderr: []byte("boot move in progress")}
			}
			restarted.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
				if argv[0] == "/usr/bin/kubectl" {
					return ToolResult{Stdout: []byte("True")}
				}
				if len(argv) > 1 && argv[1] == "is-active" {
					return ToolResult{}
				}
				t.Fatal("repeated native bootstrap")
				return ToolResult{}
			}
			restarted.ConfigureLocalAPI = executor.ConfigureLocalAPI
			restarted.RunPostHealth = executor.RunPostHealth
			efi.defaultHook = nil
			restarted.BootMover = server.restartAgent(t)
			server.Dispatcher = restarted
			req.ClientRequestId, req.RequestDigest = "recover-promoted-bootstrap", ""
			// The interrupted promotion is not published, so the running generation
			// remains the node's current generation.
			req.ExpectedCurrentGenerationId = previous.ExpectedCurrentGenerationID
			req.Bootstrap.ResumeOperationId = previous.OperationID
			req.Bootstrap.BootstrapKubeconfig, req.Bootstrap.WorkerJoinMaterial = nil, nil
			accepted, err := server.SubmitOperation(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			completed, err := server.Store.Read(accepted.OperationId)
			if err != nil || completed.Result != operation.ResultSucceeded || starts != 1 {
				t.Fatalf("promotion did not converge without bootstrap: %+v starts=%d err=%v", completed, starts, err)
			}
			if got := efi.observed(); got.Default != "katl-"+previous.CandidateGenerationID+".conf" {
				t.Fatalf("firmware default = %q, want the promoted candidate", got.Default)
			}
			assertBootstrapGenerationLive(t, server.Root, previous.CandidateGenerationID, previous.OperationID)
		})
	}
}

func TestBootstrapStoppedBeforeLocalAPIAccess(t *testing.T) {
	for _, scenario := range []struct {
		kind     string
		rebooted bool
	}{
		{"bootstrap-init", false},
		{"bootstrap-init", true},
		{"bootstrap-join-worker", false},
		{"bootstrap-join-worker", true},
	} {
		t.Run(fmt.Sprintf("%s/rebooted=%t", scenario.kind, scenario.rebooted), func(t *testing.T) {
			kind := scenario.kind
			server := newTestServer(t)
			role := "control-plane"
			if kind == "bootstrap-join-worker" {
				role = "worker"
			}
			server.seedBootstrapRuntime(t, role)
			executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
			executor.Async, executor.Now = false, server.Now
			source, ref := configureExecutorBundle(t, executor, "v1.35.0", "stopped runtime")
			server.Dispatcher = executor
			kubeadmRuns := 0
			executor.RunReadiness = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
			executor.RunTool = func(_ context.Context, _ []string, started func(int)) ToolResult {
				kubeadmRuns++
				started(123)
				writeTestFile(t, filepath.Join(server.Root, "etc/kubernetes/kubelet.conf"), "kubelet identity")
				return ToolResult{}
			}
			executor.ConfigureLocalAPI = func(context.Context, string, operation.BootstrapRequest, ToolRunner) error { panic(powerCut{}) }
			executor.RunPostHealth = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
			req := submitRequest("bootstrap-stopped")
			req.OperationKind, req.Bootstrap.SystemRole = kind, role
			if role == "worker" {
				req.Bootstrap.WorkerJoinMaterial = validWorkerJoinMaterial()
			}
			setSubmitRequestBundle(req, source, ref)

			runUntilPowerCut(t, func() error {
				_, err := server.SubmitOperation(context.Background(), req)
				return err
			})
			if _, err := AuditStartup(server.Store, server.Now()); err != nil {
				t.Fatal(err)
			}
			if err := recoverInterruptedOperations(server.BootMover, server.Store, server.Now(), nil); err != nil {
				t.Fatal(err)
			}

			ids, err := server.Store.OperationIDs()
			if err != nil || len(ids) != 1 {
				t.Fatalf("operations = %v, %v", ids, err)
			}
			// A reboot before the commit boots the previous generation, so
			// nothing of the prepared runtime runs until it is restored.
			running, apiServing := !scenario.rebooted, !scenario.rebooted
			if scenario.rebooted {
				record, err := server.Store.Read(ids[0])
				if err != nil {
					t.Fatal(err)
				}
				// Terminal records are immutable through the product API.
				if err := os.RemoveAll(filepath.Join(server.Store.Root, record.OperationID)); err != nil {
					t.Fatal(err)
				}
				record.Invocations[0].BootID = "previous-boot"
				if _, err := server.Store.Create(record, "previous-boot-fixture", record.CreatedAt); err != nil {
					t.Fatal(err)
				}
			}
			// After the reboot the first restore stops between activating the
			// candidate and starting its units.
			stopRestore := scenario.rebooted
			executor.RunReadiness = func(_ context.Context, argv []string, _ func(int)) ToolResult {
				if argv[0] != "" {
					writeTestFile(t, filepath.Join(server.Root, "run/katl/activated-generation"), argv[0]+"\n")
				}
				if stopRestore {
					stopRestore = false
					return ToolResult{ExitStatus: 1}
				}
				running = running || argv[0] != ""
				return ToolResult{}
			}
			starting := true
			executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
				if len(argv) > 1 && argv[1] == "is-active" {
					if !running {
						return ToolResult{ExitStatus: 3}
					}
					return ToolResult{}
				}
				if argv[0] != "/usr/bin/kubectl" {
					kubeadmRuns++
					return ToolResult{}
				}
				if !running || starting {
					starting = false
					return ToolResult{ExitStatus: 1}
				}
				apiServing = true
				return ToolResult{}
			}
			stopped, err := server.GetOperation(context.Background(), &agentapi.GetOperationRequest{OperationId: ids[0]})
			if err != nil || !stopped.Terminal || !stopped.ResumeSupported {
				t.Fatalf("stopped bootstrap = %+v, %v; want it resumable", stopped, err)
			}
			executor.ConfigureLocalAPI = func(context.Context, string, operation.BootstrapRequest, ToolRunner) error {
				if !running || (role == "control-plane" && !apiServing) {
					return errors.New("the local Kubernetes API is not serving")
				}
				return nil
			}
			rerun := proto.Clone(req).(*agentapi.SubmitOperationRequest)
			rerun.RequestDigest, rerun.ClientRequestId = "", "bootstrap-stopped-retry"
			rerun.Bootstrap.ResumeOperationId = ids[0]
			rerun.Bootstrap.WorkerJoinMaterial = nil
			accepted, err := server.SubmitOperation(context.Background(), rerun)
			if err != nil {
				t.Fatal(err)
			}
			if scenario.rebooted {
				rerun = proto.Clone(rerun).(*agentapi.SubmitOperationRequest)
				rerun.RequestDigest, rerun.ClientRequestId = "", "bootstrap-stopped-retry-2"
				rerun.Bootstrap.ResumeOperationId = accepted.OperationId
				if accepted, err = server.SubmitOperation(context.Background(), rerun); err != nil {
					t.Fatal(err)
				}
			}
			finished, err := server.Store.Read(accepted.OperationId)
			if err != nil || finished.Result != operation.ResultSucceeded {
				t.Fatalf("rerun = %+v, %v", finished, err)
			}
			if kubeadmRuns != 1 {
				t.Fatalf("kubeadm ran %d times", kubeadmRuns)
			}
		})
	}
}
