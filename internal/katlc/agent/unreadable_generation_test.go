package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/manifest"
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

// installedNode runs generation-0 and retains "earlier", both recorded with the
// manifest of an installed node that has a data volume.
func installedNode(t *testing.T) *testServer {
	t.Helper()
	server := retainingServer(t, nil)
	writeTestFile(t, filepath.Join(server.Root, "dev/vda3"), string(testBootRootImage()))
	writeProcCmdline(t, server.Root, "root=PARTUUID=11111111-1111-1111-1111-111111111111 katl.generation=generation-0")
	server.RunVolumeDiscovery = volumeDisksRunner("data-fs")
	server.MountBootRoot = func(context.Context, string) error { return nil }
	installed := validVolumeStatusManifest()
	installed.Install.Volumes = []manifest.Volume{{Name: "data", Selector: manifest.VolumeSelector{Disk: &manifest.DiskSelector{ByID: "/dev/disk/by-id/virtio-katl-data"}}, Filesystem: "xfs"}}
	for _, id := range []string{"generation-0", "earlier"} {
		spec, state, err := generation.ReadGeneration(server.Root, id)
		if err != nil {
			t.Fatal(err)
		}
		spec.VolumeBindings = []generation.VolumeBinding{{Name: "data", PartitionUUID: "data-part", FilesystemUUID: "data-fs"}}
		if state.SpecDigest, err = generation.CanonicalSpecDigest(spec); err != nil {
			t.Fatal(err)
		}
		// A published spec is immutable, so the bound one is written afresh.
		for _, record := range []string{"spec.json", "status.json"} {
			if err := os.Remove(filepath.Join(server.Root, generation.GenerationRecordsDir, id, record)); err != nil {
				t.Fatal(err)
			}
		}
		if err := generation.WriteGeneration(server.Root, spec, state, generation.ExtensionRecords{}); err != nil {
			t.Fatal(err)
		}
		if err := configapply.WriteGenerationManifest(server.Root, id, installed); err != nil {
			t.Fatal(err)
		}
	}
	return server
}

// katlctl reads status before every node command.
func TestStatusOfAnUnreadableRunningGenerationLeadsOut(t *testing.T) {
	for _, record := range []string{"spec.json", "status.json"} {
		t.Run(record, func(t *testing.T) {
			server := installedNode(t)
			writeTestFile(t, filepath.Join(server.Root, generation.GenerationRecordsDir, "generation-0", record), "{")

			node, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
			if err != nil {
				t.Fatalf("read status: %v", err)
			}
			if diagnostic := node.GetBootHealthDiagnostic(); !strings.Contains(diagnostic, "generation generation-0 cannot be read") {
				t.Fatalf("diagnostic = %q, want it to name generation-0", diagnostic)
			}
			req := &agentapi.GenerationMutationRequest{GenerationId: "earlier", ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName, ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: node.GetCurrentGenerationId()}
			if _, err := server.SelectGeneration(t.Context(), req); err != nil {
				t.Fatalf("select another generation: %v", err)
			}
			server.efiStatfs = testEFIVarFS
			entries := server.efi.observed()
			efiDir := rootedPath(server.Root, efiVarsPath)
			writeTestEFIVariable(t, efiDir, "LoaderEntryDefault", entries.Default)
			writeTestEFIVariable(t, efiDir, "LoaderEntryOneShot", entries.OneShot)
			server.runBootctl = func(context.Context, []string, func(int)) ToolResult {
				return ToolResult{Stdout: []byte(`[{"id":"` + entries.OneShot + `","isDefault":true}]`)}
			}
			server.RunReboot = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
			if _, err := server.Reboot(t.Context(), &agentapi.RebootRequest{ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test", ExpectedMachineId: testMachineID, TargetGenerationId: "earlier"}); err != nil {
				t.Fatalf("reboot: %v", err)
			}
			if _, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{}); err != nil {
				t.Fatalf("read status with another generation next: %v", err)
			}
		})
	}
}

// The way off it stays refused, so status only has to name it.
func TestStatusNamesAnUnreadableRunningConfiguration(t *testing.T) {
	server := installedNode(t)
	damageManifest(t, server.Root, "generation-0")

	node, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if diagnostic := node.GetBootHealthDiagnostic(); !strings.Contains(diagnostic, "configuration of generation generation-0 cannot be read") || strings.Contains(diagnostic, "generations select") {
		t.Fatalf("diagnostic = %q, want generation-0 named without advice to select", diagnostic)
	}
}

// The next boot generation is read for status too, and the running one's
// volumes are still reported beside a damaged one.
func TestStatusReportsAnUnreadableNextBootGeneration(t *testing.T) {
	for _, record := range []string{"spec.json", "status.json", "manifest.json"} {
		t.Run(record, func(t *testing.T) {
			server := installedNode(t)
			req := &agentapi.GenerationMutationRequest{GenerationId: "earlier", ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName, ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0"}
			if _, err := server.SelectGeneration(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(server.Root, generation.GenerationRecordsDir, "earlier", record), "{")

			node, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
			if err != nil {
				t.Fatalf("read status: %v", err)
			}
			if diagnostic := node.GetBootHealthDiagnostic(); !strings.Contains(diagnostic, "generation earlier cannot be read") {
				t.Fatalf("diagnostic = %q, want it to name earlier", diagnostic)
			}
			if len(node.GetVolumes()) != 1 {
				t.Fatalf("volumes = %v, want those of the running generation", node.GetVolumes())
			}
			req.GenerationId = "generation-0"
			if _, err := server.SelectGeneration(t.Context(), req); err != nil {
				t.Fatalf("select the running generation: %v", err)
			}
		})
	}
}
