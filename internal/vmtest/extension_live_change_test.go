package vmtest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/targetfacts"
)

const (
	daemonExtension    = "vmtest-daemon"
	bystanderExtension = "vmtest-bystander"
	// A development KatlOS version, whose runtime admits v3 bundles.
	developmentVersion = "2027.1.0-dev.0"
)

// daemonExtensionRequest builds a v3 extension whose unit runs a program from
// the extension's own prefix. A broken version's unit fails when it starts.
func daemonExtensionRequest(t *testing.T, ctx context.Context, facts targetfacts.Facts, level, name, version string, broken bool, claims ...extensionfacts.Claim) systemextensionbundle.BuildRequest {
	t.Helper()
	release, err := extensionrecord.V3Sysext(level, "x86-64", systemextensionbundle.ABI).Render()
	if err != nil {
		t.Fatal(err)
	}
	prefix := "/" + extensionrecord.Prefix(name)
	program := prefix + "/bin/" + name
	if broken {
		program = "/usr/bin/false"
	}
	unit := "[Unit]\nDescription=Run a daemon from a private prefix\n"
	for _, claim := range claims {
		if claim.Kind == extensionfacts.ReplacesUnitClaim {
			unit += "Conflicts=" + claim.Name + "\n"
		}
	}
	entries := map[string]prefixEntry{
		"usr/lib/extension-release.d/extension-release." + name: {content: string(release)},
		prefix[1:] + "/bin/" + name:                             {mode: 0o755, content: string(buildGuestProgram(t, ctx, "pause"))},
		prefix[1:] + "/share/version":                           {content: version},
		"usr/lib/systemd/system/" + name + ".service":           {content: unit + "[Service]\nExecStart=" + program + "\n[Install]\nWantedBy=multi-user.target\n"},
	}
	// The daemon extension carries a oneshot that never finishes, as a wait for
	// an unreachable time server does.
	if name == daemonExtension {
		entries["usr/lib/systemd/system/"+name+"-wait.service"] = prefixEntry{content: "[Unit]\nRequires=" + name + ".service\nAfter=" + name + ".service\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/usr/bin/sleep infinity\n[Install]\nWantedBy=multi-user.target\n"}
	}
	sysext, _ := prefixImages(t, ctx, entries)
	request := systemextensionbundle.BuildRequest{
		Name: name, ArtifactVersion: version, PayloadVersion: version, Architecture: "x86_64",
		SupportedRuntimeInterfaces: []string{level}, CreatedAt: time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC),
		Payloads: []systemextensionbundle.Input{{Path: sysext, Role: systemextensionbundle.SysextRole, FileName: name + ".raw"}},
	}
	inspectV3Extension(t, request, facts, []extensionfacts.Requirement{provided("core"), provided("systemd.units")}, claims...)
	request.Requires = []extensionfacts.Requirement{
		{Kind: "abi", Comparison: "equals", Operand: []byte(`"` + systemextensionbundle.ABI + `"`)},
		provided("core"), provided("systemd.units"),
	}
	request.Claims = claims
	return request
}

// runExtensionLiveChange installs, updates, fails to update and removes a
// daemon extension on a running node, which must not reboot or touch any
// process the change does not own. registry ends with the daemon's versions 1, 2
// and the broken 3, then the bystander. configuration selects no extension.
func runExtensionLiveChange(t *testing.T, ctx context.Context, guest *GuestControl, client *AgentClient, result Result, katlctl katlctlRunner, endpoint, configuration string, registry *guestExtensionRegistry) {
	t.Helper()
	recordAsDevelopment(t, ctx, guest, currentGenerationFromGuest(t, ctx, guest))
	bootID := guestBootID(t, ctx, client)
	// The node has rebooted since the registry was served to it, and a later
	// registry has replaced its CA.
	refs := registry.refs[len(registry.refs)-4:]
	writeGuestFile(t, ctx, guest, extensionRegistryCAPath, []byte(readFile(t, filepath.Join(registry.caDir, "extension-registry-ca.pem"))), 0o644)
	trustGuestExtensionRegistry(t, ctx, guest)
	// The restarted agent is active before it accepts management connections.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		if _, err := runKatlctlOutcome(t, ctx, result, katlctl, "live-agent-ready", "node", "status", "cp-1"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("management agent did not return after trusting the registry: %v", err)
		}
	}
	// A node without Kubernetes does not start the container runtime.
	guestCommand(t, ctx, guest, "live-start-containerd", "systemctl", "start", "containerd.service")
	containerd := mainPID(t, ctx, guest, "containerd.service")

	// A standalone kubelet watches the static-pod directory as a bootstrapped
	// node's does. A live extension change must leave its process and the
	// startup evidence that cluster apply restarts it by.
	install := func(target, content string) {
		t.Helper()
		staged := "/var/lib/katl/test-artifacts/" + filepath.Base(target)
		writeGuestFile(t, ctx, guest, staged, []byte(content), 0o600)
		guestRun(t, ctx, guest, "live-install-"+filepath.Base(target), "/usr/bin/install", "-D", "-m", "0600", staged, target)
	}
	// runStaticPod proves that kubelet's watcher sees a new manifest.
	runStaticPod := func(name string) {
		t.Helper()
		install("/etc/kubernetes/manifests/"+name+".yaml", fmt.Sprintf(watchedStaticPod, name))
		for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(2 * time.Second) {
			if strings.TrimSpace(guestRun(t, ctx, guest, name+"-pod", "/usr/bin/bash", "-c", "compgen -G '/var/log/pods/default_"+name+"-*' || true")) != "" {
				return
			} else if time.Now().After(deadline) {
				t.Fatalf("kubelet did not start the static pod %s", name)
			}
		}
	}
	install("/var/lib/kubelet/config.yaml", standaloneKubeletConfig)
	install("/run/systemd/system/kubelet.service.d/90-vmtest-standalone.conf", "[Service]\nEnvironment=KUBELET_KUBECONFIG_ARGS=\n")
	guestCommand(t, ctx, guest, "live-kubelet-reload", "systemctl", "daemon-reload")
	guestCommand(t, ctx, guest, "live-kubelet-start", "systemctl", "start", "kubelet.service")
	runStaticPod("vmtest-before")
	kubelet := mainPID(t, ctx, guest, "kubelet.service")
	kubeletCurrent := func(stage string) {
		t.Helper()
		if pid := mainPID(t, ctx, guest, "kubelet.service"); pid != kubelet {
			t.Errorf("%s restarted kubelet: process %s, want %s", stage, pid, kubelet)
		}
		var startup struct {
			ConfextTarget string `json:"confextTarget"`
		}
		if err := json.Unmarshal([]byte(guestRun(t, ctx, guest, stage+"-kubelet-startup", "/usr/bin/cat", "/run/katl/kubelet-startup.json")), &startup); err != nil {
			t.Fatal(err)
		}
		if active := strings.TrimSpace(guestRun(t, ctx, guest, stage+"-confext", "/usr/bin/readlink", "/run/confexts/"+generation.GeneratedConfextName)); startup.ConfextTarget != active {
			t.Errorf("%s leaves kubelet due a restart: it started with %s, active is %s", stage, startup.ConfextTarget, active)
		}
	}

	// Each apply is a new desired state, which needs a version of its own.
	version := 101
	apply := func(name string, wantFailure bool, daemon, bystander string) {
		t.Helper()
		selections := "  systemExtensionSelections: []\n"
		if daemon != "" {
			selections = "  systemExtensionSelections:\n"
			for _, selection := range [][2]string{{daemon, daemonExtension}, {bystander, bystanderExtension}} {
				selections += "    - bundle: " + selection[0] + "\n      units:\n        - name: " + selection[1] + ".service\n          enable: true\n"
				if selection[1] == daemonExtension {
					selections += "        - name: " + selection[1] + "-wait.service\n          enable: true\n"
				}
			}
		}
		version++
		file := filepath.Join(t.TempDir(), name+".yaml")
		if err := os.WriteFile(file, []byte(strings.Replace(configuration, `desiredVersion: "101"`, fmt.Sprintf(`desiredVersion: "%d"`, version), 1)+selections), 0o600); err != nil {
			t.Fatal(err)
		}
		submitKatlctlConfigApply(t, ctx, result, katlctl, endpoint, name, "", "2026.11.22-"+name, file, wantFailure)
		if after := guestBootID(t, ctx, client); after != bootID {
			t.Fatalf("%s rebooted the node", name)
		}
	}
	// running returns the daemon's process and the image mount it runs from.
	running := func(stage string) (string, string) {
		t.Helper()
		pid := mainPID(t, ctx, guest, daemonExtension+".service")
		program := strings.TrimSpace(guestRun(t, ctx, guest, stage+"-exe", "/usr/bin/readlink", "/proc/"+pid+"/exe"))
		mount, _, found := strings.Cut(program, "/opt/katl/"+daemonExtension+"/")
		if !found || !strings.HasPrefix(mount, "/run/katl/extensions/"+daemonExtension+"/") {
			t.Fatalf("%s: daemon runs %q, want a program of its mounted image", stage, program)
		}
		return pid, mount
	}
	mounts := func(stage string) string {
		t.Helper()
		return guestRun(t, ctx, guest, stage+"-mounts", "/usr/bin/cat", "/proc/self/mountinfo")
	}

	guestCommand(t, ctx, guest, "live-timesyncd-before", "systemctl", "is-active", replacedUnit)
	apply("live-install", false, refs[0], refs[3])
	assertReplaced(t, ctx, guest, true)
	firstPID, firstMount := running("live-install")
	bystander := mainPID(t, ctx, guest, bystanderExtension+".service")
	untouched := func(stage string) {
		t.Helper()
		if pid := mainPID(t, ctx, guest, bystanderExtension+".service"); pid != bystander {
			t.Errorf("%s restarted the second extension: process %s, want %s", stage, pid, bystander)
		}
		if pid := mainPID(t, ctx, guest, "containerd.service"); pid != containerd {
			t.Errorf("%s restarted containerd: process %s, want %s", stage, pid, containerd)
		}
	}

	kubeletCurrent("live-install")

	apply("live-update", false, refs[1], refs[3])
	kubeletCurrent("live-update")
	secondPID, secondMount := running("live-update")
	if secondPID == firstPID || secondMount == firstMount {
		t.Errorf("after the update the daemon is process %s from %s, want a new one from another image", secondPID, secondMount)
	}
	if strings.Contains(mounts("live-update"), " "+firstMount+" ") {
		t.Errorf("the replaced image is still mounted at %s", firstMount)
	}
	untouched("live-update")
	if state := strings.TrimSpace(guestRun(t, ctx, guest, "live-update-waiter", "/usr/bin/systemctl", "show", "--property=ActiveState", "--value", daemonExtension+"-wait.service")); state != "activating" {
		t.Errorf("the waiting oneshot is %q after the update, want activating", state)
	}

	current := statusGeneration(t, ctx, result, katlctl, "live-update-current")
	apply("live-broken", true, refs[2], refs[3])
	if _, mount := running("live-broken"); mount != secondMount {
		t.Errorf("after the failed update the daemon runs from %s, want %s", mount, secondMount)
	}
	if after := statusGeneration(t, ctx, result, katlctl, "live-broken-current"); after != current {
		t.Errorf("the failed update left generation %s, want %s", after, current)
	}
	untouched("live-broken")
	kubeletCurrent("live-broken")

	apply("live-removal", false, "", "")
	kubeletCurrent("live-removal")
	// The watcher that kubelet set up before the changes still sees the
	// directory behind the remounted /etc.
	runStaticPod("vmtest-after")
	kubeletCurrent("live-watched-pod")
	assertReplaced(t, ctx, guest, false)
	for _, name := range []string{daemonExtension, bystanderExtension} {
		assertGuestMissing(t, ctx, guest, "/run/systemd/system/"+name+".service")
		assertGuestMissing(t, ctx, guest, "/run/systemd/system/"+name+"-wait.service")
		assertGuestMissing(t, ctx, guest, "/run/katl/prefixes/"+name)
	}
	if pid := mainPID(t, ctx, guest, "containerd.service"); pid != containerd {
		t.Errorf("the removal restarted containerd: process %s, want %s", pid, containerd)
	}
}

// fileCheckFrequency outlasts the test, so that only the watcher can find a
// new manifest.
const standaloneKubeletConfig = `apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
cgroupDriver: systemd
containerRuntimeEndpoint: unix:///run/containerd/containerd.sock
staticPodPath: /etc/kubernetes/manifests
fileCheckFrequency: 1h
authentication:
  anonymous:
    enabled: true
  webhook:
    enabled: false
authorization:
  mode: AlwaysAllow
`

const watchedStaticPod = `apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: default
spec:
  hostNetwork: true
  containers:
    - name: pause
      image: registry.k8s.io/pause:3.10
`

func mainPID(t *testing.T, ctx context.Context, guest *GuestControl, unit string) string {
	t.Helper()
	pid := strings.TrimSpace(guestCommandOutput(t, ctx, guest, "main-pid-"+unit, "systemctl", "show", "--property=MainPID", "--value", unit))
	if pid == "" || pid == "0" {
		t.Fatalf("%s has no running process", unit)
	}
	return pid
}

// recordAsDevelopment records generation id as running a development release,
// so that the node admits v3 bundles, which no released version does yet.
func recordAsDevelopment(t *testing.T, ctx context.Context, guest *GuestControl, id string) {
	t.Helper()
	directory := "/var/lib/katl/generations/" + id
	local, rewritten := t.TempDir(), t.TempDir()
	localDir, err := generation.GenerationDir(local, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(localDir, 0o700); err != nil {
		t.Fatal(err)
	}
	names := strings.Fields(guestCommandOutput(t, ctx, guest, "generation-records", "find", directory, "-maxdepth", "1", "-type", "f", "-name", "*.json"))
	for _, name := range names {
		record, err := guest.ReadFile(ctx, GuestFileRequest{Path: name, MaxBytes: 6 << 20, StoreContent: true})
		if err != nil || record.Truncated {
			t.Fatalf("read %s: truncated %t: %v", name, record.Truncated, err)
		}
		if err := os.WriteFile(filepath.Join(localDir, path.Base(name)), []byte(readFile(t, record.Artifact)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spec, status, err := generation.ReadGeneration(local, id)
	if err != nil {
		t.Fatal(err)
	}
	var records generation.ExtensionRecords
	if read, err := generation.ReadExtensionRecords(local, id); err == nil {
		records = *read
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	spec.RuntimeVersion, spec.Root.RuntimeVersion = developmentVersion, developmentVersion
	if spec.ExtensionRelease != nil {
		spec.ExtensionRelease.Target.Version = developmentVersion
	}
	fresh, err := generation.NewGenerationStatus(spec, status.CommitState, status.BootState, status.HealthState, status.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	status.SpecDigest = fresh.SpecDigest
	generation.SetWriterVersion(developmentVersion)
	if err := generation.WriteGeneration(rewritten, spec, status, records); err != nil {
		t.Fatal(err)
	}
	rewrittenDir, err := generation.GenerationDir(rewritten, id)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(rewrittenDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		writeGuestFile(t, ctx, guest, directory+"/"+entry.Name(), []byte(readFile(t, filepath.Join(rewrittenDir, entry.Name()))), 0o644)
	}
}

func statusGeneration(t *testing.T, ctx context.Context, result Result, katlctl katlctlRunner, name string) string {
	t.Helper()
	var status struct {
		Generation string `json:"generation"`
	}
	if err := json.Unmarshal(runKatlctl(t, ctx, result, katlctl, name, "node", "status", "cp-1", "--output", "json"), &status); err != nil {
		t.Fatal(err)
	}
	return status.Generation
}
