package systemdisk

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/installer/discovery"
)

const (
	// stateMapping names the device-mapper mapping of unlocked state.
	stateMapping     = "katl-state"
	stateMappingPath = "/dev/mapper/" + stateMapping

	stateCrypttab       = "katl-state.crypttab"
	cryptsetupGenerator = "/usr/lib/systemd/system-generators/systemd-cryptsetup-generator"
	cryptsetupUnit      = "systemd-cryptsetup@katl\\x2dstate.service"
)

// stateDevice returns the device to mount at /var. The partition's header is
// the only record of whether state is encrypted. An encrypted partition also
// gets the unit that unlocks it written to dir.
func stateDevice(dir string, boot Boot, state Partition) (string, error) {
	content, err := stateContent(boot, state)
	if err != nil {
		return "", &Failure{
			Summary:  "KatlOS could not read its state partition",
			Cause:    err.Error(),
			Guidance: "Do not format the partition. Reboot the node and check its disk. If the partition header is damaged, reinstall the node and restore from backup.",
		}
	}

	switch content {
	case discovery.ContentFilesystem:
		return state.DevicePath(), nil
	case discovery.ContentLocked:
		if err := writeUnlock(dir, boot, state); err != nil {
			return "", &Failure{
				Summary:  "KatlOS could not set up the unlocking of its encrypted state partition",
				Cause:    err.Error(),
				Guidance: "Remove any luks= kernel arguments added to the boot entry, then reboot.",
			}
		}
		return stateMappingPath, nil
	default:
		return "", &Failure{
			Summary:  "KatlOS cannot use its state partition",
			Cause:    fmt.Sprintf("partition %s holds neither a filesystem nor a LUKS2 volume (%s)", state.Name, content),
			Guidance: "Do not format the partition. If its contents were damaged or replaced, reinstall the node and restore from backup.",
		}
	}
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

// writeUnlock has systemd's cryptsetup generator write the unit that opens
// state. The crypttab has no headless or try-empty-password option, so that a
// node whose TPM cannot unseal asks for the recovery key at its console.
func writeUnlock(dir string, boot Boot, state Partition) error {
	crypttab := filepath.Join(dir, stateCrypttab)
	line := fmt.Sprintf("%s %s - luks,tpm2-device=auto,tries=0\n", stateMapping, state.DevicePath())
	if err := os.WriteFile(crypttab, []byte(line), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", stateCrypttab, err)
	}
	if _, err := boot.run([]string{"SYSTEMD_CRYPTTAB=" + crypttab}, cryptsetupGenerator, dir); err != nil {
		return fmt.Errorf("run systemd-cryptsetup-generator: %w", err)
	}
	// The generator succeeds without writing anything when the kernel command
	// line disables it, which would leave var.mount waiting for the mapping.
	if _, err := os.Stat(filepath.Join(dir, cryptsetupUnit)); err != nil {
		return fmt.Errorf("systemd-cryptsetup-generator wrote no %s: %w", cryptsetupUnit, err)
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
	if got := strings.TrimSpace(string(name)); got != stateMapping {
		return Partition{}, false, fmt.Errorf("%d:%d is the mapping %s, not %s", device.Major, device.Minor, got, stateMapping)
	}

	slaves, err := os.ReadDir(filepath.Join(dir, "slaves"))
	if err != nil {
		return Partition{}, false, fmt.Errorf("list the devices below %s: %w", stateMapping, err)
	}
	if len(slaves) != 1 {
		return Partition{}, false, fmt.Errorf("%s is on %d devices, want 1", stateMapping, len(slaves))
	}
	below, err := filepath.EvalSymlinks(filepath.Join(dir, "slaves", slaves[0].Name()))
	if err != nil {
		return Partition{}, false, fmt.Errorf("resolve the device below %s: %w", stateMapping, err)
	}
	partition, err := isPartition(below)
	if err != nil {
		return Partition{}, false, err
	}
	if !partition {
		return Partition{}, false, fmt.Errorf("%s is on %s, which is not a disk partition", stateMapping, filepath.Base(below))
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
