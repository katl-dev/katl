package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// writeLinkWait records that the server's boot waits for management link
// enp1s0, as boot health leaves it.
func writeLinkWait(t *testing.T, server *testServer) generation.LinkWait {
	t.Helper()
	wait := generation.LinkWait{
		BootID: server.bootID, GenerationID: server.running, State: generation.LinkWaitWaiting,
		ConfirmOperationID: "health-" + server.bootID,
		Reason:             "systemd-networkd reports required link enp1s0 not online", Links: []string{"enp1s0"},
	}
	data, err := json.Marshal(wait)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(server.Root, "run/katl/boot-health/link-wait"), string(data))
	writeTestFile(t, filepath.Join(server.Root, "proc/sys/kernel/random/boot_id"), server.bootID+"\n")
	return wait
}

// An apply on a boot waiting for its link is refused with the wait's own
// text, not a second wording of it.
func TestApplyRefusedWhileWaiting(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	selection.TargetBootGenerationID, selection.TargetBootEntry = server.running, selection.DefaultBootEntry
	selection.PendingHealthValidation = true
	selection.PersistentDefaultPromotion = generation.DefaultPromotionPending
	if err := generation.WriteBootSelection(server.Root, selection); err != nil {
		t.Fatal(err)
	}
	wait := writeLinkWait(t, server)

	_, err = server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "live", Actor: "test",
		CandidateGenerationId: "config-live", ConfigYaml: configApplyYAML("live"),
	})
	if want := wait.Describe(selection); status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != want {
		t.Fatalf("apply while waiting = %v, want %q", err, want)
	}
}

// waitingUnits is systemd's view while the link wait holds the barrier.
const waitingUnits = "Id=katl-boot-health-settled.target\nLoadState=loaded\nActiveState=active\nJob=\n\n" +
	"Id=katl-boot-health.service\nLoadState=loaded\nActiveState=inactive\nJob=\n\n" +
	"Id=katl-boot-complete.target\nLoadState=loaded\nActiveState=inactive\nJob=2611\n\n" +
	"Id=katl-boot-link-wait.service\nLoadState=loaded\nActiveState=activating\nJob=\n"

// A host upgrade on a waiting boot is refused with the wait's guidance, ahead
// of the source check whose advice to reinstall would be wrong for it.
func TestHostUpgradeRefusedWhileWaiting(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		t.Run(map[bool]string{false: "no wait", true: "waiting"}[waiting], func(t *testing.T) {
			server := newTestServer(t)
			writeCleanGenerationZeroState(t, server.Root)
			writeTestFile(t, filepath.Join(server.Root, "proc/cmdline"), bootCommandLine(defaultRootPartUUID, server.running)+"\n")
			server.RunBootHealthStatus = func(_ context.Context, argv []string, _ func(int)) ToolResult {
				if slices.Contains(argv, "--property=Requires") {
					return ToolResult{}
				}
				return ToolResult{Stdout: []byte(waitingUnits)}
			}
			var wait generation.LinkWait
			if waiting {
				wait = writeLinkWait(t, server)
			}

			err := server.validateHostUpgradePlan(t.Context(), &agentapi.HostUpgradeOperationRequest{ImageLocalRef: "upgrade.squashfs", CandidateGenerationId: "gen1"}, false)
			if err == nil {
				t.Fatal("host upgrade admitted on an unproven boot")
			}
			// The oracle: without the wait, the source check refuses first.
			if !waiting {
				if !strings.Contains(err.Error(), "wipe and reinstall") {
					t.Fatalf("refusal without a wait = %v, want the source check's", err)
				}
				return
			}
			selection, readErr := generation.ReadBootSelection(server.Root)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !strings.Contains(err.Error(), wait.Describe(selection)) || strings.Contains(err.Error(), "wipe and reinstall") ||
				strings.Contains(err.Error(), "repair with 'katlctl cluster apply'") {
				t.Fatalf("refusal while waiting = %v, want only the wait's guidance", err)
			}
		})
	}
}
