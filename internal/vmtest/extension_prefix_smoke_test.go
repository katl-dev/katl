package vmtest

import (
	"archive/tar"
	"bytes"
	"context"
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
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/targetfacts"
	"github.com/katl-dev/katl/internal/workstationtest"
	"github.com/pelletier/go-toml/v2"
)

const (
	prefixExtension = "vmtest-prefix"
	prefixHandler   = "vmtest"
	prefixShim      = "containerd-shim-vmtest-v1"
)

// runExtensionPrefixSmoke activates an extension built to the private prefix
// layout as a mounted extension and requires that the node finds its command by
// name, starts its unit and runs a pod under its runtime handler, whose
// containers outlive a restart of containerd.
func runExtensionPrefixSmoke(t *testing.T, ctx context.Context, node *RunningInstalledRuntimeNode, guest *GuestControl, client *AgentClient, result Result, katlctl katlctlRunner, endpoint string) (*GuestControl, *AgentClient) {
	t.Helper()
	fallback := currentGenerationFromGuest(t, ctx, guest)
	ref := serveGuestPrefixExtension(t, ctx, guest)
	// The restarted agent is active before it accepts management connections.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		if _, err := runKatlctlOutcome(t, ctx, result, katlctl, prefixExtension+"-agent-ready", "node", "status", "cp-1"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("management agent did not return after trusting the registry: %v", err)
		}
	}
	change := `apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "100"
apply:
  mode: next-boot
spec:
  systemExtensionSelections:
    - bundle: ` + ref + `
      units:
        - name: ` + prefixExtension + `.service
          enable: true
          requiredForBootHealth: true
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
	recordAsMounted(t, ctx, guest, candidate)
	previousBootID := guestBootID(t, ctx, client)
	runKatlctl(t, ctx, result, katlctl, "host-reboot-"+prefixExtension, "node", "reboot", "cp-1", "--timeout", "10m")
	_ = client.Close()
	guest, client = reconnectGuestAfterGeneration(t, ctx, node, previousBootID, candidate)

	guestCommand(t, ctx, guest, "prefix-unit", "systemctl", "is-active", prefixExtension+".service")
	for name, argv := range map[string][]string{
		"prefix-command-login":   {"/usr/bin/bash", "--login", "-c", prefixExtension},
		"prefix-command-service": {prefixExtension},
	} {
		if got := strings.TrimSpace(guestRun(t, ctx, guest, name, argv...)); got != "ran from /opt/katl/"+prefixExtension+"/bin" {
			t.Errorf("%s = %q, want the program under the prefix", name, got)
		}
	}

	assertExtensionMounted(t, ctx, guest)
	assertStatusActive(t, ctx, result, katlctl, endpoint)

	assertPodOutlivesContainerdRestart(t, ctx, guest)
	return guest, client
}

// assertStatusActive requires status, which names an extension by its
// repository, to report the prefix extension active.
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
	for _, extension := range report.Extensions {
		if strings.HasSuffix(extension.Name, "/"+prefixExtension) {
			if extension.ActivationState != "active" {
				t.Errorf("extension status = %s, want it active", output)
			}
			return
		}
	}
	t.Errorf("extension status does not name %s: %s", prefixExtension, output)
}

// recordAsMounted records the generation's selection of the extension as a v3
// bundle. A node does not admit one yet, and the artifact kind is all that
// decides whether a sysext is mounted or merged.
func recordAsMounted(t *testing.T, ctx context.Context, guest *GuestControl, generationID string) {
	t.Helper()
	file := "/var/lib/katl/generations/" + generationID + "/extensions.json"
	record, err := guest.ReadFile(ctx, GuestFileRequest{Path: file, MaxBytes: 6 << 20, StoreContent: true})
	if err != nil || record.Truncated {
		t.Fatalf("read extension records: truncated %t: %v", record.Truncated, err)
	}
	data := readFile(t, record.Artifact)
	const legacy = `"artifactKind":"` + systemextensionbundle.ArtifactKind + `"`
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(data)); err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(compact.String(), legacy); count != 1 {
		t.Fatalf("extension records name %d legacy bundles, want the one selected: %s", count, data)
	}
	mounted := strings.Replace(compact.String(), legacy, `"artifactKind":"`+systemextensionbundle.ABIArtifactKind+`"`, 1)
	writeGuestFile(t, ctx, guest, file, []byte(mounted), 0o644)
}

// assertExtensionMounted requires the extension's sysext to be mounted at its
// prefix with the mount flags of mounted activation, and nothing of it merged.
func assertExtensionMounted(t *testing.T, ctx context.Context, guest *GuestControl) {
	t.Helper()
	mounts := guestRun(t, ctx, guest, "prefix-mounts", "/usr/bin/cat", "/proc/self/mountinfo")
	var target string
	for _, line := range strings.Split(mounts, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 5 && strings.HasPrefix(fields[4], "/run/katl/extensions/"+prefixExtension+"/") {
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
	link := strings.TrimSpace(guestRun(t, ctx, guest, "prefix-link", "/usr/bin/readlink", "/opt/katl/"+prefixExtension))
	if want := target + "/opt/katl/" + prefixExtension; link != want {
		t.Errorf("prefix link = %q, want %q", link, want)
	}
	command := strings.TrimSpace(guestRun(t, ctx, guest, "prefix-command-path", "/usr/bin/bash", "--login", "-c", "command -v "+prefixExtension))
	if want := "/usr/local/bin/" + prefixExtension; command != want {
		t.Errorf("command path = %q, want %q", command, want)
	}
	for _, merged := range []string{"/run/extensions/" + prefixExtension + ".raw", "/usr/bin/" + prefixExtension} {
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

// serveGuestPrefixExtension publishes the prefix extension for the node to
// select.
func serveGuestPrefixExtension(t *testing.T, ctx context.Context, guest *GuestControl) string {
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
	request := prefixExtensionRequest(t, ctx, facts, guestOSReleaseValue(t, ctx, guest, "SYSEXT_LEVEL"))

	// A node does not admit a bundle that declares its requirements until a
	// release advertises the ABI, so the images reach it in a bundle that
	// declares none. Such a bundle does not hold v3 images, so the node gets
	// the inspected entries packed as squashfs.
	return serveGuestExtensionBundle(t, ctx, guest, request)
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
		"usr/lib/systemd/system/" + prefixExtension + ".service": {content: "[Unit]\nDescription=Run a program from a private prefix\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=" +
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
	inspectPrefixExtension(t, request, version, facts)
	request.Payloads = slices.Clone(payloads)
	request.Payloads[0].Path, request.Payloads[1].Path = deliveredSysext, deliveredConfext
	return request
}

func inspectPrefixExtension(t *testing.T, request systemextensionbundle.BuildRequest, containerdConfig string, facts targetfacts.Facts) {
	t.Helper()
	provided := func(class string) extensionfacts.Requirement {
		return extensionfacts.Requirement{Kind: "path-class", Comparison: "provided", Operand: json.RawMessage(`"` + class + `"`)}
	}
	request.Requires = []extensionfacts.Requirement{
		{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"` + systemextensionbundle.ABI + `"`)},
		{Kind: "interface", Name: "containerd.config", Comparison: "exact", Operand: json.RawMessage(`["` + containerdConfig + `"]`)},
		provided("containerd.runtime"), provided("core"), provided("systemd.units"),
	}
	request.Claims = []extensionfacts.Claim{{Kind: "containerd.runtime", Name: prefixHandler}}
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
	if _, err := systemextensionbundle.Inspect(built.Bundle, images, facts, nil); err != nil {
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
