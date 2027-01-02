package vmtest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
)

// serveGuestSystemExtension publishes a sysext containing files and returns a
// pinned bundle reference, as serveGuestExtensionBundle does.
func serveGuestSystemExtension(t *testing.T, ctx context.Context, guest *GuestControl, name string, files map[string]string) string {
	t.Helper()
	return serveGuestExtensionBundle(t, ctx, guest, guestSysextRequest(t, ctx, guest, name, "v1", files))
}

// guestSysextRequest describes a bundle holding one sysext, built from files
// for the guest's extension level.
func guestSysextRequest(t *testing.T, ctx context.Context, guest *GuestControl, name, version string, files map[string]string) systemextensionbundle.BuildRequest {
	t.Helper()
	level := guestOSReleaseValue(t, ctx, guest, "SYSEXT_LEVEL")
	image := buildGuestSysext(t, ctx, level, name, files)
	return systemextensionbundle.BuildRequest{
		Name: name, ArtifactVersion: version, PayloadVersion: version, Architecture: "x86_64",
		SupportedRuntimeInterfaces: []string{level}, CreatedAt: time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC),
		Payloads: []systemextensionbundle.Input{{Path: image, Role: systemextensionbundle.SysextRole, FileName: name + ".raw"}},
	}
}

// buildGuestSysext builds a sysext image that the guest's runtime accepts.
func buildGuestSysext(t *testing.T, ctx context.Context, level, name string, files map[string]string) string {
	t.Helper()
	tree := t.TempDir()
	files["usr/lib/extension-release.d/extension-release."+name] = "ID=_any\nSYSEXT_LEVEL=" + level + "\nARCHITECTURE=x86-64\n"
	for path, content := range files {
		full := filepath.Join(tree, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	image := filepath.Join(t.TempDir(), name+".raw")
	if output, err := exec.CommandContext(ctx, "mksquashfs", tree, image, "-noappend", "-all-root", "-no-xattrs", "-quiet").CombinedOutput(); err != nil {
		t.Fatalf("build %s sysext: %v\n%s", name, err, output)
	}
	return image
}

// serveGuestExtensionBundle publishes the bundle that request describes and
// returns its pinned reference, as serveGuestExtensionRegistry does.
func serveGuestExtensionBundle(t *testing.T, ctx context.Context, guest *GuestControl, request systemextensionbundle.BuildRequest) string {
	t.Helper()
	return serveGuestExtensionRegistry(t, ctx, guest, request).refs[0]
}

// runExtensionBootHealthSmoke stages a trial generation whose extension
// breaks configured-unit activation at boot, then requires that boot health
// rejects it and Katl returns to the fallback generation with management
// access. fallbackFails says that the fallback cannot pass boot health either.
func runExtensionBootHealthSmoke(t *testing.T, ctx context.Context, node *RunningInstalledRuntimeNode, guest *GuestControl, client *AgentClient, result Result, katlctl katlctlRunner, endpoint, fallbackGeneration, scenario, version string, fallbackFails bool, files map[string]string, units string, wantJournal ...string) (*GuestControl, *AgentClient) {
	t.Helper()
	ref := serveGuestSystemExtension(t, ctx, guest, scenario, files)
	// The restarted agent is active before it accepts management connections.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		if _, err := runKatlctlOutcome(t, ctx, result, katlctl, scenario+"-agent-ready", "node", "status", "cp-1"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("%s: management agent did not return after trusting the registry: %v", scenario, err)
		}
	}
	change := `apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "` + version + `"
apply:
  mode: next-boot
spec:
  systemExtensionSelections:
    - bundle: ` + ref + `
` + units
	path := filepath.Join(t.TempDir(), scenario+".yaml")
	if err := os.WriteFile(path, []byte(change), 0o600); err != nil {
		t.Fatal(err)
	}
	candidate := "2026.11.22-" + scenario
	submitKatlctlConfigApply(t, ctx, result, katlctl, endpoint, "config-apply-"+scenario, "next-boot", candidate, path, false)
	if selection := bootSelectionFromGuest(t, ctx, guest); selection.TrialGenerationID != candidate || selection.PreviousKnownGoodGenerationID != fallbackGeneration {
		t.Fatalf("%s selection = %#v", scenario, selection)
	}

	previousBootID := guestBootID(t, ctx, client)
	_, rebootErr := runKatlctlOutcome(t, ctx, result, katlctl, "host-reboot-"+scenario, "node", "reboot", "cp-1", "--timeout", "10m")
	reports := [][]string{{"rejected generation " + candidate + " during boot health and returned on generation " + fallbackGeneration}}
	if fallbackFails {
		// Either report can come first: whether boot health has already failed
		// on the fallback when katlctl first observes it is a race.
		reports = append(reports, []string{"booted generation " + fallbackGeneration + " instead of " + candidate + ", and it failed boot health", "Generation " + candidate + " was rejected"})
	}
	reported := func(report []string) bool {
		return !slices.ContainsFunc(report, func(want string) bool { return !strings.Contains(rebootErr.Error(), want) })
	}
	if rebootErr == nil || !strings.Contains(rebootErr.Error(), "--boot=-1") || !slices.ContainsFunc(reports, reported) {
		t.Fatalf("%s reboot error = %v, want one of the fallback reports %q with --boot=-1", scenario, rebootErr, reports)
	}
	_ = client.Close()
	guest, client = reconnectGuestAfterGeneration(t, ctx, node, previousBootID, fallbackGeneration)

	if _, status := generationRecordsFromGuest(t, ctx, guest, candidate); status.BootState != generation.BootStateFailed || status.HealthState != generation.HealthStateUnhealthy {
		t.Fatalf("%s candidate status = %#v, want failed/unhealthy", scenario, status)
	}
	// Recovery can reboot before the vsock agent is reachable on the rejected boot.
	journal := guestCommandOutput(t, ctx, guest, scenario+"-journal", "journalctl", "-b", "-1", "--no-pager", "-o", "short-monotonic",
		"-u", "katl-extension-merge-check.service", "-u", "katl-system-extensions-activate.service", "-u", "katl-configured-units-check.service", "-u", "katl-boot-health.service", "-u", "katl-boot-recovery.service")
	for _, want := range append(wantJournal, "Dependency failed for katl-boot-health.service", "rebootRequested=true") {
		if !strings.Contains(journal, want) {
			t.Fatalf("%s rejected boot journal lacks %q:\n%s", scenario, want, journal)
		}
	}
	// Recovery reboots the rejected trial at once; management must work again
	// on the fallback generation.
	if status := string(runKatlctl(t, ctx, result, katlctl, scenario+"-status", "node", "status", "cp-1")); !strings.Contains(status, fallbackGeneration) {
		t.Fatalf("%s katlctl status after fallback does not report %s:\n%s", scenario, fallbackGeneration, status)
	}
	return guest, client
}

// runExtensionMergeCheckSmoke requires that the merged set equals the
// selection, as systemd reports it: a skipped confext, a same-name image from
// another source and an unexpected image each fail, and the last one rejects a
// boot trial and keeps containerd stopped until it is removed.
func runExtensionMergeCheckSmoke(t *testing.T, ctx context.Context, node *RunningInstalledRuntimeNode, guest *GuestControl, client *AgentClient, result Result, katlctl katlctlRunner, endpoint, fallbackGeneration string) (*GuestControl, *AgentClient) {
	t.Helper()
	shell := func(name, script string) string {
		t.Helper()
		return guestCommandOutput(t, ctx, guest, name, "systemd-run", "--quiet", "--wait", "--collect", "--pipe", "/usr/bin/sh", "-ec", script)
	}
	live := shell("merge-check-live", `
check() { /usr/lib/katl/runtime/katl-generation-activate --root=/ --observe-merge 2>&1 || true; }
refresh() { systemd-confext refresh --always-refresh=yes >/dev/null 2>&1; }
link=/run/confexts/`+generation.GeneratedConfextName+`
source=$(readlink "$link")
echo '== selected'; check
cp -a "$source" /run/vmtest-confext
ln -sfn /run/vmtest-confext "$link"; refresh
echo '== other-source'; check
sed -i 's/^ID=.*/ID=vmtest-other/' /run/vmtest-confext/etc/extension-release.d/extension-release.`+generation.GeneratedConfextName+`
refresh
echo '== skipped'; check
ln -sfn "$source" "$link"; refresh
echo '== restored'; check
`)
	_, rest, _ := strings.Cut(live, "== selected\n")
	selected, rest, _ := strings.Cut(rest, "== other-source\n")
	otherSource, rest, _ := strings.Cut(rest, "== skipped\n")
	skipped, restored, _ := strings.Cut(rest, "== restored\n")
	image := "confext image " + generation.GeneratedConfextName + ": "
	for _, check := range []struct{ output, want string }{
		{selected, "katl-extension-merge-check generation=" + fallbackGeneration},
		{otherSource, image + "activation source is /run/vmtest-confext, want "},
		{skipped, image + "selected but not merged"},
		{restored, "katl-extension-merge-check generation=" + fallbackGeneration},
	} {
		if !strings.Contains(check.output, check.want) {
			t.Fatalf("merge check output lacks %q:\n%s", check.want, live)
		}
	}

	// The decoder's fixtures in internal/generation/testdata are this output.
	for _, class := range []string{"sysext", "confext"} {
		for _, verb := range []string{"status", "list"} {
			t.Logf("captured systemd-%s %s:\n%s", class, verb, shell("capture-"+class+"-"+verb, "systemd-"+class+" "+verb+" --json=short"))
		}
	}

	const stray = "/var/lib/extensions/vmtest-stray.raw"
	strayImage, err := os.ReadFile(buildGuestSysext(t, ctx, guestOSReleaseValue(t, ctx, guest, "SYSEXT_LEVEL"), "vmtest-stray", map[string]string{"usr/share/vmtest-stray": "stray\n"}))
	if err != nil {
		t.Fatal(err)
	}
	const staged = "/var/lib/katl/test-artifacts/vmtest-stray.raw"
	writeGuestFile(t, ctx, guest, staged, strayImage, 0o644)
	shell("plant-stray", "mkdir -p "+filepath.Dir(stray)+" && cp "+staged+" "+stray)
	guest, client = runExtensionBootHealthSmoke(t, ctx, node, guest, client, result, katlctl, endpoint, fallbackGeneration, "vmtest-merge", "29", true,
		map[string]string{"usr/share/vmtest-merge": "selected\n"}, "",
		"sysext image vmtest-stray: merged but not selected (from "+stray+")")
	// The image is still there, so the fallback runs without consumers.
	shell("containerd-refused", "! systemctl start containerd.service")

	shell("remove-stray", "rm "+stray)
	previousBootID := guestBootID(t, ctx, client)
	runKatlctl(t, ctx, result, katlctl, "reboot-after-stray-removal", "node", "reboot", "cp-1", "--timeout", "5m")
	_ = client.Close()
	guest, client = reconnectGuestAfterBoot(t, ctx, node, previousBootID)
	guestCommand(t, ctx, guest, "containerd-after-repair", "systemctl", "start", "containerd.service")
	guestCommand(t, ctx, guest, "merge-check-after-repair", "systemctl", "is-active", "--quiet", generation.MergeCheckUnit)
	return guest, client
}
