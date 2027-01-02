package vmtest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionimage/extensionimagetest"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/targetfacts"
	"github.com/katl-dev/katl/internal/workstationtest"
	"github.com/pelletier/go-toml/v2"
)

const (
	prefixExtension = "vmtest-prefix"
	secondExtension = "vmtest-second"
	kernelExtension = "vmtest-kernel"
	prefixHandler   = "vmtest"
	prefixShim      = "containerd-shim-vmtest-v1"
	// The kernel extension replaces this module of the base with a copy.
	replacedModule = "dummy"
	// replacedUnit is the base service that the first prefix extension
	// replaces.
	replacedUnit = "systemd-timesyncd.service"
)

// runExtensionPrefixSmoke activates two extensions built to the private prefix
// layout and one kernel extension. The first two are mounted: the node finds
// their commands by name, starts their units and runs a pod under the first
// one's runtime handler, whose containers outlive a restart of containerd. Only
// the kernel extension is merged. The first extension replaces a base service,
// which stays off while it is selected and runs again in a generation without
// it.
func runExtensionPrefixSmoke(t *testing.T, ctx context.Context, node *RunningInstalledRuntimeNode, guest *GuestControl, client *AgentClient, result Result, katlctl katlctlRunner, endpoint string) (*GuestControl, *AgentClient) {
	t.Helper()
	fallback := currentGenerationFromGuest(t, ctx, guest)
	facts := guestTargetFacts(t, ctx, guest)
	level := guestOSReleaseValue(t, ctx, guest, "SYSEXT_LEVEL")
	kernel, module := kernelExtensionRequest(t, ctx, guest, fallback)
	replacement := extensionfacts.Claim{Kind: extensionfacts.ReplacesUnitClaim, Name: replacedUnit}
	// A node of a released version does not admit a bundle that declares its
	// requirements until a release advertises the ABI, so the images of the prefix extensions reach
	// it in bundles that declare none. Such a bundle does not hold v3 images,
	// so the node gets the inspected entries packed as squashfs.
	registry := serveGuestExtensionRegistry(t, ctx, guest,
		prefixExtensionRequest(t, ctx, facts, level), secondExtensionRequest(t, ctx, facts, level), kernel,
		daemonExtensionRequest(t, ctx, facts, level, daemonExtension, "v1", false, replacement),
		daemonExtensionRequest(t, ctx, facts, level, daemonExtension, "v2", false, replacement),
		daemonExtensionRequest(t, ctx, facts, level, daemonExtension, "v3", true, replacement),
		daemonExtensionRequest(t, ctx, facts, level, bystanderExtension, "v1", false))
	refs := registry.refs
	// The restarted agent is active before it accepts management connections.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		if _, err := runKatlctlOutcome(t, ctx, result, katlctl, prefixExtension+"-agent-ready", "node", "status", "cp-1"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("management agent did not return after trusting the registry: %v", err)
		}
	}
	// The earlier stages leave the base service that the extension replaces
	// masked by the configuration, which would hide the replacement.
	configuration := readFile(t, filepath.Join(repoRoot(t), "internal/vmtest/testdata/config-apply/next-boot-networkd.yaml"))
	const masked = "        - " + replacedUnit + "\n"
	if !strings.Contains(configuration, masked) {
		t.Fatalf("the node configuration does not mask %s:\n%s", replacedUnit, configuration)
	}
	configuration = strings.Replace(configuration, masked, "", 1)
	configuration = strings.Replace(configuration, `desiredVersion: "22"`, `desiredVersion: "100"`, 1)
	change := configuration + `  systemExtensionSelections:
    - bundle: ` + refs[0] + `
      units:
        - name: ` + prefixExtension + `.service
          enable: true
          requiredForBootHealth: true
    - bundle: ` + refs[1] + `
      units:
        - name: ` + secondExtension + `.service
          enable: true
          requiredForBootHealth: true
    - bundle: ` + refs[2] + `
`
	file := filepath.Join(t.TempDir(), prefixExtension+".yaml")
	if err := os.WriteFile(file, []byte(change), 0o600); err != nil {
		t.Fatal(err)
	}
	candidate := "2026.11.22-" + prefixExtension
	submitKatlctlConfigApply(t, ctx, result, katlctl, endpoint, "config-apply-"+prefixExtension, "next-boot", candidate, file, false)
	if selection := bootSelectionFromGuest(t, ctx, guest); selection.TrialGenerationID != candidate || selection.PreviousKnownGoodGenerationID != fallback {
		t.Fatalf("%s selection = %#v", prefixExtension, selection)
	}
	restoreRecord := recordAsMounted(t, ctx, guest, candidate)
	previousBootID := guestBootID(t, ctx, client)
	runKatlctl(t, ctx, result, katlctl, "host-reboot-"+prefixExtension, "node", "reboot", "cp-1", "--timeout", "10m")
	_ = client.Close()
	guest, client = reconnectGuestAfterGeneration(t, ctx, node, previousBootID, candidate)

	for _, extension := range []string{prefixExtension, secondExtension} {
		guestCommand(t, ctx, guest, extension+"-unit", "systemctl", "is-active", extension+".service")
		for name, argv := range map[string][]string{
			extension + "-command-login":   {"/usr/bin/bash", "--login", "-c", extension},
			extension + "-command-service": {extension},
		} {
			if got := strings.TrimSpace(guestRun(t, ctx, guest, name, argv...)); got != "ran from /opt/katl/"+extension+"/bin" {
				t.Errorf("%s = %q, want the program under the prefix", name, got)
			}
		}
		assertExtensionMounted(t, ctx, guest, extension)
	}
	assertKernelExtensionMerged(t, ctx, guest, module)
	assertStatusActive(t, ctx, result, katlctl, endpoint)
	assertBootCheck(t, ctx, guest, prefixExtension)
	assertReplaced(t, ctx, guest, true)

	assertPodOutlivesContainerdRestart(t, ctx, guest)

	removal := strings.Replace(configuration, `desiredVersion: "100"`, `desiredVersion: "101"`, 1) + "  systemExtensionSelections: []\n"
	if err := os.WriteFile(file, []byte(removal), 0o600); err != nil {
		t.Fatal(err)
	}
	without := candidate + "-removed"
	submitKatlctlConfigApply(t, ctx, result, katlctl, endpoint, "config-apply-"+prefixExtension+"-removal", "next-boot", without, file, false)
	reboot := func(name, generationID string) {
		t.Helper()
		previousBootID := guestBootID(t, ctx, client)
		runKatlctl(t, ctx, result, katlctl, name, "node", "reboot", "cp-1", "--timeout", "10m")
		_ = client.Close()
		guest, client = reconnectGuestAfterGeneration(t, ctx, node, previousBootID, generationID)
		waitGenerationPromotion(t, ctx, guest, generationID)
	}
	reboot("host-reboot-"+prefixExtension+"-removal", without)
	assertReplaced(t, ctx, guest, false)

	// Going back to the generation with the extension replaces the service
	// again.
	runKatlctl(t, ctx, result, katlctl, prefixExtension+"-rollback-select", "node", "generations", "select", candidate, "cp-1")
	reboot("host-reboot-"+prefixExtension+"-rollback", candidate)
	assertReplaced(t, ctx, guest, true)
	// The node selected a legacy bundle, and the next plan admits it as one.
	restoreRecord(guest)
	assertPlanShowsPathConflict(t, ctx, guest, result, katlctl)

	runKatlctl(t, ctx, result, katlctl, prefixExtension+"-live-select", "node", "generations", "select", without, "cp-1")
	reboot("host-reboot-"+prefixExtension+"-live", without)
	runExtensionLiveChange(t, ctx, guest, client, result, katlctl, endpoint, strings.Replace(configuration, `desiredVersion: "100"`, `desiredVersion: "101"`, 1), registry, func(generationID string) (*GuestControl, *AgentClient) {
		reboot("host-reboot-"+generationID, generationID)
		return guest, client
	})
	return guest, client
}

// assertBootCheck requires the boot check to have passed over the mounted
// extensions, and to name extension while one of its commands is not linked.
func assertBootCheck(t *testing.T, ctx context.Context, guest *GuestControl, extension string) {
	t.Helper()
	guestCommand(t, ctx, guest, "boot-check-unit", "systemctl", "is-active", "--quiet", generation.MergeCheckUnit)
	script := `link=/run/katl/bin/` + extension + `
target=$(readlink "$link")
rm "$link"
/usr/lib/katl/runtime/katl-generation-activate --root=/ --observe-merge 2>&1 || true
ln -s "$target" "$link"
/usr/lib/katl/runtime/katl-generation-activate --root=/ --observe-merge 2>&1`
	output := guestCommandOutput(t, ctx, guest, "boot-check-negative", "systemd-run", "--quiet", "--wait", "--collect", "--pipe", "/usr/bin/sh", "-ec", script)
	if want := "extension " + extension + ": /run/katl/bin/" + extension + " does not link to"; !strings.Contains(output, want) {
		t.Errorf("boot check without the command link = %q, want %q", output, want)
	}
}

// assertReplaced requires the replaced base service to be masked and stopped,
// or to run again, and the units of the generation to have been activated
// either way.
func assertReplaced(t *testing.T, ctx context.Context, guest *GuestControl, replaced bool) {
	t.Helper()
	want := "LoadState=loaded\nActiveState=active"
	if replaced {
		want = "LoadState=masked\nActiveState=inactive"
	}
	name := "replaced-unit-" + strconv.FormatBool(replaced)
	for _, unit := range []string{"katl-system-extensions-activate.service", "katl-configured-units.target"} {
		guestCommand(t, ctx, guest, name+"-"+unit, "systemctl", "is-active", unit)
	}
	state := guestCommandOutput(t, ctx, guest, name, "systemctl", "show", "--property=LoadState", "--property=ActiveState", replacedUnit)
	if got := strings.TrimSpace(state); got != want {
		t.Errorf("%s = %q, want %q", replacedUnit, got, want)
	}
	if !replaced {
		assertGuestMissing(t, ctx, guest, "/run/systemd/system/"+replacedUnit)
		return
	}
	// The mask under /run is Katl's; the configuration masks under /etc.
	if got := strings.TrimSpace(guestRun(t, ctx, guest, name+"-mask", "/usr/bin/readlink", "/run/systemd/system/"+replacedUnit)); got != "/dev/null" {
		t.Errorf("mask of %s leads to %q, want /dev/null", replacedUnit, got)
	}
}

// assertPlanShowsPathConflict plans a second selection, beside the extension
// that is already active, whose bundle provides a program the base links into the
// Kubernetes payload. A legacy bundle is admitted with the conflict shown, and
// planning stages nothing.
func assertPlanShowsPathConflict(t *testing.T, ctx context.Context, guest *GuestControl, result Result, katlctl katlctlRunner) {
	t.Helper()
	const name = "vmtest-conflict"
	current := currentGenerationFromGuest(t, ctx, guest)
	// The node inventories a legacy image only as a disk image, so the payload is
	// one shaped like Katl's own, which holds usr/bin/kubelet.
	request := guestSysextRequest(t, ctx, guest, name, "v1", map[string]string{})
	if err := os.WriteFile(request.Payloads[0].Path, extensionimagetest.KatlSysext(t, name), 0o644); err != nil {
		t.Fatal(err)
	}
	ref := serveGuestExtensionBundle(t, ctx, guest, request)
	// The restarted agent is active before it accepts management connections.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		if _, err := runKatlctlOutcome(t, ctx, result, katlctl, name+"-agent-ready", "node", "status", "cp-1"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("management agent did not return after trusting the registry: %v", err)
		}
	}
	file := filepath.Join(t.TempDir(), name+".yaml")
	change := `apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "102"
apply:
  mode: next-boot
spec:
  systemExtensionSelections:
    - bundle: ` + ref + "\n"
	if err := os.WriteFile(file, []byte(change), 0o600); err != nil {
		t.Fatal(err)
	}

	args := append([]string{"node", "apply", "--node", "cp-1"}, configApplyConfigArgs(file)...)
	output := string(runKatlctl(t, ctx, result, katlctl, name+"-plan", append(args, "--plan")...))

	for _, want := range []string{name, `"/usr/bin/kubelet"`, "the KatlOS base"} {
		if !strings.Contains(output, want) {
			t.Errorf("plan does not name %q:\n%s", want, output)
		}
	}
	if got := currentGenerationFromGuest(t, ctx, guest); got != current {
		t.Errorf("current generation after plan = %s, want %s", got, current)
	}
}

// assertStatusActive requires status, which names an extension by its
// repository, to report each selected extension active.
func assertStatusActive(t *testing.T, ctx context.Context, result Result, katlctl katlctlRunner, endpoint string) {
	t.Helper()
	var report struct {
		Extensions []struct {
			Name            string `json:"name"`
			ActivationState string `json:"activation_state"`
		} `json:"extensions"`
	}
	output := runKatlctl(t, ctx, result, katlctl, prefixExtension+"-status", "system-extension", "status", "--endpoint", endpoint, "--output", "json")
	if err := json.Unmarshal(output, &report); err != nil {
		t.Fatalf("decode extension status: %v: %s", err, output)
	}
	active := map[string]string{}
	for _, extension := range report.Extensions {
		active[path.Base(extension.Name)] = extension.ActivationState
	}
	for _, name := range []string{prefixExtension, secondExtension, kernelExtension} {
		if active[name] != "active" {
			t.Errorf("extension status does not report %s active: %s", name, output)
		}
	}
}

// recordAsMounted records the generation's legacy bundles, the two prefix
// extensions, as v3 bundles, and the first with its replacement claim, until
// restore puts back what the node recorded, through the guest of the boot that
// calls it. A node does not admit one yet, and the artifact kind and claims are
// all that activation reads from the record.
func recordAsMounted(t *testing.T, ctx context.Context, guest *GuestControl, generationID string) (restore func(*GuestControl)) {
	t.Helper()
	file := "/var/lib/katl/generations/" + generationID + "/extensions.json"
	record, err := guest.ReadFile(ctx, GuestFileRequest{Path: file, MaxBytes: 6 << 20, StoreContent: true})
	if err != nil || record.Truncated {
		t.Fatalf("read extension records: truncated %t: %v", record.Truncated, err)
	}
	data := readFile(t, record.Artifact)
	const legacy = `"artifactKind":"` + systemextensionbundle.ArtifactKind + `"`
	const abi = `"artifactKind":"` + systemextensionbundle.ABIArtifactKind + `"`
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(data)); err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(compact.String(), legacy); count != 2 {
		t.Fatalf("extension records name %d legacy bundles, want the two prefix extensions: %s", count, data)
	}
	// An entry names its repository ahead of its record.
	others, replacing, found := strings.Cut(compact.String(), "/"+prefixExtension+`"`)
	if !found || !strings.Contains(replacing, legacy) {
		t.Fatalf("extension records do not record %s: %s", prefixExtension, data)
	}
	replacing = strings.Replace(replacing, legacy, abi+`,"claims":[{"kind":"`+extensionfacts.ReplacesUnitClaim+`","name":"`+replacedUnit+`"}]`, 1)
	mounted := strings.ReplaceAll(others+"/"+prefixExtension+`"`+replacing, legacy, abi)
	writeGuestFile(t, ctx, guest, file, []byte(mounted), 0o644)
	return func(guest *GuestControl) { writeGuestFile(t, ctx, guest, file, []byte(data), 0o644) }
}

// kernelExtensionRequest builds a kernel extension that replaces a module of
// the base with a copy of itself, and returns the image path of the copy.
func kernelExtensionRequest(t *testing.T, ctx context.Context, guest *GuestControl, generationID string) (systemextensionbundle.BuildRequest, string) {
	t.Helper()
	spec, _ := generationRecordsFromGuest(t, ctx, guest, generationID)
	if spec.ExtensionRelease == nil {
		t.Fatalf("generation %s records no kernel identity for a kernel extension", generationID)
	}
	target := spec.ExtensionRelease.Target.Kernel
	source := strings.TrimSpace(guestCommandOutput(t, ctx, guest, "base-module-path", "modinfo", "-n", replacedModule))
	data, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(guestRun(t, ctx, guest, "base-module", "/usr/bin/base64", source)), ""))
	if err != nil {
		t.Fatal(err)
	}
	module := "usr/lib/modules/" + target.Release + "/extra/" + path.Base(source)
	request := guestSysextRequest(t, ctx, guest, kernelExtension, "v1", map[string]string{module: string(data)})
	sum := sha256.Sum256(data)
	request.Kernel = &kernelmodule.Contract{Target: target, Modules: []kernelmodule.Module{{
		Name: replacedModule, Path: module, SHA256: hex.EncodeToString(sum[:]), Replaces: replacedModule,
	}}}
	return request, "/" + module
}

// assertKernelExtensionMerged requires the kernel extension to be merged, so
// that the kernel loads its module from it, and not mounted.
func assertKernelExtensionMerged(t *testing.T, ctx context.Context, guest *GuestControl, module string) {
	t.Helper()
	guestCommand(t, ctx, guest, "kernel-extension-merged", "test", "-e", "/run/extensions/"+kernelExtension+".raw")
	if got := strings.TrimSpace(guestCommandOutput(t, ctx, guest, "kernel-extension-module", "modinfo", "-n", replacedModule)); !strings.HasSuffix(got, strings.TrimPrefix(module, "/usr")) {
		t.Errorf("module %s resolves to %q, want %q of the merged extension", replacedModule, got, module)
	}
	guestCommand(t, ctx, guest, "kernel-extension-modprobe", "modprobe", replacedModule)
	if mounts := guestRun(t, ctx, guest, "kernel-extension-mounts", "/usr/bin/cat", "/proc/self/mountinfo"); strings.Contains(mounts, "/run/katl/extensions/"+kernelExtension+"/") {
		t.Errorf("the kernel extension is mounted:\n%s", mounts)
	}
}

// assertExtensionMounted requires the extension's sysext to be mounted at its
// prefix with the mount flags of mounted activation, and nothing of it merged.
func assertExtensionMounted(t *testing.T, ctx context.Context, guest *GuestControl, extension string) {
	t.Helper()
	mounts := guestRun(t, ctx, guest, extension+"-mounts", "/usr/bin/cat", "/proc/self/mountinfo")
	var target string
	for _, line := range strings.Split(mounts, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 5 && strings.HasPrefix(fields[4], "/run/katl/extensions/"+extension+"/") {
			target = fields[4]
			for _, flag := range []string{"ro", "nodev", "nosuid"} {
				if !slices.Contains(strings.Split(fields[5], ","), flag) {
					t.Errorf("mount %s has options %s, want %s", target, fields[5], flag)
				}
			}
		}
	}
	if target == "" {
		t.Fatalf("the extension is not mounted:\n%s", mounts)
	}
	link := strings.TrimSpace(guestRun(t, ctx, guest, extension+"-link", "/usr/bin/readlink", "/opt/katl/"+extension))
	if want := target + "/opt/katl/" + extension; link != want {
		t.Errorf("prefix link = %q, want %q", link, want)
	}
	command := strings.TrimSpace(guestRun(t, ctx, guest, extension+"-command-path", "/usr/bin/bash", "--login", "-c", "command -v "+extension))
	if want := "/usr/local/bin/" + extension; command != want {
		t.Errorf("command path = %q, want %q", command, want)
	}
	for _, merged := range []string{"/run/extensions/" + extension + ".raw", "/usr/bin/" + extension} {
		assertGuestMissing(t, ctx, guest, merged)
	}
}

// assertPodOutlivesContainerdRestart runs a pod with two containers under the
// extension's handler. The runtime serves both from one shim, so containerd
// finds the shim of the second one by name when it restarts.
func assertPodOutlivesContainerdRestart(t *testing.T, ctx context.Context, guest *GuestControl) {
	t.Helper()
	const directory = "/var/lib/katl/test-artifacts/prefix-pod/"
	// A node without Kubernetes does not start the container runtime.
	guestCommand(t, ctx, guest, "prefix-start-containerd", "systemctl", "start", "containerd.service")
	image := importSandboxImage(t, ctx, guest, directory)

	client := directory + "cripod"
	writeGuestFile(t, ctx, guest, client, buildGuestProgram(t, ctx, "cripod"), 0o755)
	cripod := func(name string, into any, args ...string) {
		t.Helper()
		output := guestRun(t, ctx, guest, name, append([]string{client}, args...)...)
		if into == nil {
			return
		}
		if err := json.Unmarshal([]byte(output), into); err != nil {
			t.Fatalf("%s: %v: %s", name, err, output)
		}
	}
	var pod struct {
		Pod        string            `json:"pod"`
		Containers map[string]string `json:"containers"`
	}
	cripod("prefix-run-pod", &pod, "run", prefixHandler, image)
	type container struct {
		State string `json:"state"`
		PID   int    `json:"pid"`
	}
	status := func(stage, name string) (current container) {
		t.Helper()
		cripod("prefix-status-"+stage+"-"+name, &current, "status", pod.Containers[name])
		return current
	}
	started := map[string]container{}
	for name := range pod.Containers {
		current := status("before", name)
		if current.State != "CONTAINER_RUNNING" || current.PID == 0 {
			t.Fatalf("%s container = %+v, want it running", name, current)
		}
		started[name] = current
	}

	guestCommand(t, ctx, guest, "prefix-restart-containerd", "systemctl", "restart", "containerd.service")

	for name, before := range started {
		if current := status("after", name); current != before {
			t.Errorf("%s container after the restart = %+v, want %+v still running", name, current, before)
		}
		guestCommand(t, ctx, guest, "prefix-process-"+name, "test", "-d", "/proc/"+strconv.Itoa(before.PID))
	}
	cripod("prefix-remove-pod", nil, "remove", pod.Pod)
}

// importSandboxImage builds an image that runs until it is stopped and imports
// it under the name of containerd's sandbox image, which the node would
// otherwise pull for the pod. It returns that name.
func importSandboxImage(t *testing.T, ctx context.Context, guest *GuestControl, directory string) string {
	t.Helper()
	var config struct {
		Plugins map[string]struct {
			PinnedImages struct {
				Sandbox string `toml:"sandbox"`
			} `toml:"pinned_images"`
		} `toml:"plugins"`
	}
	if err := toml.Unmarshal([]byte(guestRun(t, ctx, guest, "prefix-containerd-config", "/usr/bin/containerd", "config", "dump")), &config); err != nil {
		t.Fatal(err)
	}
	image := config.Plugins["io.containerd.cri.v1.images"].PinnedImages.Sandbox
	if image == "" {
		t.Fatalf("containerd names no sandbox image: %+v", config)
	}

	binary := filepath.Join(t.TempDir(), "pause")
	if err := os.WriteFile(binary, buildGuestProgram(t, ctx, "pause"), 0o755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "pause.tar")
	if err := WriteDockerArchive(archive, image, binary, "/pause"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	writeGuestFile(t, ctx, guest, directory+"pause.tar", data, 0o644)
	guestCommand(t, ctx, guest, "prefix-import-pause", "/usr/bin/ctr", "-n", "k8s.io", "images", "import", directory+"pause.tar")
	return image
}

// buildGuestProgram returns the testdata program name, built to run on a node.
func buildGuestProgram(t *testing.T, ctx context.Context, name string) []byte {
	t.Helper()
	binary := filepath.Join(t.TempDir(), name)
	build := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-trimpath", "-ldflags", "-s -w", "-o", binary, "./internal/vmtest/testdata/"+name)
	build.Dir = repoRoot(t)
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build %s program: %v: %s", name, err, output)
	}
	return []byte(readFile(t, binary))
}

// guestRun returns the output of argv run as a transient service, which
// reaches programs and files that the test agent does not serve itself.
func guestRun(t *testing.T, ctx context.Context, guest *GuestControl, name string, argv ...string) string {
	t.Helper()
	return guestCommandOutput(t, ctx, guest, name, append([]string{"/usr/bin/systemd-run", "--quiet", "--wait", "--pipe", "--collect"}, argv...)...)
}

func guestTargetFacts(t *testing.T, ctx context.Context, guest *GuestControl) targetfacts.Facts {
	t.Helper()
	// The base path inventory makes the record larger than a default read.
	record, err := guest.ReadFile(ctx, GuestFileRequest{Path: "/" + targetfacts.RecordPath, MaxBytes: 6 << 20, StoreContent: true})
	if err != nil || record.Truncated {
		t.Fatalf("read target facts: truncated %t: %v", record.Truncated, err)
	}
	facts, err := targetfacts.Decode([]byte(readFile(t, record.Artifact)))
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

// prefixExtensionRequest builds an extension that keeps everything under its
// private prefix, requires that inspection accepts its v3 images for the
// target, and returns the bundle that delivers the same entries to a node.
func prefixExtensionRequest(t *testing.T, ctx context.Context, facts targetfacts.Facts, level string) systemextensionbundle.BuildRequest {
	t.Helper()
	render := func(record extensionrecord.Record) string {
		t.Helper()
		data, err := record.Render()
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	prefix := "/" + extensionrecord.Prefix(prefixExtension)
	version := strconv.Itoa(facts.Interfaces.ContainerdConfig)

	sysext, deliveredSysext := prefixImages(t, ctx, map[string]prefixEntry{
		"usr/lib/extension-release.d/extension-release." + prefixExtension: {content: render(extensionrecord.V3Sysext(level, "x86-64", systemextensionbundle.ABI))},
		// The runc shim of the base serves the handler, and finds the
		// runtime it drives under the name runc.
		prefix[1:] + "/bin/" + prefixShim:      {mode: 0o755, content: "#!/bin/sh\nPATH=" + prefix + "/libexec:$PATH exec /usr/bin/containerd-shim-runc-v2 \"$@\"\n"},
		prefix[1:] + "/libexec/runc":           {mode: 0o755, content: "#!/bin/sh\nexec /usr/bin/crun \"$@\"\n"},
		prefix[1:] + "/bin/" + prefixExtension: {mode: 0o755, content: "#!/bin/sh\necho ran from " + prefix + "/bin\n"},
		"usr/bin/" + prefixShim:                {link: "../.." + prefix + "/bin/" + prefixShim},
		"usr/bin/" + prefixExtension:           {link: "../.." + prefix + "/bin/" + prefixExtension},
		"usr/lib/systemd/system/" + prefixExtension + ".service": {content: "[Unit]\nDescription=Run a program from a private prefix\nConflicts=" + replacedUnit + "\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=" +
			prefix + "/bin/" + prefixExtension + "\n[Install]\nWantedBy=multi-user.target\n"},
	})
	confext, deliveredConfext := prefixImages(t, ctx, map[string]prefixEntry{
		"etc/extension-release.d/extension-release." + prefixExtension + "-conf": {content: render(extensionrecord.V3Confext("x86-64", systemextensionbundle.ABI))},
		"etc/containerd/conf.d/50-" + prefixExtension + ".toml": {content: "version = " + version + "\n[plugins.'" + facts.Interfaces.ContainerdRuntimePlugin +
			"'.containerd.runtimes." + prefixHandler + "]\nruntime_type = 'io.containerd.vmtest.v1'\n"},
	})
	payloads := []systemextensionbundle.Input{
		{Path: sysext, Role: systemextensionbundle.SysextRole, FileName: prefixExtension + ".raw"},
		{Path: confext, Role: systemextensionbundle.ConfextRole, MediaType: systemextensionbundle.ConfextMediaType, FileName: prefixExtension + "-conf.raw"},
	}
	request := systemextensionbundle.BuildRequest{
		Name: prefixExtension, ArtifactVersion: "v1", PayloadVersion: "v1", Architecture: "x86_64",
		SupportedRuntimeInterfaces: []string{level}, CreatedAt: time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC),
		Payloads: payloads,
	}
	inspectV3Extension(t, request, facts, []extensionfacts.Requirement{
		{Kind: "interface", Name: "containerd.config", Comparison: "exact", Operand: json.RawMessage(`["` + version + `"]`)},
		provided("containerd.runtime"), provided("core"), provided("systemd.units"),
	}, extensionfacts.Claim{Kind: "containerd.runtime", Name: prefixHandler},
		extensionfacts.Claim{Kind: extensionfacts.ReplacesUnitClaim, Name: replacedUnit})
	request.Payloads = slices.Clone(payloads)
	request.Payloads[0].Path, request.Payloads[1].Path = deliveredSysext, deliveredConfext
	return request
}

// secondExtensionRequest builds an extension holding a command and a unit
// under its own private prefix, as prefixExtensionRequest does.
func secondExtensionRequest(t *testing.T, ctx context.Context, facts targetfacts.Facts, level string) systemextensionbundle.BuildRequest {
	t.Helper()
	release, err := extensionrecord.V3Sysext(level, "x86-64", systemextensionbundle.ABI).Render()
	if err != nil {
		t.Fatal(err)
	}
	prefix := "/" + extensionrecord.Prefix(secondExtension)
	sysext, delivered := prefixImages(t, ctx, map[string]prefixEntry{
		"usr/lib/extension-release.d/extension-release." + secondExtension: {content: string(release)},
		prefix[1:] + "/bin/" + secondExtension:                             {mode: 0o755, content: "#!/bin/sh\necho ran from " + prefix + "/bin\n"},
		"usr/bin/" + secondExtension:                                       {link: "../.." + prefix + "/bin/" + secondExtension},
		"usr/lib/systemd/system/" + secondExtension + ".service": {content: "[Unit]\nDescription=Run a second program from a private prefix\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=" +
			prefix + "/bin/" + secondExtension + "\n[Install]\nWantedBy=multi-user.target\n"},
	})
	request := systemextensionbundle.BuildRequest{
		Name: secondExtension, ArtifactVersion: "v1", PayloadVersion: "v1", Architecture: "x86_64",
		SupportedRuntimeInterfaces: []string{level}, CreatedAt: time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC),
		Payloads: []systemextensionbundle.Input{{Path: sysext, Role: systemextensionbundle.SysextRole, FileName: secondExtension + ".raw"}},
	}
	inspectV3Extension(t, request, facts, []extensionfacts.Requirement{provided("core"), provided("systemd.units")})
	request.Payloads[0].Path = delivered
	return request
}

func provided(class string) extensionfacts.Requirement {
	return extensionfacts.Requirement{Kind: "path-class", Comparison: "provided", Operand: json.RawMessage(`"` + class + `"`)}
}

// inspectV3Extension requires that inspection accepts the images of request for
// the target as a v3 bundle with these requirements.
func inspectV3Extension(t *testing.T, request systemextensionbundle.BuildRequest, facts targetfacts.Facts, requires []extensionfacts.Requirement, claims ...extensionfacts.Claim) {
	t.Helper()
	request.Requires = append([]extensionfacts.Requirement{
		{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"` + systemextensionbundle.ABI + `"`)},
	}, requires...)
	request.Claims = claims
	built, err := systemextensionbundle.Build(request)
	if err != nil {
		t.Fatal(err)
	}
	images := map[string]io.ReaderAt{}
	for _, payload := range request.Payloads {
		image, err := os.Open(payload.Path)
		if err != nil {
			t.Fatal(err)
		}
		defer image.Close()
		images[payload.FileName] = image
	}
	if _, err := systemextensionbundle.Inspect(built.Bundle, images, facts); err != nil {
		t.Fatalf("inspection refuses the extension for this node: %v", err)
	}
}

type prefixEntry struct {
	mode          int64
	content, link string
}

// prefixImages writes entries and their parent directories twice, as a v3
// extension image and as a squashfs image.
func prefixImages(t *testing.T, ctx context.Context, entries map[string]prefixEntry) (string, string) {
	t.Helper()
	all := maps.Clone(entries)
	for name := range entries {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			all[parent+"/"] = prefixEntry{mode: 0o755}
		}
	}
	var stream bytes.Buffer
	writer := tar.NewWriter(&stream)
	for _, name := range slices.Sorted(maps.Keys(all)) {
		entry := all[name]
		header := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: entry.mode, Size: int64(len(entry.content))}
		switch {
		case strings.HasSuffix(name, "/"):
			header.Typeflag = tar.TypeDir
		case entry.link != "":
			header.Typeflag, header.Linkname, header.Mode = tar.TypeSymlink, entry.link, 0o777
		case entry.mode == 0:
			header.Mode = 0o644
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, entry.content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	image, squashfs := filepath.Join(directory, "extension.raw"), filepath.Join(directory, "extension.squashfs")
	if err := extensionimage.MakeImage(ctx, workstationtest.Tool(t, "mkfs.erofs"), image, bytes.NewReader(stream.Bytes())); err != nil {
		t.Fatal(err)
	}
	pack := exec.CommandContext(ctx, workstationtest.Tool(t, "sqfstar"), "-all-root", "-root-mode", "0755", "-no-xattrs", "-quiet", "-no-progress", squashfs)
	pack.Stdin = &stream
	if output, err := pack.CombinedOutput(); err != nil {
		t.Fatalf("sqfstar: %v: %s", err, output)
	}
	return image, squashfs
}
