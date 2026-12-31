package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/recoverykey"
)

// volumeKeyAgent records what reaches it and what katlctl had saved by then.
type volumeKeyAgent struct {
	*fakeKatlcAgentClient
	t      *testing.T
	config string
	staged *agentapi.StageRecoveryKeysRequest
	saved  []recoverykey.Entry
}

func (a *volumeKeyAgent) StageRecoveryKeys(_ context.Context, request *agentapi.StageRecoveryKeysRequest, _ ...grpc.CallOption) (*agentapi.StagedRecoveryKeys, error) {
	a.staged = request
	a.saved = savedKeys(a.t, a.config)
	return &agentapi.StagedRecoveryKeys{Reference: "staged-keys"}, nil
}

func TestClusterApplySavesAndStagesTheKeyOfAVolumeItCreates(t *testing.T) {
	configPath := writeClusterConfig(t)
	agent := &volumeKeyAgent{t: t, config: configPath, fakeKatlcAgentClient: &fakeKatlcAgentClient{
		nodeStatus:     &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "generation-1"},
		validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", EncryptedVolumeCreations: []string{"data"}},
		submitAccepted: &agentapi.OperationAccepted{OperationId: "stage-cp-1", RequestDigest: strings.Repeat("e", 64)},
		operationStatus: &agentapi.OperationStatus{
			OperationId: "stage-cp-1", Terminal: true, Result: operation.ResultSucceeded,
			EncryptedVolumes: []*agentapi.EncryptedVolume{{Name: "data", LuksUuid: "luks-data"}},
		},
	}}
	previousDial := dialKatlcAgent
	defer func() { dialKatlcAgent = previousDial }()
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: agent, Close: func() error { return nil }}, nil
	}
	options := kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath, rolloutID: "rollout-1"}
	inventory, err := kubeadmConfigInventory(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	var progress bytes.Buffer
	options.progress = &progress

	if _, err := activateClusterConfig(context.Background(), options, inventory.Nodes); err != nil {
		t.Fatal(err)
	}

	staged := agent.staged
	if staged == nil || len(agent.saved) != 1 || string(agent.saved[0].Key.Secret()) != staged.RecoveryKeys["data"] {
		t.Fatalf("the key was not saved before it was sent: %d saved keys", len(agent.saved))
	}
	if staged.ExpectedEnrollmentId != "enrollment-cp-1" || staged.ExpectedInventoryNodeName != "cp-1" || staged.ExpectedMachineId != "machine-cp-1" || staged.ExpectedCurrentGenerationId != "generation-1" {
		t.Fatalf("keys staged without binding the node: %v %v %v %v", staged.ExpectedEnrollmentId, staged.ExpectedInventoryNodeName, staged.ExpectedMachineId, staged.ExpectedCurrentGenerationId)
	}
	if got := agent.submitRequest.GetConfigApply().GetRecoveryKeysReference(); got != "staged-keys" {
		t.Fatalf("apply names recovery keys %q, want the staged reference", got)
	}
	key := staged.RecoveryKeys["data"]
	if strings.Contains(agent.submitRequest.String(), key) || strings.Contains(agent.validateRequest.String(), key) || strings.Contains(progress.String(), key) {
		t.Fatal("the recovery key left the staging request")
	}
	entries := savedKeys(t, configPath)
	if len(entries) != 1 || entries[0].State != recoverykey.Active || entries[0].LUKSUUID != "luks-data" {
		t.Fatalf("saved keys after apply = %+v", entries)
	}
}

// encryptedDataVolume declares a data volume on the last node of
// configBundleSource.
const encryptedDataVolume = `      storage:
        volumes:
          - name: data
            selector:
              disk:
                byID: /dev/disk/by-id/ata-cp-data
            filesystem: xfs
            wipe: true
            encryption:
              type: luks2
              unlock:
                tpm2: {}
`

func TestClusterApplyOfADeclaredEncryptedVolume(t *testing.T) {
	for _, test := range []struct {
		name  string
		kinds []string
		want  string
	}{
		{name: "agent that encrypts volumes", kinds: []string{"extension-admission/v1", "encrypted-volumes/v1"}},
		{name: "older agent", kinds: []string{"extension-admission/v1"}, want: "katlctl node upgrade cp-1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			configPath := writeClusterConfig(t)
			if err := os.WriteFile(configPath, []byte(configBundleSource()+encryptedDataVolume), 0o600); err != nil {
				t.Fatal(err)
			}
			agent := &volumeKeyAgent{t: t, config: configPath, fakeKatlcAgentClient: &fakeKatlcAgentClient{
				nodeStatus:      &agentapi.NodeStatus{MachineId: "machine-cp-1", CurrentGenerationId: "generation-1", SupportedOperationKinds: test.kinds},
				validateResult:  &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", EncryptedVolumeCreations: []string{"data"}},
				submitAccepted:  &agentapi.OperationAccepted{OperationId: "stage-cp-1", RequestDigest: strings.Repeat("e", 64)},
				operationStatus: &agentapi.OperationStatus{OperationId: "stage-cp-1", Terminal: true, Result: operation.ResultSucceeded},
			}}
			previousDial := dialKatlcAgent
			defer func() { dialKatlcAgent = previousDial }()
			dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
				return katlcAgentConnection{Client: agent, Close: func() error { return nil }}, nil
			}
			options := kubeadmControlPlaneConfigOptions{output: "json", configPath: configPath, rolloutID: "rollout-1", progress: io.Discard}
			inventory, err := kubeadmConfigInventory(context.Background(), options)
			if err != nil {
				t.Fatal(err)
			}

			_, err = activateClusterConfig(context.Background(), options, inventory.Nodes)

			if test.want != "" {
				if err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "data") {
					t.Fatalf("activateClusterConfig() error = %v, want %q", err, test.want)
				}
				if agent.validateRequest != nil || agent.staged != nil || agent.submitRequest != nil || len(savedKeys(t, configPath)) != 0 {
					t.Fatalf("an older agent was sent the volume: validate=%v submit=%v", agent.validateRequest, agent.submitRequest)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(agent.validateRequest.GetConfigYaml(), "type: luks2") || agent.staged == nil || agent.staged.RecoveryKeys["data"] == "" {
				t.Fatalf("the node was not asked to create an encrypted volume:\n%s", agent.validateRequest.GetConfigYaml())
			}
		})
	}
}

func TestUpgradeWithConfigurationTellsAnOlderNodeToUpgradeAlone(t *testing.T) {
	configPath := writeClusterConfig(t)
	if err := os.WriteFile(configPath, []byte(configBundleSource()+encryptedDataVolume), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, err := renderUpgradeConfig(context.Background(), configPath, &agentapi.NodeStatus{
		InventoryNodeName:       "cp-1",
		SupportedOperationKinds: []string{"extension-admission/v1"},
	}, nil, io.Discard)

	if err == nil || !strings.Contains(err.Error(), "without --apply-config") || !strings.Contains(err.Error(), "katlctl cluster apply --config CLUSTER.yaml --node cp-1") {
		t.Fatalf("renderUpgradeConfig() error = %v, want the upgrade and apply to run separately", err)
	}
}

// A rendered change names no ClusterConfig, so there is nowhere to keep the key.
func TestNodeApplyRefusesToCreateAnEncryptedVolume(t *testing.T) {
	contextPath := writeNodeAEnrollmentContext(t)
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("apiVersion: katl.dev/v1alpha1\nkind: NodeConfigurationChange\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := &fakeKatlcAgentClient{
		nodeStatus:     enrolledNodeAStatus(),
		validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: generation.ApplyModeLive, EncryptedVolumeCreations: []string{"data"}},
	}
	previousDial := dialKatlcAgent
	defer func() { dialKatlcAgent = previousDial }()
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: fake, Close: func() error { return nil }}, nil
	}

	err := run(context.Background(), []string{
		"node", "apply", "--context-file", contextPath, "--endpoint", "node-a.example.test:9443",
		"--config", configPath, "--candidate-generation", "generation-1",
	}, io.Discard, io.Discard)

	if err == nil || !strings.Contains(err.Error(), "katlctl cluster apply") {
		t.Fatalf("node apply error = %v, want the command that keeps the key", err)
	}
	if len(fake.submitRequests) != 0 || fake.stageRequest != nil || fake.applyRequest != nil {
		t.Fatal("node apply sent a request that would create the volume")
	}
}
