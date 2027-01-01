package agent

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/boothealth"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// systemctl show output for the settle target, katl-boot-health.service, and
// katl-boot-complete.target, as observed on systemd for each phase of a boot.
const (
	healthSettling = "Id=katl-boot-health-settled.target\nLoadState=loaded\nActiveState=inactive\nJob=2529\n\n" +
		"Id=katl-boot-health.service\nLoadState=loaded\nActiveState=activating\nJob=2530\n\n" +
		"Id=katl-boot-complete.target\nLoadState=loaded\nActiveState=inactive\nJob=2528\n"
	healthSucceeded = "Id=katl-boot-health-settled.target\nLoadState=loaded\nActiveState=active\nJob=\n\n" +
		"Id=katl-boot-health.service\nLoadState=loaded\nActiveState=inactive\nJob=\n\n" +
		"Id=katl-boot-complete.target\nLoadState=loaded\nActiveState=active\nJob=\n"
	healthFailed = "Id=katl-boot-health-settled.target\nLoadState=loaded\nActiveState=active\nJob=\n\n" +
		"Id=katl-boot-health.service\nLoadState=loaded\nActiveState=failed\nJob=\n\n" +
		"Id=katl-boot-complete.target\nLoadState=loaded\nActiveState=inactive\nJob=\n"
	healthDependencyFailed = "Id=katl-boot-health-settled.target\nLoadState=loaded\nActiveState=active\nJob=\n\n" +
		"Id=katl-boot-health.service\nLoadState=loaded\nActiveState=inactive\nJob=\n\n" +
		"Id=katl-boot-complete.target\nLoadState=loaded\nActiveState=inactive\nJob=\n"
	healthStalled = "Id=katl-boot-health-settled.target\nLoadState=loaded\nActiveState=inactive\nJob=\n\n" +
		"Id=katl-boot-health.service\nLoadState=loaded\nActiveState=inactive\nJob=2612\n\n" +
		"Id=katl-boot-complete.target\nLoadState=loaded\nActiveState=inactive\nJob=2611\n"
	healthUnitsMissing = "Id=katl-boot-health-settled.target\nLoadState=not-found\nActiveState=inactive\nJob=\n\n" +
		"Id=katl-boot-health.service\nLoadState=not-found\nActiveState=inactive\nJob=\n\n" +
		"Id=katl-boot-complete.target\nLoadState=not-found\nActiveState=inactive\nJob=\n"
)

const readyManagementLink = `{"Interfaces":[{"Name":"management0","NetworkFile":"10-lan.network","RequiredForOnline":true,"OnlineState":"online","OperationalState":"routable","CarrierState":"carrier","AddressState":"routable"}]}`

func readReadyManagementNetwork(context.Context) ([]byte, error) {
	return []byte(readyManagementLink), nil
}

const addresslessManagementNetwork = `{"Interfaces":[
	{"Name":"management0","NetworkFile":"10-lan.network","RequiredForOnline":true,"RequiredOperationalStateForOnline":["routable","routable"],"OnlineState":"online","OperationalState":"carrier","CarrierState":"carrier","AddressState":"off"},
	{"Name":"management1","NetworkFile":"20-lan.network","RequiredForOnline":true,"OnlineState":"online","OperationalState":"routable","CarrierState":"carrier","AddressState":"routable"}
]}`

// healthUnit fakes systemd's view of katl-boot-health.service.
type healthUnit struct{ properties atomic.Value }

func (u *healthUnit) set(properties string) { u.properties.Store(properties) }

func (u *healthUnit) run(_ context.Context, argv []string, _ func(int)) ToolResult {
	properties := u.properties.Load().(string)
	if properties == "" {
		return ToolResult{Err: errors.New("systemd query failed"), ExitStatus: 1}
	}
	return ToolResult{Stdout: []byte(properties)}
}

func (u *healthUnit) runWithFailedSSH(ctx context.Context, argv []string, progress func(int)) ToolResult {
	switch {
	case slices.Contains(argv, "--property=Requires"):
		return ToolResult{Stdout: []byte("sshd.service\n")}
	case slices.Contains(argv, "sshd.service"):
		return ToolResult{Stdout: []byte("Id=sshd.service\nActiveState=failed\n")}
	default:
		return u.run(ctx, argv, progress)
	}
}

// knownGoodNode is a node whose generation-0 passed boot health in an earlier
// boot, so persisted state alone reports it healthy.
func knownGoodNode(t *testing.T, unitProperties string) (*testServer, *healthUnit) {
	t.Helper()
	server := newTestServer(t)
	server.MountBootRoot = func(context.Context, string) error { return nil }
	root := server.Root
	writeCleanGenerationZeroState(t, root)
	spec, _, err := generation.ReadGeneration(root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "var/lib/katl/generations/generation-0")); err != nil {
		t.Fatal(err)
	}
	spec.Boot.LoaderEntryPath = "loader/entries/katl-generation-0.conf"
	knownGood, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, time.Date(2026, 6, 15, 11, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, knownGood, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	writeTestBootArtifacts(t, root, spec)
	writeProcCmdline(t, root, "root=PARTUUID=11111111-1111-1111-1111-111111111111 rootfstype=squashfs ro katl.generation=generation-0")
	unit := &healthUnit{}
	unit.set(unitProperties)
	server.RunBootHealthStatus = unit.run
	return server, unit
}

func TestNodeStatusTracksRequiredManagementLink(t *testing.T) {
	for _, tc := range []struct {
		name, network string
	}{
		{name: "carrier lost", network: `{"Interfaces":[
			{"Name":"management0","NetworkFile":"10-lan.network","RequiredForOnline":true,"OnlineState":"offline","OperationalState":"no-carrier","CarrierState":"no-carrier","AddressState":"routable"},
			{"Name":"management1","NetworkFile":"20-lan.network","RequiredForOnline":true,"OnlineState":"online","OperationalState":"routable","CarrierState":"carrier","AddressState":"routable"}
		]}`},
		{name: "address lost", network: addresslessManagementNetwork},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := knownGoodNode(t, healthSucceeded)
			writeRebootEFIDefault(t, server.Server)
			efi := rootedPath(server.Root, efiVarsPath)
			writeTestEFIVariable(t, efi, "LoaderEntryOneShot", "katl-generation-0.conf")
			server.RunReboot = func(context.Context, []string, func(int)) ToolResult {
				t.Fatal("a management link outage requested a reboot")
				return ToolResult{}
			}
			files := []string{
				filepath.Join(server.Root, "var/lib/katl/boot/selection.json"),
				filepath.Join(server.Root, "var/lib/katl/generations/generation-0/status.json"),
				filepath.Join(efi, "LoaderEntryDefault"+loaderVarGUID),
				filepath.Join(efi, "LoaderEntryOneShot"+loaderVarGUID),
			}
			type snapshot struct {
				data []byte
				info os.FileInfo
			}
			readFiles := func() []snapshot {
				t.Helper()
				var snapshots []snapshot
				for _, path := range files {
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					info, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					snapshots = append(snapshots, snapshot{data, info})
				}
				return snapshots
			}
			before := readFiles()

			// A second routable link must not hide the required link's outage.
			network := tc.network
			server.readManagementNetwork = func(context.Context) ([]byte, error) { return []byte(network), nil }
			for _, want := range []string{boothealth.Unhealthy, boothealth.Healthy} {
				report, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
				if err != nil {
					t.Fatal(err)
				}
				diagnostic := report.GetBootHealthDiagnostic()
				if report.GetBootHealthState() != want {
					t.Fatalf("boot health = %s (%s), want %s", report.GetBootHealthState(), diagnostic, want)
				}
				if want == boothealth.Unhealthy && (!strings.Contains(diagnostic, "management0") ||
					!strings.Contains(diagnostic, "systemd-networkd") || strings.Contains(diagnostic, "cable") ||
					strings.Contains(diagnostic, "switch port") || strings.Contains(diagnostic, "lost carrier") || strings.Contains(diagnostic, "link down") || !strings.Contains(diagnostic, "katlctl node status")) {
					t.Fatalf("boot health diagnostic = %q, want link and repair guidance", diagnostic)
				}
				if want == boothealth.Healthy && diagnostic != "" {
					t.Fatalf("recovered boot health diagnostic = %q, want empty", diagnostic)
				}
				for i, after := range readFiles() {
					if !bytes.Equal(before[i].data, after.data) || !os.SameFile(before[i].info, after.info) ||
						!before[i].info.ModTime().Equal(after.info.ModTime()) {
						t.Fatalf("%s changed while reporting boot health %s", files[i], want)
					}
				}
				network = readyManagementLink
			}
			if server.efi.written() {
				t.Fatalf("reporting boot health wrote firmware variables: %+v", server.efi.observed())
			}
		})
	}
}

func TestNodeStatusBootHealthFollowsCurrentBoot(t *testing.T) {
	for _, tc := range []struct {
		name, unit, want string
	}{
		{name: "settling", unit: healthSettling, want: boothealth.Pending},
		{name: "succeeded", unit: healthSucceeded, want: boothealth.Healthy},
		{name: "failed", unit: healthFailed, want: boothealth.Failed},
		{name: "dependency failed", unit: healthDependencyFailed, want: boothealth.Failed},
		// Boot health passes because the generation is sound, but the node
		// still reports the volumes the activation check left unmounted.
		{name: "volumes refused", unit: healthSucceeded + "\n\nId=katl-volumes-activate.service\nLoadState=loaded\nActiveState=failed\nJob=\n", want: boothealth.Failed},
		{name: "settle timed out", unit: healthStalled, want: boothealth.Pending},
		{name: "units unavailable", unit: healthUnitsMissing, want: boothealth.Unknown},
		{name: "query failed", want: boothealth.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := knownGoodNode(t, tc.unit)

			nodeStatus, err := server.GetNodeStatus(context.Background(), &agentapi.GetNodeStatusRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if nodeStatus.GetBootHealthState() != tc.want {
				t.Fatalf("boot health = %q (%s), want %q", nodeStatus.GetBootHealthState(), nodeStatus.GetBootHealthDiagnostic(), tc.want)
			}
		})
	}
}

func TestFailedOneShotBootTargets(t *testing.T) {
	for _, tc := range []struct {
		name, oneShot, want string
		unreadable          bool
	}{
		{name: "consumed", want: "generation-0"},
		{name: "armed again", oneShot: "katl-manual.conf", want: "manual"},
		{name: "unreadable EFI", unreadable: true, want: "manual"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := failedOneShotBoot(t)
			dir := rootedPath(server.Root, efiVarsPath)
			if tc.oneShot != "" {
				server.efi.entries.OneShot = tc.oneShot
				writeTestEFIVariable(t, dir, "LoaderEntryOneShot", tc.oneShot)
			}
			if tc.unreadable {
				server.efi.readErr = errors.New("EFI unavailable")
				writeTestFile(t, filepath.Join(dir, "LoaderEntryDefault"+loaderVarGUID), "bad")
			}
			path, err := generation.BootSelectionPath(server.Root)
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			t.Run("status", func(t *testing.T) {
				status, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
				if err != nil {
					t.Fatal(err)
				}
				if status.GetCurrentGenerationId() != "manual" || status.GetBootTargetGenerationId() != tc.want || status.GetBootHealthState() != boothealth.Failed {
					t.Errorf("current = %q, next boot = %q, health = %q, want manual, %s, failed", status.GetCurrentGenerationId(), status.GetBootTargetGenerationId(), status.GetBootHealthState(), tc.want)
				}
			})
			t.Run("list", func(t *testing.T) {
				list, err := server.ListGenerations(t.Context(), &agentapi.ListGenerationsRequest{})
				if err != nil {
					t.Fatal(err)
				}
				if list.GetDefaultGenerationId() != "generation-0" || list.GetNextBootGenerationId() != tc.want || list.GetOneShot() != (tc.want == "manual") {
					t.Errorf("default = %q, next boot = %q, one-shot = %t, want generation-0, %s, %t", list.GetDefaultGenerationId(), list.GetNextBootGenerationId(), list.GetOneShot(), tc.want, tc.want == "manual")
				}
			})

			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("boot selection changed during read: %v", err)
			}
		})
	}
}

func TestRebootAfterFailedOneShot(t *testing.T) {
	server := failedOneShotBoot(t)
	var scheduled bool
	server.RunReboot = func(context.Context, []string, func(int)) ToolResult {
		scheduled = true
		return ToolResult{}
	}

	accepted, err := server.Reboot(t.Context(), &agentapi.RebootRequest{
		ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test",
		TargetGenerationId: "generation-0",
	})
	if err != nil || !scheduled || !accepted.GetScheduled() || accepted.GetTargetGenerationId() != "generation-0" {
		t.Fatalf("reboot = %v, %v, scheduled = %t, want generation-0 scheduled", accepted, err, scheduled)
	}
}

func failedOneShotBoot(t *testing.T) *testServer {
	t.Helper()
	server, _ := knownGoodNode(t, healthFailed)
	root := server.Root
	spec, _, err := generation.ReadGeneration(root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	spec.GenerationID = "manual"
	spec.Boot.LoaderEntryPath = "loader/entries/katl-manual.conf"
	spec.Boot.UKIPath = "/efi/EFI/Linux/katl-manual.efi"
	spec.Confexts = nil
	state, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, spec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, state, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	writeTestBootArtifacts(t, root, spec)
	if err := server.BootMover.Select(t.Context(), generation.SelectRequest{GenerationID: "manual", OneShot: true}); err != nil {
		t.Fatal(err)
	}

	// Firmware consumed the one-shot on this boot. The persistent default is
	// still generation-0, which is also what the bootctl fixture reports.
	server.efi.entries.OneShot = ""
	writeRebootEFIDefault(t, server.Server)
	writeProcCmdline(t, root, bootCommandLine(spec.Root.PartitionUUID, "manual"))
	mover := server.bootAs(t, "boot-2", spec.Root.PartitionUUID, "manual")
	if _, _, err := mover.Activate("manual"); err != nil {
		t.Fatal(err)
	}
	if result, err := mover.FailTrial("health failed"); err != nil || !result.ReportOnly || result.RebootRequested {
		t.Fatalf("health failure = %+v, %v, want report-only failure", result, err)
	}
	return server
}

func TestRepairDuringStalledBootHealth(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	writeProcCmdline(t, server.Root, "root=PARTUUID=11111111-1111-1111-1111-111111111111 rootfstype=squashfs ro katl.generation=generation-0")
	unit := &healthUnit{}
	unit.set(healthStalled)
	server.RunBootHealthStatus = unit.run
	server.MountBootRoot = func(context.Context, string) error { return nil }
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	server.Dispatcher = executor

	accepted, err := server.SubmitOperation(t.Context(), &agentapi.SubmitOperationRequest{
		ApiVersion: APIVersion, Kind: RequestKind, ClientRequestId: "repair-apply",
		OperationKind: OperationKindGenerationApply, Actor: "test-actor",
		ConfigApply: &agentapi.ConfigApplyOperationRequest{
			CandidateGenerationId: "repair",
			ApplyMode:             generation.ApplyModeAuto,
			ConfigYaml:            configApplyNoChangesYAML(),
		},
	})
	if err != nil {
		t.Fatalf("apply during stalled boot health: %v", err)
	}
	record, err := server.Store.Read(accepted.GetOperationId())
	if err != nil || record.Result != operation.ResultSucceeded {
		t.Fatalf("apply result = %q, read error = %v", record.Result, err)
	}

	writeRebootEFIDefault(t, server.Server)
	server.RunReboot = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
	if _, err := server.Reboot(t.Context(), &agentapi.RebootRequest{
		ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test", TargetGenerationId: "generation-0",
	}); err != nil {
		t.Fatalf("reboot during stalled boot health: %v", err)
	}
}

func TestNodeStatusReportsFailedBootDependencies(t *testing.T) {
	for _, tc := range []struct {
		name, units, details string
		failed, mismatch     bool
	}{
		{name: "skipped", units: healthDependencyFailed, failed: true, details: "did not run in this boot"},
		{name: "failed with durable diagnostic", units: healthFailed, failed: true, mismatch: true, details: "does not match durable boot evidence"},
		{name: "skipped with failed volumes", units: healthDependencyFailed + "\n\nId=katl-volumes-activate.service\nLoadState=loaded\nActiveState=failed\nJob=\n", failed: true, details: "katl-volumes-activate.service failed"},
		{name: "dependency no longer failed", units: healthDependencyFailed, details: "journalctl -b -u katl-boot-health"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, unit := knownGoodNode(t, tc.units)
			if tc.mismatch {
				selection, err := generation.ReadBootSelection(server.Root)
				if err != nil {
					t.Fatal(err)
				}
				selection.BootedGenerationID = "older"
				selection.ActiveGenerationID = "generation-0"
				if err := generation.WriteBootSelection(server.Root, selection); err != nil {
					t.Fatal(err)
				}
			}
			server.RunBootHealthStatus = func(ctx context.Context, argv []string, progress func(int)) ToolResult {
				switch {
				case slices.Contains(argv, "--property=Requires") && slices.Contains(argv, "katl-boot-health.service"):
					return ToolResult{Stdout: []byte("sshd.service systemd-networkd.service\n")}
				case slices.Contains(argv, "--property=Id,ActiveState") && slices.Contains(argv, "sshd.service"):
					state := "active"
					if tc.failed {
						state = "failed"
					}
					return ToolResult{Stdout: []byte("ActiveState=" + state + "\nId=sshd.service\n\nActiveState=active\nId=systemd-networkd.service\n")}
				default:
					return unit.run(ctx, argv, progress)
				}
			}

			nodeStatus, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
			if err != nil {
				t.Fatal(err)
			}
			diagnostic := nodeStatus.GetBootHealthDiagnostic()
			if nodeStatus.GetBootHealthState() != boothealth.Failed ||
				!strings.Contains(diagnostic, tc.details) ||
				!strings.Contains(diagnostic, "katlctl cluster apply") ||
				!strings.Contains(diagnostic, "katlctl node reboot <node>") {
				t.Fatalf("boot health = %s (%s), want failed with %q and repair guidance", nodeStatus.GetBootHealthState(), diagnostic, tc.details)
			}
			if strings.Contains(diagnostic, "sshd.service") != tc.failed || strings.Contains(diagnostic, "systemd-networkd.service") {
				t.Fatalf("diagnostic = %q, want failed dependencies only", diagnostic)
			}
		})
	}
}

func TestMutationWaitsForBootHealth(t *testing.T) {
	restoreWait := bootHealthAdmissionWait
	t.Cleanup(func() { bootHealthAdmissionWait = restoreWait })
	// Removing the running generation fails its own precondition once admitted.
	remove := &agentapi.GenerationMutationRequest{
		GenerationId: "generation-0", ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName,
		ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0",
	}

	t.Run("held while boot health runs", func(t *testing.T) {
		bootHealthAdmissionWait = 50 * time.Millisecond
		server, _ := knownGoodNode(t, healthSettling)

		if _, err := server.RemoveGeneration(context.Background(), remove); status.Code(err) != codes.Unavailable {
			t.Fatalf("generation mutation = %v, want Unavailable", err)
		}
		if _, err := server.SubmitOperation(context.Background(), submitRequest("during-boot-health")); status.Code(err) != codes.Unavailable {
			t.Fatalf("operation = %v, want Unavailable", err)
		}
		dryRun := submitRequest("dry-run-during-boot-health")
		dryRun.DryRun = true
		if _, err := server.SubmitOperation(context.Background(), dryRun); status.Code(err) == codes.Unavailable {
			t.Fatalf("dry run = %v, want it evaluated", err)
		}
	})

	t.Run("admitted when boot health settles", func(t *testing.T) {
		bootHealthAdmissionWait = 10 * time.Second
		server, unit := knownGoodNode(t, healthSettling)
		var finished atomic.Bool
		go func() {
			time.Sleep(100 * time.Millisecond)
			finished.Store(true)
			unit.set(healthSucceeded)
		}()

		_, err := server.RemoveGeneration(context.Background(), remove)
		if !finished.Load() {
			t.Fatalf("mutation returned while boot health was running: %v", err)
		}
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("mutation after boot health = %v, want the generation precondition", err)
		}
	})

	for name, unit := range map[string]string{"dependency failed": healthDependencyFailed, "failed": healthFailed, "settle timed out": healthStalled} {
		t.Run("admitted when boot health "+name, func(t *testing.T) {
			bootHealthAdmissionWait = 10 * time.Second
			server, _ := knownGoodNode(t, unit)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()

			if _, err := server.RemoveGeneration(ctx, remove); status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("repair mutation = %v, want it admitted", err)
			}
		})
	}

	t.Run("refused before the caller's deadline", func(t *testing.T) {
		bootHealthAdmissionWait = 10 * time.Second
		server, _ := knownGoodNode(t, healthSettling)
		ctx, cancel := context.WithTimeout(context.Background(), bootHealthReplyMargin+500*time.Millisecond)
		defer cancel()

		if _, err := server.RemoveGeneration(ctx, remove); status.Code(err) != codes.Unavailable {
			t.Fatalf("mutation near caller deadline = %v, want Unavailable guidance", err)
		}
	})

	t.Run("reboot and shutdown", func(t *testing.T) {
		bootHealthAdmissionWait = 10 * time.Second
		server, _ := knownGoodNode(t, healthSettling)
		writeRebootEFIDefault(t, server.Server)
		server.RunReboot = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
		server.RunShutdown = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		if _, err := server.Reboot(ctx, &agentapi.RebootRequest{
			ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test", TargetGenerationId: "generation-0",
			ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName,
			ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0",
		}); err != nil {
			t.Fatalf("reboot during boot health: %v", err)
		}
		if _, err := server.Shutdown(ctx, &agentapi.ShutdownRequest{
			ApiVersion: APIVersion, Kind: ShutdownRequestKind, Actor: "test",
			ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName,
			ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0",
		}); err != nil {
			t.Fatalf("shutdown during boot health: %v", err)
		}
	})
}

// Node status reports each link reconfiguration in this boot, whatever its
// outcome, while the node stays healthy.
func TestNodeStatusReportsLinkRecovery(t *testing.T) {
	server, _ := knownGoodNode(t, healthSucceeded)
	server.readManagementNetwork = readReadyManagementNetwork
	dir := filepath.Join(server.Root, "run/katl/link-recovery")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for link, record := range map[string]string{
		"management0": `{"link":"management0","at":"2026-11-27T06:00:00Z","outcome":"reconfigured"}`,
		"management1": `{"link":"management1","at":"2026-11-27T06:01:00Z","outcome":"failed","error":"networkctl reconfigure: exit status 1: access denied"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, link), []byte(record), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	snapshot := func() map[string]string {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		files := make(map[string]string, len(entries))
		for _, entry := range entries {
			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			files[entry.Name()] = string(data)
		}
		return files
	}
	before := snapshot()
	report, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	diagnostic := report.GetBootHealthDiagnostic()
	if report.GetBootHealthState() != boothealth.Healthy {
		t.Fatalf("boot health = %s (%s), want healthy", report.GetBootHealthState(), diagnostic)
	}
	for _, want := range []string{
		"Required link management0 was reconfigured once in this boot",
		"Required link management1 could not be reconfigured",
		"access denied",
	} {
		if !strings.Contains(diagnostic, want) {
			t.Fatalf("boot health diagnostic = %q, want %q", diagnostic, want)
		}
	}
	if strings.Contains(diagnostic, ". required") {
		t.Fatalf("boot health diagnostic = %q starts a joined sentence in lowercase", diagnostic)
	}
	if strings.Contains(diagnostic, "management1 was reconfigured") {
		t.Fatalf("boot health diagnostic = %q reports the failed reconfiguration as done", diagnostic)
	}
	if after := snapshot(); !maps.Equal(before, after) {
		t.Fatalf("node status changed the record directory: %v -> %v", before, after)
	}
}

func TestNodeStatusReportsUnreadableLinkRecoveryRecord(t *testing.T) {
	server, _ := knownGoodNode(t, healthSucceeded)
	server.readManagementNetwork = readReadyManagementNetwork
	dir := filepath.Join(server.Root, "run/katl/link-recovery")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "management0"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}

	report, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	diagnostic := report.GetBootHealthDiagnostic()
	for _, want := range []string{"Cannot read link recovery records", "management0", "journalctl -b -u katl-link-recovery"} {
		if !strings.Contains(diagnostic, want) {
			t.Fatalf("boot health diagnostic = %q, want %q", diagnostic, want)
		}
	}
}

const activationFailed = "\n\nId=katl-generation-activate.service\nLoadState=loaded\nActiveState=failed\nJob=\n"

func writeRecoveryNetworkState(t *testing.T, root, state string) {
	t.Helper()
	path := filepath.Join(root, "run/katl/recovery-network/state.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(state), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestNodeStatusNamesFailedActivation(t *testing.T) {
	const activationGuidance = "Generation activation failed (katl-generation-activate.service), so the selected generation's extensions and configuration are not active. " +
		"Run 'katlctl node logs <node> --unit katl-generation-activate' to see why. " +
		"While activation has failed, live changes, upgrades and bootstrap are refused; rerun a configuration change with '--mode next-boot'. " +
		"To recover, run 'katlctl node generations list <node>'. If it lists an earlier healthy generation, run 'katlctl node generations select GENERATION <node>', then 'katlctl node reboot <node>'. " +
		"If the cause has gone, 'katlctl node reboot <node>' is enough. " +
		"Otherwise, for a node that has booted healthy before, whether or not it has joined Kubernetes, remove the cause in cluster.yaml, run 'katlctl cluster apply --config cluster.yaml --node <node> --mode next-boot', then 'katlctl node reboot <node> --config cluster.yaml'; if the node answers away from its management.address, add '--endpoint ADDRESS' to both. " +
		"If that cannot repair it, or its first boot never became healthy, reinstall it by booting installer media and running 'katlctl install apply --config cluster.yaml --node <node>'. " +
		"First remove a node that has joined Kubernetes with 'katlctl node wipe <node> --config cluster.yaml --kubeconfig kubeconfig' ('--plan' previews it; add '--endpoint ADDRESS' at another address), and after the reinstall run 'katlctl context save --config cluster.yaml' and 'katlctl node join <node> --config cluster.yaml'. " +
		"katlctl refuses to wipe the only control plane, or one of two whose etcd member is down; if such a node cannot be repaired in place, katlctl cannot keep the cluster. " +
		"Rebuilding discards all Kubernetes and etcd state and replaces every node's system disk, workers included: run 'katlctl cluster wipe --config cluster.yaml --all' ('--plan' previews it), boot every node from installer media, then run 'katlctl install apply --config cluster.yaml', 'katlctl context save --config cluster.yaml' and 'katlctl cluster bootstrap --config cluster.yaml'. " +
		"'katlctl cluster wipe' reaches a node only at its management.address, so for a node at another address set that field to it for the wipe and restore it before 'install apply'"
	const activationText = "katl-boot-health.service did not run in this boot. " + activationGuidance
	const generationRecovery = "The node is on its recovery network: the network configuration of generation generation-0, applied without the rest of the generation"
	for _, tc := range []struct {
		name, unit, recovery, state string
		want                        []string
	}{
		{name: "skipped", unit: healthDependencyFailed + activationFailed, want: []string{activationText}},
		{name: "failed", unit: healthFailed + activationFailed, want: []string{"katl-boot-health.service failed in this boot. " + activationGuidance}},
		{name: "boot health settling", unit: healthSettling + activationFailed, state: boothealth.Pending, want: []string{"boot health is running for this boot. " + activationGuidance}},
		{
			name: "recovery network", unit: healthDependencyFailed + activationFailed,
			recovery: `{"source":"generation","generationID":"generation-0","files":["10-lan.network"]}`,
			want:     []string{activationText + ". " + generationRecovery},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := knownGoodNode(t, tc.unit)
			if tc.recovery != "" {
				writeRecoveryNetworkState(t, server.Root, tc.recovery)
			}

			report, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if state := cmp.Or(tc.state, boothealth.Failed); report.GetBootHealthState() != state {
				t.Fatalf("boot health = %q (%s), want %q", report.GetBootHealthState(), report.GetBootHealthDiagnostic(), state)
			}
			for _, want := range tc.want {
				if !strings.Contains(report.GetBootHealthDiagnostic(), want) {
					t.Fatalf("boot health diagnostic = %q, want it to contain %q", report.GetBootHealthDiagnostic(), want)
				}
			}
			if !report.GetGenerationActivationFailed() {
				t.Fatal("status does not report the failed activation")
			}
			// No unit is inspected or repaired from a shell in this state.
			if strings.Contains(report.GetBootHealthDiagnostic(), "systemctl --failed") {
				t.Fatalf("boot health diagnostic = %q, want no shell command", report.GetBootHealthDiagnostic())
			}
		})
	}
}

// The console shows the boot health diagnostic beside a blocked boot move and,
// when it cuts it, sends the reader to node status for the full text.
func TestNodeStatusKeepsBootHealthWhenBootMoveBlocked(t *testing.T) {
	for _, tc := range []struct {
		name, unit, want string
	}{
		{name: "failed activation", unit: healthDependencyFailed + activationFailed, want: ". katl-boot-health.service did not run in this boot. Generation activation failed (katl-generation-activate.service)"},
		{name: "healthy", unit: healthSucceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := knownGoodNode(t, tc.unit)
			server.readManagementNetwork = func(context.Context) ([]byte, error) { return []byte(readyManagementLink), nil }
			writeTestFile(t, filepath.Join(server.Root, "var/lib/katl/boot/move-intent.json"), "not a boot move intent")

			report, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
			if err != nil {
				t.Fatal(err)
			}
			// The blocked move leads: it refuses changes boot health may suggest.
			blocked, rest, _ := strings.Cut(report.GetBootHealthDiagnostic(), "before retrying")
			if !strings.HasPrefix(blocked, "boot move in progress: ") || !strings.HasPrefix(rest, tc.want) || tc.want == "" && rest != "" {
				t.Fatalf("boot health diagnostic = %q, want the blocked boot move followed by %q", report.GetBootHealthDiagnostic(), tc.want)
			}
		})
	}
}

// The recovery network keeps management reachable, but it is not the
// generation's configuration, so it must never read as healthy.
func TestNodeStatusRecoveryNetworkIsUnhealthy(t *testing.T) {
	server, _ := knownGoodNode(t, healthSucceeded)
	writeRecoveryNetworkState(t, server.Root, `{"source":"default","generationID":"generation-0","reason":"verify confext \"base\": SHA-256 mismatch","files":["10-lan.network"]}`)

	report, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if report.GetBootHealthState() != boothealth.Unhealthy {
		t.Fatalf("boot health = %q (%s), want %q", report.GetBootHealthState(), report.GetBootHealthDiagnostic(), boothealth.Unhealthy)
	}
	const want = `The node is on its recovery network: DHCP on physical Ethernet links, because the network configuration of generation generation-0 could not be verified (verify confext "base": SHA-256 mismatch). If the node normally uses a static address, read its current address from the node console and pass it with --endpoint`
	if report.GetBootHealthDiagnostic() != want {
		t.Fatalf("boot health diagnostic = %q, want %q", report.GetBootHealthDiagnostic(), want)
	}
}

// After a failed activation the selection record may be undecodable and no
// confext is merged. Management must still start and answer status so the
// node can be repaired through katlctl.
func TestNodeStatusAnswersAfterFailedActivation(t *testing.T) {
	server, _ := knownGoodNode(t, healthDependencyFailed+activationFailed)
	if err := os.WriteFile(filepath.Join(server.Root, "var/lib/katl/boot/selection.json"), []byte(`{"truncated":`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(server.Root, "etc/systemd/network")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture has merged network configuration: %v", err)
	}

	if _, err := AuditStartup(server.Store, timeNow()); err != nil {
		t.Fatalf("startup audit: %v", err)
	}
	executor := NewExecutor(server.Root, server.Store, server.AgentStartID)
	if _, err := executor.recoverLivePromotions(t.Context(), "boot-1"); err != nil {
		t.Fatalf("startup recovery: %v", err)
	}

	report, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatalf("GetNodeStatus() error = %v", err)
	}
	diagnostic := report.GetBootHealthDiagnostic()
	if report.GetBootHealthState() != boothealth.Failed || report.GetSelectedGenerationId() != "generation-0" ||
		!strings.Contains(diagnostic, "katl-generation-activate.service") {
		t.Fatalf("boot health = %q for %q (%s), want failed activation of generation-0", report.GetBootHealthState(), report.GetSelectedGenerationId(), diagnostic)
	}
	for _, want := range []string{"'katlctl node logs <node> --unit katl-generation-activate'", "'katlctl node generations select generation-0 <node>'", "'katlctl node reboot <node>'"} {
		if !strings.Contains(diagnostic, want) {
			t.Fatalf("boot health diagnostic = %q, want it to contain %q", diagnostic, want)
		}
	}
	// Commands with effects elsewhere in the cluster refuse a node with no
	// current generation before they start.
	if current := report.GetCurrentGenerationId(); current != "" {
		t.Fatalf("current generation = %q, want none while the selection is unreadable", current)
	}
	listed, err := server.ListGenerations(t.Context(), &agentapi.ListGenerationsRequest{})
	if err != nil || len(listed.GetGenerations()) != 1 || listed.GetDefaultGenerationId() != "" {
		t.Fatalf("ListGenerations() = %v, %v, want generation-0 with no boot roles", listed, err)
	}
	request := &agentapi.GenerationMutationRequest{GenerationId: "generation-0", ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName, ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0"}
	_, err = server.RemoveGeneration(t.Context(), request)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "'katlctl node generations select generation-0 <node>'") {
		t.Fatalf("RemoveGeneration() = %v, want a refusal that names the repair", err)
	}
	selected, err := server.SelectGeneration(t.Context(), request)
	if err != nil || !strings.Contains(strings.Join(selected.GetWarnings(), "\n"), "rebuilt the boot selection record") {
		t.Fatalf("SelectGeneration() = %v, %v, want a warned rebuild", selected, err)
	}
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil || selection.DefaultGenerationID != "generation-0" {
		t.Fatalf("boot selection = %+v, %v, want generation-0 as the default", selection, err)
	}
}

// Without the generation's configuration /etc/hostname holds the runtime image
// default, which must not read as the node's enrolled Kubernetes name.
func TestNodeStatusWithholdsNodeNameAfterFailedActivation(t *testing.T) {
	for _, tc := range []struct {
		name, unit    string
		kubeletActive bool
	}{
		{name: "boot health skipped", unit: healthDependencyFailed + activationFailed},
		{name: "boot health settling", unit: healthSettling + activationFailed},
		{name: "kubelet still running", unit: healthSucceeded + activationFailed, kubeletActive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := knownGoodNode(t, tc.unit)
			server.readManagementNetwork = readReadyManagementNetwork
			for path, content := range map[string]string{
				"etc/hostname":                "katl-runtime\n",
				"etc/kubernetes/kubelet.conf": "kubelet",
				"etc/kubernetes/admin.conf":   "admin",
			} {
				path = filepath.Join(server.Root, path)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			server.RunKubernetesStatus = func(_ context.Context, argv []string, _ func(int)) ToolResult {
				if slices.Contains(argv, "katl-runtime") {
					t.Errorf("queried Kubernetes for the image default node name: %q", argv)
				}
				if !tc.kubeletActive {
					return ToolResult{Err: errors.New("inactive"), ExitStatus: 3}
				}
				return ToolResult{Stdout: []byte("True")}
			}

			report, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
			if err != nil {
				t.Fatal(err)
			}
			kubernetes := report.GetKubernetes()
			if kubernetes.GetNodeName() != "" {
				t.Fatalf("Kubernetes node name = %q, want none", kubernetes.GetNodeName())
			}
			// The node stays enrolled, so operations that require that still see it.
			if kubernetes.GetState() == "not-configured" || kubernetes.GetState() == "ready" || kubernetes.GetRole() != "control-plane" || kubernetes.GetKubeletActive() != tc.kubeletActive {
				t.Fatalf("Kubernetes status = %v, want an enrolled control plane that is not ready, kubelet active %v", kubernetes, tc.kubeletActive)
			}
			if !strings.Contains(kubernetes.GetFailureReason(), "katl-generation-activate.service") {
				t.Fatalf("Kubernetes failure reason = %q, want the failed activation", kubernetes.GetFailureReason())
			}
		})
	}
}
