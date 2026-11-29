package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlc/transport"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// A join that failed before the target was asked to join keeps the cause of
// the coordinator's failure, so katlctl can wait for a coordinator that
// stopped answering and still stop at once for a credential failure. A failure
// after the target accepted the join is never repeated blindly.
func TestRunAgentNodeJoinFailureClassification(t *testing.T) {
	dropped := grpcstatus.Error(codes.Unavailable, "error reading from server: EOF")
	untrusted := grpcstatus.Error(codes.Unavailable, "transport: authentication handshake failed: x509: certificate signed by unknown authority")

	for _, test := range []struct {
		name                string
		coordinator, target func(*fakeAgentClient)
		wantWait            bool
		wantFailedNode      string
	}{
		{
			name:           "coordinator drops the readiness check",
			coordinator:    func(c *fakeAgentClient) { c.statusErr = dropped },
			wantFailedNode: "cp-1", wantWait: true,
		},
		{
			name:           "coordinator drops the join material request",
			coordinator:    func(c *fakeAgentClient) { c.createMaterialErr = dropped },
			wantFailedNode: "cp-1", wantWait: true,
		},
		{
			name:           "coordinator refuses its credentials at the join material request",
			coordinator:    func(c *fakeAgentClient) { c.createMaterialErr = untrusted },
			wantFailedNode: "cp-1", wantWait: false,
		},
		{
			name:           "target drops the readiness check",
			target:         func(c *fakeAgentClient) { c.statusErr = dropped },
			wantFailedNode: "cp-2", wantWait: true,
		},
		{
			name:     "target drops the join submission",
			target:   func(c *fakeAgentClient) { c.submitErr = dropped },
			wantWait: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			inv := validSingleNodeInventory(t)
			inv.ControlPlaneEndpoint = mustHostPort(t, "api.katl.test:6443")
			inv.Nodes[0].KubernetesAddress = mustKubernetesAddr(t, "10.1.0.11")
			inv.Nodes = append(inv.Nodes, inventory.Node{
				Name:              "cp-2",
				Address:           mustManagementAddress(t, "10.0.0.12"),
				KubernetesAddress: mustKubernetesAddr(t, "10.1.0.12"),
				SystemRole:        inventory.RoleControlPlane,
				Access:            inventory.Access{Method: "agent"},
				KubeadmConfig:     inventory.KubeadmConfig{Ref: "control-plane", Path: "/etc/katl/kubeadm/control-plane/config.yaml", Intent: inventory.IntentControlPlane},
				KubernetesVersion: "v1.36.1",
				EnrollmentID:      "enrollment-cp-2",
				MachineID:         "machine-cp-2",
			})
			cp1 := &fakeAgentClient{
				status: readyAgentStatusWithKinds("machine-cp-1", "bootstrap-init"),
				createMaterial: &agentapi.CreateWorkerJoinMaterialResponse{
					MaterialRef:        "operation:existing-cluster/control-plane:cp-2",
					WorkerJoinMaterial: &agentapi.WorkerJoinMaterial{ExpiresAt: "2026-06-16T13:00:00Z", JoinArgv: []string{"kubeadm", "join", "api.katl.test:6443", "--token", "abcdef.0123456789abcdef", "--discovery-token-ca-cert-hash", "sha256:" + strings.Repeat("a", 64), "--control-plane", "--certificate-key", strings.Repeat("b", 64)}, DiscoveryKubeconfig: []byte("apiVersion: v1\nkind: Config\nclusters:\n  - name: katl-discovery\n    cluster:\n      certificate-authority-data: ca-data\n      server: https://api.katl.test:6443\n")},
				},
			}
			cp2 := &fakeAgentClient{status: readyAgentStatusWithKinds("machine-cp-2", "bootstrap-join-control-plane")}
			if test.coordinator != nil {
				test.coordinator(cp1)
			}
			if test.target != nil {
				test.target(cp2)
			}

			_, err := RunAgentNodeJoin(context.Background(), Request{Inventory: inv, InitNode: "cp-1"}, "cp-2", AgentBootstrapDependencies{
				Connector: newFakeAgentConnector(map[string]*fakeAgentClient{"cp-1": cp1, "cp-2": cp2}),
				Actor:     "katlctl node join",
			})

			if err == nil {
				t.Fatal("join succeeded")
			}
			if got, _ := JoinNotSubmittedAt(err); got != test.wantFailedNode {
				t.Errorf("failed node before the join = %q, want %q; error: %v", got, test.wantFailedNode, err)
			}
			if got := transport.ManagementNotAnswering(err); got != test.wantWait {
				t.Errorf("ManagementNotAnswering = %t, want %t; error: %v", got, test.wantWait, err)
			}
			var status interface{ GRPCStatus() *grpcstatus.Status }
			if !errors.As(err, &status) && test.wantFailedNode != "" {
				t.Errorf("error lost its gRPC status: %v", err)
			}
		})
	}
}

// The join output never shows secrets that the cause carries, although the
// cause stays available for classification.
func TestRedactedErrorHidesSecretsAndKeepsCause(t *testing.T) {
	cause := grpcstatus.Error(codes.Unavailable, "EOF while sending --token abcdef.0123456789abcdef")
	err := fmt.Errorf("worker join material for cp-2: %w", redactedError{err: cause, node: "cp-1"})

	if strings.Contains(err.Error(), "abcdef.0123456789abcdef") {
		t.Fatalf("error exposes a bootstrap token: %v", err)
	}
	if !errors.Is(err, cause) || !notSubmitted(err) {
		t.Fatalf("error lost its cause: %v", err)
	}
}

func notSubmitted(err error) bool {
	_, ok := JoinNotSubmittedAt(err)
	return ok
}
