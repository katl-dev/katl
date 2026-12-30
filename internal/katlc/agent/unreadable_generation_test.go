package agent

import (
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

// nodeWithAnotherDefault runs generation-0 while "later" is the boot default,
// as after booting an earlier entry once, and retains "other".
func nodeWithAnotherDefault(t *testing.T) *testServer {
	t.Helper()
	server, _ := knownGoodNode(t, healthSucceeded)
	server.readStateVolume = plaintextStateVolume
	server.volumeDevices = hermeticVolumeDevices(t)
	server.RunVolumeDiscovery = decoyDiskRunner("")
	current, _, err := generation.ReadGeneration(server.Root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	writeRetainedGeneration(t, server.Root, "later", current.Root.PartitionUUID)
	writeRetainedGeneration(t, server.Root, "other", current.Root.PartitionUUID)
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	selection.ActiveGenerationID = "generation-0"
	selection.BootedGenerationID = "generation-0"
	selection.BootedBootEntry = "loader/entries/katl-generation-0.conf"
	selection.DefaultGenerationID = "later"
	selection.DefaultBootEntry = "loader/entries/katl-later.conf"
	if err := generation.WriteBootSelection(server.Root, selection); err != nil {
		t.Fatal(err)
	}
	return server
}

func selectGeneration(t *testing.T, server *testServer, id string) error {
	t.Helper()
	_, err := server.SelectGeneration(t.Context(), &agentapi.GenerationMutationRequest{
		GenerationId: id, ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName,
		ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0",
	})
	return err
}

func TestAnUnreadableDefaultGenerationSaysHowToLeave(t *testing.T) {
	const advice = "'katlctl node generations select generation-0 <node>'"
	for _, test := range []struct {
		name   string
		change func(*testing.T, *testServer) error
	}{
		{name: "selecting another generation", change: func(t *testing.T, server *testServer) error {
			return selectGeneration(t, server, "other")
		}},
		{name: "planning an encrypted volume", change: func(_ *testing.T, server *testServer) error {
			_, err := server.unbootableWarnings([]string{"data"})
			return err
		}},
		{name: "updating the boot menu", change: func(_ *testing.T, server *testServer) error {
			return server.offerBootGenerations(nil)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := nodeWithAnotherDefault(t)
			damageManifest(t, server.Root, "later")

			err := test.change(t, server)
			if err == nil || !strings.Contains(err.Error(), "configuration of generation later cannot be read") || !strings.Contains(err.Error(), advice) {
				t.Fatalf("error = %v, want it to name generation later and %s", err, advice)
			}

			if err := selectGeneration(t, server, "generation-0"); err != nil {
				t.Fatalf("select the running generation: %v", err)
			}
			if err := test.change(t, server); err != nil {
				t.Fatalf("retry after following the advice: %v", err)
			}
		})
	}
}

// katlctl reads status before it sends a selection.
func TestStatusOfAnUnreadableDefaultGenerationLeadsOut(t *testing.T) {
	server := nodeWithAnotherDefault(t)
	damageManifest(t, server.Root, "later")

	status, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if diagnostic := status.GetBootHealthDiagnostic(); !strings.Contains(diagnostic, "configuration of generation later cannot be read") || !strings.Contains(diagnostic, "'katlctl node generations select generation-0 <node>'") {
		t.Fatalf("diagnostic = %q, want it to name generation later and the way out", diagnostic)
	}
	if status.GetBootTargetGenerationId() != "later" {
		t.Fatalf("boot target = %q, want later", status.GetBootTargetGenerationId())
	}
}

func TestAnUnreadableRunningGenerationIsNotOfferedAsTheWayOut(t *testing.T) {
	for _, test := range []struct {
		name    string
		damaged []string
	}{
		{name: "running", damaged: []string{"generation-0"}},
		{name: "running and default", damaged: []string{"generation-0", "later"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := nodeWithAnotherDefault(t)
			for _, id := range test.damaged {
				damageManifest(t, server.Root, id)
			}

			err := server.offerBootGenerations(nil)
			if err == nil || !strings.Contains(err.Error(), "cannot be read") || strings.Contains(err.Error(), "generations select") {
				t.Fatalf("error = %v, want the unreadable generation named without advice to select", err)
			}
		})
	}
}
