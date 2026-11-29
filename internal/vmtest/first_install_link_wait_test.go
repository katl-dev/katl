package vmtest

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/boothealth"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/retry"
)

// The first boot of an installed node whose only management link is down
// waits for the link on that boot instead of failing, and passes boot health
// once networkd reports the link online, without a reboot or any durable
// change while it waits.
func TestFirstInstallLinkWait(t *testing.T) {
	if !DefaultOptions().Enabled {
		t.Skip("run with scripts/vmtest-run")
	}
	const scenario = "first-install-link-wait"
	run, ok := installedRuntimeWorldRunFor(t, scenario, NodeSpec{Name: "cp-1", Role: ControlPlane})
	if !ok {
		t.Fatal("run this test with a vmtest world")
	}
	result, err := run.Runner.Plan(Scenario{Name: scenario})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	run.Config.VM.Timeout = 15 * time.Minute
	run.Config.VM.PreserveNVRAM = true
	run.Config.VM.Network.LinkDown = true
	node, err := StartInstalledRuntimeNode(ctx, result, InstalledRuntimeNodeConfig{
		Name: run.Node.Name, Runtime: run.Config, Unsettled: true,
	}, VMRunner{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if t.Failed() {
			_ = node.StopFailure("first-install link wait failed")
		} else if err := node.Stop(); err != nil && err != context.Canceled {
			t.Errorf("stop installed node: %v", err)
		}
	}()
	client, err := DialAgent(ctx, node.VSock.GuestCID, node.VSock.Port, node.Result.Artifacts.VSockTranscript)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	guest := NewGuestControl(node.Result, client)
	plan := node.handle.Plan
	link, err := guestInterfaceForMAC(ctx, guest, plan.MACAddress)
	if err != nil {
		t.Fatal(err)
	}

	show := func(name, unit string, properties ...string) map[string]string {
		t.Helper()
		argv := []string{"systemctl", "show", unit}
		for _, property := range properties {
			argv = append(argv, "--property="+property)
		}
		values := map[string]string{}
		for _, line := range strings.Split(guestCommandOutput(t, ctx, guest, name, argv...), "\n") {
			if key, value, ok := strings.Cut(line, "="); ok {
				values[key] = value
			}
		}
		return values
	}
	journal := func(name, unit string) string {
		t.Helper()
		return guestCommandOutput(t, ctx, guest, name, "journalctl", "-b", "-q", "--no-pager", "--output=cat", "--unit="+unit)
	}
	// awaitJournal returns the unit's journal once it has the given number of
	// lines carrying marker.
	awaitJournal := func(name, unit, marker string, count int, within time.Duration) string {
		t.Helper()
		waitCtx, stop := context.WithTimeout(ctx, within)
		defer stop()
		backoff := retry.NewBackoff(250*time.Millisecond, 2*time.Second)
		text, err := retry.Await(waitCtx, &backoff, func(context.Context) (string, bool, error) {
			text := journal(name, unit)
			return text, strings.Count(text, marker) >= count, nil
		}, nil)
		if err != nil {
			t.Fatalf("%s: %s has fewer than %d lines with %q: %v\n%s", name, unit, count, marker, err, text)
		}
		return text
	}
	// awaitActive returns the unit's properties once it is active. systemd
	// activates a unit ordered after another only once that unit's process has
	// exited, so a line the earlier unit logged does not yet imply it.
	awaitActive := func(name, unit string, within time.Duration, properties ...string) map[string]string {
		t.Helper()
		waitCtx, stop := context.WithTimeout(ctx, within)
		defer stop()
		backoff := retry.NewBackoff(100*time.Millisecond, time.Second)
		got, err := retry.Await(waitCtx, &backoff, func(context.Context) (map[string]string, bool, error) {
			got := show(name, unit, append([]string{"ActiveState"}, properties...)...)
			return got, got["ActiveState"] == "active", nil
		}, nil)
		if err != nil {
			t.Fatalf("%s: %s is not active: %v (last %v)", name, unit, err, got)
		}
		return got
	}
	// lastArmed returns the newest instance of the deadline kind in text.
	lastArmed := func(text, kind string) string {
		t.Helper()
		instance := ""
		for _, line := range strings.Split(text, "\n") {
			if rest, ok := strings.CutPrefix(line, "armed "+kind+" deadline "); ok {
				instance = strings.Fields(rest)[0]
			}
		}
		if instance == "" {
			t.Fatalf("no %s deadline armed:\n%s", kind, text)
		}
		return instance
	}
	readWait := func(name string) generation.LinkWait {
		t.Helper()
		data := readGuestFile(t, ctx, guest, "/run/katl/boot-health/link-wait")
		var wait generation.LinkWait
		if err := json.Unmarshal([]byte(data), &wait); err != nil {
			t.Fatalf("%s: decode link wait: %v\n%s", name, err, data)
		}
		return wait
	}

	// 1. Nothing durable may change while the boot waits.
	bootID := guestBootID(t, ctx, client)
	current := currentGenerationFromGuest(t, ctx, guest)
	const selectionPath = "/var/lib/katl/boot/selection.json"
	statusPath := "/var/lib/katl/generations/" + current + "/status.json"
	selection := readGuestFile(t, ctx, guest, selectionPath)
	status := readGuestFile(t, ctx, guest, statusPath)
	efiTargets := func(name string) string {
		t.Helper()
		return guestCommandOutput(t, ctx, guest, name, "systemd-run", "--quiet", "--wait", "--collect", "--pipe",
			"/usr/bin/sh", "-ec", `
for name in LoaderEntryDefault LoaderEntryOneShot; do
    path="/sys/firmware/efi/efivars/${name}-4a67b082-0a4c-41cf-b6c7-440b29bb8c4f"
    printf '%s\n' "$name"
    if [ -e "$path" ]; then
        od -An -v -tx1 "$path"
    fi
done`)
	}
	targets := efiTargets("efi-baseline")
	assertUnchanged := func(phase string) {
		t.Helper()
		if got := guestBootID(t, ctx, client); got != bootID {
			t.Fatalf("%s: boot ID changed from %s to %s", phase, bootID, got)
		}
		if readGuestFile(t, ctx, guest, selectionPath) != selection {
			t.Fatalf("%s: boot selection changed", phase)
		}
		if readGuestFile(t, ctx, guest, statusPath) != status {
			t.Fatalf("%s: generation %s status changed", phase, current)
		}
		if efiTargets(phase) != targets {
			t.Fatalf("%s: EFI boot variables changed", phase)
		}
	}

	// 2. Expire the management-link deadline while the link is down.
	health := awaitJournal("health-armed", "katl-boot-health.service", "armed management-link deadline ", 1, 3*time.Minute)
	guestCommand(t, ctx, guest, "expire-management-link", "systemctl", "start", "--no-block", DeadlineExpiryUnit(lastArmed(health, "management-link")))
	health = awaitJournal("health-waiting", "katl-boot-health.service", "generation="+current+" result=waiting", 1, time.Minute)
	if strings.Contains(health, "result=failure") || !containsAll(health, link, "Connect the link or check the switch port") {
		t.Fatalf("boot health did not wait for %s:\n%s", link, health)
	}
	began := readWait("wait-began")
	if began.State != generation.LinkWaitWaiting || began.GenerationID != current {
		t.Fatalf("link wait = %+v, want waiting on generation %s", began, current)
	}

	// A unit ordered after the success barrier waits with it.
	guestCommand(t, ctx, guest, "start-sentinel", "systemd-run", "--no-block", "--unit=journey-sentinel",
		"--property=After=katl-boot-complete.target",
		"--property=Type=oneshot", "--remain-after-exit", "/bin/true")

	// 3. The boot settles and keeps the barrier queued, with no recovery.
	if got := show("settled-target", "katl-boot-health-settled.target", "ActiveState"); got["ActiveState"] != "active" {
		t.Fatalf("settle target = %v, want active", got)
	}
	if got := show("complete-target", "katl-boot-complete.target", "ActiveState", "Job"); got["ActiveState"] != "inactive" || got["Job"] == "" {
		t.Fatalf("success barrier = %v, want inactive with a queued job", got)
	}
	if got := show("sentinel-waiting", "journey-sentinel.service", "ActiveState", "Job"); got["ActiveState"] != "inactive" || got["Job"] == "" {
		t.Fatalf("sentinel = %v, want inactive with a queued job", got)
	}
	if got := show("multi-user", "multi-user.target", "ActiveState"); got["ActiveState"] != "active" {
		t.Fatalf("multi-user.target = %v, want active while the boot waits", got)
	}
	// systemd reports "starting" while any job is queued, and the barrier's
	// job stays queued for the whole wait, so the system state is recorded
	// rather than asserted.
	running, _ := guest.RunCommand(ctx, GuestCommandRequest{Name: "system-state", Argv: []string{"systemctl", "is-system-running"}, AllowFailure: true, StdoutLimit: 4096})
	if running.Stdout != "" {
		t.Logf("system state while waiting: %s", strings.TrimSpace(readFile(t, running.Stdout)))
	}
	if got := show("recovery-invocation", "katl-boot-recovery.service", "InvocationID"); got["InvocationID"] != "" {
		t.Fatalf("katl-boot-recovery.service ran in this boot: %v", got)
	}
	if text := journal("recovery-journal", "katl-boot-recovery.service"); strings.TrimSpace(text) != "" {
		t.Fatalf("katl-boot-recovery.service logged in this boot:\n%s", text)
	}
	assertDeadmanTimerInactive(t, ctx, guest, "waiting-deadman")
	waitConsole := func(phase string, matches func(compact string) bool) {
		t.Helper()
		consoleCtx, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		backoff := retry.NewBackoff(250*time.Millisecond, time.Second)
		rendered, err := retry.Await(consoleCtx, &backoff, func(ctx context.Context) (string, bool, error) {
			text := readGuestFile(t, ctx, guest, "/run/katl/console/rendered.txt")
			return text, matches(strings.Join(strings.Fields(text), "")), nil
		}, nil)
		if err != nil {
			t.Fatalf("%s: console state: %v\n%s", phase, err, rendered)
		}
	}
	waitConsole("console-waiting", func(compact string) bool {
		return containsAll(compact, "Boothealthpending", "waitingformanagementlink", link)
	})
	assertUnchanged("waiting")

	// 4. The first retry runs on the production schedule; later ones are the
	// test's to expire.
	wait := awaitJournal("retry-armed", "katl-boot-link-wait.service", "armed management-link-retry deadline ", 1, time.Minute)
	first := lastArmed(wait, "management-link-retry")
	timer := "katl-deadline-management-link-retry@" + first + ".timer"
	if got := show("retry-timer", timer, "ActiveState", "TimersMonotonic"); got["ActiveState"] != "active" || !strings.Contains(got["TimersMonotonic"], "OnActiveUSec=30s") {
		t.Fatalf("first retry timer = %v, want active with OnActiveSec=30s", got)
	}
	guestCommand(t, ctx, guest, "manual-retries", "systemd-run", "--quiet", "--wait", "--collect",
		"/usr/bin/install", "-D", "-m", "0644", "/dev/null", "/run/katl-vmtest/management-link-retry-manual")

	// 5. Each retry with the link still down arms a new deadline and keeps
	// the wait's token.
	armed := 1
	instance := first
	// The first instance elapses on its own; the next two are expired here.
	for range 2 {
		wait = awaitJournal("retry-rearmed", "katl-boot-link-wait.service", "armed management-link-retry deadline ", armed+1, time.Minute)
		armed++
		next := lastArmed(wait, "management-link-retry")
		if next == instance {
			t.Fatalf("retry reused deadline %s", next)
		}
		instance = next
		if got := readWait("retry"); got.Revision != began.Revision || got.ConfirmOperationID != began.ConfirmOperationID ||
			got.BootID != began.BootID || got.GenerationID != began.GenerationID || got.State != generation.LinkWaitWaiting {
			t.Fatalf("retry changed the wait from %+v to %+v", began, got)
		}
		guestCommand(t, ctx, guest, "expire-retry", "systemctl", "start", "--no-block", DeadlineExpiryUnit(instance))
	}
	wait = awaitJournal("retry-after-manual", "katl-boot-link-wait.service", "armed management-link-retry deadline ", armed+1, time.Minute)
	instance = lastArmed(wait, "management-link-retry")
	assertUnchanged("retrying")

	// 6. The link comes up and the next retry passes boot health on this boot.
	virsh := LibvirtVMExecutor{VirshPath: plan.VirshPath, URI: plan.LibvirtURI}
	if err := virsh.virsh(ctx, "domif-setlink", plan.DomainName, plan.MACAddress, "up"); err != nil {
		t.Fatal(err)
	}
	guestCommand(t, ctx, guest, "link-online", "systemd-run", "--quiet", "--wait", "--collect", "--pipe",
		"/usr/lib/systemd/systemd-networkd-wait-online", "--interface="+link+":routable", "--timeout=60")
	guestCommand(t, ctx, guest, "expire-ready-retry", "systemctl", "start", "--no-block", DeadlineExpiryUnit(instance))
	wait = awaitJournal("wait-confirmed", "katl-boot-link-wait.service", "result=success", 1, time.Minute)
	confirms := 0
	for _, line := range strings.Split(wait, "\n") {
		if strings.Contains(line, "generation="+current+" result=success ") && strings.Contains(line, " promoted=true") {
			confirms++
		}
	}
	if got := confirms; got != 1 {
		t.Fatalf("link wait confirmed %d times, want once:\n%s", got, wait)
	}
	awaitActive("complete-after", "katl-boot-complete.target", time.Minute)
	if got := guestBootID(t, ctx, client); got != bootID {
		t.Fatalf("boot ID changed from %s to %s", bootID, got)
	}
	if got := readWait("wait-final"); got.State != generation.LinkWaitConfirmed {
		t.Fatalf("link wait = %+v, want confirmed", got)
	}

	// The sentinel started only after the confirm was logged.
	confirmedAt := guestCommandOutput(t, ctx, guest, "confirm-timestamp", "journalctl", "-b", "-q", "--no-pager",
		"--unit=katl-boot-link-wait.service", "--grep=result=success", "--output=json", "--output-fields=MESSAGE")
	var entry struct {
		Monotonic string `json:"__MONOTONIC_TIMESTAMP"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(strings.Split(strings.TrimSpace(confirmedAt), "\n")[0])), &entry); err != nil || entry.Monotonic == "" {
		t.Fatalf("decode the confirm's journal timestamp: %v\n%s", err, confirmedAt)
	}
	sentinel := awaitActive("sentinel-after", "journey-sentinel.service", time.Minute, "ActiveEnterTimestampMonotonic")
	if !monotonicAfter(sentinel["ActiveEnterTimestampMonotonic"], entry.Monotonic) {
		t.Fatalf("sentinel = %v, want active after the confirm at %s", sentinel, entry.Monotonic)
	}
	if text := guestCommandOutput(t, ctx, guest, "retry-timers-left", "systemctl", "list-units", "--state=active", "--no-legend", "--plain", "katl-deadline-management-link-retry@*.timer"); strings.TrimSpace(text) != "" {
		t.Fatalf("retry deadline left after the confirm:\n%s", text)
	}

	// The management API reports the boot healthy through its public path.
	conn, katlc := dialKatlcAgentForVMTest(t, ctx, katlcEndpoint(t, node, run.Node.Address), run.Node.Name)
	defer conn.Close()
	statusCtx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	backoff := retry.NewBackoff(250*time.Millisecond, time.Second)
	nodeStatus, err := retry.Await(statusCtx, &backoff, func(ctx context.Context) (*agentapi.NodeStatus, bool, error) {
		got, err := katlc.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
		return got, err == nil && got.GetBootHealthState() == boothealth.Healthy, nil
	}, nil)
	if err != nil {
		t.Fatalf("node status after the link came up = %v: %v", nodeStatus, err)
	}
	if got := bootSelectionFromGuest(t, ctx, guest); got.DefaultGenerationID != current || got.PendingHealthValidation {
		t.Fatalf("boot selection after the confirm = %+v, want %s default and settled", got, current)
	}

	if err := run.Scenario.WriteResult(WorldStatusPassed, ""); err != nil {
		t.Fatal(err)
	}
}

// monotonicAfter reports whether systemd's microsecond timestamp later is
// greater than earlier.
func monotonicAfter(later, earlier string) bool {
	a, errA := strconv.ParseUint(later, 10, 64)
	b, errB := strconv.ParseUint(earlier, 10, 64)
	return errA == nil && errB == nil && a > b
}
