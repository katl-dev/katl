package systemdisk

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/systemdunit"
)

const (
	// VolumeCrypttab is the generation's list of the data volumes to unlock.
	VolumeCrypttab = "/etc/katl/volumes.crypttab"

	unlockCrypttab      = "katl.crypttab"
	cryptsetupGenerator = "/usr/lib/systemd/system-generators/systemd-cryptsetup-generator"
	unlockWaitDropIn    = "50-katl-unlock-wait.conf"
	// consolePromptUnit is the stock unit that asks on /dev/console, and
	// monitorPromptUnit asks on the virtual terminal a monitor shows.
	consolePromptUnit = "systemd-ask-password-console.service"
	monitorPromptUnit = "katl-unlock-console.service"
	monitorPromptDrop = "50-katl-monitor-prompt.conf"
)

var cryptsetupUnit = CryptsetupUnit(disk.StateMapping)

// CryptsetupUnit names the unit that systemd's cryptsetup generator writes to
// open mapping, which holds no characters beyond those a volume name may.
func CryptsetupUnit(mapping string) string {
	return "systemd-cryptsetup@" + strings.ReplaceAll(mapping, "-", `\x2d`) + ".service"
}

// stateDevice returns the device to mount at /var and whether it has to be
// unlocked first. The partition's header is the only record of whether state
// is encrypted.
func stateDevice(boot Boot, state Partition) (string, bool, error) {
	content, err := stateContent(boot, state)
	if err != nil {
		return "", false, &Failure{
			Summary:  "KatlOS could not read its state partition",
			Cause:    err.Error(),
			Guidance: "Do not format the partition. Reboot the node and check its disk. If the partition header is damaged, reinstall the node and restore from backup.",
		}
	}

	switch content {
	case discovery.ContentFilesystem:
		return state.DevicePath(), false, nil
	case discovery.ContentLocked:
		return disk.StateMappingPath, true, nil
	default:
		return "", false, &Failure{
			Summary:  "KatlOS cannot use its state partition",
			Cause:    fmt.Sprintf("partition %s holds neither a filesystem nor a LUKS2 volume (%s)", state.Name, content),
			Guidance: "Do not format the partition. If its contents were damaged or replaced, reinstall the node and restore from backup.",
		}
	}
}

// unlockGuidance blames kernel arguments only when the command line carries
// some for cryptsetup.
func unlockGuidance(cmdline string) string {
	for _, argument := range strings.Fields(cmdline) {
		if strings.HasPrefix(argument, "luks") || strings.HasPrefix(argument, "rd.luks") {
			return "Remove the luks= kernel arguments added to the boot entry, then reboot."
		}
	}
	return "Do not format the partition. Reboot the node. If it fails again, reinstall the node and restore from backup."
}

// stateContent probes the partition itself, because udev's database is not a
// generator's to rely on.
func stateContent(boot Boot, state Partition) (discovery.Content, error) {
	node, err := state.Node()
	if err != nil {
		return "", err
	}
	output, err := boot.run(nil, "blkid", "--probe", "--match-tag", "TYPE", "--match-tag", "VERSION", "--output", "export", node)
	// blkid exits 2 when it finds no signature, and also when it cannot open
	// the device, which it then reports on standard error.
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 2 && len(exit.Stderr) == 0 {
		return discovery.ContentUninitialised, nil
	}
	if err != nil {
		return "", fmt.Errorf("probe %s: %w", node, err)
	}
	var partition discovery.BlockDevice
	for _, line := range strings.Split(string(output), "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "TYPE":
			partition.FilesystemSignature = value
		case "VERSION":
			partition.FilesystemVersion = value
		}
	}
	return discovery.PartitionContent(partition), nil
}

// writeUnlocks has systemd's cryptsetup generator write the units that open
// state, when it is encrypted, and the generation's data volumes. stateErr
// reports that state cannot be unlocked; volumesErr concerns only data
// volumes and must not stop the boot.
//
// The state line has no headless or try-empty-password option, so that a node
// whose TPM cannot unseal asks for the recovery key at its console.
func writeUnlocks(dir string, boot Boot, state *Partition) (stateErr, volumesErr error) {
	var lines strings.Builder
	if state != nil {
		fmt.Fprintf(&lines, "%s %s - luks,tpm2-device=auto,tries=0\n", disk.StateMapping, state.DevicePath())
	}
	volumes, volumesErr := volumeUnlocks(boot)
	lines.WriteString(volumes)
	if lines.Len() == 0 {
		return nil, volumesErr
	}

	runErr := runCryptsetupGenerator(dir, boot, lines.String())
	if state == nil {
		return nil, errors.Join(volumesErr, runErr)
	}
	// The generator succeeds without writing anything when the kernel command
	// line disables it, which would leave var.mount waiting for the mapping.
	if _, err := os.Stat(filepath.Join(dir, cryptsetupUnit)); err != nil {
		if runErr != nil {
			return runErr, volumesErr
		}
		return fmt.Errorf("systemd-cryptsetup-generator wrote no %s: %w", cryptsetupUnit, err), volumesErr
	}
	volumesErr = errors.Join(volumesErr, runErr)
	// The console wait for a recovery key has no limit, so the settle target's
	// job timeout, which runs from the start of boot, would give up during it.
	// Management would then admit mutations before boot health has run.
	if err := writeDropIn(dir, systemdunit.BootHealthSettledTarget, unlockWaitDropIn, "[Unit]\nJobTimeoutSec=infinity\n"); err != nil {
		return err, volumesErr
	}
	// /dev/console is not the foreground virtual terminal, so a prompt asked
	// there is also asked on the one a monitor shows.
	return writeDropIn(dir, consolePromptUnit, monitorPromptDrop, "[Unit]\nWants="+monitorPromptUnit+"\n"), volumesErr
}

func writeDropIn(dir, unit, name, content string) error {
	dropIns := filepath.Join(dir, unit+".d")
	if err := os.MkdirAll(dropIns, 0o755); err != nil {
		return fmt.Errorf("create %s drop-in directory: %w", unit, err)
	}
	if err := os.WriteFile(filepath.Join(dropIns, name), []byte(content), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

// volumeUnlocks returns the crypttab lines of the active generation's data
// volumes. There are none before the generation's confext is active.
func volumeUnlocks(boot Boot) (string, error) {
	if boot.VolumeCrypttab == "" {
		return "", nil
	}
	data, err := os.ReadFile(boot.VolumeCrypttab)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the data volumes to unlock: %w", err)
	}
	return string(data), nil
}

func runCryptsetupGenerator(dir string, boot Boot, lines string) error {
	crypttab := filepath.Join(dir, unlockCrypttab)
	if err := os.WriteFile(crypttab, []byte(lines), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", unlockCrypttab, err)
	}
	if _, err := boot.run([]string{"SYSTEMD_CRYPTTAB=" + crypttab}, cryptsetupGenerator, dir); err != nil {
		return fmt.Errorf("run systemd-cryptsetup-generator: %w", err)
	}
	return nil
}

// mountedState identifies the state partition behind the mounted /var, which
// is either that partition or the mapping that unlocked it.
func mountedState(sysfs string, device Device) (state Partition, unlocked bool, err error) {
	dir := filepath.Join(sysfs, "dev/block", fmt.Sprintf("%d:%d", device.Major, device.Minor))
	name, err := os.ReadFile(filepath.Join(dir, "dm/name"))
	if errors.Is(err, os.ErrNotExist) {
		state, err = partitionOf(sysfs, device)
		return state, false, err
	}
	if err != nil {
		return Partition{}, false, fmt.Errorf("read the mapping name of %d:%d: %w", device.Major, device.Minor, err)
	}
	if got := strings.TrimSpace(string(name)); got != disk.StateMapping {
		return Partition{}, false, fmt.Errorf("%d:%d is the mapping %s, not %s", device.Major, device.Minor, got, disk.StateMapping)
	}

	slaves, err := os.ReadDir(filepath.Join(dir, "slaves"))
	if err != nil {
		return Partition{}, false, fmt.Errorf("list the devices below %s: %w", disk.StateMapping, err)
	}
	if len(slaves) != 1 {
		return Partition{}, false, fmt.Errorf("%s is on %d devices, want 1", disk.StateMapping, len(slaves))
	}
	below, err := filepath.EvalSymlinks(filepath.Join(dir, "slaves", slaves[0].Name()))
	if err != nil {
		return Partition{}, false, fmt.Errorf("resolve the device below %s: %w", disk.StateMapping, err)
	}
	partition, err := isPartition(below)
	if err != nil {
		return Partition{}, false, err
	}
	if !partition {
		return Partition{}, false, fmt.Errorf("%s is on %s, which is not a disk partition", disk.StateMapping, filepath.Base(below))
	}
	state, err = readPartition(sysfs, below)
	return state, true, err
}

func (boot Boot) run(env []string, name string, args ...string) ([]byte, error) {
	if boot.Run != nil {
		return boot.Run(env, name, args...)
	}
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	output, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	return output, err
}
