package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/cluster"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
)

func unrecoveredStatus() *agentapi.OperationStatus {
	return &agentapi.OperationStatus{
		OperationId:      "operation-1",
		Phase:            "activate",
		Result:           operation.ResultFailedNeedsRepair,
		RecoveryRequired: true,
		FailureReason:    "startup recovery failed: boot default unavailable",
		NextAction:       "correct the cause, then check this operation again",
	}
}

type singleAgentConnector struct{ client *fakeKatlcAgentClient }

func (c singleAgentConnector) Connect(context.Context, inventory.PlannedNode) (cluster.AgentConnection, error) {
	return cluster.AgentConnection{Client: c.client}, nil
}

func TestWaitsStopAtUnrecoveredOperation(t *testing.T) {
	tests := map[string]func(context.Context) error{
		"accepted operation": func(ctx context.Context) error {
			client := &fakeOperationClient{watchErrs: []error{errors.New("stream unavailable")}, statuses: []*agentapi.OperationStatus{unrecoveredStatus()}}
			_, err := followOperation(ctx, client, &agentapi.GetOperationRequest{OperationId: "operation-1"}, &agentapi.OperationStatus{OperationId: "operation-1", Phase: "accepted"}, io.Discard)
			return err
		},
		"node configuration": func(ctx context.Context) error {
			client := &fakeKatlcAgentClient{operationStatus: unrecoveredStatus()}
			_, err := waitClusterApplyNodeConfig(ctx, client, &agentapi.OperationAccepted{OperationId: "operation-1"}, "cp-1", io.Discard)
			return err
		},
		"control plane configuration": func(ctx context.Context) error {
			client := &fakeKatlcAgentClient{operationStatus: unrecoveredStatus()}
			_, err := waitKubeadmControlPlaneConfig(ctx, client, "operation-1", "apiServer", "cp-1", io.Discard)
			return err
		},
		"kubernetes upgrade": func(ctx context.Context) error {
			client := &fakeKatlcAgentClient{operationStatus: unrecoveredStatus()}
			_, err := waitKubernetesUpgrade(ctx, client, "operation-1", "cp-1", io.Discard)
			return err
		},
		"etcd member removal": func(ctx context.Context) error {
			previous := newWipeClusterConnector
			defer func() { newWipeClusterConnector = previous }()
			client := &fakeKatlcAgentClient{
				nodeStatus:      &agentapi.NodeStatus{MachineId: "machine-cp-1", EnrollmentId: "enrollment-cp-1", InventoryNodeName: "cp-1", CurrentGenerationId: "gen-1"},
				submitAccepted:  &agentapi.OperationAccepted{OperationId: "operation-1"},
				operationStatus: unrecoveredStatus(),
			}
			newWipeClusterConnector = func() cluster.AgentConnector {
				return singleAgentConnector{client}
			}
			plan := etcdRemovalPlan{
				Target:      inventory.PlannedNode{Name: "cp-2"},
				Coordinator: inventory.PlannedNode{Name: "cp-1", EnrollmentID: "enrollment-cp-1", MachineID: "machine-cp-1"},
				Member:      &agentapi.EtcdMember{Id: "1"},
				Status:      &agentapi.EtcdStatus{ClusterId: "2"},
			}
			return submitEtcdRemoval(ctx, plan, time.Hour, io.Discard, "test")
		},
	}
	for name, wait := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()

				err := wait(ctx)

				var unrecovered *agentapi.UnrecoveredError
				if !errors.As(err, &unrecovered) {
					t.Fatalf("wait error = %v, want an unrecovered operation", err)
				}
				for _, want := range []string{"operation-1", "boot default unavailable", "check this operation again"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not report %q", err, want)
					}
				}
			})
		})
	}
}

// The rollout report carries the node's own next action, not the one for a
// wait whose outcome is unknown.
func TestKubernetesUpgradeReportsUnrecoveredOperation(t *testing.T) {
	node := workstation.Node{Name: "cp-1", ManagementEndpoint: "192.0.2.1:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "machine-cp-1"}
	clusterConfig, configPath := writeKubernetesUpgradeConfig(t, "v1.36.1", node)
	client := healthyKubernetesUpgradeClient()
	client.nodeStatus.MachineId = node.MachineID
	client.generation.Sysexts[0].PayloadVersion = "v1.36.0"
	client.onSubmit = func(req *agentapi.SubmitOperationRequest) {
		if !req.DryRun && req.OperationKind == "kubeadm-upgrade" {
			client.operationStatus = unrecoveredStatus()
		}
	}
	previousDial, previousEndpointDial := dialKatlcAgent, dialKubernetesEndpoint
	t.Cleanup(func() { dialKatlcAgent, dialKubernetesEndpoint = previousDial, previousEndpointDial })
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	dialKubernetesEndpoint = func(context.Context, string) error { return nil }

	var stdout bytes.Buffer
	err := runKubernetesUpgrade(t.Context(), kubernetesUpgradeOptions{clusterConfig: clusterConfig, configPath: configPath, timeout: time.Minute, output: "json"}, &stdout, io.Discard)
	var unrecovered *agentapi.UnrecoveredError
	if !errors.As(err, &unrecovered) {
		t.Fatalf("runKubernetesUpgrade() error = %v, want an unrecovered operation", err)
	}
	var report kubernetesUpgradeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Nodes) != 1 || !report.Nodes[0].RecoveryRequired || report.Nodes[0].NextAction != unrecoveredStatus().NextAction {
		t.Fatalf("report = %s", stdout.String())
	}
}
