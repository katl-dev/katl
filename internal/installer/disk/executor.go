package disk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/recoverykey"
)

type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) error
}

type RootSlotInstaller func(context.Context, RootSlotInstallRequest) (RootSlotInstallResult, error)

type DiskExecutor struct {
	Commands           CommandRunner
	InstallRootSlot    RootSlotInstaller
	InstallBoot        BootInstaller
	RecordStateMounted func(context.Context) error
	BeforeOperation    func(DiskOperation) error
	// Discovery rediscovers hardware to revalidate a volume disk before each
	// destructive command on it.
	Discovery discovery.DiscoverySource
	// KeyDir holds recovery keys while a command reads them. It must be on
	// tmpfs; empty selects DefaultKeyDir.
	KeyDir string
}

type DiskExecutionRequest struct {
	Plan              DiskLayoutPlan
	RootSlotInstall   *RootSlotInstallRequest
	AllowDestructive  bool
	DryRun            bool
	TargetMountPrefix string
	// Keys holds the recovery keys of what the plan creates encrypted, by
	// volume name; state's is under recoverykey.StateVolume.
	Keys map[string]recoverykey.Key
}

type DiskExecutionResult struct {
	Operations []DiskOperation
	DryRun     bool
	Boot       *BootResult
}

type DiskOperation struct {
	Name        string
	Command     string
	Args        []string
	Definitions []string
	Env         []string
	Destructive bool
	// Partition names the Katl GPT label of the target-disk partition this
	// operation addresses; it runs only once that partition is bound.
	Partition string
	// Volume names the data volume this operation addresses. A destructive
	// volume operation runs only after the volume disk is revalidated, and any
	// other runs only once the volume is bound.
	Volume string
	// KeyFile is where the recovery key named KeyName is written for this
	// command, and only while it runs.
	KeyFile string
	KeyName string
}

type DiskOperationGroup string

const (
	PrepareOperations   DiskOperationGroup = "prepare"
	PartitionOperations DiskOperationGroup = "partition"
	FormatOperations    DiskOperationGroup = "format"
	MountOperations     DiskOperationGroup = "mount"
)

var ErrDestructiveInstallNotAllowed = errors.New("destructive install is not allowed")

func (e DiskExecutor) Execute(ctx context.Context, request DiskExecutionRequest) (DiskExecutionResult, error) {
	if err := checkBootPlan(request.Plan); err != nil {
		return DiskExecutionResult{}, err
	}
	operations, err := e.operations(request)
	if err != nil {
		return DiskExecutionResult{}, err
	}
	return e.executeOperations(ctx, request, operations)
}

func (e DiskExecutor) ExecuteGroup(ctx context.Context, request DiskExecutionRequest, group DiskOperationGroup) (DiskExecutionResult, error) {
	if err := checkBootPlan(request.Plan); err != nil {
		return DiskExecutionResult{}, err
	}
	operations, err := e.operations(request)
	if err != nil {
		return DiskExecutionResult{}, err
	}
	return e.executeOperations(ctx, request, filterOperations(operations, group))
}

func (e DiskExecutor) operations(request DiskExecutionRequest) ([]DiskOperation, error) {
	return BuildDiskOperations(request.Plan, request.TargetMountPrefix, e.keyFiles(request.Keys))
}

// keyFiles names the file each recovery key is read from.
func (e DiskExecutor) keyFiles(keys map[string]recoverykey.Key) map[string]string {
	files := make(map[string]string, len(keys))
	for name, key := range keys {
		if len(key.Secret()) > 0 {
			files[name] = filepath.Join(e.keyDir(), name)
		}
	}
	return files
}

func (e DiskExecutor) executeOperations(ctx context.Context, request DiskExecutionRequest, operations []DiskOperation) (DiskExecutionResult, error) {
	if hasDestructiveOperations(operations) && !request.AllowDestructive {
		return DiskExecutionResult{}, ErrDestructiveInstallNotAllowed
	}

	result := DiskExecutionResult{Operations: operations, DryRun: request.DryRun}
	if request.DryRun {
		return result, nil
	}
	if e.Commands == nil {
		return DiskExecutionResult{}, fmt.Errorf("command runner is required")
	}

	installRootSlot := e.InstallRootSlot
	if installRootSlot == nil {
		installRootSlot = func(ctx context.Context, request RootSlotInstallRequest) (RootSlotInstallResult, error) {
			return WriteRootSlot(request)
		}
	}
	volumes := volumeChecker{executor: e, plan: request.Plan}
	if hasDestructiveOperations(operations) || slices.ContainsFunc(request.Plan.VolumeMounts, preservedEncrypted) {
		if err := volumes.checkAll(ctx); err != nil {
			return DiskExecutionResult{}, err
		}
	}
	for _, operation := range operations {
		if operation.Partition != "" {
			if _, err := SystemPartitionDevice(request.Plan, operation.Partition); err != nil {
				return DiskExecutionResult{}, fmt.Errorf("%s: %w", operation.Name, err)
			}
		}
		if operation.Volume != "" {
			if err := volumes.check(ctx, operation); err != nil {
				return DiskExecutionResult{}, fmt.Errorf("%s: %w", operation.Name, err)
			}
		}
		// Any command may change the disks, so the next check rediscovers.
		volumes.facts = nil
		if e.BeforeOperation != nil {
			if err := e.BeforeOperation(operation); err != nil {
				return DiskExecutionResult{}, err
			}
		}
		if isRootWrite(operation) {
			if request.RootSlotInstall == nil {
				return DiskExecutionResult{}, fmt.Errorf("%s: root slot install request is required", operation.Name)
			}
			if err := validateRootWrite(operation, request.RootSlotInstall.Plan); err != nil {
				return DiskExecutionResult{}, err
			}
			if _, err := installRootSlot(ctx, *request.RootSlotInstall); err != nil {
				return DiskExecutionResult{}, fmt.Errorf("%s: %w", operation.Name, err)
			}
			continue
		}
		if operation.Name == "install-systemd-boot" {
			installBoot := e.InstallBoot
			if installBoot == nil {
				installBoot = InstallBoot
			}
			boot, err := installBoot(ctx, BootRequest{
				Commands:          e.Commands,
				Plan:              request.Plan,
				TargetMountPrefix: request.TargetMountPrefix,
			})
			if err != nil {
				return DiskExecutionResult{}, fmt.Errorf("%s: %w", operation.Name, err)
			}
			result.Boot = &boot
			continue
		}
		if err := e.runCommand(ctx, operation, request.Keys[operation.KeyName]); err != nil {
			return DiskExecutionResult{}, fmt.Errorf("%s: %w", operation.Name, err)
		}
		if operation.Name == "mount-state" && e.RecordStateMounted != nil {
			if err := e.RecordStateMounted(ctx); err != nil {
				return DiskExecutionResult{}, fmt.Errorf("record state checkpoint: %w", err)
			}
		}
	}

	return result, nil
}

func (e DiskExecutor) runCommand(ctx context.Context, operation DiskOperation, key recoverykey.Key) (err error) {
	if operation.KeyFile != "" {
		if err := writeKeyFile(operation.KeyFile, key); err != nil {
			return err
		}
		defer func() {
			err = errors.Join(err, os.Remove(operation.KeyFile))
		}()
	}
	if len(operation.Definitions) > 0 {
		return runRepartOperation(ctx, e.Commands, operation)
	}
	return e.Commands.Run(ctx, operation.Command, operation.Args...)
}

func runRepartOperation(ctx context.Context, commands CommandRunner, operation DiskOperation) error {
	dir, err := os.MkdirTemp("", "katl-repart-")
	if err != nil {
		return fmt.Errorf("create repart definition directory: %w", err)
	}
	defer os.RemoveAll(dir)
	for i, definition := range operation.Definitions {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%02d-katl.conf", i)), []byte(definition), 0o600); err != nil {
			return fmt.Errorf("write repart definition: %w", err)
		}
	}
	args := make([]string, len(operation.Args))
	for i, arg := range operation.Args {
		args[i] = strings.ReplaceAll(arg, "{definitions}", dir)
	}
	if len(operation.Env) > 0 {
		args = append(append(append([]string{}, operation.Env...), operation.Command), args...)
		return commands.Run(ctx, "env", args...)
	}
	return commands.Run(ctx, operation.Command, args...)
}

func filterOperations(operations []DiskOperation, group DiskOperationGroup) []DiskOperation {
	filtered := make([]DiskOperation, 0, len(operations))
	for _, operation := range operations {
		if operationInGroup(operation, group) {
			filtered = append(filtered, operation)
		}
	}
	return filtered
}

func operationInGroup(operation DiskOperation, group DiskOperationGroup) bool {
	switch group {
	case PrepareOperations:
		return operation.Name == "wipe-target-signatures"
	case PartitionOperations:
		return operation.Name == "create-gpt" || operation.Name == "reread-partitions" || operation.Name == "settle-partitions" || strings.HasPrefix(operation.Name, "wipe-volume-") || strings.HasPrefix(operation.Name, "settle-wipe-volume-") || strings.HasPrefix(operation.Name, "repart-volume-") || strings.HasPrefix(operation.Name, "settle-volume-")
	case FormatOperations:
		return strings.HasPrefix(operation.Name, "format-")
	case MountOperations:
		return strings.HasPrefix(operation.Name, "unlock-state-") || operation.Name == "lock-state" || strings.HasPrefix(operation.Name, "unlock-volume-") || strings.HasPrefix(operation.Name, "lock-volume-") || strings.HasPrefix(operation.Name, "create-mountpoint-") || strings.HasPrefix(operation.Name, "mount-") || operation.Name == "install-systemd-boot"
	default:
		return false
	}
}

// BuildDiskOperations lists the commands that carry out plan. keyFiles names,
// for each volume the plan creates encrypted, the file its recovery key is
// read from.
func BuildDiskOperations(plan DiskLayoutPlan, targetMountPrefix string, keyFiles map[string]string) ([]DiskOperation, error) {
	if targetMountPrefix == "" {
		targetMountPrefix = "/mnt/target"
	}
	target, err := diskDevice(plan.TargetDisk)
	if err != nil {
		return nil, fmt.Errorf("target disk: %w", err)
	}

	stateKeyFile := keyFiles[recoverykey.StateVolume]
	definitions, err := systemDefinitions(plan, stateKeyFile)
	if err != nil {
		return nil, err
	}
	createGPT := DiskOperation{Name: "create-gpt", Command: "systemd-repart", Args: repartArgs(target), Definitions: definitions, Env: []string{"SYSTEMD_REPART_MKFS_OPTIONS_EXT4=-O verity"}, Destructive: true}
	encryptedState, encrypted := plan.encryptedState()
	if encrypted {
		encryptRepart(&createGPT, recoverykey.StateVolume, stateKeyFile)
	}

	operations := []DiskOperation{
		{Name: "wipe-target-signatures", Command: "wipefs", Args: []string{"--all", target}, Destructive: true},
		createGPT,
		{Name: "reread-partitions", Command: "partprobe", Args: []string{target}},
		{Name: "settle-partitions", Command: "udevadm", Args: []string{"settle"}},
	}

	for _, partition := range plan.Partitions {
		switch partition.Name {
		case "root-a", "root-b":
			if RootSlot(partition.Name) == plan.Boot.RootSlot {
				operations = append(operations, DiskOperation{Name: "write-" + partition.Name, Command: "katlos-write-root-slot", Args: []string{partition.GPTLabel}, Destructive: true, Partition: partition.GPTLabel})
			}
		}
		if partition.MountPath != "" && partition.Name != "root-a" {
			name := "mount-" + partition.Name
			if partition.Name == "state" {
				name = "mount-state"
			}
			operations = append(operations, DiskOperation{Name: "create-mountpoint-" + partition.Name, Command: "mkdir", Args: []string{"-p", targetMountPrefix + partition.MountPath}})
			source, _ := SystemPartitionDevice(plan, partition.GPTLabel)
			if encrypted && partition.GPTLabel == encryptedState.GPTLabel {
				operations = append(operations, unlockStateOperations(partition.GPTLabel, source, stateKeyFile)...)
				source = StateMappingPath
			}
			operations = append(operations, DiskOperation{Name: name, Command: "mount", Args: []string{source, targetMountPrefix + partition.MountPath}, Partition: partition.GPTLabel})
		}
	}

	if _, ok := findPartitionByName(plan.Partitions, "esp"); ok {
		operations = append(operations, DiskOperation{Name: "install-systemd-boot", Command: "bootctl", Args: []string{"install"}, Destructive: true})
	}

	for _, volume := range plan.VolumeMounts {
		prepare, err := volumeOperations(volume, keyFiles[volume.Name])
		if err != nil {
			return nil, err
		}
		operations = append(operations, prepare...)
		operations = append(operations, DiskOperation{Name: "create-mountpoint-volume-" + volume.Name, Command: "mkdir", Args: []string{"-p", targetMountPrefix + volume.MountPath}})
		source := volume.MountSource
		if volume.Encrypted {
			unlock, err := unlockVolumeOperations(volume, keyFiles[volume.Name])
			if err != nil {
				return nil, err
			}
			operations = append(operations, unlock...)
			source = VolumeMappingPath(volume.Name)
		}
		operations = append(operations, DiskOperation{Name: "mount-volume-" + volume.Name, Command: "mount", Args: []string{source, targetMountPrefix + volume.MountPath}, Volume: volume.Name})
	}

	return operations, nil
}

func volumeDefinition(volume VolumePlan, keyFile string) (string, error) {
	lines := []string{
		"[Partition]",
		"Type=" + volume.TypeUUID,
		"Label=" + volumePartitionLabel(volume.Name),
		"Format=" + volume.Filesystem,
	}
	if volume.Encrypted {
		encryption, err := encryptionDefinition(keyFile)
		if err != nil {
			return "", fmt.Errorf("volume %q is to be encrypted: %w", volume.Name, err)
		}
		lines = append(lines, encryption...)
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// encryptionDefinition is what a repart partition definition adds to encrypt
// the partition.
func encryptionDefinition(keyFile string) ([]string, error) {
	// Without a key file repart encrypts to an empty key.
	if keyFile == "" {
		return nil, ErrNoRecoveryKey
	}
	// Discard is explicit because --discard=no would disable it.
	return []string{"Encrypt=key-file+tpm2", "KeyFile=" + keyFile, "EncryptKDF=minimal", "Discard=yes"}, nil
}

// encryptRepart prepares a repart operation that encrypts a partition.
// Encryption needs repart's online mode, and the TPM credential is sealed to
// no PCR.
func encryptRepart(operation *DiskOperation, keyName, keyFile string) {
	operation.Args = append([]string{"--offline=no", "--tpm2-device=auto", "--tpm2-pcrs="}, operation.Args...)
	operation.KeyName, operation.KeyFile = keyName, keyFile
}

// unlockStateOperations opens state once with each credential before anything
// is written to it, and leaves it open through the TPM. Neither attempt may
// prompt or fall back to another credential.
func unlockStateOperations(label, device, keyFile string) []DiskOperation {
	attach := func(name, key, options string) DiskOperation {
		return DiskOperation{Name: name, Command: "systemd-cryptsetup", Args: []string{"attach", StateMapping, device, key, "luks,headless=true,tries=1" + options}, Partition: label}
	}
	recovery := attach("unlock-state-recovery-key", keyFile, "")
	recovery.KeyName, recovery.KeyFile = recoverykey.StateVolume, keyFile
	return []DiskOperation{
		recovery,
		{Name: "lock-state", Command: "systemd-cryptsetup", Args: []string{"detach", StateMapping}, Partition: label},
		attach("unlock-state-tpm2", "-", ",tpm2-device=auto"),
	}
}

// unlockVolumeOperations leaves a volume open through the TPM, having opened a
// volume that was just created once with each credential. It first closes the
// mapping, because systemd-cryptsetup reports success for a name that is
// already open without looking at the device.
func unlockVolumeOperations(volume VolumePlan, keyFile string) ([]DiskOperation, error) {
	device, err := volumePartitionDevice(volume)
	if err != nil {
		return nil, fmt.Errorf("volume %q: %w", volume.Name, err)
	}
	mapping := VolumeMapping(volume.Name)
	attach := func(name, key, options string) DiskOperation {
		return DiskOperation{Name: name, Command: "systemd-cryptsetup", Args: []string{"attach", mapping, device, key, "luks,headless=true,tries=1" + options}}
	}
	operations := []DiskOperation{lockVolumeOperation("lock-volume-stale-", volume.Name)}
	if volume.Destructive() {
		recovery := attach("unlock-volume-recovery-key-"+volume.Name, keyFile, "")
		recovery.KeyName, recovery.KeyFile = volume.Name, keyFile
		operations = append(operations, recovery, lockVolumeOperation("lock-volume-", volume.Name))
	}
	return append(operations, attach("unlock-volume-tpm2-"+volume.Name, "-", ",tpm2-device=auto")), nil
}

func lockVolumeOperation(prefix, name string) DiskOperation {
	return DiskOperation{Name: prefix + name, Command: "systemd-cryptsetup", Args: []string{"detach", VolumeMapping(name)}}
}

// volumePartitionDevice addresses a volume's partition on its bound disk.
// Repartitioning a disk leaves the one partition Katl defined on it.
func volumePartitionDevice(volume VolumePlan) (string, error) {
	disk, err := diskDevice(volume.Disk)
	if err != nil {
		return "", err
	}
	number := volume.Partition.Number
	if volume.Repartition {
		number = 1
	}
	return fmt.Sprintf("%s-part%d", disk, number), nil
}

// Repart creates and formats Katl-owned partitions in definition order. Root
// slots remain unformatted because their immutable images are written separately.
func systemDefinitions(plan DiskLayoutPlan, stateKeyFile string) ([]string, error) {
	var definitions []string
	for _, partition := range plan.Partitions {
		lines := []string{"[Partition]", "Type=" + partitionTypeGUID(partition.Type), "Label=" + partition.GPTLabel}
		if !partition.Remaining {
			size := fmt.Sprintf("%dM", partition.SizeMiB)
			lines = append(lines, "SizeMinBytes="+size, "SizeMaxBytes="+size)
		}
		if partition.Name != "root-a" && partition.Name != "root-b" {
			lines = append(lines, "Format="+partition.Filesystem)
		}
		if partition.Encrypted {
			encryption, err := encryptionDefinition(stateKeyFile)
			if err != nil {
				return nil, fmt.Errorf("%s is to be encrypted: %w", partition.GPTLabel, err)
			}
			lines = append(lines, encryption...)
		}
		definitions = append(definitions, strings.Join(lines, "\n")+"\n")
	}
	return definitions, nil
}

// repartArgs seeds partition and disk GUIDs randomly so every install gets
// fresh identities; the default machine-id seed would repeat them across
// installs that share an installer machine-id.
func repartArgs(device string) []string {
	return []string{"--dry-run=no", "--empty=force", "--discard=no", "--seed=random", "--definitions={definitions}", device}
}

// PrepareVolumes executes the volume provisioning plans of a live apply, as
// install does: every volume is rechecked against hardware rediscovered
// through e.Discovery before the first destructive command, and its own volume
// again before each one. An encrypted volume is left locked. It returns the
// volumes a destructive command was started on, even on failure, since their
// earlier storage may be gone.
func (e DiskExecutor) PrepareVolumes(ctx context.Context, plans []VolumePlan, keys map[string]recoverykey.Key) ([]string, error) {
	keyFiles := e.keyFiles(keys)
	var operations []DiskOperation
	var mappings []string
	for _, plan := range plans {
		prepare, err := volumeOperations(plan, keyFiles[plan.Name])
		if err != nil {
			return nil, err
		}
		operations = append(operations, prepare...)
		// A preserved volume is proved by the check before the first
		// destructive command.
		if !plan.Encrypted || !plan.Destructive() {
			continue
		}
		unlock, err := unlockVolumeOperations(plan, keyFiles[plan.Name])
		if err != nil {
			return nil, err
		}
		operations = append(append(operations, unlock...), lockVolumeOperation("lock-volume-", plan.Name))
		mappings = append(mappings, plan.Name)
	}
	var changed []string
	before := e.BeforeOperation
	e.BeforeOperation = func(operation DiskOperation) error {
		if operation.Destructive && !slices.Contains(changed, operation.Volume) {
			changed = append(changed, operation.Volume)
		}
		if before != nil {
			return before(operation)
		}
		return nil
	}
	request := DiskExecutionRequest{Plan: DiskLayoutPlan{VolumeMounts: plans}, AllowDestructive: true, Keys: keys}
	if _, err := e.executeOperations(ctx, request, operations); err != nil {
		for _, name := range mappings {
			lock := lockVolumeOperation("lock-volume-", name)
			err = errors.Join(err, e.Commands.Run(context.WithoutCancel(ctx), lock.Command, lock.Args...))
		}
		return changed, err
	}
	return changed, nil
}

// volumeChecker rechecks volume targets against discovered hardware. Facts
// stay current until the next command runs, so the check before the first
// destructive command and the check of that command share one discovery.
type volumeChecker struct {
	executor DiskExecutor
	plan     DiskLayoutPlan
	facts    *HardwareFacts
}

func (c *volumeChecker) current(ctx context.Context) (HardwareFacts, error) {
	if c.facts != nil {
		return *c.facts, nil
	}
	if c.executor.Discovery == nil {
		return HardwareFacts{}, fmt.Errorf("%w: hardware discovery is required to recheck volume disks", ErrVolumeRefused)
	}
	// udev settles first so aliases dropped while the kernel rereads a
	// partition table are back before the disks are compared.
	if err := c.executor.Commands.Run(ctx, "udevadm", "settle"); err != nil {
		return HardwareFacts{}, fmt.Errorf("settle udev before rechecking volume disks: %w", err)
	}
	facts, err := c.executor.Discovery.Discover(ctx)
	if err != nil {
		return HardwareFacts{}, fmt.Errorf("rediscover volume disks: %w", err)
	}
	c.facts = &facts
	return facts, nil
}

// checkAll rechecks every planned volume, so a changed volume disk is refused
// before any destructive command, including those on the system disk.
func (c *volumeChecker) checkAll(ctx context.Context) error {
	if len(c.plan.VolumeMounts) == 0 {
		return nil
	}
	facts, err := c.current(ctx)
	if err != nil {
		return err
	}
	for _, volume := range c.plan.VolumeMounts {
		if err := checkVolume(facts, volume); err != nil {
			return fmt.Errorf("%w: volume %q: %w", ErrVolumeRefused, volume.Name, err)
		}
	}
	for _, volume := range c.plan.VolumeMounts {
		if !preservedEncrypted(volume) {
			continue
		}
		if err := c.proveUnlock(ctx, volume); err != nil {
			return fmt.Errorf("%w: volume %q: %w", ErrVolumeRefused, volume.Name, err)
		}
	}
	return nil
}

func preservedEncrypted(volume VolumePlan) bool {
	return volume.Encrypted && !volume.Destructive()
}

// ProvePreserved proves every encrypted volume of plans that is to keep its
// data, so that a running node refuses one it cannot keep before it stops
// anything. A volume open as its own mapping has shown that it opens; the TPM
// is tried on the others.
func (e DiskExecutor) ProvePreserved(ctx context.Context, plans []VolumePlan) error {
	checker := volumeChecker{executor: e, plan: DiskLayoutPlan{VolumeMounts: plans}}
	for _, volume := range plans {
		if !preservedEncrypted(volume) {
			continue
		}
		facts, err := checker.current(ctx)
		if err != nil {
			return err
		}
		partition, err := boundVolumePartition(facts, volume)
		if err != nil {
			return fmt.Errorf("%w: volume %q: %w", ErrVolumeRefused, volume.Name, err)
		}
		_, err = mountDevice(partition, volume.mapping())
		open := err == nil
		used := facts
		if open {
			// The node's own mount of the open volume is not another use of it.
			used = WithoutVolumeUse(facts, []string{volume.Name})
		}
		if err := checkVolume(used, volume); err != nil {
			return fmt.Errorf("%w: volume %q: %w", ErrVolumeRefused, volume.Name, err)
		}
		if open {
			err = checkUnlockedVolume(partition, volume)
		} else {
			err = checker.proveUnlock(ctx, volume)
		}
		if err != nil {
			return fmt.Errorf("%w: volume %q: %w", ErrVolumeRefused, volume.Name, err)
		}
	}
	return nil
}

// ErrVolumeLocked marks a volume to be preserved that the TPM does not open.
var ErrVolumeLocked = errors.New("volume is locked")

// proveUnlock opens a preserved volume with the TPM, checks the filesystem
// inside and closes it again. A volume that does not open is never treated as
// empty.
func (c *volumeChecker) proveUnlock(ctx context.Context, volume VolumePlan) (err error) {
	unlock, err := unlockVolumeOperations(volume, "")
	if err != nil {
		return err
	}
	commands := c.executor.Commands
	lock := lockVolumeOperation("lock-volume-", volume.Name)
	defer func() {
		err = errors.Join(err, commands.Run(context.WithoutCancel(ctx), lock.Command, lock.Args...))
		c.facts = nil
	}()
	for _, operation := range unlock {
		if err := commands.Run(ctx, operation.Command, operation.Args...); err != nil {
			return fmt.Errorf("%w: the TPM does not open it; enroll this node's TPM with `katlctl node encryption enroll-tpm`, or set wipe to true to erase it: %w", ErrVolumeLocked, err)
		}
	}
	c.facts = nil
	facts, err := c.current(ctx)
	if err != nil {
		return err
	}
	partition, err := boundVolumePartition(facts, volume)
	if err != nil {
		return err
	}
	return checkUnlockedVolume(partition, volume)
}

// checkUnlockedVolume refuses an open volume that does not hold the requested
// filesystem.
func checkUnlockedVolume(partition BlockDevice, volume VolumePlan) error {
	device, err := mountDevice(partition, volume.mapping())
	if err != nil {
		return fmt.Errorf("partition %s %w", partition.Path, err)
	}
	for _, child := range partition.Partitions {
		if child.Path == device && child.FilesystemSignature != volume.Filesystem {
			held := child.FilesystemSignature
			if held == "" {
				held = "no"
			}
			return fmt.Errorf("it holds %s filesystem, not requested %s; set wipe to true to reformat it", held, volume.Filesystem)
		}
	}
	return nil
}

// check enforces the bound-disk rule for one volume operation: a destructive
// command runs only on a rechecked target, and any other only once the volume
// is bound.
func (c *volumeChecker) check(ctx context.Context, operation DiskOperation) error {
	volume, ok := findVolume(c.plan.VolumeMounts, operation.Volume)
	if !ok {
		return fmt.Errorf("volume %q is not in the disk plan", operation.Volume)
	}
	if !operation.Destructive {
		if volume.MountSource == "" {
			return fmt.Errorf("volume %q is not bound to a partition on disk %s", volume.Name, volume.Disk.Path)
		}
		return nil
	}
	facts, err := c.current(ctx)
	if err != nil {
		return err
	}
	if err := checkVolume(facts, volume); err != nil {
		return fmt.Errorf("%w: volume %q: %w", ErrVolumeRefused, volume.Name, err)
	}
	return nil
}

func findVolume(volumes []VolumePlan, name string) (VolumePlan, bool) {
	for _, volume := range volumes {
		if volume.Name == name {
			return volume, true
		}
	}
	return VolumePlan{}, false
}

func volumeOperations(volume VolumePlan, keyFile string) ([]DiskOperation, error) {
	if !volume.Destructive() {
		return nil, nil
	}
	device, err := volumeDevice(volume)
	if err != nil {
		return nil, fmt.Errorf("volume %q: %w", volume.Name, err)
	}
	if volume.Repartition {
		definition, err := volumeDefinition(volume, keyFile)
		if err != nil {
			return nil, err
		}
		repart := DiskOperation{Name: "repart-volume-" + volume.Name, Command: "systemd-repart", Args: repartArgs(device), Definitions: []string{definition}, Destructive: true, Volume: volume.Name}
		if volume.Encrypted {
			encryptRepart(&repart, volume.Name, keyFile)
		}
		return []DiskOperation{
			// systemd-repart cannot add a partition where the kernel still
			// lists an old one, so wipefs, which rereads the partition table,
			// clears the disk first, as it does for the system disk.
			{Name: "wipe-volume-" + volume.Name, Command: "wipefs", Args: []string{"--all", device}, Destructive: true, Volume: volume.Name},
			{Name: "settle-wipe-volume-" + volume.Name, Command: "udevadm", Args: []string{"settle"}},
			repart,
			{Name: "settle-volume-" + volume.Name, Command: "udevadm", Args: []string{"settle"}},
		}, nil
	}
	if volume.Encrypted {
		return nil, fmt.Errorf("volume %q can only be encrypted by repartitioning a selected disk", volume.Name)
	}
	// A selected existing partition grants no authority over its parent disk.
	// Format it in place; repart here would create a nested partition table.
	args := []string{}
	switch volume.Filesystem {
	case "xfs":
		args = append(args, "-K")
	case "ext4":
		args = append(args, "-E", "nodiscard")
	case "btrfs":
		args = append(args, "--nodiscard")
	}
	args = append(args, device)
	return []DiskOperation{
		{Name: "format-wipe-volume-" + volume.Name, Command: "wipefs", Args: []string{"--all", device}, Destructive: true, Volume: volume.Name},
		{Name: "format-volume-" + volume.Name, Command: "mkfs." + volume.Filesystem, Args: args, Destructive: true, Volume: volume.Name},
	}, nil
}

func partitionTypeGUID(kind string) string {
	switch kind {
	case "esp":
		return "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"
	case "xbootldr":
		return "bc13c2ff-59e6-4262-a352-b275fd6f7172"
	case "root-x86-64":
		return "4f68bce3-e8cd-4db1-96e7-fbcaf984b709"
	case "var":
		return "4d21b016-b534-45c2-a9fb-5c16e091fd2d"
	default:
		return "0fc63daf-8483-4772-8e79-3d69d8477de4"
	}
}

func ValidateAppliedLayout(facts HardwareFacts, plan DiskLayoutPlan) error {
	return ValidateAppliedLayoutAt(facts, plan, "")
}

// ValidateAppliedLayoutAt checks the installed layout through discovered
// hardware: the Katl partitions are on the bound target disk and mounted from
// it, and each volume is mounted from its bound partition.
func ValidateAppliedLayoutAt(facts HardwareFacts, plan DiskLayoutPlan, targetMountPrefix string) error {
	if targetMountPrefix == "" {
		targetMountPrefix = "/"
	}
	target, err := discovery.MatchBoundDisk(facts, plan.TargetDisk)
	if err != nil {
		return fmt.Errorf("target disk: %w", err)
	}

	partitionsByLabel := make(map[string]BlockDevice)
	for _, partition := range target.Partitions {
		partitionsByLabel[partition.GPTLabel] = partition
	}
	for _, expected := range plan.Partitions {
		partition, ok := partitionsByLabel[expected.GPTLabel]
		if !ok {
			return fmt.Errorf("partition label %s not found", expected.GPTLabel)
		}
		if bound := plan.PartitionUUIDs[expected.GPTLabel]; bound != "" && !strings.EqualFold(strings.TrimSpace(partition.PartitionUUID), bound) {
			return fmt.Errorf("%s on %s has PARTUUID %s, not the bound %s", expected.GPTLabel, target.Path, partition.PartitionUUID, bound)
		}
		if _, err := mountDevice(partition, stateMapping(expected.Encrypted)); err != nil {
			return fmt.Errorf("%s on %s %w", expected.GPTLabel, target.Path, err)
		}
	}
	if _, ok := partitionsByLabel[plan.Boot.RootPartitionLabel]; !ok {
		return fmt.Errorf("boot root label %s not found", plan.Boot.RootPartitionLabel)
	}
	for _, expected := range plan.Partitions {
		if expected.MountPath == "" || expected.Name == "root-a" {
			continue
		}
		target := targetPath(targetMountPrefix, expected.MountPath)
		source, ok := mountSource(facts.Mounts, target)
		if !ok {
			return fmt.Errorf("%s partition is not mounted at %s", expected.GPTLabel, target)
		}
		want, err := mountDevice(partitionsByLabel[expected.GPTLabel], stateMapping(expected.Encrypted))
		if err != nil {
			return fmt.Errorf("%s %w", expected.GPTLabel, err)
		}
		if source != want {
			return fmt.Errorf("%s is mounted from %s, not the target disk partition %s", target, source, want)
		}
	}

	for _, volume := range plan.VolumeMounts {
		target := targetPath(targetMountPrefix, volume.MountPath)
		source, ok := mountSource(facts.Mounts, target)
		if !ok {
			return fmt.Errorf("volume %q is not mounted at %s", volume.Name, target)
		}
		partition, err := boundVolumePartition(facts, volume)
		if err != nil {
			return fmt.Errorf("volume %q: %w", volume.Name, err)
		}
		device, err := mountDevice(partition, volume.mapping())
		if err != nil {
			return fmt.Errorf("volume %q partition %s %w", volume.Name, partition.Path, err)
		}
		binding, err := bindVolume(facts, volume)
		if err != nil {
			return fmt.Errorf("volume %q: %w", volume.Name, err)
		}
		if bound, _ := VolumeBindingMountSource(binding); volume.MountSource == "" || bound != volume.MountSource {
			return fmt.Errorf("volume %q partition %s is %s, not the bound %q", volume.Name, partition.Path, bound, volume.MountSource)
		}
		if source != device {
			return fmt.Errorf("%s is mounted from %s, not volume %q partition %s", target, source, volume.Name, device)
		}
	}

	return nil
}

// mountDevice returns the device a partition's filesystem is mounted from: the
// partition itself, or the mapping opened on it when mapping names one. It
// refuses a partition whose encryption differs from the one requested.
func mountDevice(partition BlockDevice, mapping string) (string, error) {
	if mapping == "" {
		if partition.FilesystemSignature == discovery.SignatureLUKS {
			return "", fmt.Errorf("is encrypted with LUKS, but no encryption was requested")
		}
		return partition.Path, nil
	}
	if discovery.PartitionContent(partition) != discovery.ContentUnlocked {
		return "", fmt.Errorf("is not an unlocked LUKS2 volume, but encryption was requested")
	}
	path := "/dev/mapper/" + mapping
	for _, child := range partition.Partitions {
		if child.Type == discovery.DeviceCrypt && child.Path == path {
			return child.Path, nil
		}
	}
	return "", fmt.Errorf("is not open as %s", path)
}

// ForeignVolumeMount returns the storage mounted at a volume's mount point when
// it is not what the volume is bound to, named by PARTUUID where it has one,
// and "" when nothing or the bound storage is mounted there. The error is the
// *VolumeBindingError of a binding that does not resolve.
func ForeignVolumeMount(facts HardwareFacts, system BlockDevice, binding VolumeBinding, encrypted bool) (string, error) {
	var source string
	for _, mount := range facts.Mounts {
		// Mounts stacked on a target follow the ones they cover.
		if mount.Target == VolumeMountRoot+"/"+binding.Name {
			source = mount.Source
		}
	}
	if source == "" {
		return "", nil
	}
	partition, err := MatchVolumeBinding(facts, system, binding)
	if err == nil {
		mapping := ""
		if encrypted {
			mapping = VolumeMapping(binding.Name)
		}
		if device, deviceErr := mountDevice(partition, mapping); deviceErr == nil && device == source {
			return "", nil
		}
	}
	return mountedStorageName(facts.BlockDevices, source), err
}

// mountedStorageName names a mounted device by the partition that holds it,
// directly or through a mapping.
func mountedStorageName(devices []BlockDevice, source string) string {
	var holds func(BlockDevice) bool
	holds = func(device BlockDevice) bool {
		return device.Path == source || slices.ContainsFunc(device.Partitions, holds)
	}
	for _, device := range devices {
		for _, partition := range device.Partitions {
			if partition.PartitionUUID != "" && holds(partition) {
				return "PARTUUID=" + partition.PartitionUUID
			}
		}
	}
	return source
}

func stateMapping(encrypted bool) string {
	if encrypted {
		return StateMapping
	}
	return ""
}

func isRootWrite(operation DiskOperation) bool {
	return operation.Name == "write-root-a" || operation.Name == "write-root-b"
}

func validateRootWrite(operation DiskOperation, plan RootSlotWritePlan) error {
	if len(operation.Args) != 1 || operation.Args[0] != plan.TargetPartition.GPTLabel {
		return fmt.Errorf("%s target label does not match root slot plan", operation.Name)
	}
	return nil
}

func hasDestructiveOperations(operations []DiskOperation) bool {
	for _, operation := range operations {
		if operation.Destructive {
			return true
		}
	}
	return false
}

func mountSource(mounts []MountFact, target string) (string, bool) {
	for _, mount := range mounts {
		if mount.Target == target {
			return mount.Source, true
		}
	}
	return "", false
}
