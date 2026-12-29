package systemdisk

import (
	"path/filepath"
	"testing"
)

func TestReadStateVolume(t *testing.T) {
	const mappingMinor, runningStateMinor = 40, 16 + 4
	for _, test := range []struct {
		name string
		// mappingUUID is the device-mapper UUID of the mapping on /var, empty
		// when /var is the partition itself.
		mappingUUID string
		wantUUID    string
		wantError   bool
	}{
		{name: "plaintext"},
		{name: "LUKS2", mappingUUID: "CRYPT-LUKS2-0f6b0f3e6a434f0a9d1c3b6f1c2d4e5a-katl-state", wantUUID: "0f6b0f3e-6a43-4f0a-9d1c-3b6f1c2d4e5a"},
		{name: "plain dm-crypt", mappingUUID: "CRYPT-PLAIN-katl-state", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			sysfs := twoKatlDisks(t)
			device := sysfs.device(runningStateMinor)
			if test.mappingUUID != "" {
				sysfs.addMapping(t, "katl-state", mappingMinor, runningStateMinor)
				mustWrite(t, filepath.Join(sysfs.root, "devices/virtual/block/dm-0/dm/uuid"), test.mappingUUID+"\n")
				device = sysfs.device(mappingMinor)
			}

			volume, err := readStateVolume(sysfs.root, device)

			if test.wantError {
				if err == nil {
					t.Fatalf("readStateVolume() = %+v, want an error", volume)
				}
				return
			}
			if err != nil {
				t.Fatalf("readStateVolume() error = %v", err)
			}
			if volume.LUKSUUID != test.wantUUID || volume.Encrypted() != (test.wantUUID != "") || volume.Partition.DevicePath() != "/dev/disk/by-diskseq/9-part4" {
				t.Fatalf("readStateVolume() = %+v (%s)", volume, volume.Partition.DevicePath())
			}
		})
	}
}
