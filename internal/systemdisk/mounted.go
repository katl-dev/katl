package systemdisk

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// StateVolume is what backs the mounted /var.
type StateVolume struct {
	Partition Partition
	// LUKSUUID identifies the LUKS2 header the state partition was unlocked
	// from, and is empty when state is not encrypted.
	LUKSUUID string
}

// Encrypted reports whether /var is on an unlocked LUKS2 volume.
func (v StateVolume) Encrypted() bool { return v.LUKSUUID != "" }

// MountedStateVolume reads what backs /var below root from the running
// kernel, never from configuration.
func MountedStateVolume(root string) (StateVolume, error) {
	var info unix.Stat_t
	if err := unix.Stat(filepath.Join(root, "var"), &info); err != nil {
		return StateVolume{}, fmt.Errorf("stat the mounted /var: %w", err)
	}
	device := uint64(info.Dev)
	return readStateVolume(filepath.Join(root, "sys"), Device{Major: unix.Major(device), Minor: unix.Minor(device)})
}

func readStateVolume(sysfs string, device Device) (StateVolume, error) {
	partition, unlocked, err := mountedState(sysfs, device)
	if err != nil {
		return StateVolume{}, err
	}
	volume := StateVolume{Partition: partition}
	if !unlocked {
		return volume, nil
	}
	// The kernel names the mapping's header type and UUID in
	// CRYPT-LUKS2-<uuid without dashes>-<mapping name>.
	uuid, err := os.ReadFile(filepath.Join(sysfs, "dev/block", fmt.Sprintf("%d:%d", device.Major, device.Minor), "dm/uuid"))
	if err != nil {
		return StateVolume{}, fmt.Errorf("read the mapping UUID of %d:%d: %w", device.Major, device.Minor, err)
	}
	digits, ok := strings.CutPrefix(strings.TrimSpace(string(uuid)), "CRYPT-LUKS2-")
	digits, _, found := strings.Cut(digits, "-")
	if !ok || !found || len(digits) != 32 {
		return StateVolume{}, fmt.Errorf("/var is on a mapping that is not LUKS2: %s", strings.TrimSpace(string(uuid)))
	}
	volume.LUKSUUID = strings.Join([]string{digits[:8], digits[8:12], digits[12:16], digits[16:20], digits[20:]}, "-")
	return volume, nil
}
