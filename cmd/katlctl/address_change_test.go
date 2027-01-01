package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlc/transport"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	workerCurrentEndpoint = "10.0.0.13:9443"
	workerDesiredEndpoint = "10.0.0.23:9443"
)

// writeMovedWorkerConfig writes a trusted-network cluster whose worker-1
// management.address names the worker's new address.
func writeMovedWorkerConfig(t *testing.T, workerKubernetes string) string {
	t.Helper()
	t.Setenv("KATLCTL_CONFIG", filepath.Join(t.TempDir(), "katlctl.yaml"))
	t.Setenv("KATLCTL_CONFIG_DIR", "")
	source := strings.Replace(configBundleSource(), "managementAuthentication: mtls", "managementAuthentication: trusted-network", 1) + `    - name: worker-1
      management:
        address: 10.0.0.23
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-worker-root
` + workerKubernetes
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func movedWorkerClient(agentStart string) *fakeKatlcAgentClient {
	client := healthyHostClient("machine-worker-1", agentStart, "generation-1")
	client.nodeStatus.InventoryNodeName = "worker-1"
	client.nodeStatus.Kubernetes = &agentapi.KubernetesStatus{State: "ready", Role: "worker", NodeName: "worker-1", KubeletActive: true, NodeReady: true}
	return client
}

func TestClusterApplyStagesWorkerAddressChange(t *testing.T) {
	path := writeMovedWorkerConfig(t, "")
	worker := movedWorkerClient("agent-1")
	worker.validateResult = &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: generation.ApplyModeNextBoot, ChangedDomains: []string{configapply.DomainHostConfiguration}}
	worker.submitAccepted = &agentapi.OperationAccepted{OperationId: "stage-worker-1"}
	worker.operationStatus = &agentapi.OperationStatus{OperationId: "stage-worker-1", Terminal: true, Result: operation.ResultSucceeded}
	var dialed []string
	installKatlcDial(t, func(endpoint string) {
		dialed = append(dialed, endpoint)
		if endpoint != workerCurrentEndpoint {
			t.Fatalf("apply dialed %s; the worker answers only at %s", endpoint, workerCurrentEndpoint)
		}
	}, worker)

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "worker-1", "--endpoint", "10.0.0.13"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, stderr.String())
	}

	if len(dialed) == 0 {
		t.Fatal("apply did not contact the worker")
	}
	if got := worker.validateRequest.GetApplyMode(); got != generation.ApplyModeNextBoot {
		t.Fatalf("validation apply mode = %q, want next-boot", got)
	}
	var staged int
	for _, request := range worker.submitRequests {
		if request.GetConfigApply() != nil {
			staged++
			if request.GetConfigApply().GetApplyMode() != generation.ApplyModeNextBoot {
				t.Fatalf("config apply mode = %q, want next-boot", request.GetConfigApply().GetApplyMode())
			}
		}
		if request.GetKubeadmControlPlaneConfig() != nil {
			t.Fatal("Kubernetes configuration ran before the worker rebooted at its new address")
		}
	}
	if staged != 1 {
		t.Fatalf("config apply operations = %d, want 1", staged)
	}
	want := "katlctl node reboot worker-1 --config " + path + " --endpoint 10.0.0.13', which waits for it at 10.0.0.23"
	if !strings.Contains(stdout.String(), want) {
		t.Fatalf("stdout = %q, want reboot guidance containing %q", stdout.String(), want)
	}
}

func TestClusterApplyRefusesAddressChange(t *testing.T) {
	for _, test := range []struct {
		name             string
		args             []string
		workerKubernetes string
		dials            bool
		want             string
	}{
		{name: "live", args: []string{"--node", "worker-1", "--endpoint", "10.0.0.13", "--mode", "live"}, dials: true, want: "moving worker-1 from 10.0.0.13 to 10.0.0.23 requires a reboot"},
		{name: "no node", args: []string{"--endpoint", "10.0.0.13"}, want: "exactly one --node"},
		{name: "two nodes", args: []string{"--node", "worker-1", "--node", "cp-1", "--endpoint", "10.0.0.13"}, want: "exactly one --node"},
		{name: "pinned kubelet", args: []string{"--node", "worker-1", "--endpoint", "10.0.0.13"}, workerKubernetes: "      kubernetes:\n        address: 10.0.0.13\n", dials: true, want: "pins its kubelet node IP to 10.0.0.13"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeMovedWorkerConfig(t, test.workerKubernetes)
			worker := movedWorkerClient("agent-1")
			installKatlcDial(t, func(endpoint string) {
				if !test.dials {
					t.Fatalf("refused change dialed %s", endpoint)
				}
			}, worker)

			err := run(context.Background(), append([]string{"cluster", "apply", "--config", path}, test.args...), &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
			if worker.validateRequest != nil || len(worker.submitRequests) != 0 {
				t.Fatal("refused change reached node validation or mutation")
			}
		})
	}
}

func TestClusterApplyGuidesUnansweredWorkerAddress(t *testing.T) {
	for _, test := range []struct {
		name       string
		saved      string
		desiredErr error
		answeredAs string
		want       string
		notWant    string
	}{
		{name: "saved previous address", saved: workerCurrentEndpoint, desiredErr: context.DeadlineExceeded, want: "worker-1 is not answering at 10.0.0.23:9443, and the saved context last reached it at 10.0.0.13:9443; if you are changing its address, run 'katlctl cluster apply --config CONFIG --node worker-1 --endpoint 10.0.0.13'"},
		{name: "refused at desired address", saved: workerCurrentEndpoint, desiredErr: grpcstatus.Error(codes.Unavailable, "connection refused"), want: "--node worker-1 --endpoint 10.0.0.13'"},
		{name: "no saved context", desiredErr: context.DeadlineExceeded, want: "run 'katlctl cluster apply --config CONFIG --node worker-1 --endpoint CURRENT_ADDRESS' with the address it answers at now"},
		{name: "saved address is configured", saved: workerDesiredEndpoint, desiredErr: context.DeadlineExceeded, want: "--endpoint CURRENT_ADDRESS", notWant: "saved context last reached"},
		{name: "answers at desired address", answeredAs: "worker-2", want: `answered as enrolled node "worker-2"`, notWant: "--endpoint"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeMovedWorkerConfig(t, "")
			if test.saved != "" {
				saved := workstation.Config{}.UpsertCluster("lab", workstation.Cluster{Name: "lab", Nodes: []workstation.Node{
					{Name: "cp-1", ManagementEndpoint: "10.0.0.11:9443", SystemRole: inventory.RoleControlPlane},
					{Name: "worker-1", ManagementEndpoint: test.saved, SystemRole: inventory.RoleWorker},
				}})
				if err := workstation.Save(os.Getenv("KATLCTL_CONFIG"), saved); err != nil {
					t.Fatal(err)
				}
			}
			worker := movedWorkerClient("agent-1")
			if test.answeredAs != "" {
				worker.nodeStatus.InventoryNodeName = test.answeredAs
			}
			oldDial := dialKatlcAgent
			t.Cleanup(func() { dialKatlcAgent = oldDial })
			dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
				if endpoint == workerDesiredEndpoint && test.desiredErr != nil {
					return katlcAgentConnection{}, test.desiredErr
				}
				return katlcAgentConnection{Client: worker, Close: func() error { return nil }}, nil
			}

			err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "worker-1"}, &bytes.Buffer{}, &bytes.Buffer{})

			want := strings.ReplaceAll(test.want, "CONFIG", path)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want %q", err, want)
			}
			if test.notWant != "" && strings.Contains(err.Error(), test.notWant) {
				t.Fatalf("error = %v, want no %q", err, test.notWant)
			}
			if worker.validateRequest != nil || len(worker.submitRequests) != 0 {
				t.Fatal("unverified worker reached node validation or mutation")
			}
		})
	}
}

func TestHostRebootFollowsAddressChange(t *testing.T) {
	for _, test := range []struct {
		name string
		// answer returns the client answering at endpoint after the reboot.
		answer     func(endpoint string) *fakeKatlcAgentClient
		wantStdout string
		wantError  string
	}{
		{
			name: "new address",
			answer: func(endpoint string) *fakeKatlcAgentClient {
				if endpoint == workerDesiredEndpoint {
					return movedWorkerClient("agent-2")
				}
				return nil
			},
			wantStdout: "worker-1 rebooted successfully at 10.0.0.23; health OK\n",
		},
		{
			name: "previous address",
			answer: func(endpoint string) *fakeKatlcAgentClient {
				if endpoint == workerCurrentEndpoint {
					return movedWorkerClient("agent-2")
				}
				return nil
			},
			wantError: "still answers at its previous address 10.0.0.13",
		},
		{
			name: "other installation",
			answer: func(endpoint string) *fakeKatlcAgentClient {
				if endpoint == workerDesiredEndpoint {
					other := movedWorkerClient("agent-9")
					other.nodeStatus.MachineId = "machine-other"
					return other
				}
				return nil
			},
			wantError: "address 10.0.0.23:9443 answered as a different KatlOS installation",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeMovedWorkerConfig(t, "")
			before := movedWorkerClient("agent-1")
			rebooted := false
			before.onReboot = func(*agentapi.RebootRequest) { rebooted = true }
			oldDial := dialKatlcAgent
			t.Cleanup(func() { dialKatlcAgent = oldDial })
			dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
				client := before
				if rebooted {
					client = test.answer(endpoint)
				} else if endpoint != workerCurrentEndpoint {
					return katlcAgentConnection{}, errors.New("no route to host")
				}
				if client == nil {
					return katlcAgentConnection{}, errors.New("no route to host")
				}
				return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
			}
			previousInterval := upgradeRebootPollInterval
			upgradeRebootPollInterval = time.Millisecond
			t.Cleanup(func() { upgradeRebootPollInterval = previousInterval })

			var stdout, stderr bytes.Buffer
			err := run(context.Background(), []string{"node", "reboot", "worker-1", "--config", path, "--endpoint", "10.0.0.13", "--timeout", "1s"}, &stdout, &stderr)

			if len(before.rebootRequests) != 1 {
				t.Fatalf("reboot requests at the current address = %d, want 1", len(before.rebootRequests))
			}
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("error = %v, want %q", err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("reboot: %v\n%s", err, stderr.String())
			}
			if got := stdout.String(); got != test.wantStdout {
				t.Fatalf("stdout = %q, want %q", got, test.wantStdout)
			}
		})
	}
}

// TestAddressChangeRetryAfterMove covers rerunning a re-address step at the
// previous address once the worker answers only at its management.address.
func TestAddressChangeRetryAfterMove(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		// mtls selects a configuration whose nodes are reached through the
		// saved context instead of being observed at management.address.
		mtls bool
	}{
		{name: "apply", args: []string{"cluster", "apply", "--node", "worker-1", "--endpoint", "10.0.0.13"}},
		{name: "apply with saved context", args: []string{"cluster", "apply", "--node", "worker-1", "--endpoint", "10.0.0.13"}, mtls: true},
		{name: "reboot", args: []string{"node", "reboot", "worker-1", "--endpoint", "10.0.0.13", "--timeout", "1s"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeMovedWorkerConfig(t, "")
			if test.mtls {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(strings.Replace(string(data), "managementAuthentication: trusted-network", "managementAuthentication: mtls", 1)), 0o600); err != nil {
					t.Fatal(err)
				}
				saved := workstation.Config{}.UpsertCluster("lab", workstation.Cluster{Name: "lab", Nodes: []workstation.Node{
					{Name: "cp-1", ManagementEndpoint: "10.0.0.11:9443", SystemRole: inventory.RoleControlPlane},
					{Name: "worker-1", ManagementEndpoint: workerCurrentEndpoint, SystemRole: inventory.RoleWorker, EnrollmentID: "enrollment-worker-1", MachineID: "machine-worker-1"},
				}})
				if err := workstation.Save(os.Getenv("KATLCTL_CONFIG"), saved); err != nil {
					t.Fatal(err)
				}
			}
			moved := movedWorkerClient("agent-2")
			gone := movedWorkerClient("agent-1")
			gone.nodeStatusErr = grpcstatus.Error(codes.Unavailable, "dial tcp 10.0.0.13:9443: connect: no route to host")
			oldDial := dialKatlcAgent
			t.Cleanup(func() { dialKatlcAgent = oldDial })
			// Like gRPC, the dial succeeds and the first request fails.
			dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
				client := moved
				if endpoint == workerCurrentEndpoint {
					client = gone
				}
				return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
			}

			err := run(context.Background(), append(test.args, "--config", path), &bytes.Buffer{}, &bytes.Buffer{})

			want := "if worker-1 already moved to its management.address 10.0.0.23, finish with 'katlctl cluster apply --config " + path + " --node worker-1' without --endpoint"
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want %q", err, want)
			}
			if len(moved.submitRequests) != 0 || len(moved.rebootRequests) != 0 || len(gone.rebootRequests) != 0 {
				t.Fatal("a retry at the previous address changed a node")
			}
		})
	}
}

// TestClusterApplyChecksEndpointBeforeMove covers cluster apply --endpoint on
// a cluster whose cp-1, worker-1 and worker-2 answer at 192.0.2.11, .12 and
// .13. The address is checked before any move is decided, so a wrong address
// is told to check the address, and only a node that answered as itself on
// another host is refused a move.
func TestClusterApplyChecksEndpointBeforeMove(t *testing.T) {
	const down = ""
	// A control plane cannot move, so no failed check for one names the
	// worker re-address steps.
	notMoved := []string{"already moved", "context rebind", "re-address-a-worker"}
	tests := map[string]struct {
		args []string
		// routes sends an extra endpoint to the named node, or to a stopped
		// listener when the name is down.
		routes map[string]string
		// management selects how the nodes are reached: "" for
		// trusted-network management and no saved context, "saved" for
		// trusted-network management with a saved context, "mtls" for mTLS
		// with a secrets reference, and "bundle" for mTLS through the saved
		// context, without a secrets reference.
		management string
		// configured replaces cp-1's management.address after the context is
		// saved.
		configured string
		// dialedAsCP1 is an endpoint whose dial requires cp-1's name in the
		// certificate, whichever node serves it.
		dialedAsCP1 string
		// reinstalled makes the saved context record an earlier installation
		// of cp-1.
		reinstalled bool
		want        []string
		refuse      []string
		// onlyRead requires that the command made one status read, at this
		// endpoint, and nothing else.
		onlyRead string
		// proceeds requires that apply reached the node's config validation.
		proceeds bool
		// activationFailed makes every node report a failed generation
		// activation.
		activationFailed bool
		// workerPinnedAndMoved pins worker-1's kubernetes.address and changes
		// its management.address after the context is saved.
		workerPinnedAndMoved bool
		// saveThenRerun runs the context save the error names, and requires
		// that the same apply then reaches config validation.
		saveThenRerun bool
	}{
		"control plane, nothing answers": {
			args:   []string{"--node", "cp-1", "--endpoint", "192.0.2.99", "--timeout", "10s"},
			routes: map[string]string{"192.0.2.99:9443": down},
			want:   []string{"did not answer at 192.0.2.99:9443", "check that 192.0.2.99:9443 is the node's management address, then rerun the same command"},
			refuse: append([]string{"refusing to move", "node wipe", "restore management.address", "omit --endpoint"}, notMoved...),
		},
		"control plane, nothing answers, address edited": {
			args:       []string{"--node", "cp-1", "--endpoint", "192.0.2.99", "--timeout", "10s"},
			routes:     map[string]string{"192.0.2.99:9443": down},
			management: "saved",
			configured: "192.0.2.51",
			want:       []string{"did not answer at 192.0.2.99:9443", "check that 192.0.2.99:9443 is the node's management address, then rerun the same command"},
			refuse:     append([]string{"refusing to move", "node wipe", "omit --endpoint"}, notMoved...),
		},
		"worker, nothing answers, saved context at configured address": {
			args:       []string{"--node", "worker-1", "--endpoint", "192.0.2.99", "--timeout", "10s"},
			routes:     map[string]string{"192.0.2.99:9443": down},
			management: "saved",
			want: []string{
				"check that 192.0.2.99:9443 is the node's management address, then rerun the same command",
				"; if worker-1 already moved to its management.address 192.0.2.12, finish with 'katlctl cluster apply --config CONFIG --node worker-1' without --endpoint, after 'katlctl context rebind --node worker-1 --endpoint 192.0.2.12' if you use a saved context (see docs/operations/change-cluster-nodes.md#re-address-a-worker)",
			},
			refuse: []string{"omit --endpoint"},
		},
		"closed port on the configured host": {
			args:   []string{"--node", "cp-1", "--endpoint", "192.0.2.11:9999", "--timeout", "10s"},
			routes: map[string]string{"192.0.2.11:9999": down},
			want:   []string{"did not answer at 192.0.2.11:9999", "check that 192.0.2.11:9999 is the node's management address"},
			refuse: []string{"refusing to move", "node wipe", "from 192.0.2.11 to 192.0.2.11"},
		},
		"control plane answers on another host": {
			args:     []string{"--node", "cp-1", "--endpoint", "192.0.2.99"},
			routes:   map[string]string{"192.0.2.99:9443": "cp-1"},
			want:     []string{"refusing to move control-plane node cp-1 from 192.0.2.99 to 192.0.2.11: cp-1 answers at 192.0.2.99", "katlctl cluster wipe --config CONFIG --all"},
			onlyRead: "192.0.2.99:9443",
		},
		"another node answers": {
			args:   []string{"--node", "cp-1", "--endpoint", "192.0.2.13"},
			want:   []string{`the endpoint answered as node "worker-2", not cp-1; check that 192.0.2.13:9443 is cp-1's management address, then rerun the same command`},
			refuse: append([]string{"refusing to move", "node wipe"}, notMoved...),
		},
		// Under mTLS the other node's certificate names it, so the transport
		// fails before any status is read.
		"another node's certificate": {
			args:        []string{"--node", "cp-1", "--endpoint", "192.0.2.13", "--timeout", "10s"},
			management:  "mtls",
			dialedAsCP1: "192.0.2.13:9443",
			want:        []string{"verify node cp-1 management endpoint 192.0.2.13:9443", "not cp-1"},
			refuse:      append([]string{"refusing to move", "node wipe"}, notMoved...),
		},
		"another node's certificate, saved context": {
			args:        []string{"--node", "cp-1", "--endpoint", "192.0.2.13", "--timeout", "10s"},
			management:  "bundle",
			dialedAsCP1: "192.0.2.13:9443",
			want:        []string{"verify node cp-1 management endpoint 192.0.2.13:9443", "not cp-1"},
			refuse:      append([]string{"refusing to move", "node wipe"}, notMoved...),
		},
		"another installation answers": {
			args:        []string{"--node", "cp-1", "--endpoint", "192.0.2.99"},
			routes:      map[string]string{"192.0.2.99:9443": "cp-1"},
			management:  "saved",
			reinstalled: true,
			want:        []string{"verify node cp-1 management endpoint 192.0.2.99:9443: the endpoint answered as a different KatlOS installation than the saved context records for cp-1; check that 192.0.2.99:9443 is cp-1's management address, then rerun the same command"},
			refuse:      []string{"refusing to move", "node wipe"},
			onlyRead:    "192.0.2.99:9443",
		},
		"another installation answers, saved context": {
			args:        []string{"--node", "cp-1", "--endpoint", "192.0.2.99"},
			routes:      map[string]string{"192.0.2.99:9443": "cp-1"},
			management:  "bundle",
			reinstalled: true,
			want:        []string{"verify node cp-1 management endpoint 192.0.2.99:9443: the endpoint answered as a different KatlOS installation than the saved context records for cp-1; check that 192.0.2.99:9443 is cp-1's management address, then rerun the same command"},
			refuse:      []string{"refusing to move", "node wipe"},
			onlyRead:    "192.0.2.99:9443",
		},
		"reinstalled at the configured address": {
			args:          []string{"--node", "cp-1", "--endpoint", "192.0.2.11", "--plan"},
			management:    "saved",
			reinstalled:   true,
			want:          []string{"; if cp-1 was reinstalled, run katlctl context save --config 'CONFIG' first to record it"},
			refuse:        []string{"refusing to move", "node wipe"},
			saveThenRerun: true,
		},
		"reinstalled at the configured address, saved context": {
			args:          []string{"--node", "cp-1", "--endpoint", "192.0.2.11", "--plan"},
			management:    "bundle",
			reinstalled:   true,
			want:          []string{"; if cp-1 was reinstalled, run katlctl context save --config 'CONFIG' first to record it"},
			refuse:        []string{"refusing to move", "node wipe"},
			saveThenRerun: true,
		},
		"control plane on its recovery network": {
			args:             []string{"--node", "cp-1", "--endpoint", "192.0.2.99", "--mode", "next-boot", "--plan"},
			routes:           map[string]string{"192.0.2.99:9443": "cp-1"},
			management:       "saved",
			activationFailed: true,
			proceeds:         true,
		},
		"failed control plane, address edited": {
			args:             []string{"--node", "cp-1", "--endpoint", "192.0.2.99", "--mode", "next-boot", "--plan"},
			routes:           map[string]string{"192.0.2.99:9443": "cp-1"},
			management:       "saved",
			configured:       "192.0.2.51",
			activationFailed: true,
			want:             []string{"refusing to move control-plane node cp-1 from 192.0.2.99 to 192.0.2.51"},
		},
		"failed control plane, no saved address": {
			args:             []string{"--node", "cp-1", "--endpoint", "192.0.2.99", "--mode", "next-boot", "--plan"},
			routes:           map[string]string{"192.0.2.99:9443": "cp-1"},
			activationFailed: true,
			want:             []string{"refusing to move control-plane node cp-1", "the saved context does not record its configured address"},
		},
		"failed pinned worker, address edited": {
			args:                 []string{"--node", "worker-1", "--endpoint", "192.0.2.99", "--mode", "next-boot", "--plan"},
			routes:               map[string]string{"192.0.2.99:9443": "worker-1"},
			management:           "saved",
			workerPinnedAndMoved: true,
			activationFailed:     true,
			want:                 []string{"refusing to move worker worker-1 from 192.0.2.99 to 192.0.2.52"},
		},
		"live mode, nothing answers": {
			args:   []string{"--node", "worker-1", "--endpoint", "192.0.2.99", "--mode", "live", "--timeout", "10s"},
			routes: map[string]string{"192.0.2.99:9443": down},
			want:   []string{"check that 192.0.2.99:9443 is the node's management address"},
			refuse: []string{"requires a reboot"},
		},
		"saved context, nothing answers": {
			args:       []string{"--node", "cp-1", "--endpoint", "192.0.2.99", "--timeout", "10s"},
			routes:     map[string]string{"192.0.2.99:9443": down},
			management: "bundle",
			want: []string{
				"did not answer at 192.0.2.99:9443",
				"check that 192.0.2.99:9443 is the node's management address, then rerun the same command; the saved context and CONFIG both place cp-1 at 192.0.2.11, so omit --endpoint to use it",
			},
			refuse: append([]string{"refusing to move", "node wipe"}, notMoved...),
		},
		"forwarded port on the configured host": {
			args:     []string{"--node", "cp-1", "--endpoint", "192.0.2.11:9999", "--plan"},
			routes:   map[string]string{"192.0.2.11:9999": "cp-1"},
			refuse:   []string{"refusing to move", "from 192.0.2.11 to 192.0.2.11"},
			proceeds: true,
		},
		"configured address": {
			args:     []string{"--node", "cp-1", "--endpoint", "192.0.2.11:9443", "--plan"},
			refuse:   []string{"refusing to move"},
			proceeds: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			testEnableMTLSWithVirtualTime(t, []string{"cp-1", "worker-1", "worker-2"}, func(t *testing.T, world enableMTLSWorld) {
				if test.management == "mtls" || test.management == "bundle" {
					if _, stderr, err := world.enable(); err != nil {
						t.Fatalf("enable-mtls: %v\n%s", err, stderr)
					}
				}
				if test.management != "" {
					if err := run(t.Context(), []string{"context", "save", "--config", world.configPath}, io.Discard, io.Discard); err != nil {
						t.Fatal(err)
					}
				}
				data, err := os.ReadFile(world.configPath)
				if err != nil {
					t.Fatal(err)
				}
				config := string(data)
				if test.management == "bundle" {
					var kept []string
					for _, line := range strings.Split(config, "\n") {
						if !strings.Contains(line, "managementIdentity:") {
							kept = append(kept, line)
						}
					}
					config = strings.Join(kept, "\n")
				}
				if test.configured != "" {
					config = strings.Replace(config, "address: 192.0.2.11\n", "address: "+test.configured+"\n", 1)
				}
				if test.workerPinnedAndMoved {
					config = strings.Replace(config, "address: 192.0.2.12\n", "address: 192.0.2.52\n      kubernetes:\n        address: 192.0.2.52\n", 1)
				}
				if err := os.WriteFile(world.configPath, []byte(config), 0o600); err != nil {
					t.Fatal(err)
				}
				if test.reinstalled {
					contextPath, err := workstation.ConfigPath()
					if err != nil {
						t.Fatal(err)
					}
					saved, err := workstation.Load(contextPath)
					if err != nil {
						t.Fatal(err)
					}
					for i := range saved.Clusters {
						for j := range saved.Clusters[i].Nodes {
							if saved.Clusters[i].Nodes[j].Name == "cp-1" {
								saved.Clusters[i].Nodes[j].EnrollmentID = "enrollment-before-reinstall"
							}
						}
					}
					if err := workstation.Save(contextPath, saved); err != nil {
						t.Fatal(err)
					}
				}
				listeners := map[string]*trialNode{}
				byName := map[string]*trialNode{}
				for i, node := range world.nodes {
					listeners[fmt.Sprintf("192.0.2.%d:9443", i+11)] = node
					byName[node.name] = node
				}
				for endpoint, name := range test.routes {
					if name != down {
						listeners[endpoint] = byName[name]
						continue
					}
					stopped := newTrialNode(t, "stopped")
					stopped.mu.Lock()
					stopped.server.Stop()
					stopped.mu.Unlock()
					listeners[endpoint] = stopped
				}
				var mu sync.Mutex
				var calls []string
				for _, node := range world.nodes {
					node.interceptRPC = func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
						mu.Lock()
						calls = append(calls, cc.Target()+" "+method)
						mu.Unlock()
						err := invoker(ctx, method, req, reply, cc, opts...)
						if status, ok := reply.(*agentapi.NodeStatus); ok && test.activationFailed {
							status.GenerationActivationFailed = true
						}
						return err
					}
				}
				routeManagement(listeners)
				if test.dialedAsCP1 != "" {
					// Production dials expect the target node's name in the
					// certificate; the test listeners expect their own.
					route := dialKatlcAgent
					dialKatlcAgent = func(ctx context.Context, endpoint string) (katlcAgentConnection, error) {
						identity := transport.ClientCredentialsFromContext(ctx)
						if endpoint != test.dialedAsCP1 || identity == nil {
							return route(ctx, endpoint)
						}
						creds, err := transport.ClientCredentialsForNode(*identity, "cp-1")
						if err != nil {
							return katlcAgentConnection{}, err
						}
						return listeners[endpoint].dialWithTransport(ctx, endpoint, creds)
					}
				}
				validated := func() bool {
					mu.Lock()
					defer mu.Unlock()
					return slices.ContainsFunc(calls, func(call string) bool { return strings.HasSuffix(call, "/ValidateConfig") })
				}
				apply := append([]string{"cluster", "apply", "--config", world.configPath}, test.args...)

				err = run(t.Context(), apply, io.Discard, io.Discard)

				if err == nil && !test.proceeds {
					t.Fatal("apply accepted the endpoint")
				}
				for _, want := range test.want {
					if want = strings.ReplaceAll(want, "CONFIG", world.configPath); err == nil || !strings.Contains(err.Error(), want) {
						t.Errorf("error = %v, want %q", err, want)
					}
				}
				for _, refuse := range test.refuse {
					if err != nil && strings.Contains(err.Error(), refuse) {
						t.Errorf("error = %v, contains %q", err, refuse)
					}
				}
				mu.Lock()
				if test.onlyRead != "" {
					if want := []string{"passthrough:///" + test.onlyRead + " " + agentapi.KatlcAgent_GetNodeStatus_FullMethodName}; !slices.Equal(calls, want) {
						t.Errorf("calls = %q, want only the status read %q", calls, want)
					}
				}
				refusedMutated := slices.ContainsFunc(calls, func(call string) bool {
					return strings.HasSuffix(call, "/ValidateConfig") || strings.HasSuffix(call, "/SubmitOperation")
				})
				mu.Unlock()
				if test.proceeds && !validated() {
					t.Errorf("calls = %q, error = %v; want apply to reach config validation", calls, err)
				}
				if !test.proceeds && refusedMutated {
					t.Errorf("calls = %q; a refused apply reached validation or mutation", calls)
				}

				if test.saveThenRerun {
					if test.management == "bundle" {
						// Without a secrets reference, context save reads the
						// cluster's secrets from their default location.
						path, err := managementIdentityPath("lab")
						if err != nil {
							t.Fatal(err)
						}
						secrets, err := os.ReadFile(world.secretsPath)
						if err != nil {
							t.Fatal(err)
						}
						if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(path, secrets, 0o600); err != nil {
							t.Fatal(err)
						}
					}
					if err := run(t.Context(), []string{"context", "save", "--config", world.configPath}, io.Discard, io.Discard); err != nil {
						t.Fatalf("context save named by the error: %v", err)
					}
					mu.Lock()
					calls = nil
					mu.Unlock()
					if err := run(t.Context(), apply, io.Discard, io.Discard); !validated() {
						t.Errorf("apply after context save: %v; want it to reach config validation", err)
					}
				}
			})
		})
	}
}

// A status read that fails before cluster apply changes anything is explained
// like every other management check, whatever window of a node's shutdown it
// lands in.
func TestClusterApplyExplainsStatusFailureBeforeApply(t *testing.T) {
	path := writeMovedWorkerConfig(t, "")
	cp := healthyHostClient("machine-cp-1", "agent-1", "generation-1")
	cp.nodeStatus.InventoryNodeName = "cp-1"
	cp.nodeStatusErr = grpcstatus.Error(codes.Unavailable, "error reading from server: EOF")
	oldDial := dialKatlcAgent
	t.Cleanup(func() { dialKatlcAgent = oldDial })
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: cp, Close: func() error { return nil }}, nil
	}

	err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "cp-1"}, &bytes.Buffer{}, &bytes.Buffer{})

	for _, want := range []string{"could not confirm the node answers", "rerun the same command"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want %q", err, want)
		}
	}
	if len(cp.submitRequests) != 0 {
		t.Fatal("a node whose status could not be read was changed")
	}
}

// A node on its recovery network answers only at --endpoint, so the reboot that
// finishes its repair has to be sent there too.
func TestStagedGuidanceKeepsRecoveryEndpoint(t *testing.T) {
	report := clusterApplyReport{StagedNodes: []string{"cp-1"}, configPath: "cluster.yaml", recoveryEndpoint: "192.0.2.99"}
	var out strings.Builder

	if err := writeStagedGuidance(&out, report); err != nil {
		t.Fatal(err)
	}

	if want := "katlctl node reboot cp-1 --config cluster.yaml --endpoint 192.0.2.99\n"; !strings.Contains(out.String(), want) {
		t.Fatalf("guidance = %q, want %q", out.String(), want)
	}
}
