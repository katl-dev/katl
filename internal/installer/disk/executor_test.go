package disk

import (
	"bytes"
	"context"
	"errors"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestDiskExecutorDryRunOutput(t *testing.T) {
	plan := executorPlan()
	result, err := (DiskExecutor{}).Execute(context.Background(), DiskExecutionRequest{
		Plan:             plan,
		AllowDestructive: true,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !result.DryRun {
		t.Fatalf("DryRun = false, want true")
	}
	if len(result.Operations) == 0 {
		t.Fatalf("dry-run operations are empty")
	}
	if result.Operations[0].Name != "wipe-target-signatures" || result.Operations[0].Command != "wipefs" {
		t.Fatalf("first operation = %#v", result.Operations[0])
	}
	createGPT := findOp(result.Operations, "create-gpt")
	if createGPT.Command != "systemd-repart" || !strings.Contains(strings.Join(createGPT.Args, " "), "--discard=no") {
		t.Fatalf("system disk provisioning = %#v", createGPT)
	}
	want := []string{
		"[Partition]\nType=c12a7328-f81f-11d2-ba4b-00a0c93ec93b\nLabel=KATL_ESP\nSizeMinBytes=512M\nSizeMaxBytes=512M\nFormat=vfat\n",
		"[Partition]\nType=4f68bce3-e8cd-4db1-96e7-fbcaf984b709\nLabel=KATL_ROOT_A\nSizeMinBytes=1024M\nSizeMaxBytes=1024M\n",
		"[Partition]\nType=4f68bce3-e8cd-4db1-96e7-fbcaf984b709\nLabel=KATL_ROOT_B\nSizeMinBytes=1024M\nSizeMaxBytes=1024M\n",
		"[Partition]\nType=4d21b016-b534-45c2-a9fb-5c16e091fd2d\nLabel=KATL_STATE\nFormat=ext4\n",
	}
	if !reflect.DeepEqual(createGPT.Definitions, want) {
		t.Fatalf("definitions = %#v", createGPT.Definitions)
	}
	if !slices.Contains(createGPT.Env, "SYSTEMD_REPART_MKFS_OPTIONS_EXT4=-O verity") {
		t.Fatal("state filesystem must support fs-verity")
	}
	if countOps(result.Operations, "write-root-a") != 1 || countOps(result.Operations, "write-root-b") != 0 {
		t.Fatalf("root write operations = %#v", result.Operations)
	}
}

func TestDiskExecutorRefusesDestructiveActionsWithoutPermission(t *testing.T) {
	_, err := (DiskExecutor{}).Execute(context.Background(), DiskExecutionRequest{
		Plan:   executorPlan(),
		DryRun: true,
	})
	if !errors.Is(err, ErrDestructiveInstallNotAllowed) {
		t.Fatalf("Execute() error = %v, want ErrDestructiveInstallNotAllowed", err)
	}
}

func TestDiskExecutorPreservesReusableVolume(t *testing.T) {
	plan := executorPlan()
	plan.VolumeMounts[0].Wipe = false
	plan.VolumeMounts[0].Repartition = false

	result, err := (DiskExecutor{}).Execute(context.Background(), DiskExecutionRequest{
		Plan:             plan,
		AllowDestructive: true,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if countOps(result.Operations, "format-volume-data") != 0 || countOps(result.Operations, "wipe-volume-data") != 0 || countOps(result.Operations, "repart-volume-data") != 0 {
		t.Fatalf("preserved volume has destructive operations: %#v", result.Operations)
	}
	if countOps(result.Operations, "mount-volume-data") != 1 {
		t.Fatalf("preserved volume is not mounted: %#v", result.Operations)
	}
}

func TestDiskExecutorPartitionVolumeOnlyCreatesAndMounts(t *testing.T) {
	plan := executorPlan()
	plan.VolumeMounts = []VolumePlan{{
		Name:        "local-hostpath",
		TargetKind:  "partition",
		Disk:        discovery.DiskIdentity{Path: "/dev/nvme1n1", DiskSeq: 4},
		Partition:   PartitionIdentity{Number: 1, UUID: "data-part"},
		MountSource: "PARTUUID=data-part",
		Filesystem:  "xfs",
		MountPath:   "/var/mnt/local-hostpath",
	}}

	result, err := (DiskExecutor{}).Execute(context.Background(), DiskExecutionRequest{
		Plan:             plan,
		AllowDestructive: true,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	create := findOp(result.Operations, "create-mountpoint-volume-local-hostpath")
	mount := findOp(result.Operations, "mount-volume-local-hostpath")
	if create.Destructive || mount.Destructive {
		t.Fatalf("adoption operations are destructive: %#v %#v", create, mount)
	}
	if got := strings.Join(mount.Args, " "); got != "PARTUUID=data-part /mnt/target/var/mnt/local-hostpath" {
		t.Fatalf("adoption mount args = %q", got)
	}
	for _, operation := range result.Operations {
		if strings.Contains(operation.Name, "volume-local-hostpath") && (operation.Command == "wipefs" || strings.HasPrefix(operation.Command, "mkfs.") || operation.Command == "sfdisk" || operation.Command == "systemd-repart") {
			t.Fatalf("preserved partition volume has destructive operation: %#v", operation)
		}
	}
}

func TestDiskExecutorExecutesOperationGroups(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	plan := executorPlan()
	commands := &NoopCommandRunner{}
	if _, err := (DiskExecutor{Commands: commands, Discovery: executorDiscovery()}).ExecuteGroup(context.Background(), DiskExecutionRequest{
		Plan:             plan,
		AllowDestructive: true,
	}, PartitionOperations); err != nil {
		t.Fatalf("ExecuteGroup(partition) error = %v", err)
	}
	if got := callNames(commands.Calls); !strings.Contains(got, "systemd-repart") || !strings.Contains(got, "partprobe") || !strings.Contains(got, "udevadm") {
		t.Fatalf("partition calls = %s", got)
	}
	if strings.Contains(callNames(commands.Calls), "mkfs.") || strings.Contains(callNames(commands.Calls), "mount") {
		t.Fatalf("partition group ran later operations: %#v", commands.Calls)
	}
	repart := findCall(commands.Calls, "systemd-repart")
	var definitions string
	for _, arg := range repart.Args {
		if path, ok := strings.CutPrefix(arg, "--definitions="); ok {
			definitions = path
		}
	}
	if definitions == "" || strings.Contains(definitions, "{definitions}") {
		t.Fatalf("repart definitions argument was not materialized: %q", repart.Args)
	}

	commands = &NoopCommandRunner{}
	result, err := (DiskExecutor{Commands: commands, Discovery: executorDiscovery()}).ExecuteGroup(context.Background(), DiskExecutionRequest{
		Plan:             plan,
		AllowDestructive: true,
	}, MountOperations)
	if err != nil {
		t.Fatalf("ExecuteGroup(mount) error = %v", err)
	}
	if result.Boot == nil || result.Boot.RootPartitionUUID == "" {
		t.Fatalf("boot result = %#v", result.Boot)
	}
	if countCalls(commands.Calls, "mkdir") == 0 || countCalls(commands.Calls, "mount") == 0 || countCalls(commands.Calls, "bootctl") != 1 {
		t.Fatalf("mount calls = %#v", commands.Calls)
	}
}

func TestDiskExecutorClearsVolumeDiskBeforeRepartitioning(t *testing.T) {
	// systemd-repart fails to add a partition while the kernel still lists an
	// old one, so a reused volume disk must be cleared first.
	t.Setenv("TMPDIR", t.TempDir())
	commands := &NoopCommandRunner{}

	if _, err := (DiskExecutor{Commands: commands, Discovery: executorDiscovery()}).ExecuteGroup(context.Background(), DiskExecutionRequest{
		Plan:             executorPlan(),
		AllowDestructive: true,
	}, PartitionOperations); err != nil {
		t.Fatalf("ExecuteGroup(partition) error = %v", err)
	}

	var volumeCalls []string
	var wipe CommandCall
	for _, call := range commands.Calls {
		if slices.Contains(call.Args, "/dev/disk/by-diskseq/3") {
			volumeCalls = append(volumeCalls, call.Name)
			if call.Name == "wipefs" {
				wipe = call
			}
		}
	}
	if !reflect.DeepEqual(volumeCalls, []string{"wipefs", "systemd-repart"}) {
		t.Fatalf("commands on the volume disk = %q, want wipefs, then systemd-repart", volumeCalls)
	}
	if !slices.Contains(wipe.Args, "--all") {
		t.Fatalf("wipefs args = %q, want --all so every signature is erased", wipe.Args)
	}
}

func TestDiskExecutorRecordsCheckpointAfterStateMount(t *testing.T) {
	artifact := []byte("runtime-root")
	commands := &NoopCommandRunner{}
	recorded := 0
	_, err := (DiskExecutor{
		Commands:  commands,
		Discovery: executorDiscovery(),
		RecordStateMounted: func(context.Context) error {
			recorded++
			return nil
		},
	}).Execute(context.Background(), DiskExecutionRequest{
		Plan:             executorPlan(),
		RootSlotInstall:  rootInstall(artifact, newMemSlot(len(artifact))),
		AllowDestructive: true,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if len(commands.Calls) == 0 {
		t.Fatalf("expected command calls")
	}
	if recorded != 1 {
		t.Fatalf("state mount checkpoint count = %d, want 1", recorded)
	}
	if countCalls(commands.Calls, "bootctl") != 1 {
		t.Fatalf("bootctl calls = %#v", commands.Calls)
	}
}

func TestDiskExecutorRequiresRootSlotInstall(t *testing.T) {
	commands := &NoopCommandRunner{}

	_, err := (DiskExecutor{Commands: commands, Discovery: executorDiscovery()}).Execute(context.Background(), DiskExecutionRequest{
		Plan:             executorPlan(),
		AllowDestructive: true,
	})
	if err == nil || !strings.Contains(err.Error(), "root slot install request is required") {
		t.Fatalf("Execute() error = %v, want missing root slot install request", err)
	}
	if countCalls(commands.Calls, "katlos-write-root-slot") != 0 {
		t.Fatalf("root slot external command calls = %#v", commands.Calls)
	}
}

func TestDiskExecutorWritesRootSlot(t *testing.T) {
	artifact := []byte("runtime-root")
	target := newMemSlot(len(artifact) + 4096)
	commands := &NoopCommandRunner{}
	installed := 0
	recorded := 0

	_, err := (DiskExecutor{
		Commands:  commands,
		Discovery: executorDiscovery(),
		InstallRootSlot: func(ctx context.Context, request RootSlotInstallRequest) (RootSlotInstallResult, error) {
			installed++
			if request.Plan.Slot != RootSlotA || request.Plan.TargetPartition.GPTLabel != GPTLabelRootA {
				t.Fatalf("root slot plan = %#v", request.Plan)
			}
			return WriteRootSlot(request)
		},
		RecordStateMounted: func(context.Context) error {
			recorded++
			return nil
		},
	}).Execute(context.Background(), DiskExecutionRequest{
		Plan:             executorPlan(),
		RootSlotInstall:  rootInstall(artifact, target),
		AllowDestructive: true,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if installed != 1 {
		t.Fatalf("root slot installs = %d, want 1", installed)
	}
	if recorded != 1 {
		t.Fatalf("state mount checkpoint count = %d, want 1", recorded)
	}
	if countCalls(commands.Calls, "katlos-write-root-slot") != 0 {
		t.Fatalf("root slot external command calls = %#v", commands.Calls)
	}
	if got := string(target.data[:len(artifact)]); got != string(artifact) {
		t.Fatalf("written bytes = %q, want artifact", got)
	}
	if !target.synced {
		t.Fatal("target was not synced")
	}
}

func TestDiskExecutorInstallsBoot(t *testing.T) {
	artifact := []byte("runtime-root")
	commands := &NoopCommandRunner{}

	result, err := (DiskExecutor{Commands: commands, Discovery: executorDiscovery()}).Execute(context.Background(), DiskExecutionRequest{
		Plan:             executorPlan(),
		RootSlotInstall:  rootInstall(artifact, newMemSlot(len(artifact))),
		AllowDestructive: true,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if result.Boot == nil {
		t.Fatalf("boot result is nil")
	}
	if result.Boot.ESP.PartitionUUID == "" || result.Boot.RootPartitionUUID == "" {
		t.Fatalf("boot result = %#v", result.Boot)
	}
	if countCalls(commands.Calls, "bootctl") != 1 {
		t.Fatalf("bootctl calls = %#v", commands.Calls)
	}
}

func TestDiskExecutorRejectsXBOOTLDR(t *testing.T) {
	plan := executorPlan()
	plan.Partitions = append(plan.Partitions[:1], append([]PartitionPlan{
		{Name: "xbootldr", GPTLabel: GPTLabelXBOOTLDR, Filesystem: "ext4", MountPath: "/boot"},
	}, plan.Partitions[1:]...)...)
	commands := &NoopCommandRunner{}

	_, err := (DiskExecutor{Commands: commands, Discovery: executorDiscovery()}).Execute(context.Background(), DiskExecutionRequest{
		Plan:             plan,
		RootSlotInstall:  rootInstall([]byte("runtime-root"), newMemSlot(len("runtime-root"))),
		AllowDestructive: true,
	})
	if err == nil || !strings.Contains(err.Error(), "XBOOTLDR filesystem") {
		t.Fatalf("Execute() error = %v, want XBOOTLDR filesystem failure", err)
	}
	if len(commands.Calls) != 0 {
		t.Fatalf("command calls = %#v, want none", commands.Calls)
	}
}

func TestDiskExecutorStopsOnRootSlotFailure(t *testing.T) {
	artifact := []byte("runtime-root")
	target := newMemSlot(len(artifact))
	recorded := 0

	_, err := (DiskExecutor{
		Commands:  &NoopCommandRunner{},
		Discovery: executorDiscovery(),
		RecordStateMounted: func(context.Context) error {
			recorded++
			return nil
		},
	}).Execute(context.Background(), DiskExecutionRequest{
		Plan: executorPlan(),
		RootSlotInstall: &RootSlotInstallRequest{
			Plan:     writePlan([]byte("expected")),
			Artifact: bytes.NewReader([]byte("corrupt!")),
			Target:   target,
		},
		AllowDestructive: true,
	})
	if err == nil || !strings.Contains(err.Error(), "write-root-a") || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("Execute() error = %v, want write-root-a digest failure", err)
	}
	if recorded != 0 {
		t.Fatalf("state mount checkpoint count = %d, want 0", recorded)
	}
	if target.writes != 0 {
		t.Fatalf("target writes = %d, want 0", target.writes)
	}
}

func TestValidateAppliedLayout(t *testing.T) {
	plan := executorPlan()
	// An earlier install's disk carries the same Katl and u-data labels.
	oldDisk := BlockDevice{Path: "/dev/sda", Type: DeviceDisk, DiskSeq: 7, ByDiskSeq: "/dev/disk/by-diskseq/7", Partitions: []BlockDevice{
		{Path: "/dev/sda1", Type: DevicePartition, GPTLabel: "u-data", PartitionUUID: "old-data"},
	}}
	installed := func() HardwareFacts {
		return HardwareFacts{
			BlockDevices: []BlockDevice{
				oldDisk,
				{
					Path: "/dev/nvme0n1", Type: DeviceDisk, DiskSeq: 1, ByDiskSeq: "/dev/disk/by-diskseq/1",
					Partitions: []BlockDevice{
						{Path: "/dev/nvme0n1p1", GPTLabel: GPTLabelESP, PartitionUUID: "uuid-katl_esp"},
						{Path: "/dev/nvme0n1p2", GPTLabel: GPTLabelRootA, PartitionUUID: "uuid-katl_root_a"},
						{Path: "/dev/nvme0n1p3", GPTLabel: GPTLabelRootB, PartitionUUID: "uuid-katl_root_b"},
						{Path: "/dev/nvme0n1p4", GPTLabel: GPTLabelState, PartitionUUID: "uuid-katl_state"},
					},
				},
				{Path: "/dev/sdb", Type: DeviceDisk, DiskSeq: 3, ByDiskSeq: "/dev/disk/by-diskseq/3", SizeBytes: 16 << 30, Partitions: []BlockDevice{
					{Path: "/dev/sdb1", Type: DevicePartition, PartitionNumber: 1, GPTLabel: "u-data", PartitionUUID: "data-part"},
				}},
			},
			Mounts: []MountFact{
				{Source: "/dev/nvme0n1p1", Target: "/target/efi", Filesystem: "vfat"},
				{Source: "/dev/nvme0n1p4", Target: "/target/var", Filesystem: "ext4"},
				{Source: "/dev/sdb1", Target: "/target/var/mnt/data", Filesystem: "xfs"},
			},
		}
	}

	if err := ValidateAppliedLayoutAt(installed(), plan, "/target"); err != nil {
		t.Fatalf("ValidateAppliedLayoutAt() error = %v", err)
	}

	for _, test := range []struct {
		name   string
		change func(*HardwareFacts)
		want   string
	}{
		{"volume not mounted", func(f *HardwareFacts) { f.Mounts = f.Mounts[:2] }, `volume "data" is not mounted at /target/var/mnt/data`},
		{"volume mounted from an earlier install's disk", func(f *HardwareFacts) { f.Mounts[2].Source = "/dev/sda1" }, `/target/var/mnt/data is mounted from /dev/sda1, not volume "data" partition /dev/sdb1`},
		{"volume partition no longer the bound one", func(f *HardwareFacts) { f.BlockDevices[2].Partitions[0].PartitionUUID = "other" }, `not the bound "PARTUUID=data-part"`},
		{"system partition no longer the bound one", func(f *HardwareFacts) { f.BlockDevices[1].Partitions[3].PartitionUUID = "other" }, "KATL_STATE on /dev/nvme0n1 has PARTUUID other, not the bound uuid-katl_state"},
		{"target disk renamed", func(f *HardwareFacts) { f.BlockDevices[1].DiskSeq = 2 }, "not the selected"},
		{"state encrypted and mounted through a mapping", func(f *HardwareFacts) {
			state := &f.BlockDevices[1].Partitions[3]
			state.FilesystemSignature, state.FilesystemVersion = discovery.SignatureLUKS, "2"
			state.Partitions = []BlockDevice{{Path: "/dev/mapper/state", Type: discovery.DeviceCrypt}}
			f.Mounts[1].Source = "/dev/mapper/state"
		}, "KATL_STATE on /dev/nvme0n1 is encrypted with LUKS"},
		{"volume encrypted", func(f *HardwareFacts) {
			f.BlockDevices[2].Partitions[0].FilesystemSignature = discovery.SignatureLUKS
		}, `volume "data" partition /dev/sdb1 is encrypted with LUKS`},
	} {
		t.Run(test.name, func(t *testing.T) {
			facts := installed()
			test.change(&facts)

			err := ValidateAppliedLayoutAt(facts, plan, "/target")

			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ValidateAppliedLayoutAt() error = %v, want %q", err, test.want)
			}
		})
	}
}

var executorVolumeDisk = discovery.DiskIdentity{Path: "/dev/sdb", DiskSeq: 3, SizeBytes: 16 << 30}

// executorDiscovery reports the volume disk of executorPlan unchanged.
func executorDiscovery() discovery.StaticDiscoverySource {
	return discovery.StaticDiscoverySource{Facts: HardwareFacts{BlockDevices: []BlockDevice{
		{Path: "/dev/sdb", Type: DeviceDisk, DiskSeq: 3, ByDiskSeq: "/dev/disk/by-diskseq/3", SizeBytes: 16 << 30},
	}}}
}

func executorPlan() DiskLayoutPlan {
	return DiskLayoutPlan{
		TargetDiskPath: "/dev/nvme0n1",
		TargetDisk:     discovery.DiskIdentity{Path: "/dev/nvme0n1", DiskSeq: 1},
		Partitions: []PartitionPlan{
			{Name: "esp", GPTLabel: GPTLabelESP, Type: "esp", Filesystem: "vfat", MountPath: "/efi", SizeMiB: 512},
			{Name: "root-a", GPTLabel: GPTLabelRootA, Type: "root-x86-64", Filesystem: "squashfs", MountPath: "/", SizeMiB: 1024},
			{Name: "root-b", GPTLabel: GPTLabelRootB, Type: "root-x86-64", Filesystem: "squashfs", SizeMiB: 1024},
			{Name: "state", GPTLabel: GPTLabelState, Type: "var", Filesystem: "ext4", MountPath: "/var", Remaining: true},
		},
		VolumeMounts: []VolumePlan{
			{
				Name: "data", TargetKind: "disk", Disk: executorVolumeDisk,
				MountSource: "PARTUUID=data-part", Filesystem: "xfs",
				MountPath: "/var/mnt/data", Wipe: true, Repartition: true,
				TypeUUID: volumePartitionTypeUUID("data"),
			},
		},
		Boot: BootTargetMetadata{RootSlot: RootSlotA, RootPartitionLabel: GPTLabelRootA},
		PartitionUUIDs: map[string]string{
			GPTLabelESP:      "uuid-katl_esp",
			GPTLabelXBOOTLDR: "uuid-katl_xbootldr",
			GPTLabelRootA:    "uuid-katl_root_a",
			GPTLabelRootB:    "uuid-katl_root_b",
			GPTLabelState:    "uuid-katl_state",
		},
	}
}

func rootInstall(data []byte, target RootSlotDevice) *RootSlotInstallRequest {
	return &RootSlotInstallRequest{
		Plan:     writePlan(data),
		Artifact: bytes.NewReader(data),
		Target:   target,
	}
}

func countOps(operations []DiskOperation, name string) int {
	count := 0
	for _, operation := range operations {
		if operation.Name == name {
			count++
		}
	}
	return count
}

func findOp(operations []DiskOperation, name string) DiskOperation {
	for _, operation := range operations {
		if operation.Name == name {
			return operation
		}
	}
	return DiskOperation{}
}

func countCalls(calls []CommandCall, name string) int {
	count := 0
	for _, call := range calls {
		if call.Name == name {
			count++
		}
	}
	return count
}

func findCall(calls []CommandCall, name string) CommandCall {
	for _, call := range calls {
		if call.Name == name {
			return call
		}
	}
	return CommandCall{}
}

func callNames(calls []CommandCall) string {
	names := make([]string, 0, len(calls))
	for _, call := range calls {
		names = append(names, call.Name)
	}
	return strings.Join(names, " ")
}

type NoopCommandRunner struct {
	Calls  []CommandCall
	Inputs map[string]string
}

type CommandCall struct {
	Name string
	Args []string
}

func (r *NoopCommandRunner) Run(_ context.Context, name string, args ...string) error {
	r.Calls = append(r.Calls, CommandCall{Name: name, Args: append([]string(nil), args...)})
	return nil
}

func (r *NoopCommandRunner) RunInput(_ context.Context, input string, name string, args ...string) error {
	if r.Inputs == nil {
		r.Inputs = make(map[string]string)
	}
	r.Calls = append(r.Calls, CommandCall{Name: name, Args: append([]string(nil), args...)})
	r.Inputs["create-gpt"] = input
	return nil
}

func (r *NoopCommandRunner) Output(_ context.Context, name string, args ...string) ([]byte, error) {
	r.Calls = append(r.Calls, CommandCall{Name: name, Args: append([]string(nil), args...)})
	return []byte(""), nil
}

func TestPartitionFormatting(t *testing.T) {
	disk := discovery.DiskIdentity{Path: "/dev/vdb", DiskSeq: 8, SizeBytes: 8 << 30}
	const device = "/dev/disk/by-diskseq/8-part2"
	for _, test := range []struct {
		filesystem string
		args       []string
	}{
		{"xfs", []string{"-K", device}},
		{"ext4", []string{"-E", "nodiscard", device}},
		{"btrfs", []string{"--nodiscard", device}},
	} {
		t.Run(test.filesystem, func(t *testing.T) {
			plan := executorPlan()
			plan.VolumeMounts = []VolumePlan{{Name: "data", TargetKind: "partition", Disk: disk, Partition: PartitionIdentity{Number: 2, UUID: "data-part"}, Filesystem: test.filesystem, Wipe: true}}
			// A mounted sibling partition does not block formatting the
			// selected one.
			source := discovery.StaticDiscoverySource{Facts: HardwareFacts{BlockDevices: []BlockDevice{{
				Path: "/dev/vdb", Type: DeviceDisk, DiskSeq: 8, ByDiskSeq: "/dev/disk/by-diskseq/8", SizeBytes: 8 << 30,
				Partitions: []BlockDevice{
					{Path: "/dev/vdb1", Type: DevicePartition, PartitionNumber: 1, PartitionUUID: "other-part", Mountpoints: []string{"/srv"}},
					{Path: "/dev/vdb2", Type: DevicePartition, PartitionNumber: 2, PartitionUUID: "data-part"},
				},
			}}}}
			commands := &NoopCommandRunner{}

			_, err := (DiskExecutor{Commands: commands, Discovery: source}).ExecuteGroup(context.Background(), DiskExecutionRequest{Plan: plan, AllowDestructive: true}, FormatOperations)
			if err != nil {
				t.Fatal(err)
			}

			var writes []CommandCall
			for _, call := range commands.Calls {
				if call.Name != "udevadm" {
					writes = append(writes, call)
				}
			}
			want := []CommandCall{{Name: "wipefs", Args: []string{"--all", device}}, {Name: "mkfs." + test.filesystem, Args: test.args}}
			if !reflect.DeepEqual(writes, want) {
				t.Fatalf("partition formatting must wipe only the selected partition then format without discard: %+v", commands.Calls)
			}
		})
	}
}

func TestDestructiveTargetOperationsUseDiskSequence(t *testing.T) {
	plan := executorPlan()
	plan.TargetDisk = discovery.DiskIdentity{Path: plan.TargetDiskPath, DiskSeq: 12}
	operations, err := BuildDiskOperations(plan, "", nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"wipe-target-signatures", "create-gpt", "reread-partitions"} {
		args := findOp(operations, name).Args
		if got := args[len(args)-1]; got != "/dev/disk/by-diskseq/12" {
			t.Errorf("%s targets %s, want /dev/disk/by-diskseq/12", name, got)
		}
	}
}
