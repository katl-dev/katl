package agent

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/systemdisk"
	"github.com/katl-dev/katl/internal/workstationtest"
	"golang.org/x/sys/unix"
)

const (
	espType   = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"
	rootType  = "4f68bce3-e8cd-4db1-96e7-fbcaf984b709"
	stateType = "0fc63daf-8483-4772-8e79-3d69d8477de4"
)

type hostPartition struct {
	number         int
	label, uuid, t string
}

type hostDisk struct {
	name       string
	seq        uint64
	partitions []hostPartition
}

// hostDisks models the block devices of a node: a sysfs tree that
// systemdisk.Resolve reads, and lsblk and blkid answers for the same disks
// whether addressed by kernel name or by diskseq.
type hostDisks struct {
	// devRoot, when set, is the executor root the device paths are under; a path
	// outside it is not a block device.
	devRoot string
	sysfs   string
	disks   []hostDisk
	calls   []string
}

// newHostDisks attaches disks in order, giving disk i minors 16*i to 16*i+15.
func newHostDisks(t *testing.T, disks ...hostDisk) *hostDisks {
	t.Helper()
	sysfs := t.TempDir()
	for i, disk := range disks {
		diskDir := filepath.Join(sysfs, "devices/virtual/block", disk.name)
		writeTestFile(t, filepath.Join(diskDir, "diskseq"), fmt.Sprintf("%d\n", disk.seq))
		for _, partition := range disk.partitions {
			name := fmt.Sprintf("%s%d", disk.name, partition.number)
			dir := filepath.Join(diskDir, name)
			minor := 16*i + partition.number
			writeTestFile(t, filepath.Join(dir, "partition"), fmt.Sprintf("%d\n", partition.number))
			writeTestFile(t, filepath.Join(dir, "uevent"), fmt.Sprintf("MAJOR=253\nMINOR=%d\nDEVNAME=%s\nDEVTYPE=partition\nPARTN=%d\nPARTNAME=%s\nPARTUUID=%s\n", minor, name, partition.number, partition.label, partition.uuid))
			for _, link := range []string{filepath.Join("dev/block", fmt.Sprintf("253:%d", minor)), filepath.Join("class/block", name)} {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(sysfs, link)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(dir, filepath.Join(sysfs, link)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	return &hostDisks{sysfs: sysfs, disks: disks}
}

// booted resolves the system disk as the agent does, with / backed by the
// given partition of disk index.
func (h *hostDisks) booted(index, partition int) func() (systemdisk.Layout, error) {
	return func() (systemdisk.Layout, error) {
		return systemdisk.Resolve(h.sysfs, 253, uint32(16*index+partition), true)
	}
}

func (h *hostDisks) mountRoot(t *testing.T, root string, part int) {
	t.Helper()
	var stat unix.Stat_t
	if err := unix.Stat(root, &stat); err != nil {
		t.Fatal(err)
	}
	mounted := fmt.Sprintf("%d:%d", unix.Major(uint64(stat.Dev)), unix.Minor(uint64(stat.Dev)))
	if err := os.Symlink(filepath.Join(h.sysfs, "devices/virtual/block", h.disks[0].name, fmt.Sprintf("%s%d", h.disks[0].name, part)), filepath.Join(h.sysfs, "dev/block", mounted)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(h.sysfs, filepath.Join(root, "sys")); err != nil {
		t.Fatal(err)
	}
}

func testBootRootImage() []byte {
	image := make([]byte, 4096)
	copy(image, "hsqs")
	binary.LittleEndian.PutUint64(image[40:48], 96)
	return image
}

func writeTestBootDisk(t *testing.T, root, partUUID string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, "dev/vda1")); err == nil {
		return
	}
	host := newHostDisks(t, hostDisk{"vda", 17, []hostPartition{
		{1, "KATL_ROOT_A", partUUID, rootType},
		{2, "KATL_ESP", "esp-partuuid", espType},
		{3, "KATL_STATE", "state-partuuid", stateType},
	}})
	host.mountRoot(t, root, 1)
	writeTestFile(t, filepath.Join(root, "dev/vda1"), string(testBootRootImage()))
}

func (h *hostDisks) run(_ context.Context, argv []string, _ func(int)) ToolResult {
	h.calls = append(h.calls, strings.Join(argv, " "))
	device := argv[len(argv)-1]
	if h.devRoot != "" {
		if !strings.HasPrefix(device, h.devRoot+"/") {
			device = "unrooted:" + device
		} else {
			device = strings.TrimPrefix(device, h.devRoot)
		}
	}
	switch argv[0] {
	case "lsblk":
		for _, disk := range h.disks {
			if device != "/dev/"+disk.name && device != fmt.Sprintf("/dev/disk/by-diskseq/%d", disk.seq) {
				continue
			}
			// lsblk lists the disk, its partitions and the devices stacked on
			// them as one flat array when no tree column is selected, as
			// util-linux 2.42 prints for
			// lsblk --json --output PARTN,PKNAME,PARTUUID,PARTTYPE DISK.
			rows := []string{`{"partn": null, "pkname": null, "partuuid": null, "parttype": null}`}
			for _, partition := range disk.partitions {
				rows = append(rows, fmt.Sprintf(`{"partn": %d, "pkname": %q, "partuuid": %q, "parttype": %q}`, partition.number, disk.name, partition.uuid, partition.t))
			}
			// A partitioned array assembled on the disk's partitions.
			rows = append(rows, `{"partn": null, "pkname": "`+disk.name+`1", "partuuid": null, "parttype": null}`,
				`{"partn": 1, "pkname": "md0", "partuuid": "stacked-part", "parttype": "`+rootType+`"}`)
			return ToolResult{Stdout: []byte("{\n   \"blockdevices\": [\n      " + strings.Join(rows, ",") + "\n   ]\n}\n")}
		}
		return ToolResult{ExitStatus: 32, Stderr: []byte(device + ": not a block device")}
	case "blkid":
		var matches []string
		for _, disk := range h.disks {
			for _, partition := range disk.partitions {
				if strings.Contains(strings.Join(argv, " "), "PARTUUID="+partition.uuid) {
					matches = append(matches, fmt.Sprintf("/dev/%s%d", disk.name, partition.number))
				}
			}
		}
		if len(matches) == 0 {
			return ToolResult{ExitStatus: 2}
		}
		return ToolResult{Stdout: []byte(strings.Join(matches, "\n") + "\n")}
	default:
		return ToolResult{}
	}
}

func katlHostDisk(name string, seq uint64, prefix string) hostDisk {
	return hostDisk{name: name, seq: seq, partitions: []hostPartition{
		{1, "KATL_ESP", prefix + "-esp", espType},
		{2, "KATL_ROOT_A", prefix + "-root-a", rootType},
		{3, "KATL_ROOT_B", prefix + "-root-b", rootType},
		{4, "KATL_STATE", prefix + "-state", stateType},
	}}
}

func TestFindRootSlots(t *testing.T) {
	// The decoy is an earlier install, attached first so that a lookup by
	// label or by first match reaches it before the running install.
	decoy := katlHostDisk("vda", 3, "old")
	system := katlHostDisk("vdb", 7, "new")
	// An upgraded node's slots carry sysupdate labels rather than the
	// install's.
	upgraded := katlHostDisk("vdb", 7, "new")
	upgraded.partitions[1].label, upgraded.partitions[2].label = "_empty", "katl_1"

	t.Run("beside a decoy Katl disk", func(t *testing.T) {
		for _, disk := range []hostDisk{system, upgraded} {
			host := newHostDisks(t, decoy, disk)
			executor := &Executor{RunTool: host.run, volumeDevices: volumeDevices{bootedDisk: host.booted(1, 3)}}

			slots, err := executor.findRootSlots(context.Background(), "new-root-b")
			if err != nil {
				t.Fatalf("findRootSlots() error = %v", err)
			}
			if slots.Disk != "/dev/disk/by-diskseq/7" || slots.ActivePart != 3 || slots.InactivePart != 2 || slots.InactivePartUUID != "new-root-a" {
				t.Fatalf("findRootSlots() = %+v, want slots 3 and 2 of /dev/disk/by-diskseq/7", slots)
			}
			if node, err := slots.Inactive.Node(); err != nil || node != "/dev/vdb2" {
				t.Fatalf("inactive slot node = %q, %v; want /dev/vdb2", node, err)
			}
		}
	})

	for _, test := range []struct {
		name   string
		disks  []hostDisk
		system int // index of the disk holding the running root, partition 2
		active string
		want   string
	}{
		{
			// The generation's root exists only on the decoy disk, so the
			// node is not running the generation it would upgrade from.
			name:   "generation root on decoy disk",
			disks:  []hostDisk{decoy, system},
			system: 1,
			active: "old-root-a",
			want:   "the running root vdb2 has PARTUUID new-root-a, but the current generation records old-root-a",
		},
		{
			name: "clone of running root",
			disks: []hostDisk{system, {name: "vdc", seq: 9, partitions: []hostPartition{
				{1, "KATL_ROOT_A", "new-root-a", rootType},
			}}},
			active: "new-root-a",
			want:   "same PARTUUID new-root-a",
		},
		{
			name: "missing peer",
			disks: []hostDisk{{name: "vdb", seq: 7, partitions: []hostPartition{
				{1, "KATL_ESP", "new-esp", espType}, {2, "KATL_ROOT_A", "new-root-a", rootType}, {4, "KATL_STATE", "new-state", stateType},
			}}},
			active: "new-root-a",
			want:   "found 1 root partitions",
		},
		{
			name: "extra peer",
			disks: []hostDisk{{name: "vdb", seq: 7, partitions: append(append([]hostPartition(nil), system.partitions...),
				hostPartition{5, "KATL_ROOT_C", "new-root-c", rootType})}},
			active: "new-root-a",
			want:   "found 3 root partitions",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			host := newHostDisks(t, test.disks...)
			executor := &Executor{RunTool: host.run, volumeDevices: volumeDevices{bootedDisk: host.booted(test.system, 2)}}

			_, err := executor.findRootSlots(context.Background(), test.active)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("findRootSlots() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestPrepareSysupdateSlotsAddressesDiskSeq(t *testing.T) {
	host := newHostDisks(t, katlHostDisk("vda", 3, "old"), katlHostDisk("vdb", 7, "new"))
	executor := &Executor{RunTool: host.run, volumeDevices: volumeDevices{bootedDisk: host.booted(1, 2)}}
	slots, err := executor.findRootSlots(context.Background(), "new-root-a")
	if err != nil {
		t.Fatal(err)
	}
	host.calls = nil

	if err := executor.prepareSysupdateSlots(context.Background(), slots); err != nil {
		t.Fatalf("prepareSysupdateSlots() error = %v", err)
	}
	want := []string{
		"sfdisk --no-tell-kernel --part-label /dev/disk/by-diskseq/7 2 katl_0",
		"sfdisk --no-tell-kernel --part-type /dev/disk/by-diskseq/7 3 " + rootType,
		"sfdisk --no-tell-kernel --part-label /dev/disk/by-diskseq/7 3 _empty",
	}
	if !reflect.DeepEqual(host.calls, want) {
		t.Fatalf("relabel commands = %q, want %q", host.calls, want)
	}
	// Slot preparation edits the GPT on the disk only. Making the kernel re-read
	// or re-add partitions loses the inactive slot's PARTUUID until reboot.
	for _, call := range host.calls {
		for _, forbidden := range []string{"partx", "partprobe", "--rereadpt"} {
			if strings.Contains(call, forbidden) {
				t.Fatalf("slot preparation asked the kernel to re-read partitions: %q", call)
			}
		}
	}
}

// A sysupdate transfer that fails after acquiring the inactive slot leaves it
// with a partial or pending type until the next sysupdate run.
func TestFindRootSlotsAfterInterruptedTransfer(t *testing.T) {
	// Types sysupdate derives from rootType, computed independently with
	// HMAC-SHA256 as sd_id128_get_app_specific does.
	const (
		partialType = "7a01d3c6-92ac-43e9-bd77-5726b602ad9d"
		pendingType = "64362e66-88a7-463b-b325-7af60c81be06"
	)
	for _, test := range []struct {
		name         string
		active       int // booted partition
		activeType   string
		inactiveType string
		wantErr      string
	}{
		{name: "inactive partial", active: 2, inactiveType: partialType},
		{name: "inactive pending", active: 2, inactiveType: pendingType},
		{name: "inactive pending, other slot", active: 3, inactiveType: pendingType},
		{name: "active pending", active: 2, activeType: pendingType, wantErr: "found 1 root partitions"},
		{name: "active partial", active: 2, activeType: partialType, wantErr: "found 1 root partitions"},
		{name: "inactive foreign type", active: 2, inactiveType: stateType, wantErr: "found 1 root partitions"},
	} {
		t.Run(test.name, func(t *testing.T) {
			disk := katlHostDisk("vdb", 7, "new")
			active, inactive := &disk.partitions[test.active-1], &disk.partitions[4-test.active]
			if test.activeType != "" {
				active.t = test.activeType
			}
			if test.inactiveType != "" {
				inactive.t = test.inactiveType
			}
			host := newHostDisks(t, disk)
			executor := &Executor{RunTool: host.run, volumeDevices: volumeDevices{bootedDisk: host.booted(0, test.active)}}

			slots, err := executor.findRootSlots(context.Background(), active.uuid)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("findRootSlots() error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("findRootSlots() error = %v", err)
			}
			if slots.InactivePartUUID != inactive.uuid || slots.RootType != rootType {
				t.Fatalf("findRootSlots() = %+v, want inactive %s with root type %s", slots, inactive.uuid, rootType)
			}

			// The stuck slot is restored before staging.
			host.calls = nil
			if err := executor.prepareSysupdateSlots(context.Background(), slots); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("sfdisk --no-tell-kernel --part-type /dev/disk/by-diskseq/7 %d %s", inactive.number, rootType)
			if !slices.Contains(host.calls, want) {
				t.Fatalf("commands = %q, want %q", host.calls, want)
			}
		})
	}
}

func TestFindRootSlotsUnderExecutorRoot(t *testing.T) {
	root := t.TempDir()
	host := newHostDisks(t, katlHostDisk("vdb", 7, "new"))
	host.devRoot = root
	executor := &Executor{Root: root, RunTool: host.run, volumeDevices: volumeDevices{bootedDisk: host.booted(0, 2)}}

	slots, err := executor.findRootSlots(context.Background(), "new-root-a")
	if err != nil {
		t.Fatalf("findRootSlots() error = %v", err)
	}
	host.calls = nil
	if err := executor.prepareSysupdateSlots(context.Background(), slots); err != nil {
		t.Fatalf("prepareSysupdateSlots() error = %v", err)
	}

	disk := filepath.Join(root, "dev/disk/by-diskseq/7")
	if slots.Disk != disk {
		t.Fatalf("slots.Disk = %q, want %q", slots.Disk, disk)
	}
	for _, call := range host.calls {
		if !strings.Contains(call, " "+disk+" ") {
			t.Fatalf("relabel command %q does not address %s", call, disk)
		}
	}
}

// testRuntimeDeclaring is a runtime root that declares it can unlock encrypted
// storage, or one from before it could.
func testRuntimeDeclaring(t *testing.T, encryption bool) []byte {
	t.Helper()
	files := map[string]string{"usr/lib/katl/configuration-capabilities-v1": "shared-kubelet-base-v1\n"}
	if encryption {
		files = map[string]string{"usr/lib/katl/target-facts.json": `{"schemaVersion":2,"capabilities":{"node":["storage-encryption-v1"]}}`}
	}
	return []byte(runtimeHolding(t, files))
}

// runtimeHolding is a runtime root holding files.
func runtimeHolding(t *testing.T, files map[string]string) string {
	t.Helper()
	data, err := os.ReadFile(workstationtest.SquashFS(t, files))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
