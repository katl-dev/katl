package agent

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var testStorageKey = strings.Repeat("cccccccc-", 7) + "cccccccc"

// encryptedNode is a healthy node whose state is encrypted.
func encryptedNode(t *testing.T, commands *countingCredentialRunner) *testServer {
	t.Helper()
	server, _ := knownGoodNode(t, healthSucceeded)
	server.readStateVolume = encryptedStateVolume
	server.RunVolumeDiscovery = cryptenrollSlots
	server.encryptionCommands = commands
	// tmpfiles.d creates it on a node.
	if err := os.MkdirAll(server.Store.Root, 0o750); err != nil {
		t.Fatal(err)
	}
	return server
}

// countingCredentialRunner accepts every command.
type countingCredentialRunner struct{ calls int }

func (r *countingCredentialRunner) Run(context.Context, string, ...string) error {
	r.calls++
	return nil
}

func (r *countingCredentialRunner) RunInput(context.Context, string, string, ...string) error {
	r.calls++
	return nil
}

func rotateRequest(newKey string) *agentapi.RotateRecoveryKeyRequest {
	return &agentapi.RotateRecoveryKeyRequest{
		ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName,
		ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0",
		Volume: &agentapi.VolumeRecoveryKeys{Volume: "state"}, NewKey: newKey,
	}
}

func TestRotateRecoveryKeyWritesNoRecordOfTheKey(t *testing.T) {
	commands := &countingCredentialRunner{}
	server := encryptedNode(t, commands)
	before, err := server.Store.Inventory()
	if err != nil {
		t.Fatal(err)
	}

	reply, err := server.RotateRecoveryKey(t.Context(), rotateRequest(testStorageKey))

	if err != nil || !reply.GetChanged() || reply.GetLuksUuid() != testLUKSUUID || commands.calls == 0 {
		t.Fatalf("RotateRecoveryKey() = %v, %v after %d commands", reply, err, commands.calls)
	}
	encoded, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), testStorageKey) {
		t.Fatalf("reply holds the key: %s", encoded)
	}
	after, err := server.Store.Inventory()
	if err != nil || len(after.Records) != len(before.Records) {
		t.Fatalf("operation records went from %d to %d, %v", len(before.Records), len(after.Records), err)
	}
}

func TestCredentialChangeRefusals(t *testing.T) {
	for _, test := range []struct {
		name    string
		arrange func(*testing.T, *testServer)
		request *agentapi.RotateRecoveryKeyRequest
		code    codes.Code
		says    string
	}{
		{name: "pending boot trial", arrange: armBootTrial, request: rotateRequest(testStorageKey), code: codes.FailedPrecondition, says: "boot trial"},
		{name: "malformed key", request: rotateRequest("not-a-key"), code: codes.InvalidArgument, says: "modhex"},
		{name: "plaintext state", arrange: func(_ *testing.T, server *testServer) { server.readStateVolume = plaintextStateVolume },
			request: rotateRequest(testStorageKey), code: codes.FailedPrecondition, says: "not encrypted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			commands := &countingCredentialRunner{}
			server := encryptedNode(t, commands)
			if test.arrange != nil {
				test.arrange(t, server)
			}

			_, err := server.RotateRecoveryKey(t.Context(), test.request)

			if status.Code(err) != test.code || !strings.Contains(err.Error(), test.says) || commands.calls != 0 {
				t.Fatalf("RotateRecoveryKey() = %v after %d commands, want %s saying %q and none", err, commands.calls, test.code, test.says)
			}
		})
	}
}

func armBootTrial(t *testing.T, server *testServer) {
	t.Helper()
	spec, _, err := generation.ReadGeneration(server.Root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	spec.GenerationID = "candidate"
	spec.PreviousGenerationID = "generation-0"
	spec.Boot.LoaderEntryPath = "loader/entries/katl-candidate.conf"
	spec.Confexts = nil
	state, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStatePending, generation.HealthStateUnknown, spec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(server.Root, spec, state, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	writeTestBootArtifacts(t, server.Root, spec)
	if _, err := server.BootMover.ArmTrial(generation.TrialRequest{OperationID: "arm", GenerationID: "candidate", Reason: "test"}); err != nil {
		t.Fatal(err)
	}
}
