package configapply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/pathinventory"
)

const (
	unitDirectory = "run/systemd/system/"
	timesync      = "systemd-timesyncd.service"
)

func TestSwitchExtensions(t *testing.T) {
	node := &switchNode{t: t, root: t.TempDir(), images: map[string]map[string]string{}, active: map[string]string{timesync: "active"}}
	generation.SetWriterVersion("test")
	node.writeMountinfo("")
	node.writeGeneration("none", "")
	node.writeGeneration("v1", "v1", "chronyd.service", "chrony.socket", "old.service")
	node.writeGeneration("v2", "v2", "chronyd.service", "chrony.socket")
	executor := Executor{Root: node.root, Runner: node}
	change := func(from, to string) {
		t.Helper()
		node.log = nil
		if _, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: from, To: to}); err != nil {
			t.Fatalf("switch %s to %s: %v", from, to, err)
		}
	}

	change("none", "v1")
	// The base unit stops and loses its enablement before the replacement runs.
	node.assertOrder("stop "+timesync, "disable "+timesync, "reenable chronyd.service", "restart chronyd.service")
	node.assertMasked(true)
	node.assertPayload("v1")

	node.active = map[string]string{"chronyd.service": "active", "chrony.socket": "active", "old.service": "active"}
	change("v1", "v2")
	// The trigger stops in the same transaction as its service.
	node.assertOrder("stop chrony.socket chronyd.service old.service", "disable chrony.socket chronyd.service old.service", "restart chronyd.service")
	node.assertPayload("v2")
	node.assertMasked(true)
	if _, err := os.Lstat(filepath.Join(node.root, unitDirectory+"old.service")); !os.IsNotExist(err) {
		t.Errorf("a unit the next version drops remains: %v", err)
	}
	if node.ran(timesync) {
		t.Errorf("an update touched the replaced base unit: %v", node.log)
	}

	node.active = map[string]string{"chronyd.service": "active"}
	change("v2", "none")
	node.assertOrder("stop chronyd.service", "reenable "+timesync, "restart "+timesync)
	node.assertMasked(false)
	if _, err := os.Lstat(filepath.Join(node.root, unitDirectory+"chronyd.service")); !os.IsNotExist(err) {
		t.Errorf("a removed extension's unit remains: %v", err)
	}
	// A repeat after a completed change changes no entry.
	change("v2", "none")
	node.assertMasked(false)
}

func TestSwitchExtensionsReportsAFailedUnit(t *testing.T) {
	node := &switchNode{t: t, root: t.TempDir(), images: map[string]map[string]string{}, active: map[string]string{}}
	generation.SetWriterVersion("test")
	node.writeMountinfo("")
	node.writeGeneration("v1", "v1", "chronyd.service")
	node.writeGeneration("v2", "v2", "chronyd.service")
	executor := Executor{Root: node.root, Runner: node}
	if _, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: "v1", To: "v1"}); err != nil {
		t.Fatal(err)
	}
	node.failAfterStart = "chronyd.service"
	node.journal = "chrony has no time source: add a server line"

	_, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: "v1", To: "v2"})

	if err == nil || !strings.Contains(err.Error(), "chronyd.service is failed") || !strings.Contains(err.Error(), node.journal) {
		t.Fatalf("switchExtensions() error = %v, want the failed unit and its journal", err)
	}
}

// systemctl reports only that a start job failed, so the reason the program
// logged has to come with it.
func TestSwitchExtensionsReportsWhyAUnitDidNotStart(t *testing.T) {
	node := &switchNode{t: t, root: t.TempDir(), images: map[string]map[string]string{}, active: map[string]string{}}
	generation.SetWriterVersion("test")
	node.writeMountinfo("")
	node.writeGeneration("none", "")
	node.writeGeneration("v1", "v1", "chronyd.service")
	node.failStart = "chronyd.service"
	node.journal = "chrony has no time source: add a server line"
	executor := Executor{Root: node.root, Runner: node}

	_, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: "none", To: "v1"})

	if err == nil || !strings.Contains(err.Error(), node.journal) {
		t.Fatalf("switchExtensions() error = %v, want the journal of the unit", err)
	}
}

func TestSwitchExtensionsEnablesTemplateInstances(t *testing.T) {
	const instance = "worker@a.service"
	node := &switchNode{t: t, root: t.TempDir(), images: map[string]map[string]string{}, active: map[string]string{}}
	generation.SetWriterVersion("test")
	node.writeMountinfo("")
	node.writeGeneration("none", "")
	node.writeGeneration("v1", "v1", "worker@.service")
	node.writeGeneration("v2", "v2", instance)
	executor := Executor{Root: node.root, Runner: node}
	change := func(from, to string) {
		t.Helper()
		node.log = nil
		if _, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: from, To: to}); err != nil {
			t.Fatalf("switch %s to %s: %v", from, to, err)
		}
	}

	change("none", "v2")
	node.assertOrder("reenable "+instance, "restart "+instance)

	change("v2", "none")
	node.assertOrder("disable " + instance)

	change("none", "v1")
	change("v1", "v2")
	node.assertOrder("reenable "+instance, "restart "+instance)
}

func TestSwitchExtensionsLeavesTheKubernetesPayload(t *testing.T) {
	node := &switchNode{t: t, root: t.TempDir(), images: map[string]map[string]string{}, active: map[string]string{}}
	generation.SetWriterVersion("test")
	node.writeMountinfo("")
	node.kubernetes = "v1.36.1"
	node.writeGeneration("v1", "v1", "chronyd.service")
	node.kubernetes = "v1.36.2"
	node.writeGeneration("v2", "v2", "chronyd.service")
	executor := Executor{Root: node.root, Runner: node}

	if _, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: "v1", To: "v2"}); err != nil {
		t.Fatal(err)
	}

	if slices.ContainsFunc(node.log, func(line string) bool { return strings.Contains(line, "kubernetes") }) {
		t.Errorf("the switch touched the Kubernetes payload: %v", node.log)
	}
}

// A configuration image can change while the sysext stays the same.
func TestSwitchExtensionsRestartsOnAConfextChange(t *testing.T) {
	node := &switchNode{t: t, root: t.TempDir(), images: map[string]map[string]string{}, active: map[string]string{}}
	generation.SetWriterVersion("test")
	node.writeMountinfo("")
	node.writeGeneration("v1", "v1", "chronyd.service")
	node.writeGeneration("reconfigured", "v1", "chronyd.service")
	changed, err := ReadGenerationManifest(node.root, "reconfigured")
	if err != nil {
		t.Fatal(err)
	}
	extension := &changed.Node.SystemExtensions[0]
	extension.Payloads = append(extension.Payloads, manifest.SystemExtensionPayloadRef{
		Name: "chrony.confext.raw", Role: "systemd-confext", MediaType: "application/vnd.katl.confext", Digest: "sha256:" + strings.Repeat("c", 64), SizeBytes: 1,
	})
	if err := WriteGenerationManifest(node.root, "reconfigured", changed); err != nil {
		t.Fatal(err)
	}
	executor := Executor{Root: node.root, Runner: node}
	change := ExtensionSwitch{From: "v1", To: "reconfigured"}
	if _, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: "v1", To: "v1"}); err != nil {
		t.Fatal(err)
	}
	node.active = map[string]string{"chronyd.service": "active"}
	node.log = nil

	if _, err := executor.switchExtensions(t.Context(), change); err != nil {
		t.Fatal(err)
	}
	node.assertOrder("stop chronyd.service", "restart chronyd.service")

	// The sysext mount is still the running one.
	node.log = nil
	node.detached = false
	if err := executor.DetachReplaced(t.Context(), change); err != nil {
		t.Fatal(err)
	}
	if node.detached {
		t.Error("DetachReplaced detached the mounted sysext")
	}
}

// A oneshot that waits for the network, like chrony-wait, never finishes
// starting while its servers are unreachable.
func TestSwitchExtensionsDoesNotWaitForAOneshot(t *testing.T) {
	const waiter = "chrony-wait.service"
	node := &switchNode{t: t, root: t.TempDir(), images: map[string]map[string]string{}, active: map[string]string{}, oneshot: waiter}
	generation.SetWriterVersion("test")
	node.writeMountinfo("")
	node.writeGeneration("v1", "v1", "chronyd.service", waiter)
	node.writeGeneration("v2", "v2", "chronyd.service", waiter)
	executor := Executor{Root: node.root, Runner: node}
	if _, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: "v1", To: "v1"}); err != nil {
		t.Fatal(err)
	}
	node.active = map[string]string{"chronyd.service": "active", waiter: "activating"}

	if _, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: "v1", To: "v2"}); err != nil {
		t.Fatalf("switch with a waiting oneshot: %v", err)
	}
	node.assertOrder("stop "+waiter, "restart chronyd.service", "restart "+waiter)

	node.failAfterStart = waiter
	if _, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: "v2", To: "v1"}); err == nil || !strings.Contains(err.Error(), waiter+" is failed") {
		t.Fatalf("switchExtensions() error = %v, want the failed oneshot", err)
	}
}

func TestDifferingMergeWhileReversingASwitch(t *testing.T) {
	differs := errors.New("confext image stray: merged but not selected")
	setup := func(t *testing.T) (*switchNode, Executor) {
		node := &switchNode{t: t, root: t.TempDir(), images: map[string]map[string]string{}, active: map[string]string{}}
		generation.SetWriterVersion("test")
		node.writeMountinfo("")
		node.writeGeneration("v1", "v1", "chronyd.service")
		node.writeGeneration("v2", "v2", "chronyd.service")
		executor := Executor{Root: node.root, Runner: node, Now: fixedNow}
		if _, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: "v1", To: "v1"}); err != nil {
			t.Fatal(err)
		}
		return node, executor
	}

	// The agent reversing an interrupted apply starts no unit on the difference.
	t.Run("recovery", func(t *testing.T) {
		node, executor := setup(t)
		if _, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: "v1", To: "v2"}); err != nil {
			t.Fatal(err)
		}
		activator := &fakeActivator{mergeErrs: map[string]error{"v1": differs}}
		executor.Activator = activator
		node.log = nil

		err := executor.RevertExtensions(t.Context(), ExtensionSwitch{From: "v2", To: "v1"}, []string{DomainSystemExtensions})

		if !errors.Is(err, differs) {
			t.Fatalf("RevertExtensions() error = %v, want the differing merge", err)
		}
		if len(node.log) != 0 {
			t.Fatalf("unit commands = %q, want none", node.log)
		}
		// The candidate is linked again, as after a failed reverse switch.
		if activator.rollbackTarget != "v2" {
			t.Fatalf("linked %q, want the candidate v2", activator.rollbackTarget)
		}
		node.assertPayload("v2")
	})

	// A running rollback restores everything and then reports the difference.
	rollback := func(t *testing.T, failOnce bool) (*switchNode, error) {
		node, executor := setup(t)
		plan := liveExecutorPlan(t, []Change{{Domain: DomainSystemExtensions, LivePreflightOK: true}})
		executor.Activator = &fakeActivator{mergeErrs: map[string]error{plan.GenerationRecord.ConfigApply.PreviousGeneration: differs}}
		executor.Extensions = &ExtensionSwitch{From: "v1", To: "v2"}
		node.failAfterStart, node.failOnce = "chronyd.service", failOnce
		node.log = nil

		status, outcome, err := executor.ExecuteLive(t.Context(), plan)

		if !errors.Is(err, differs) || outcome != OutcomeRollbackFailed {
			t.Fatalf("ExecuteLive() = %v, %v, want a failed rollback for the differing merge", outcome, err)
		}
		if status.Rollback == nil || status.Rollback.Result != generation.ConfigApplyActionFailed || !strings.Contains(status.Rollback.Reason, differs.Error()) {
			t.Fatalf("rollback = %#v, want it recorded as failed for the differing merge", status.Rollback)
		}
		return node, err
	}

	t.Run("rollback", func(t *testing.T) {
		node, _ := rollback(t, true)

		node.assertPayload("v1")
		// The forward switch, then the reverse one.
		node.assertOrder("restart chronyd.service", "stop chronyd.service", "restart chronyd.service")
		if state := node.active["chronyd.service"]; state == "failed" {
			t.Fatalf("chronyd.service is %s, want the previous unit started again", state)
		}
	})

	t.Run("rollback with a failing unit", func(t *testing.T) {
		_, err := rollback(t, false)

		_, after, _ := strings.Cut(err.Error(), "rollback failed:")
		if !strings.Contains(after, "chronyd.service is failed") {
			t.Fatalf("error = %v, want the reverse switch failure joined to the difference", err)
		}
	})
}

func TestSwitchExtensionsStartsNothingFromAWrongMount(t *testing.T) {
	node := &switchNode{t: t, root: t.TempDir(), images: map[string]map[string]string{}, active: map[string]string{}}
	generation.SetWriterVersion("test")
	node.writeMountinfo("")
	node.writeGeneration("none", "")
	node.writeGeneration("v1", "v1", "chronyd.service")
	executor := Executor{Root: node.root, Runner: node, Now: fixedNow}
	node.writable = true

	_, err := executor.switchExtensions(t.Context(), ExtensionSwitch{From: "none", To: "v1"})

	if err == nil || !strings.Contains(err.Error(), "is not ro") {
		t.Fatalf("switchExtensions() error = %v, want the writable mount", err)
	}
	for _, command := range node.log {
		if strings.HasPrefix(command, "restart ") {
			t.Fatalf("unit commands = %q, want no unit started", node.log)
		}
	}
}

// switchNode stands in for the host: it unpacks images that are mounted and
// records the unit commands.
type switchNode struct {
	t              *testing.T
	root           string
	images         map[string]map[string]string
	active         map[string]string
	failAfterStart string
	failOnce       bool
	// failStart makes the start job of that unit fail, and journal is what it
	// logged.
	failStart string
	journal   string
	oneshot   string
	detached  bool
	log       []string
	devices   map[string]string
	attached  int
	// writable leaves an image writable after its remount.
	writable bool
	// kubernetes is the payload version that the next generation mounts.
	kubernetes string
}

func (n *switchNode) Run(_ context.Context, command Command) (CommandResult, error) {
	argv := command.Argv
	last := argv[len(argv)-1]
	switch {
	case argv[0] == "journalctl":
		return CommandResult{Stdout: n.journal + "\n"}, nil
	case argv[0] == "systemd-dissect":
		for name, content := range n.images[filepath.Base(last)] {
			writeConfigurationFile(n.t, filepath.Join(last, name), content)
		}
		n.attach(argv[len(argv)-2], strings.TrimPrefix(last, n.root))
	case argv[0] == "mountpoint" || argv[0] == "umount" || argv[0] == "systemd-dissect" && argv[1] == "--umount":
		n.detached = true
		if argv[0] != "mountpoint" {
			n.removeMount(strings.TrimPrefix(last, n.root))
		}
	case argv[0] == "mount":
		mount := strings.TrimPrefix(last, n.root)
		n.removeMount(mount)
		access := "ro"
		if n.writable {
			access = "rw"
		}
		n.writeMountinfo("90 1 " + n.devices[mount] + " / " + mount + " " + access + ",nosuid,nodev - erofs /dev/loop0 ro\n")
	case argv[0] == "systemctl" && argv[1] == "show" && argv[2] == "--property=Type":
		if last == n.oneshot {
			return CommandResult{Stdout: "oneshot\n"}, nil
		}
		return CommandResult{Stdout: "simple\n"}, nil
	case argv[0] == "systemctl" && argv[1] == "show":
		state := n.active[last]
		if state == "" {
			state = "inactive"
		}
		return CommandResult{Stdout: state + "\n"}, nil
	case argv[0] == "systemd-run":
		for _, argument := range argv {
			if units, ok := strings.CutPrefix(argument, "--property=Conflicts="); ok {
				for _, unit := range strings.Fields(units) {
					if n.active[unit] == "activating" {
						return CommandResult{ExitStatus: 1, Stderr: "Transaction is destructive"}, nil
					}
				}
				n.log = append(n.log, "stop "+units)
			}
			if units, ok := strings.CutPrefix(argument, "--property=Requires="); ok {
				if n.oneshot != "" && slices.Contains(strings.Fields(units), n.oneshot) {
					return CommandResult{ExitStatus: 1, Stderr: "timed out"}, nil
				}
				n.log = append(n.log, "restart "+units)
			}
		}
		return CommandResult{Stdout: command.ExpectedStdout}, nil
	case argv[0] == "systemctl":
		words := slices.DeleteFunc(slices.Clone(argv[1:]), func(word string) bool { return strings.HasPrefix(word, "--") })
		n.log = append(n.log, strings.Join(words, " "))
		if words[0] == "stop" {
			for _, unit := range words[1:] {
				delete(n.active, unit)
			}
		}
		if words[0] == "restart" && n.oneshot != "" && slices.Contains(words, n.oneshot) {
			if !slices.Contains(argv, "--no-block") {
				return CommandResult{ExitStatus: 1, Stderr: "timed out"}, nil
			}
			n.active[n.oneshot] = "activating"
		}
		if words[0] == "restart" && n.failStart != "" && slices.Contains(words, n.failStart) {
			n.active[n.failStart] = "failed"
			return CommandResult{ExitStatus: 1, Stderr: "Job for " + n.failStart + " failed"}, nil
		}
		if words[0] == "restart" && slices.Contains(words, n.failAfterStart) {
			n.active[n.failAfterStart] = "failed"
			if n.failOnce {
				n.failAfterStart = ""
			}
		}
	}
	return CommandResult{}, nil
}

// attach makes a new loop device over image for the mount at mount.
func (n *switchNode) attach(image, mount string) {
	n.t.Helper()
	if n.devices == nil {
		n.devices = map[string]string{}
	}
	n.attached++
	number := fmt.Sprintf("7:%d", n.attached)
	n.devices[mount] = number
	device := filepath.Join(n.root, "sys/devices/virtual/block", fmt.Sprintf("loop%d", n.attached))
	writeConfigurationFile(n.t, filepath.Join(device, "loop/backing_file"), strings.TrimPrefix(image, n.root)+"\n")
	// A live observation reads the image through the device.
	content, err := os.ReadFile(filepath.Join(n.root, strings.TrimPrefix(image, n.root)))
	if err != nil {
		n.t.Fatal(err)
	}
	writeConfigurationFile(n.t, filepath.Join(n.root, "dev", filepath.Base(device)), string(content))
	link := filepath.Join(n.root, "sys/dev/block", number)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		n.t.Fatal(err)
	}
	if err := os.Symlink(device, link); err != nil {
		n.t.Fatal(err)
	}
}

func (n *switchNode) removeMount(mount string) {
	path := filepath.Join(n.root, "proc/self/mountinfo")
	existing, _ := os.ReadFile(path)
	var kept strings.Builder
	for line := range strings.Lines(string(existing)) {
		if strings.Fields(line)[4] != mount {
			kept.WriteString(line)
		}
	}
	writeConfigurationFile(n.t, path, kept.String())
}

func (n *switchNode) writeMountinfo(line string) {
	path := filepath.Join(n.root, "proc/self/mountinfo")
	existing, _ := os.ReadFile(path)
	writeConfigurationFile(n.t, path, string(existing)+line)
}

// writeGeneration writes a generation that selects the given version of
// extension chrony, which provides units and enables the services among them,
// or no extension when version is empty.
func (n *switchNode) writeGeneration(id, version string, units ...string) {
	n.t.Helper()
	var sysexts []generation.ExtensionRef
	records := generation.ExtensionRecords{}
	node := baseManifest()
	if version != "" {
		content := version + " image\n"
		sum := sha256.Sum256([]byte(content))
		digest := hex.EncodeToString(sum[:])
		ref := generation.ExtensionRef{
			Name: "chrony", Path: "/var/lib/katl/generations/" + id + "/sysext/chrony.raw", ActivationPath: "/run/extensions/chrony.raw",
			SHA256: digest, Architecture: "x86_64", Compatibility: generation.ExtensionCompatibility{RuntimeInterfaces: []string{"katl-runtime-1"}},
		}
		writeConfigurationFile(n.t, filepath.Join(n.root, ref.Path), content)
		sysexts = append(sysexts, ref)

		image := map[string]string{"opt/katl/chrony/version": version}
		paths := pathinventory.Inventory{}
		var hooked []extensionfacts.HookedFile
		extension := manifest.SystemExtension{
			Bundle:            "registry.example/chrony:" + version,
			OCIManifestDigest: "sha256:" + digest, BundleManifestDigest: "sha256:" + digest,
			ArtifactVersion: version, PayloadVersion: version, Architecture: "x86_64", SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
			Payloads: []manifest.SystemExtensionPayloadRef{{Name: "chrony.raw", Role: "systemd-sysext", MediaType: "application/vnd.katl.sysext", Digest: "sha256:" + digest, SizeBytes: 1}},
		}
		// An instance in units enables that instance of a provided template.
		for _, unit := range units {
			file := templateOf(unit)
			image["usr/lib/systemd/system/"+file] = "[Unit]\n"
			paths["usr/lib/systemd/system/"+file] = pathinventory.Entry{Type: pathinventory.File}
			// Inspection records every unit file as hooked.
			unitSum := sha256.Sum256([]byte("[Unit]\n"))
			hooked = append(hooked, extensionfacts.HookedFile{Path: "usr/lib/systemd/system/" + file, SHA256: hex.EncodeToString(unitSum[:])})
			if !isTemplate(unit) {
				extension.Units = append(extension.Units, manifest.SystemExtensionUnit{Name: unit, Enable: true})
			}
		}
		n.images[digest] = image
		node.Node.SystemExtensions = []manifest.SystemExtension{extension}
		records.Extensions = []generation.ExtensionEntry{{
			Repository: "registry.example/chrony", OCIManifestDigest: "sha256:" + digest, BundleManifestDigest: "sha256:" + digest,
			Payloads: []generation.ExtensionPayload{{FileName: "chrony.raw", Role: "systemd-sysext", SHA256: digest}},
			Record: extensionfacts.Record{
				ArtifactKind: extensionfacts.ABIArtifactKind,
				HookedFiles:  hooked,
				Claims:       []extensionfacts.Claim{{Kind: extensionfacts.ReplacesUnitClaim, Name: timesync}},
				Images: []extensionfacts.Image{{
					FileName: "chrony.raw", Class: extensionrecord.Sysext,
					ReleaseRecord: extensionrecord.Record{extensionrecord.ID: "katlos"}, Paths: paths,
				}},
			},
		}}
	}
	if n.kubernetes != "" {
		content := n.kubernetes + " payload\n"
		sum := sha256.Sum256([]byte(content))
		ref := generation.ExtensionRef{
			Name: generation.KubernetesExtensionName, Path: "/var/lib/katl/generations/" + id + "/sysext/kubernetes.raw", ActivationPath: "/run/extensions/katl-kubernetes.raw",
			SHA256: hex.EncodeToString(sum[:]), Architecture: "x86_64", Compatibility: generation.ExtensionCompatibility{RuntimeInterfaces: []string{"katl-runtime-1"}},
		}
		writeConfigurationFile(n.t, filepath.Join(n.root, ref.Path), content)
		sysexts = append(sysexts, ref)
	}
	created := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	spec := generation.SpecFromRecord(generation.Record{
		APIVersion: generation.APIVersion, Kind: generation.Kind, GenerationID: id, RuntimeVersion: "2026.12.31",
		Root:    generation.RootSelection{Slot: "A", PartitionUUID: "11111111-1111-1111-1111-111111111111", RuntimeVersion: "2026.12.31", RuntimeInterface: "katl-runtime-1", Architecture: "x86_64", RuntimeArtifactSHA256: strings.Repeat("a", 64)},
		Boot:    generation.BootSelection{UKIPath: "EFI/Linux/katl.efi", LoaderEntryPath: "loader/entries/katl-" + id + ".conf"},
		Sysexts: sysexts, CreatedAt: created,
	})
	status, err := generation.NewGenerationStatus(spec, generation.CommitStateCandidate, generation.BootStatePending, generation.HealthStateUnknown, created)
	if err != nil {
		n.t.Fatal(err)
	}
	if err := generation.WriteGeneration(n.root, spec, status, records); err != nil {
		n.t.Fatal(err)
	}
	if err := WriteGenerationManifest(n.root, id, node); err != nil {
		n.t.Fatal(err)
	}
}

// ran reports whether any recorded unit command names unit.
func (n *switchNode) ran(unit string) bool {
	return slices.ContainsFunc(n.log, func(line string) bool { return slices.Contains(strings.Fields(line), unit) })
}

// assertOrder checks that the commands ran in this order, each matched by its
// verb and every unit it names.
func (n *switchNode) assertOrder(commands ...string) {
	n.t.Helper()
	next := 0
	for _, line := range n.log {
		if next == len(commands) {
			break
		}
		fields, want := strings.Fields(line), strings.Fields(commands[next])
		if fields[0] == want[0] && !slices.ContainsFunc(want[1:], func(unit string) bool { return !slices.Contains(fields, unit) }) {
			next++
		}
	}
	if next != len(commands) {
		n.t.Fatalf("missing %q in order, ran %q", commands[next], n.log)
	}
}

func (n *switchNode) assertMasked(masked bool) {
	n.t.Helper()
	target, _ := os.Readlink(filepath.Join(n.root, unitDirectory+timesync))
	if (target == "/dev/null") != masked {
		n.t.Fatalf("%s masked = %t, want %t", timesync, target == "/dev/null", masked)
	}
}

func (n *switchNode) assertPayload(version string) {
	n.t.Helper()
	// The prefix link is absolute within the node's root.
	target, err := os.Readlink(filepath.Join(n.root, "run/katl/prefixes/chrony"))
	if err != nil {
		n.t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(n.root, target, "version"))
	if err != nil || string(data) != version {
		n.t.Fatalf("prefix holds %q, %v, want %q", data, err, version)
	}
}
