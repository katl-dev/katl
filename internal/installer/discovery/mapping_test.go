package discovery

import (
	"errors"
	"strings"
	"testing"
)

// A wipe of a disk or partition with an open mapping fails part way on a busy
// device, so selecting one is refused and names the mapping.
func TestOpenMappingRefusesSelection(t *testing.T) {
	partition := BlockDevice{
		Path: "/dev/vdb1", Type: DevicePartition,
		Partitions: []BlockDevice{{Path: "/dev/mapper/old", Type: DeviceCrypt}},
	}
	facts := HardwareFacts{BlockDevices: []BlockDevice{{Path: "/dev/vdb", Type: DeviceDisk, SizeBytes: 64 << 30, Partitions: []BlockDevice{partition}}}}

	_, diskErr := MatchTargetDisk(facts, TargetDiskSelector{Name: "/dev/vdb"})
	partitionErr := ValidatePartitionSafety(facts, partition)

	for _, err := range []error{diskErr, partitionErr} {
		if !errors.Is(err, ErrUnsafeTargetDisk) || !strings.Contains(err.Error(), "/dev/mapper/old") {
			t.Errorf("error = %v, want a refusal naming /dev/mapper/old", err)
		}
	}
}
