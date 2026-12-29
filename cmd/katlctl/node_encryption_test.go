package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/recoverykey"
	"google.golang.org/grpc"
)

// encryptedNodeAgent is a node whose state the keys in opens unlock.
type encryptedNodeAgent struct {
	agentapi.KatlcAgentClient
	opens     []string
	tpm       bool
	loseReply bool
	// sent records the keys of each request.
	sent [][]string
	// beforeChange observes the workstation when a request arrives.
	beforeChange func()
}

func (n *encryptedNodeAgent) GetNodeStatus(context.Context, *agentapi.GetNodeStatusRequest, ...grpc.CallOption) (*agentapi.NodeStatus, error) {
	return &agentapi.NodeStatus{
		InventoryNodeName: "cp-1", EnrollmentId: "enrollment-cp-1", MachineId: "machine-cp-1", CurrentGenerationId: "generation-0",
		StateEncryption: &agentapi.EncryptionStatus{RequestedType: "luks2", ActualType: "luks2", State: "unlocked", CredentialTypes: []string{"password", "tpm2"}},
	}, nil
}

func (n *encryptedNodeAgent) opening(keys []string) []uint32 {
	var indices []uint32
	for i, key := range keys {
		if slices.Contains(n.opens, key) {
			indices = append(indices, uint32(i))
		}
	}
	return indices
}

func (n *encryptedNodeAgent) EnrollStorageTPM(_ context.Context, request *agentapi.EnrollStorageTPMRequest, _ ...grpc.CallOption) (*agentapi.StorageCredentialsResult, error) {
	keys := request.GetVolume().GetKeys()
	n.sent = append(n.sent, keys)
	reply := &agentapi.StorageCredentialsResult{Volume: "state", LuksUuid: "luks-uuid", OpeningKeys: n.opening(keys), TpmUnlocks: n.tpm}
	if !n.tpm && len(reply.OpeningKeys) > 0 {
		n.tpm = true
		reply.TpmUnlocks, reply.Changed = true, true
	}
	return reply, nil
}

func (n *encryptedNodeAgent) RotateRecoveryKey(_ context.Context, request *agentapi.RotateRecoveryKeyRequest, _ ...grpc.CallOption) (*agentapi.StorageCredentialsResult, error) {
	keys := request.GetVolume().GetKeys()
	n.sent = append(n.sent, keys)
	if n.beforeChange != nil {
		n.beforeChange()
	}
	reply := &agentapi.StorageCredentialsResult{Volume: "state", LuksUuid: "luks-uuid", TpmUnlocks: n.tpm}
	if n.tpm || len(n.opening(keys)) > 0 || slices.Contains(n.opens, request.GetNewKey()) {
		n.opens = []string{request.GetNewKey()}
		reply.Changed = true
	}
	if n.loseReply {
		return nil, errors.New("connection reset")
	}
	return reply, nil
}

type encryptionWorkstation struct {
	t      *testing.T
	config string
	store  recoverykey.Store
}

func newEncryptionWorkstation(t *testing.T, node *encryptedNodeAgent) encryptionWorkstation {
	t.Helper()
	config := writeClusterConfig(t)
	store, _, _, err := recoveryKeys(config)
	if err != nil {
		t.Fatal(err)
	}
	oldDial := dialKatlcAgent
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: node, Close: func() error { return nil }}, nil
	}
	t.Cleanup(func() { dialKatlcAgent = oldDial })
	return encryptionWorkstation{t: t, config: config, store: store}
}

func (w encryptionWorkstation) run(command string) (string, error) {
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"node", "encryption", command, "cp-1", "--config", w.config}, &stdout, &stderr)
	return stdout.String() + stderr.String(), err
}

// activeKey saves a key that a node has proved to open the volume, and
// supersedes replaced.
func (w encryptionWorkstation) activeKey(replaced ...recoverykey.Key) recoverykey.Key {
	w.t.Helper()
	volume := recoverykey.Volume{Cluster: "lab", Node: "cp-1", Name: "state"}
	entry, err := w.store.Pending(volume)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.store.Confirm(volume, "luks-uuid", []recoverykey.Key{entry.Key}, replaced); err != nil {
		w.t.Fatal(err)
	}
	return entry.Key
}

func (w encryptionWorkstation) states() map[string]recoverykey.State {
	w.t.Helper()
	entries, err := w.store.Entries()
	if err != nil {
		w.t.Fatal(err)
	}
	states := map[string]recoverykey.State{}
	for _, entry := range entries {
		states[string(entry.Key.Secret())] = entry.State
	}
	return states
}

func TestRotateRecoveryKeyRecoversFromALostReply(t *testing.T) {
	node := &encryptedNodeAgent{loseReply: true}
	workstation := newEncryptionWorkstation(t, node)
	old := string(workstation.activeKey().Secret())
	node.opens = []string{old}
	var savedBefore int
	node.beforeChange = func() { savedBefore = len(workstation.states()) }

	output, err := workstation.run("rotate-recovery-key")

	if err == nil || savedBefore != 2 {
		t.Fatalf("rotate = %v with %d keys saved before the node was asked, want a failure and 2", err, savedBefore)
	}
	working := node.opens[0]
	if strings.Contains(output+err.Error(), working) || strings.Contains(output+err.Error(), old) {
		t.Fatalf("rotate printed a key: %s %v", output, err)
	}
	printed, err := workstation.run("recovery-key")
	if err != nil || !strings.Contains(printed, working) || !strings.Contains(printed, old) {
		t.Fatalf("recovery-key = %v, want both the active and the pending key:\n%s", err, printed)
	}

	node.loseReply = false
	output, err = workstation.run("rotate-recovery-key")

	if err != nil || !strings.Contains(output, "no new key was made") {
		t.Fatalf("rerun = %v: %s", err, output)
	}
	states := workstation.states()
	if len(states) != 2 || states[working] != recoverykey.Active || states[old] != recoverykey.Superseded || !slices.Equal(node.opens, []string{working}) {
		t.Fatalf("saved keys = %d after rerun, working key %s", len(states), states[working])
	}
}

func TestEnrollTPMSendsSupersededKeysOnlyAfterTheOthers(t *testing.T) {
	node := &encryptedNodeAgent{}
	workstation := newEncryptionWorkstation(t, node)
	first := workstation.activeKey()
	second := string(workstation.activeKey(first).Secret())
	// An earlier drive, which only the superseded key opens, is back.
	node.opens = []string{string(first.Secret())}

	if output, err := workstation.run("enroll-tpm"); err != nil {
		t.Fatalf("enroll-tpm = %v: %s", err, output)
	}

	if len(node.sent) != 2 || !slices.Equal(node.sent[0], []string{second}) || !slices.Equal(node.sent[1], []string{string(first.Secret())}) {
		t.Fatalf("sent %d requests", len(node.sent))
	}
	states := workstation.states()
	if states[string(first.Secret())] != recoverykey.Active || states[second] != recoverykey.Superseded {
		t.Fatalf("states after the node opened with the earlier key = %v and %v", states[string(first.Secret())], states[second])
	}

	node.sent, node.tpm = nil, false
	if output, err := workstation.run("enroll-tpm"); err != nil || len(node.sent) != 1 {
		t.Fatalf("enroll-tpm = %v after %d requests, want one: %s", err, len(node.sent), output)
	}
}

func TestEnrollTPMFailsWhenNoSavedKeyOpens(t *testing.T) {
	node := &encryptedNodeAgent{}
	workstation := newEncryptionWorkstation(t, node)
	saved := string(workstation.activeKey().Secret())

	_, err := workstation.run("enroll-tpm")

	if err == nil || !strings.Contains(err.Error(), "nothing was removed") || workstation.states()[saved] != recoverykey.Active {
		t.Fatalf("enroll-tpm = %v, saved key is %s", err, workstation.states()[saved])
	}
}

// An apply leaves state encryption as installed, so it says so.
func TestClusterApplyWarnsThatStateEncryptionIsSetAtInstall(t *testing.T) {
	for _, test := range []struct {
		name, declared, actual string
		warns                  bool
	}{
		{name: "declared on an unencrypted node", declared: "luks2", actual: "none", warns: true},
		{name: "removed from an encrypted node", actual: "luks2", warns: true},
		{name: "declared on a node too old to report", declared: "luks2", warns: true},
		{name: "as installed", declared: "luks2", actual: "luks2"},
		{name: "never encrypted", actual: "none"},
		{name: "older node without encryption"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake, path := planFixture(t, &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: "live", NoChanges: true})
			if test.declared != "" {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				declared := strings.Replace(string(data), "  defaults:\n", "  defaults:\n    storage:\n      state:\n        encryption:\n          type: "+test.declared+"\n          unlock:\n            tpm2: {}\n", 1)
				if err := os.WriteFile(path, []byte(declared), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if test.actual != "" {
				fake.nodeStatus.StateEncryption = &agentapi.EncryptionStatus{ActualType: test.actual}
			}

			var stderr bytes.Buffer
			if err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "cp-1", "--plan"}, io.Discard, &stderr); err != nil {
				t.Fatalf("plan = %v: %s", err, stderr.String())
			}

			if got := strings.Contains(stderr.String(), "storage.state.encryption is set only at install"); got != test.warns {
				t.Fatalf("warned = %v, want %v:\n%s", got, test.warns, stderr.String())
			}
		})
	}
}
