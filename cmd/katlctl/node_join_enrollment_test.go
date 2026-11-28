package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/bootstrap/cluster"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc"
)

func TestNodeJoinEnrollment(t *testing.T) {
	for _, topology := range []string{"managed", "external"} {
		for _, test := range []struct {
			name, enrollment, afterSubmit, want, wantError string
			submit, submitFailure, differentReceipt        bool
			trial, unhealthy, healthOnly                   bool
		}{
			{name: "resume after promotion", enrollment: "resumable", submit: true, afterSubmit: "enrolled", want: "joined"},
			{name: "resume fails after promotion", enrollment: "resumable", submit: true, submitFailure: true, wantError: "join finalization failed"},
			{name: "missing success after submit", enrollment: "resumable", submit: true, afterSubmit: "resumable", wantError: "did not report a succeeded join receipt"},
			{name: "different receipt after submit", enrollment: "resumable", submit: true, afterSubmit: "enrolled", differentReceipt: true, wantError: "did not report a succeeded join receipt"},
			{name: "enrollment disappears after submit", enrollment: "resumable", submit: true, wantError: "did not report a succeeded join receipt"},
			{name: "wait before finishing trial", enrollment: "in-progress", trial: true, want: "joined"},
			{name: "repeat with succeeded receipt", enrollment: "enrolled", want: "unchanged"},
			{name: "healthy without receipt", enrollment: "none", want: "unchanged", healthOnly: true},
			{name: "unhealthy without receipt", enrollment: "none", unhealthy: true, wantError: "already configured but is not healthy"},
			{name: "old agent", want: "unchanged"},
		} {
			for _, output := range []string{"text", "json"} {
				t.Run(topology+"/"+test.name+"/"+output, func(t *testing.T) {
					const candidate = "bootstrap-join-example-candidate"
					const receiptID = "expected-join"
					path, node, role, endpoint, kind := "", "cp-2", "control-plane", "", "bootstrap-join-control-plane"
					if topology == "external" {
						p, target := writeExternalWorkerJoinConfig(t)
						path, node, role, endpoint, kind = p, target.Name, string(target.SystemRole), "api.external.test:6443", "bootstrap-join-worker"
					} else {
						path = writeMultiControlPlaneClusterConfig(t)
					}
					status := func(name, role, generation, machine string) *agentapi.NodeStatus {
						return &agentapi.NodeStatus{
							MachineId: machine, EnrollmentId: "enrollment-" + name, InventoryNodeName: name,
							CurrentGenerationId: generation, AgentStartId: "before", BootHealthState: "healthy",
							Kubernetes: &agentapi.KubernetesStatus{
								State: "ready", Role: role, NodeName: name, KubeletActive: true,
								ControlPlaneComponentsReady: role == "control-plane", NodeReady: true,
							},
						}
					}
					target := &joinWatchAgent{fakeKatlcAgentClient: &fakeKatlcAgentClient{
						nodeStatus: status(node, role, candidate, "machine-"+node),
						generation: &agentapi.Generation{GenerationId: candidate, CommitState: "committed", HealthState: "healthy", BootState: "good"},
					}}
					kubernetes := target.nodeStatus.Kubernetes
					kubernetes.ExternalEndpoint = endpoint
					setEnrollment := func(state, id string) {
						switch state {
						case "":
							kubernetes.Enrollment = nil
						case "none":
							kubernetes.Enrollment = &agentapi.Enrollment{State: "none"}
						default:
							kubernetes.Enrollment = &agentapi.Enrollment{State: state, OperationId: id, OperationKind: kind, Role: role, CandidateGenerationId: candidate}
						}
					}
					setEnrollment(test.enrollment, receiptID)
					if test.unhealthy {
						kubernetes.State, kubernetes.KubeletActive, kubernetes.NodeReady = "waiting-for-kubelet", false, false
					}

					var watched bool
					if test.trial {
						target.generation.CommitState, target.generation.HealthState = "trial", "unknown"
						// A control plane can look like a worker until admin.conf is written.
						kubernetes.Role = "worker"
						kubernetes.ControlPlaneComponentsReady = false
						target.operationStatus = &agentapi.OperationStatus{OperationId: receiptID, OperationKind: kind, Phase: "post-kubeadm-health"}
						target.watch = func(req *agentapi.WatchOperationRequest) agentapi.KatlcAgent_WatchOperationClient {
							if req.GetOperationId() != receiptID {
								t.Fatalf("watched operation %q, want %q", req.GetOperationId(), receiptID)
							}
							final := &agentapi.OperationStatus{OperationId: receiptID, OperationKind: kind, Terminal: true, Result: operation.ResultSucceeded}
							return &joinReceiptStream{
								fakeOperationStream: fakeOperationStream{events: []*agentapi.OperationEvent{{JournalSeq: 1, Terminal: true, Status: final}}},
								onTerminal: func() {
									watched = true
									setEnrollment("enrolled", receiptID)
									kubernetes.Role = role
									kubernetes.ControlPlaneComponentsReady = role == "control-plane"
								},
							}
						}
						target.onReboot = func(*agentapi.RebootRequest) {
							if !watched {
								t.Fatal("rebooted the trial candidate before waiting for its receipt")
							}
							target.generation.CommitState, target.generation.HealthState = "committed", "healthy"
							target.nodeStatus.AgentStartId = "after"
						}
					}

					oldDial, oldManagedJoin, oldExternalJoin := dialKatlcAgent, runAgentNodeJoin, runAgentExternalWorkerJoin
					t.Cleanup(func() {
						dialKatlcAgent, runAgentNodeJoin, runAgentExternalWorkerJoin = oldDial, oldManagedJoin, oldExternalJoin
					})
					coordinator := &fakeKatlcAgentClient{
						nodeStatus: status("cp-1", "control-plane", "0", "cp-machine"),
						generation: &agentapi.Generation{GenerationId: "0", CommitState: "committed", HealthState: "healthy", BootState: "good"},
					}
					dialKatlcAgent = func(_ context.Context, address string) (katlcAgentConnection, error) {
						switch {
						case topology == "managed" && address == "10.0.0.11:9443" && test.submit:
							return katlcAgentConnection{Client: coordinator, Close: func() error { return nil }}, nil
						case topology == "managed" && address == "10.0.0.12:9443", topology == "external" && address == "10.0.0.21:9443":
							return katlcAgentConnection{Client: target, Close: func() error { return nil }}, nil
						default:
							return katlcAgentConnection{}, fmt.Errorf("unexpected node contact at %s", address)
						}
					}
					submits := 0
					submit := func() (cluster.Result, error) {
						submits++
						if !test.submit {
							t.Fatal("unexpected join submission")
						}
						if test.submitFailure {
							return cluster.Result{}, errors.New("join finalization failed")
						}
						id := receiptID
						if test.differentReceipt {
							id = "different-join"
						}
						setEnrollment(test.afterSubmit, id)
						return cluster.Result{Phases: []cluster.Phase{{Node: node, OperationID: receiptID}}}, nil
					}
					runAgentNodeJoin = func(context.Context, cluster.Request, string, cluster.AgentBootstrapDependencies) (cluster.Result, error) {
						if topology != "managed" {
							t.Fatal("external join submitted a managed join")
						}
						return submit()
					}
					runAgentExternalWorkerJoin = func(_ context.Context, _ cluster.Request, _ string, credentials []byte, _ cluster.AgentBootstrapDependencies) (cluster.Result, error) {
						if topology != "external" || len(credentials) != 0 {
							t.Fatal("external continuation should use the existing enrollment credentials")
						}
						return submit()
					}

					var stdout, stderr bytes.Buffer
					err := run(t.Context(), []string{"node", "join", node, "--config", path, "-o", output}, &stdout, &stderr)
					if test.wantError != "" {
						if err == nil || !strings.Contains(err.Error(), test.wantError) || stdout.Len() != 0 {
							t.Fatalf("join = %v, stdout = %q, want refusal %q with no success output", err, stdout.String(), test.wantError)
						}
					} else {
						if err != nil {
							t.Fatalf("join: %v\n%s", err, stderr.String())
						}
						want := node + " is already joined\n"
						if test.want == "joined" {
							want = node + " joined Kubernetes\n"
						}
						if test.healthOnly {
							want += "no join record was found on this installation; confirmed from Kubernetes health only\n"
						}
						if output == "json" {
							verified := ""
							if test.healthOnly {
								verified = `,"verified":"health-only"`
							}
							want = fmt.Sprintf("{\"node\":%q,\"result\":%q%s}\n", node, test.want, verified)
						}
						if stdout.String() != want {
							t.Fatalf("stdout = %q, want %q", stdout.String(), want)
						}
					}
					if submits > 1 || (submits == 1) != test.submit {
						t.Fatalf("join submissions = %d, want submission %t", submits, test.submit)
					}
					if watched != test.trial || len(target.rebootRequests) > 1 || (len(target.rebootRequests) == 1) != test.trial {
						t.Fatalf("watched = %t and reboots = %d, want trial completion %t", watched, len(target.rebootRequests), test.trial)
					}
					if test.enrollment != "" && target.operationsRequest != nil {
						t.Fatal("read a window of recent operations despite having enrollment")
					}
					if test.enrollment == "enrolled" && output == "json" {
						stdout.Reset()
						err := run(t.Context(), []string{"node", "status", node, "--config", path, "-o", "json"}, &stdout, &stderr)
						if err != nil {
							t.Fatalf("node status did not expose receipt %s: %v\n%s", receiptID, err, stdout.String())
						}
						var report struct {
							Kubernetes struct {
								Enrollment struct {
									OperationID string `json:"operationId"`
									State       string `json:"state"`
								} `json:"enrollment"`
							} `json:"kubernetes"`
						}
						if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
							t.Fatal(err)
						}
						if got := report.Kubernetes.Enrollment; got.OperationID != receiptID || got.State != "enrolled" {
							t.Fatalf("reported enrollment = %+v, want enrolled from receipt %s", got, receiptID)
						}
					}
				})
			}
		}
	}
}

type joinWatchAgent struct {
	*fakeKatlcAgentClient
	watch func(*agentapi.WatchOperationRequest) agentapi.KatlcAgent_WatchOperationClient
}

func (a *joinWatchAgent) WatchOperation(_ context.Context, req *agentapi.WatchOperationRequest, _ ...grpc.CallOption) (agentapi.KatlcAgent_WatchOperationClient, error) {
	if a.watch == nil {
		return nil, fmt.Errorf("unexpected watch for operation %s", req.GetOperationId())
	}
	return a.watch(req), nil
}

type joinReceiptStream struct {
	fakeOperationStream
	onTerminal func()
}

func (s *joinReceiptStream) Recv() (*agentapi.OperationEvent, error) {
	event, err := s.fakeOperationStream.Recv()
	if event.GetTerminal() {
		s.onTerminal()
	}
	return event, err
}
