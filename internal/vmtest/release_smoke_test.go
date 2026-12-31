package vmtest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/persistedrecord"
	"github.com/katl-dev/katl/internal/releaseversion"
)

// Release qualification uses public SSH and the shipped CLI. Neither the
// installer nor the runtime is rebuilt or augmented with test support.
func TestReleaseLifecycle(t *testing.T) {
	if !DefaultOptions().Enabled {
		t.Skip("run with scripts/vmtest-run")
	}
	candidate := os.Getenv("KATL_VMTEST_RELEASE_DIR")
	if candidate == "" {
		t.Skip("set KATL_VMTEST_RELEASE_DIR to a verified production bundle")
	}
	previous := os.Getenv("KATL_VMTEST_PREVIOUS_RELEASE_DIR")
	if previous == "" {
		t.Fatal("KATL_VMTEST_PREVIOUS_RELEASE_DIR is required for release qualification")
	}
	// Each flavour's directory holds what katl-mkosi-artifacts
	// compose-release-extensions wrote for that flavour's install image.
	extensions := os.Getenv("KATL_VMTEST_RELEASE_EXTENSIONS_DIR")
	if extensions == "" {
		t.Fatal("KATL_VMTEST_RELEASE_EXTENSIONS_DIR is required for release qualification")
	}
	for _, journey := range []struct {
		name, source string
		upgrade      bool
	}{
		{"install", candidate, false}, {"upgrade", previous, true},
	} {
		t.Run(journey.name, func(t *testing.T) { runReleaseLifecycle(t, journey.source, candidate, extensions, journey.upgrade) })
	}
}

func releaseFile(t *testing.T, dir, pattern string) string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil || len(paths) != 1 {
		t.Fatalf("expected one release file %s: %v, %v", pattern, paths, err)
	}
	return paths[0]
}

// releaseJourney is one installed release node driven over public SSH and
// the shipped CLI.
type releaseJourney struct {
	t       *testing.T
	ctx     context.Context
	result  Result
	address string
	key     string
	public  string
	// installed is the ClusterConfig the node was installed from.
	installed string
	katlctl   katlctlRunner
}

func (j *releaseJourney) observe(command string) (string, error) {
	return releaseSSH(j.ctx, j.key, j.address, command)
}

func (j *releaseJourney) cli(label string, args ...string) {
	runKatlctl(j.t, j.ctx, j.result, j.katlctl, label, args...)
}

// healthy waits until the node runs the expected release with healthy boot
// health, SSH and management, and no VM test agent.
func (j *releaseJourney) healthy(expected katlosimage.ArtifactMetadata) error {
	if expected.ExtensionRelease == nil {
		return fmt.Errorf("release %s has no kernel identity", expected.Version)
	}
	want := expected.Version + "\n" + expected.ExtensionRelease.Target.Kernel.Release
	deadline, stop := context.WithTimeout(j.ctx, 3*time.Minute)
	defer stop()
	var last error
	for {
		text, err := releaseSSH(deadline, j.key, j.address, "systemctl is-active --quiet katl-boot-complete.target && systemctl is-active --quiet sshd.service && systemctl is-active --quiet katlc-agent.service && test \"$(systemctl show katl-boot-health.service -p Result --value)\" = success && test ! -e /usr/lib/katl/vmtest/katl-vmtest-agent && . /usr/lib/os-release && printf '%s\\n' \"$VERSION_ID\" && uname -r")
		if err == nil && text == want {
			return nil
		}
		last = fmt.Errorf("version/health: %q, expected %q: %v", text, want, err)
		select {
		case <-deadline.Done():
			return last
		case <-time.After(time.Second):
		}
	}
}

// rawSelection is the published selection file as the node holds it.
func (j *releaseJourney) rawSelection() (string, error) {
	return j.observe("cat /var/lib/katl/boot/selection.json")
}

// selection decodes the published selection and requires a settled boot.
func (j *releaseJourney) selection() (generation.BootSelectionRecord, error) {
	data, err := j.rawSelection()
	if err != nil {
		return generation.BootSelectionRecord{}, err
	}
	var envelope persistedrecord.Envelope
	if err := json.Unmarshal([]byte(data), &envelope); err != nil {
		return generation.BootSelectionRecord{}, err
	}
	value, err := persistedrecord.DecodePayload[generation.BootSelectionRecord](envelope)
	if err != nil {
		return value, err
	}
	if err := generation.ValidateBootSelection(value); err != nil {
		return value, err
	}
	if value.PendingHealthValidation || value.RecoveryRequired || value.DefaultGenerationID != value.BootedGenerationID {
		return value, fmt.Errorf("unhealthy boot selection: %+v", value)
	}
	return value, nil
}

func (j *releaseJourney) bootID() (string, error) {
	return j.observe("cat /proc/sys/kernel/random/boot_id")
}

// releaseFlavour returns the flavour's file suffix and image prefix.
func releaseFlavour() (suffix, imagePrefix string) {
	if os.Getenv("KATL_FLAVOUR") == "lts" {
		return "-lts", "katlos-lts-"
	}
	return "", "katlos-"
}

func releaseImage(t *testing.T, dir string, role, kind string) (string, katlosimage.ArtifactMetadata) {
	t.Helper()
	_, imagePrefix := releaseFlavour()
	image := releaseFile(t, dir, imagePrefix+kind+"-*.squashfs")
	metadata, err := katlosimage.ReadArtifactMetadata(image+".json", role)
	if err != nil {
		t.Fatal(err)
	}
	return image, metadata
}

func releaseKatlctl(t *testing.T, dir string) Katlctl {
	t.Helper()
	path := releaseFile(t, dir, "katlctl-*-linux-amd64")
	// A gate may mount the bundle read-only, so only a download that lost
	// its mode is changed.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o111 != 0o111 {
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return NewKatlctl(path)
}

// runReleaseJourney installs the source release with its own installer,
// reboots into it, enrolls the node through bin, and runs journey once the
// installed runtime is up. Journeys must never skip: katl-vmtest-ran checks
// only the outcome of the top-level test, so a skipped subtest would pass the
// gate.
func runReleaseJourney(t *testing.T, name, source string, bin Katlctl, journey func(*releaseJourney) error) {
	t.Helper()
	world := RequireWorld(t)
	suffix, _ := releaseFlavour()
	image, metadata := releaseImage(t, source, katlosimage.RoleInstall, "install")
	key := filepath.Join(t.TempDir(), "id_ed25519")
	if output, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("SSH key: %v: %s", err, output)
	}
	public, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(t.TempDir(), "artifacts.json")
	if err := writeJSON(indexPath, mkosiArtifactIndex{Artifacts: []mkosiArtifact{{Kind: "katlos-install-image", Path: image, MetadataPath: image + ".json"}}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KATL_MKOSI_ARTIFACT_INDEX", indexPath)
	run, err := PlanFirstInstallWorldRun(world, name, repoRoot(t), NodeSpec{Name: "cp-1", Role: ControlPlane}, FirstInstallWorldInput{
		Installer: InstallerBootConfig{InstallerISO: releaseFile(t, source, "katl-installer"+suffix+".iso")},
		Mode:      FirstInstallWorldPreseed, SSHAuthorizedKey: strings.TrimSpace(string(public)), UseInstalledESP: true, TargetDiskSize: "32G",
		DataVolumeDiskID: "/dev/disk/by-id/virtio-katl-data",
	}, KVMOn)
	if run.Scenario != nil {
		t.Cleanup(run.Scenario.Release)
	}
	if err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(run.Scenario.Dir, "inputs", "config-bundle-source", "cp-1", "cluster.yaml")
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()
	vm := VMConfig{KVM: KVMOn, RAMMiB: 2048, CPUs: 2, Timeout: 35 * time.Minute, SerialIdleTimeout: -1, PreserveNVRAM: true, Expect: runtimeKernelBootSignal}
	vm.Network = run.Node.VMNetwork()
	vm.SerialHooks = []SerialHook{{Name: name, Signal: runtimeKernelBootSignal, Run: func(ctx context.Context, event SerialHookEvent) error {
		lease, err := WaitLibvirtLease(ctx, event.Plan.VirshPath, event.Plan.LibvirtURI, event.Plan.LibvirtNetwork, event.Plan.MACAddress, 2*time.Minute)
		if err != nil {
			return err
		}
		result := event.Result
		result.IPAddress = lease.IPAddress
		j := &releaseJourney{t: t, ctx: ctx, result: result, address: lease.IPAddress, key: key, public: strings.TrimSpace(string(public)), installed: installed, katlctl: configApplyKatlctl(bin, result)}
		if err := j.healthy(metadata); err != nil {
			return err
		}
		// Reuse the installation's management identity through the public CLI.
		enrollConfigApplyNode(t, ctx, result, j.katlctl, lease.IPAddress+":9443", j.public)
		return journey(j)
	}}}
	run.Config.Installer.VM = vm
	run.Config.Runtime.VM = vm
	run.Config.RebootIntoInstalled = true
	result, err := RunFirstInstall(ctx, run.Runner, Scenario{Name: name, Disks: []DiskFixture{ExtraDisk("data", string(DiskRaw), "4G")}}, run.Config)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != StatusPassed {
		t.Fatalf("release journey: %s (%s)", result.FailureSummary, result.RunDir)
	}
	if err := run.Scenario.WriteResult(WorldStatusPassed, ""); err != nil {
		t.Fatal(err)
	}
}

func runReleaseLifecycle(t *testing.T, source, candidate, extensionsDir string, upgrade bool) {
	t.Helper()
	image, metadata := releaseImage(t, source, katlosimage.RoleInstall, "install")
	var extensions releaseExtensions
	if !upgrade {
		composed := filepath.Join(extensionsDir, first(os.Getenv("KATL_FLAVOUR"), "standard"))
		var err error
		if extensions, err = readReleaseExtensions(composed); err != nil {
			t.Fatalf("compose the candidate's release extensions first with `go run ./cmd/katl-mkosi-artifacts compose-release-extensions %s %s` (see docs/development/releases.md): %v", image, composed, err)
		}
	}
	target, targetMetadata := releaseImage(t, candidate, katlosimage.RoleUpgrade, "upgrade")
	name := "release-install"
	if upgrade {
		name = "release-upgrade"
	}
	runReleaseJourney(t, name, source, releaseKatlctl(t, candidate), func(j *releaseJourney) error {
		ctx, result, katlctl, observe, cli, healthy, selection := j.ctx, j.result, j.katlctl, j.observe, j.cli, j.healthy, j.selection
		// The data volume mounts, through the runtime's own activation unit
		// rather than a copy installed into /etc that would shadow later
		// runtimes' units.
		volumeMounted := func(stage string) error {
			text, err := observe("findmnt --noheadings --output SOURCE --mountpoint /var/mnt/data >/dev/null && cat /var/mnt/data/marker && test ! -e /etc/systemd/system/katl-volumes-activate.service && systemctl show katl-volumes-activate.service -p FragmentPath --value")
			if err != nil || text != "release\n/usr/lib/systemd/system/katl-volumes-activate.service" {
				return fmt.Errorf("%s: data volume and activation unit = %q: %v", stage, text, err)
			}
			return nil
		}
		if _, err := observe("echo release > /var/mnt/data/marker && sync"); err != nil {
			return fmt.Errorf("write data volume marker: %w", err)
		}
		if err := volumeMounted("installed"); err != nil {
			return err
		}
		cli("initial-status", "node", "status", "cp-1", "--output", "json")
		original, err := selection()
		if err != nil {
			return err
		}
		machine, err := observe("cat /etc/machine-id")
		if err != nil {
			return err
		}
		boot, err := j.bootID()
		if err != nil {
			return err
		}
		cli("reboot", "node", "reboot", "cp-1", "--timeout", "5m")
		if err := healthy(metadata); err != nil {
			return err
		}
		rebooted, err := j.bootID()
		if err != nil || rebooted == boot {
			return fmt.Errorf("public reboot did not change boot identity: %v", err)
		}
		if upgrade {
			config := filepath.Join(result.RunDir, "katlctl", "enrollment", "cluster.yaml")
			cli("upgrade-plan", "node", "upgrade", "cp-1", "--config", config, "--artifact", target, "--flavour", first(targetMetadata.Flavour, "standard"), "--plan")
			planned, err := selection()
			if err != nil || planned.BootedGenerationID != original.BootedGenerationID || planned.DefaultGenerationID != original.DefaultGenerationID || planned.TargetBootGenerationID != "" || planned.TrialGenerationID != "" {
				return fmt.Errorf("plan changed current generation: %v", err)
			}
			plannedBoot, err := j.bootID()
			if err != nil || plannedBoot != rebooted {
				return fmt.Errorf("plan rebooted the node: %v", err)
			}
			cli("upgrade", "node", "upgrade", "cp-1", "--config", config, "--artifact", target, "--flavour", first(targetMetadata.Flavour, "standard"), "--timeout", "10m")
			if err := healthy(targetMetadata); err != nil {
				return err
			}
			active, err := selection()
			if err != nil || active.BootedGenerationID == original.BootedGenerationID {
				return fmt.Errorf("upgrade did not promote a new generation: %v", err)
			}
			// Verify the booted kernel independently of management success.
			kernel, err := observe("uname -r")
			if err != nil {
				return err
			}
			if targetMetadata.ExtensionRelease == nil || kernel != targetMetadata.ExtensionRelease.Target.Kernel.Release {
				return fmt.Errorf("booted kernel %q does not match release metadata", kernel)
			}
			if err := volumeMounted("upgraded"); err != nil {
				return err
			}
			// A generation the candidate applies carries extension records,
			// which the source release must still list and boot.
			desired := filepath.Join(filepath.Dir(config), "cluster.records.yaml")
			if err := writeInstalledConfig(j.installed, j.address, desired, map[string]any{"fileSets": map[string]any{
				"records": map[string]any{"files": []any{
					map[string]any{"path": "/etc/modprobe.d/90-katl-records.conf", "content": "options loop max_loop=64\n"},
				}},
			}}); err != nil {
				return err
			}
			cli("records-apply", "cluster", "apply", "--config", desired, "--node", "cp-1", "--mode", "next-boot")
			cli("records-reboot", "node", "reboot", "cp-1", "--timeout", "5m")
			if err := healthy(targetMetadata); err != nil {
				return err
			}
			applied, err := selection()
			if err != nil || applied.BootedGenerationID == active.BootedGenerationID {
				return fmt.Errorf("apply did not boot a new generation: %v", err)
			}
			recorded := applied.BootedGenerationID
			dir := "/var/lib/katl/generations/" + recorded
			if _, err := observe("test -s " + dir + "/extensions.json && grep -q writtenBy " + dir + "/spec.json"); err != nil {
				return fmt.Errorf("applied generation %s has no extension records: %w", recorded, err)
			}
			cli("rollback-select", "node", "generations", "select", original.BootedGenerationID, "cp-1")
			cli("rollback-reboot", "node", "reboot", "cp-1", "--timeout", "5m")
			if err := healthy(metadata); err != nil {
				return err
			}
			rolledBack, err := selection()
			if err != nil || rolledBack.BootedGenerationID != original.BootedGenerationID {
				return fmt.Errorf("rollback did not restore source generation: %v", err)
			}
			if err := volumeMounted("rolled back"); err != nil {
				return err
			}
			// The runtime that owns boot-move intents completes any intent it
			// finds, so this assertion needs a runtime that can read them but
			// cannot complete them: a release between the first reader and
			// this build. Delete the block when the upgrade baseline reaches
			// the first release with the owner.
			readerOnly, err := readerOnlyBaseline(metadata.Version, targetMetadata.Version, observe)
			if err != nil {
				return err
			}
			if readerOnly {
				if err := assertReaderOnlyKeepsIntent(t, ctx, result, katlctl, observe, rolledBack); err != nil {
					return err
				}
				if err := healthy(metadata); err != nil {
					return err
				}
			}
			listed, err := runKatlctlOutcome(j.t, ctx, result, katlctl, "records-list", "node", "generations", "list", "cp-1")
			if err != nil || !strings.Contains(string(listed), recorded) {
				return fmt.Errorf("source release does not list generation %s: %v:\n%s", recorded, err, listed)
			}
			cli("records-select", "node", "generations", "select", recorded, "cp-1")
			cli("records-select-reboot", "node", "reboot", "cp-1", "--timeout", "5m")
			if err := healthy(targetMetadata); err != nil {
				return err
			}
			if selected, err := selection(); err != nil || selected.BootedGenerationID != recorded {
				return fmt.Errorf("source release did not select generation %s: %v", recorded, err)
			}
			cli("return-select", "node", "generations", "select", original.BootedGenerationID, "cp-1")
			cli("return-reboot", "node", "reboot", "cp-1", "--timeout", "5m")
			if err := healthy(metadata); err != nil {
				return err
			}
		}
		finalSelection, err := selection()
		if err != nil || finalSelection.BootedGenerationID != original.BootedGenerationID {
			return fmt.Errorf("final boot selection differs from the source: %v", err)
		}
		persisted, err := observe("cat /etc/machine-id")
		if err != nil || persisted != machine {
			return fmt.Errorf("machine identity changed: %v", err)
		}
		cli("final-status", "node", "status", "cp-1", "--output", "json")
		if !upgrade {
			// The installed runtime is the candidate's, so its release
			// extensions must load on it. This runs last because the merge
			// and the loaded modules stay until the node stops.
			run := func(command string, stdin io.Reader) (string, error) {
				return releaseSSHInput(ctx, 5*time.Minute, j.key, j.address, command, stdin)
			}
			if err := loadReleaseExtensions(extensions, run, t.Logf); err != nil {
				return err
			}
		}
		return nil
	})
}

// TestReleaseNonReaderUpgrade upgrades a node from a published release that
// predates boot-move records straight to the candidate with the candidate
// katlctl: a failed upgrade returns to a manageable old release, and a
// promoted one can roll back to it.
func TestReleaseNonReaderUpgrade(t *testing.T) {
	source, metadata, target, targetMetadata := nonReaderReleases(t)

	runReleaseJourney(t, "release-nonreader-upgrade", source, releaseKatlctl(t, os.Getenv("KATL_VMTEST_RELEASE_DIR")), func(j *releaseJourney) error {
		gen0, err := nonReaderFailedUpgrade(j, metadata, target, targetMetadata)
		if err != nil {
			return err
		}

		// A healthy upgrade promotes, and the old release stays a rollback
		// target.
		config := filepath.Join(j.result.RunDir, "katlctl", "enrollment", "cluster.yaml")
		j.cli("upgrade", "node", "upgrade", "cp-1", "--config", config, "--artifact", target, "--flavour", first(targetMetadata.Flavour, "standard"), "--timeout", "15m")
		if err := j.healthy(targetMetadata); err != nil {
			return err
		}
		promoted, err := j.selection()
		if err != nil || promoted.BootedGenerationID == gen0 {
			return fmt.Errorf("upgrade did not promote a new generation: %v", err)
		}
		j.cli("rollback-select", "node", "generations", "select", gen0, "cp-1")
		j.cli("rollback-reboot", "node", "reboot", "cp-1", "--timeout", "5m")
		if err := j.healthy(metadata); err != nil {
			return err
		}
		if back, err := j.selection(); err != nil || back.BootedGenerationID != gen0 {
			return fmt.Errorf("rollback did not restore generation %s: %v", gen0, err)
		}
		if err := assertNonReaderRecords(j); err != nil {
			return err
		}
		j.cli("final-status", "node", "status", "cp-1")
		return nil
	})
}

// TestReleaseNonReaderUpgradeOldClient drives the same direct upgrade with the
// old release's own katlctl, which knows nothing of boot-move records. Only the
// node-side writer can keep the fallback readable on this path, so a failed
// upgrade must still return to a manageable old release, and a healthy one
// must still promote.
func TestReleaseNonReaderUpgradeOldClient(t *testing.T) {
	source, metadata, target, targetMetadata := nonReaderReleases(t)

	runReleaseJourney(t, "release-nonreader-upgrade-old-client", source, releaseKatlctl(t, source), func(j *releaseJourney) error {
		gen0, err := nonReaderFailedUpgrade(j, metadata, target, targetMetadata)
		if err != nil {
			return err
		}

		config := filepath.Join(j.result.RunDir, "katlctl", "enrollment", "cluster.yaml")
		j.cli("upgrade", "node", "upgrade", "cp-1", "--config", config, "--artifact", target, "--flavour", first(targetMetadata.Flavour, "standard"), "--timeout", "15m")
		if err := j.healthy(targetMetadata); err != nil {
			return err
		}
		if promoted, err := j.selection(); err != nil || promoted.BootedGenerationID == gen0 {
			return fmt.Errorf("upgrade did not promote a new generation: %v", err)
		}
		// Generation 0 stays bootable, so the candidate must still publish
		// the selection form the old release reads.
		return assertNonReaderRecords(j)
	})
}

// nonReaderReleases returns the non-reader source bundle and its install
// metadata, and the candidate's upgrade image and metadata.
func nonReaderReleases(t *testing.T) (source string, metadata katlosimage.ArtifactMetadata, target string, targetMetadata katlosimage.ArtifactMetadata) {
	t.Helper()
	if !DefaultOptions().Enabled {
		t.Skip("run with scripts/vmtest-run")
	}
	candidate := os.Getenv("KATL_VMTEST_RELEASE_DIR")
	if candidate == "" {
		t.Skip("set KATL_VMTEST_RELEASE_DIR to a verified production bundle")
	}
	source = os.Getenv("KATL_VMTEST_NONREADER_RELEASE_DIR")
	if source == "" {
		t.Fatal("KATL_VMTEST_NONREADER_RELEASE_DIR is required: a verified bundle of a release before " + generation.FirstBootMoveReader.String())
	}
	_, metadata = releaseImage(t, source, katlosimage.RoleInstall, "install")
	if generation.ReadsBootMoves(metadata.Version) {
		t.Fatalf("KATL_VMTEST_NONREADER_RELEASE_DIR holds %s, which reads boot-move records", metadata.Version)
	}
	target, targetMetadata = releaseImage(t, candidate, katlosimage.RoleUpgrade, "upgrade")
	return source, metadata, target, targetMetadata
}

// nonReaderFailedUpgrade runs a faulted direct upgrade with the journey's
// katlctl and requires the node to report the failure and return to the old
// release on its original generation, which it returns. The old release must
// then read its records, stay manageable and reboot.
func nonReaderFailedUpgrade(j *releaseJourney, metadata katlosimage.ArtifactMetadata, target string, targetMetadata katlosimage.ArtifactMetadata) (string, error) {
	original, err := j.selection()
	if err != nil {
		return "", err
	}
	gen0 := original.BootedGenerationID

	config := filepath.Join(j.result.RunDir, "katlctl", "enrollment", "cluster.yaml")
	fault := filepath.Join(filepath.Dir(config), "cluster.fault.yaml")
	if err := writeNonReaderFaultConfig(j.installed, j.address, fault); err != nil {
		return "", err
	}
	failed, err := runKatlctlOutcome(j.t, j.ctx, j.result, j.katlctl, "upgrade-failed",
		"node", "upgrade", "cp-1", "--config", fault, "--apply-config", "--artifact", target, "--flavour", first(targetMetadata.Flavour, "standard"), "--timeout", "15m")
	if err == nil || !strings.Contains(string(failed)+err.Error(), "upgrade result: failed; health failed") {
		return "", fmt.Errorf("faulted upgrade = %v:\n%s\nwant 'upgrade result: failed; health failed'", err, failed)
	}
	if err := j.healthy(metadata); err != nil {
		return "", fmt.Errorf("after the failed upgrade: %w", err)
	}
	if back, err := j.selection(); err != nil || back.BootedGenerationID != gen0 {
		return "", fmt.Errorf("failed upgrade did not return to generation %s: %v", gen0, err)
	}
	if err := assertNonReaderRecords(j); err != nil {
		return "", err
	}

	j.cli("failed-status", "node", "status", "cp-1")
	j.cli("failed-generations", "node", "generations", "list", "cp-1")
	failedBoot, err := j.bootID()
	if err != nil {
		return "", err
	}
	j.cli("failed-reboot", "node", "reboot", "cp-1", "--timeout", "5m")
	if err := j.healthy(metadata); err != nil {
		return "", err
	}
	if next, err := j.bootID(); err != nil || next == failedBoot {
		return "", fmt.Errorf("reboot after the failed upgrade did not change boot identity: %v", err)
	}
	if err := assertNonReaderRecords(j); err != nil {
		return "", err
	}
	return gen0, nil
}

// assertNonReaderRecords checks, on a node running a release before the first
// boot-move reader, that the selection carries no boot-move field and that
// the release never failed to read its boot records.
func assertNonReaderRecords(j *releaseJourney) error {
	selection, err := j.rawSelection()
	if err != nil {
		return err
	}
	if strings.Contains(selection, "revision") || strings.Contains(selection, "spentRecoveryTrialID") {
		return fmt.Errorf("selection carries a boot-move field:\n%s", selection)
	}
	journal, err := j.observe("journalctl --no-pager -o cat | grep -E 'unknown field|cannot read boot-move records' || true")
	if err != nil {
		return err
	}
	if journal != "" {
		return fmt.Errorf("journal reports unreadable boot records:\n%s", journal)
	}
	return nil
}

// writeNonReaderFaultConfig writes the installed config with a host
// configuration that cannot apply, so the upgrade passes preflight and the
// upgraded candidate fails boot health.
func writeNonReaderFaultConfig(installed, address, fault string) error {
	return writeInstalledConfig(installed, address, fault, map[string]any{"sysfs": []any{
		map[string]any{"path": "/sys/module/katl_nonreader_missing/parameters/never", "value": "1"},
	}})
}

// writeInstalledConfig writes the installed config with the node's management
// address and the given host configuration. The enrollment config cannot serve
// as the base: applying it would also change the endpoint, system disk, kernel
// and volumes the node was installed with, which preflight rejects.
func writeInstalledConfig(installed, address, out string, hostConfiguration map[string]any) error {
	data, err := os.ReadFile(installed)
	if err != nil {
		return err
	}
	var config map[string]any
	if err := yaml.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("installed config: %w", err)
	}
	spec, _ := config["spec"].(map[string]any)
	nodes, _ := spec["nodes"].([]any)
	var node map[string]any
	for _, item := range nodes {
		if candidate, ok := item.(map[string]any); ok && candidate["name"] == "cp-1" {
			node = candidate
		}
	}
	if node == nil {
		return fmt.Errorf("installed config %s has no node cp-1", installed)
	}
	node["management"] = map[string]any{"address": address}
	node["hostConfiguration"] = hostConfiguration
	desired, err := yaml.Marshal(config)
	if err != nil {
		return err
	}
	return os.WriteFile(out, desired, 0o600)
}

func releaseSSH(ctx context.Context, key, address, command string) (string, error) {
	return releaseSSHInput(ctx, 15*time.Second, key, address, command, nil)
}

func releaseSSHInput(ctx context.Context, timeout time.Duration, key, address, command string, stdin io.Reader) (string, error) {
	probe, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ssh := exec.CommandContext(probe, "ssh", "-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "ConnectTimeout=5", "-i", key, "root@"+address, command)
	ssh.Stdin = stdin
	output, err := ssh.Output()
	return strings.TrimSpace(string(output)), err
}

// readerOnlyBaseline reports whether the runtime of the baseline release reads
// boot-move records without owning their completion. It must be a release
// before the candidate that still ships the legacy boot-deadline unit, which
// only the intent owner removes.
func readerOnlyBaseline(baseline, candidate string, observe func(string) (string, error)) (bool, error) {
	if !generation.ReadsBootMoves(baseline) {
		return false, nil
	}
	baselineVersion, err := releaseversion.Parse(baseline)
	if err != nil {
		return false, nil
	}
	candidateVersion, err := releaseversion.Parse(candidate)
	if err != nil || baselineVersion.Base().Compare(candidateVersion.Base()) >= 0 {
		return false, nil
	}
	unit, err := observe("systemctl cat katl-boot-deadman.service")
	if err != nil {
		return false, fmt.Errorf("read the baseline boot deadline unit: %w", err)
	}
	return strings.Contains(unit, "ConditionPathExists=/run/katl/boot-health/pending"), nil
}

// assertReaderOnlyKeepsIntent plants a boot-move intent on a reader-only
// runtime and requires it to leave the intent and the selection alone, fail
// boot health and refuse managed reboots. It removes the intent and reboots
// before returning.
func assertReaderOnlyKeepsIntent(t *testing.T, ctx context.Context, result Result, katlctl katlctlRunner, observe func(string) (string, error), current generation.BootSelectionRecord) error {
	t.Helper()
	const intentPath = "/var/lib/katl/boot/move-intent.json"
	bootID, err := observe("cat /proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	intent := string(plantedBootMoveIntent(t, "vmtest-reader-only-intent", bootID, current, current))
	if _, err := observe("printf '%s' '" + intent + "' > " + intentPath + " && sync"); err != nil {
		return fmt.Errorf("plant boot-move intent: %w", err)
	}
	selectionBefore, err := observe("cat /var/lib/katl/boot/selection.json")
	if err != nil {
		return err
	}
	if _, err := observe("systemd-run --quiet --collect --on-active=1s systemctl reboot --no-block"); err != nil {
		return fmt.Errorf("reboot with a planted intent: %w", err)
	}
	deadline, stop := context.WithTimeout(ctx, 5*time.Minute)
	defer stop()
	for {
		if next, err := observe("cat /proc/sys/kernel/random/boot_id"); err == nil && next != bootID {
			break
		}
		select {
		case <-deadline.Done():
			return fmt.Errorf("node did not reboot with the planted intent: %w", deadline.Err())
		case <-time.After(2 * time.Second):
		}
	}

	// The reader-only runtime still activates the generation, but it cannot
	// complete the intent, so boot health fails and nothing changes.
	for {
		if _, err := observe("systemctl is-failed --quiet katl-boot-health.service"); err == nil {
			break
		}
		select {
		case <-deadline.Done():
			return fmt.Errorf("katl-boot-health.service did not fail with the planted intent: %w", deadline.Err())
		case <-time.After(2 * time.Second):
		}
	}
	activation, err := observe("systemctl show katl-generation-activate.service --property=Result --value")
	if err != nil || activation != "success" {
		return fmt.Errorf("generation activation result = %q with the planted intent: %v", activation, err)
	}
	if got, err := observe("cat /var/lib/katl/boot/selection.json"); err != nil || got != selectionBefore {
		return fmt.Errorf("reader-only runtime changed the boot selection: %v", err)
	}
	if got, err := observe("cat " + intentPath); err != nil || got != intent {
		return fmt.Errorf("reader-only runtime changed the boot-move intent: %v", err)
	}
	if _, err := observe("systemctl start katlc-agent.service"); err != nil {
		return fmt.Errorf("start the management agent: %w", err)
	}
	if _, err := runKatlctlOutcome(t, ctx, result, katlctl, "reboot-refused-by-intent", "node", "reboot", "cp-1", "--timeout", "1m"); err == nil {
		return fmt.Errorf("managed reboot was accepted while an unreadable boot-move intent exists")
	}

	if _, err := observe("rm -- " + intentPath); err != nil {
		return fmt.Errorf("remove the planted intent: %w", err)
	}
	runKatlctl(t, ctx, result, katlctl, "reboot-after-intent-removed", "node", "reboot", "cp-1", "--timeout", "5m")
	return nil
}
