package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/recoverykey"
	"github.com/katl-dev/katl/internal/systemdisk"
)

type volumeTransitionPlan struct {
	stopNames       []string
	prepare         []disk.VolumePlan
	bindings        []generation.VolumeBinding
	requiredRebinds []string
}

func (p volumeTransitionPlan) validateApplyMode(mode string) error {
	if mode == generation.ApplyModeLive || len(p.stopNames) == 0 && len(p.prepare) == 0 {
		return nil
	}
	return fmt.Errorf("volume changes that stop or prepare devices require live apply and cannot be combined with next-boot-only changes; apply the volume change separately")
}

type VolumeRebindAuthorityError struct {
	Required    []string
	Transitions []string
}

func (e *VolumeRebindAuthorityError) Error() string {
	flags := make([]string, 0, len(e.Required))
	for _, required := range e.Required {
		flags = append(flags, "--rebind-volume "+required)
	}
	message := "volume replacement requires explicit rebind authority: " + strings.Join(flags, ", ")
	if len(e.Transitions) > 0 {
		message += " (" + strings.Join(e.Transitions, "; ") + ")"
	}
	return message
}

// encryptedCreations names the volumes the plan creates and encrypts, each of
// which needs a recovery key.
func (p volumeTransitionPlan) encryptedCreations() []string {
	return disk.DiskLayoutPlan{VolumeMounts: p.prepare}.EncryptedCreations()
}

func (e *Executor) applyVolumes(ctx context.Context, keys volumeKeys, current, desired manifest.Manifest, currentBindings []generation.VolumeBinding, nodeName string, acknowledgements, rebinds []string) ([]generation.VolumeBinding, error) {
	run := e.RunTool
	if run == nil {
		run = runChildProcess
	}
	source := e.volumeDevices.source(run)
	plan, err := planVolumeTransition(ctx, e.Root, e.volumeDevices, run, current, desired, currentBindings, nodeName, acknowledgements, rebinds)
	if err != nil {
		return nil, err
	}

	encryptor := disk.DiskExecutor{Commands: liveVolumeRunner{volumeDiscoveryRunner{run: run}}, Discovery: source, KeyDir: keys.dir}
	if keys.dir != "" {
		defer os.RemoveAll(keys.dir)
	}
	// A node that cannot create or open the encrypted volumes refuses before
	// it stops anything.
	err = encryptor.CheckEncryption(ctx, disk.DiskLayoutPlan{VolumeMounts: plan.prepare}, keys.keys)
	if err == nil {
		err = encryptor.ProvePreserved(ctx, plan.prepare)
	}
	if err != nil {
		return nil, fmt.Errorf("encrypted volumes: %w; no volume was stopped or changed", err)
	}

	recovery := volumeRecovery{run: run, devices: e.volumeDevices, bindings: volumeBindingsByName(currentBindings), prepared: plan.prepare}
	for _, name := range plan.stopNames {
		unit, err := generation.MountUnitName("/var/mnt/" + name)
		if err != nil {
			return nil, recovery.fail(ctx, err)
		}
		result := run(ctx, []string{"systemctl", "stop", unit}, nil)
		// Exit status 5 means the unit is not loaded, so nothing was mounted
		// and there is nothing to start again.
		if result.Err == nil && result.ExitStatus == 5 {
			continue
		}
		if result.Err != nil || result.ExitStatus != 0 {
			err := fmt.Errorf("stop volume %s: %s; stop workloads using /var/mnt/%s and retry", name, toolFailure(result), name)
			return nil, recovery.fail(ctx, err)
		}
		recovery.stopped = append(recovery.stopped, name)
	}
	if err := closeVolumeMappings(ctx, run, current.Install.Volumes, plan); err != nil {
		return nil, recovery.fail(ctx, err)
	}
	if len(plan.prepare) == 0 {
		return plan.bindings, nil
	}

	recovery.rewritten, err = prepareLiveVolumes(ctx, encryptor, e.Root, plan.prepare, keys.keys)
	if err != nil {
		return nil, recovery.fail(ctx, fmt.Errorf("%w; check the disks attached to the node, then retry the apply", err))
	}
	// udev settles so the partitions just created or formatted are visible
	// before they are bound.
	if err := runVolumeTool(ctx, run, "settle udev", "udevadm", "settle"); err != nil {
		return nil, recovery.fail(ctx, err)
	}
	facts, err := discoverVolumeFacts(ctx, source)
	if err != nil {
		return nil, recovery.fail(ctx, err)
	}
	_, diskBindings, err := disk.BindVolumePlans(facts, plan.prepare)
	if err != nil {
		return nil, recovery.fail(ctx, fmt.Errorf("bind prepared volumes: %w; check the disks attached to the node, then retry the apply", err))
	}
	byName := volumeBindingsByName(plan.bindings)
	for _, binding := range diskBindings {
		byName[binding.Name] = generation.VolumeBinding{
			Name: binding.Name, PartitionUUID: binding.PartitionUUID, FilesystemUUID: binding.FilesystemUUID,
		}
	}
	return sortedVolumeBindings(byName), nil
}

// closeVolumeMappings closes the mappings of the encrypted volumes the plan
// stops or prepares. systemd-cryptsetup reports success for a name that is
// already open, whatever it is open on, so a mapping left open would be
// mounted in place of the volume's new storage.
func closeVolumeMappings(ctx context.Context, run ToolRunner, current []manifest.Volume, plan volumeTransitionPlan) error {
	var names []string
	for _, volume := range current {
		if volume.Encrypted() && slices.Contains(plan.stopNames, volume.Name) {
			names = append(names, volume.Name)
		}
	}
	for _, volume := range plan.prepare {
		if volume.Encrypted {
			names = append(names, volume.Name)
		}
	}
	for _, name := range uniqueSorted(names) {
		if err := lockVolumeMapping(ctx, run, disk.VolumeMapping(name)); err != nil {
			return fmt.Errorf("lock volume %s: %w; stop workloads using /var/mnt/%s and retry", name, err, name)
		}
	}
	return nil
}

// lockVolumeMapping closes a volume's mapping on the running node. Opening a
// mapping starts its crypttab unit, which stays active after a bare detach and
// then never opens the volume again, so the unit is stopped too. The detach
// comes first: it fails on a mapping in use, whose mount stopping the unit
// would take down.
func lockVolumeMapping(ctx context.Context, run ToolRunner, mapping string) error {
	if err := runVolumeTool(ctx, run, "close "+mapping, "systemd-cryptsetup", "detach", mapping); err != nil {
		return err
	}
	unit := systemdisk.CryptsetupUnit(mapping)
	// Exit status 5 means the unit is not loaded.
	result := run(ctx, []string{"systemctl", "stop", unit}, nil)
	if result.ExitStatus != 5 && (result.Err != nil || result.ExitStatus != 0) {
		return fmt.Errorf("stop %s: %s", unit, toolFailure(result))
	}
	return nil
}

func changedVolumes(current, desired manifest.Manifest) ([]string, []manifest.Volume) {
	currentByName := volumesByName(current.Install.Volumes)
	desiredByName := volumesByName(desired.Install.Volumes)
	var stopNames []string
	for name, before := range currentByName {
		after, remains := desiredByName[name]
		if remains && reflect.DeepEqual(before, after) {
			continue
		}
		stopNames = append(stopNames, name)
	}
	sort.Strings(stopNames)

	var changed []manifest.Volume
	for name, after := range desiredByName {
		if before, exists := currentByName[name]; exists && reflect.DeepEqual(before, after) {
			continue
		}
		changed = append(changed, after)
	}
	sort.Slice(changed, func(i, j int) bool { return changed[i].Name < changed[j].Name })
	return stopNames, changed
}

// planVolumeTransition plans an apply's volume changes and requires rebind
// authority for those that replace a bound volume, or that erase storage this
// node has bound under any generation recorded below root.
func planVolumeTransition(ctx context.Context, root string, devices volumeDevices, run ToolRunner, current, desired manifest.Manifest, currentBindings []generation.VolumeBinding, nodeName string, acknowledgements, rebinds []string) (volumeTransitionPlan, error) {
	if err := disk.ValidateDestructiveVolumeAcknowledgementKeys(acknowledgements); err != nil {
		return volumeTransitionPlan{}, err
	}
	if err := disk.ValidateVolumeRebindKeys(rebinds); err != nil {
		return volumeTransitionPlan{}, err
	}
	stopNames, _ := changedVolumes(current, desired)
	if len(current.Install.Volumes) == 0 && len(desired.Install.Volumes) == 0 {
		return volumeTransitionPlan{bindings: sortedVolumeBindings(volumeBindingsByName(currentBindings))}, nil
	}
	if len(desired.Install.Volumes) == 0 {
		return volumeTransitionPlan{stopNames: stopNames, bindings: sortedVolumeBindings(volumeBindingsByName(currentBindings))}, nil
	}
	facts, err := discoverVolumeFacts(ctx, devices.source(run))
	if err != nil {
		return volumeTransitionPlan{}, err
	}
	currentNames := make([]string, 0, len(current.Install.Volumes))
	for _, volume := range current.Install.Volumes {
		currentNames = append(currentNames, volume.Name)
	}
	facts = disk.WithoutVolumeUse(facts, currentNames)
	rootDisk, err := systemDiskDevice(facts, devices.systemDisk)
	if err != nil {
		return volumeTransitionPlan{}, err
	}

	currentVolumes := volumesByName(current.Install.Volumes)
	currentByName := volumeBindingsByName(currentBindings)
	// Retain bindings for removed volumes as generation-owned tombstones. They
	// render no mount, but prevent remove/re-add from bypassing replacement
	// authority for the same logical name.
	desiredBindings := volumeBindingsByName(currentBindings)
	var prepare []disk.VolumePlan
	var requiredRebinds []string
	var rebindTransitions []string
	nodeName = storageAuthorityNodeName(nodeName, current)

	// Unchanged volumes still found by their bindings are kept as they are;
	// every other desired volume is resolved again. All of them are planned
	// together, so no volume can claim storage another one holds.
	var kept []disk.VolumeBinding
	var resolve []manifest.Volume
	var changed []bool
	for _, desiredVolume := range desired.Install.Volumes {
		before, existed := currentVolumes[desiredVolume.Name]
		configChanged := !existed || !reflect.DeepEqual(before, desiredVolume)
		binding, wasBound := currentByName[desiredVolume.Name]
		if wasBound && !configChanged {
			if _, matchErr := disk.MatchVolumeBinding(facts, rootDisk, diskVolumeBinding(binding)); matchErr == nil {
				desiredBindings[binding.Name] = binding
				kept = append(kept, diskVolumeBinding(binding))
				continue
			}
		}
		if !configChanged {
			// Wipe is desired provisioning state, not permission to repeat a
			// destructive action merely to migrate a legacy generation binding.
			desiredVolume.Wipe = false
		}
		resolve = append(resolve, desiredVolume)
		changed = append(changed, configChanged)
	}
	// Every volume the apply stops is changed or removed, and its current
	// storage is held until the apply succeeds.
	var released []disk.VolumeBinding
	for _, name := range stopNames {
		if binding, ok := currentByName[name]; ok {
			released = append(released, diskVolumeBinding(binding))
		}
	}
	plans, err := disk.PlanVolumeChanges(facts, rootDisk, manifest.BuildVolumeRequests(resolve), kept, released)
	if err != nil {
		return volumeTransitionPlan{}, err
	}

	recorded, err := recordedBindingsAtRisk(root, plans)
	if err != nil {
		return volumeTransitionPlan{}, err
	}
	for i, candidate := range plans {
		binding, wasBound := currentByName[candidate.Name]
		var candidateBinding generation.VolumeBinding
		if !candidate.Repartition {
			_, bound, bindErr := disk.BindVolumePlans(facts, []disk.VolumePlan{candidate})
			if bindErr != nil {
				return volumeTransitionPlan{}, bindErr
			}
			candidateBinding = generationVolumeBinding(bound[0])
		}
		if wasBound && (candidate.Repartition || !sameVolumeDevice(binding, candidateBinding)) {
			key := nodeName + "/" + candidate.Name
			requiredRebinds = append(requiredRebinds, key)
			rebindTransitions = append(rebindTransitions, fmt.Sprintf("%s: %s -> %s", key, volumeBindingDescription(binding), candidateVolumeDescription(candidate, candidateBinding)))
		}
		erased, err := disk.ErasedBindings(facts, candidate, recorded)
		if err != nil {
			return volumeTransitionPlan{}, err
		}
		for _, bound := range erased {
			// A replacement of the same name may already need this key; the
			// refusal still has to say which recorded data it erases.
			key := nodeName + "/" + bound.Name
			requiredRebinds = append(requiredRebinds, key)
			transition := fmt.Sprintf("%s: volume %s would erase its data on %s", key, candidate.Name, volumeBindingDescription(generationVolumeBinding(bound)))
			// The volume can keep its own data; another name cannot adopt it.
			if bound.Name == candidate.Name {
				transition += ", set wipe: false to keep it"
			}
			// Bindings of one partition that differ only in filesystem read
			// the same.
			if !slices.Contains(rebindTransitions, transition) {
				rebindTransitions = append(rebindTransitions, transition)
			}
		}
		if changed[i] {
			prepare = append(prepare, candidate)
		} else {
			desiredBindings[candidate.Name] = candidateBinding
		}
	}

	result := volumeTransitionPlan{
		stopNames: stopNames, prepare: prepare, bindings: sortedVolumeBindings(desiredBindings),
		requiredRebinds: uniqueSorted(requiredRebinds),
	}
	if missing := missingAuthorities(result.requiredRebinds, rebinds); len(missing) > 0 {
		return result, &VolumeRebindAuthorityError{Required: missing, Transitions: rebindTransitions}
	}
	return result, nil
}

func (s *Server) validateVolumeTransition(ctx context.Context, nodeName string, current, desired manifest.Manifest, currentBindings []generation.VolumeBinding, acknowledgements, rebinds []string) (volumeTransitionPlan, error) {
	run := s.RunVolumeDiscovery
	if run == nil {
		run = runChildProcess
	}
	return planVolumeTransition(ctx, s.Root, s.volumeDevices, run, current, desired, currentBindings, nodeName, acknowledgements, rebinds)
}

// recordedBindingsAtRisk reads the node's recorded bindings when a plan
// erases anything.
func recordedBindingsAtRisk(root string, plans []disk.VolumePlan) ([]disk.VolumeBinding, error) {
	if !slices.ContainsFunc(plans, disk.VolumePlan.Destructive) {
		return nil, nil
	}
	recorded, err := generation.RecordedVolumeBindings(root)
	if err != nil {
		return nil, fmt.Errorf("check which volumes this node has bound before erasing storage: %w", err)
	}
	out := make([]disk.VolumeBinding, 0, len(recorded))
	for _, binding := range recorded {
		out = append(out, diskVolumeBinding(binding))
	}
	return out, nil
}

func diskVolumeBinding(binding generation.VolumeBinding) disk.VolumeBinding {
	return disk.VolumeBinding{Name: binding.Name, PartitionUUID: binding.PartitionUUID, FilesystemUUID: binding.FilesystemUUID}
}

func generationVolumeBinding(binding disk.VolumeBinding) generation.VolumeBinding {
	return generation.VolumeBinding{Name: binding.Name, PartitionUUID: binding.PartitionUUID, FilesystemUUID: binding.FilesystemUUID}
}

func volumeBindingsByName(bindings []generation.VolumeBinding) map[string]generation.VolumeBinding {
	out := make(map[string]generation.VolumeBinding, len(bindings))
	for _, binding := range bindings {
		out[binding.Name] = binding
	}
	return out
}

func sortedVolumeBindings(bindings map[string]generation.VolumeBinding) []generation.VolumeBinding {
	out := make([]generation.VolumeBinding, 0, len(bindings))
	for _, binding := range bindings {
		out = append(out, binding)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// sameVolumeDevice reports whether two bindings name the same storage. A
// partition whose filesystem was recreated keeps its PARTUUID but is no
// longer the bound volume, so recorded filesystem UUIDs must also agree.
func sameVolumeDevice(left, right generation.VolumeBinding) bool {
	if strings.TrimSpace(left.PartitionUUID) != "" && strings.TrimSpace(right.PartitionUUID) != "" {
		if !strings.EqualFold(strings.TrimSpace(left.PartitionUUID), strings.TrimSpace(right.PartitionUUID)) {
			return false
		}
		leftFS, rightFS := strings.TrimSpace(left.FilesystemUUID), strings.TrimSpace(right.FilesystemUUID)
		return leftFS == "" || rightFS == "" || strings.EqualFold(leftFS, rightFS)
	}
	return strings.TrimSpace(left.FilesystemUUID) != "" && strings.EqualFold(strings.TrimSpace(left.FilesystemUUID), strings.TrimSpace(right.FilesystemUUID))
}

func volumeBindingDescription(binding generation.VolumeBinding) string {
	source, err := disk.VolumeBindingMountSource(diskVolumeBinding(binding))
	if err != nil {
		return "unbound"
	}
	return source
}

func candidateVolumeDescription(plan disk.VolumePlan, binding generation.VolumeBinding) string {
	if source := volumeBindingDescription(binding); source != "unbound" {
		return source
	}
	return plan.Disk.Path + " (identity assigned during provisioning)"
}

func missingAuthorities(required, provided []string) []string {
	have := make(map[string]struct{}, len(provided))
	for _, value := range provided {
		have[strings.TrimSpace(value)] = struct{}{}
	}
	var missing []string
	for _, value := range required {
		if _, ok := have[value]; !ok {
			missing = append(missing, value)
		}
	}
	return missing
}

func uniqueSorted(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		seen[value] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for value := range seen {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func storageAuthorityNodeName(requested string, current manifest.Manifest) string {
	if requested = strings.TrimSpace(requested); requested != "" {
		return requested
	}
	if current.Node.Bootstrap != nil {
		if name := strings.TrimSpace(current.Node.Bootstrap.InventoryNodeName); name != "" {
			return name
		}
	}
	return strings.TrimSpace(current.Node.Identity.Hostname)
}

func discoverVolumeFacts(ctx context.Context, source discovery.DiscoverySource) (discovery.HardwareFacts, error) {
	facts, err := source.Discover(ctx)
	if err != nil {
		return discovery.HardwareFacts{}, fmt.Errorf("rediscover volume targets: %w", err)
	}
	return facts, nil
}

// systemDiskDevice finds the resolved system disk among the discovered block
// devices. Both the kernel name and the diskseq must match, so a disk that
// took the name after resolution is not mistaken for it.
func systemDiskDevice(facts discovery.HardwareFacts, resolve func() (systemdisk.Layout, error)) (discovery.BlockDevice, error) {
	layout, err := resolve()
	if err != nil {
		return discovery.BlockDevice{}, err
	}
	var disks []discovery.BlockDevice
	for _, device := range facts.BlockDevices {
		if device.Name == layout.Disk.Name && device.DiskSeq == layout.Disk.Seq {
			disks = append(disks, device)
		}
	}
	if len(disks) != 1 {
		return discovery.BlockDevice{}, fmt.Errorf("identify the system disk: %d discovered disks are %s with diskseq %d, which holds the running root; want 1", len(disks), layout.Disk.Name, layout.Disk.Seq)
	}
	return disks[0], nil
}

func volumesByName(volumes []manifest.Volume) map[string]manifest.Volume {
	out := make(map[string]manifest.Volume, len(volumes))
	for _, volume := range volumes {
		out[volume.Name] = volume
	}
	return out
}

type volumeDiscoveryRunner struct {
	run ToolRunner
}

func (r volumeDiscoveryRunner) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	result := r.run(ctx, append([]string{name}, args...), nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return nil, fmt.Errorf("%s: %s", name, toolFailure(result))
	}
	return result.Stdout, nil
}

// prepareLiveVolumes creates the volumes' mount points, then provisions them
// through the disk executor and returns the volumes it rewrote.
func prepareLiveVolumes(ctx context.Context, executor disk.DiskExecutor, root string, plans []disk.VolumePlan, keys map[string]recoverykey.Key) ([]string, error) {
	for _, plan := range plans {
		mountPath := filepath.Join(filepath.Clean(root), plan.MountPath[1:])
		if err := os.MkdirAll(mountPath, 0o755); err != nil {
			return nil, fmt.Errorf("create volume %q mount point: %w", plan.Name, err)
		}
	}
	return executor.PrepareVolumes(ctx, plans, keys)
}

func (r volumeDiscoveryRunner) Run(ctx context.Context, name string, args ...string) error {
	return runVolumeTool(ctx, r.run, name, append([]string{name}, args...)...)
}

// liveVolumeRunner runs the storage commands that prepare and prove volumes on
// a running node, closing mappings as that node requires.
type liveVolumeRunner struct{ volumeDiscoveryRunner }

func (r liveVolumeRunner) Run(ctx context.Context, name string, args ...string) error {
	if name == "systemd-cryptsetup" && len(args) == 2 && args[0] == "detach" {
		return lockVolumeMapping(ctx, r.run, args[1])
	}
	return r.volumeDiscoveryRunner.Run(ctx, name, args...)
}

func runVolumeTool(ctx context.Context, run ToolRunner, action string, argv ...string) error {
	result := run(ctx, argv, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("%s: %s", action, toolFailure(result))
	}
	return nil
}

// volumeDevices names the host directories volume discovery reads and how the
// system disk is resolved. The zero value reads the running host.
type volumeDevices struct {
	sysBlockDir  string
	byIDDir      string
	byPathDir    string
	byDiskSeqDir string
	bootedDisk   func() (systemdisk.Layout, error)
}

// systemDisk resolves the disk holding the partition backing /.
func (d volumeDevices) systemDisk() (systemdisk.Layout, error) {
	if d.bootedDisk != nil {
		return d.bootedDisk()
	}
	return bootedSystemDisk()
}

func (d volumeDevices) source(run ToolRunner) discovery.CommandDiscoverySource {
	return discovery.CommandDiscoverySource{
		Commands:     volumeDiscoveryRunner{run: run},
		SysBlockDir:  d.sysBlockDir,
		ByIDDir:      d.byIDDir,
		ByPathDir:    d.byPathDir,
		ByDiskSeqDir: d.byDiskSeqDir,
	}
}

// volumeRecovery records what a live volume apply has done to the node's
// storage so that, when it fails, it can restore what is still intact.
type volumeRecovery struct {
	run     ToolRunner
	devices volumeDevices
	// bindings are the current generation's volume bindings, which the
	// stopped volumes' mount units mount.
	bindings map[string]generation.VolumeBinding
	// prepared are the plans of the volumes the apply prepares.
	prepared []disk.VolumePlan
	// stopped are the volumes whose mount units the apply stopped.
	stopped []string
	// rewritten are the volumes a destructive command was started on.
	rewritten []string
}

// volumeStorage is a disk, by kernel attachment sequence, or one partition on
// it; partition 0 is the whole disk.
type volumeStorage struct {
	diskSeq   uint64
	partition uint64
}

// touched lists the storage the rewritten volumes' commands write.
func (r volumeRecovery) touched() map[volumeStorage]string {
	out := map[volumeStorage]string{}
	for _, plan := range r.prepared {
		if !slices.Contains(r.rewritten, plan.Name) {
			continue
		}
		storage := volumeStorage{diskSeq: plan.Disk.DiskSeq}
		if !plan.Repartition {
			storage.partition = plan.Partition.Number
		}
		out[storage] = plan.Name
	}
	return out
}

// rewrittenBy names the rewritten volume whose commands wrote the storage the
// named volume's current binding resolves to, or returns "" when its storage
// was not written. A binding that cannot be matched to one partition is an
// error: its storage cannot be shown to be intact.
func (r volumeRecovery) rewrittenBy(facts discovery.HardwareFacts, touched map[volumeStorage]string, name string) (string, error) {
	binding, ok := r.bindings[name]
	if !ok {
		return "", nil
	}
	system, err := systemDiskDevice(facts, r.devices.systemDisk)
	if err != nil {
		return "", err
	}
	partition, err := disk.MatchVolumeBinding(facts, system, diskVolumeBinding(binding))
	if err != nil {
		return "", err
	}
	for _, device := range facts.BlockDevices {
		if !slices.ContainsFunc(device.Partitions, func(candidate discovery.BlockDevice) bool { return candidate.Path == partition.Path }) {
			continue
		}
		for _, storage := range []volumeStorage{{diskSeq: device.DiskSeq}, {diskSeq: device.DiskSeq, partition: partition.PartitionNumber}} {
			if owner, ok := touched[storage]; ok {
				return owner, nil
			}
		}
	}
	return "", nil
}

// fail starts the mount units of the stopped volumes whose storage was not
// rewritten, so a refused change leaves their workloads' storage mounted. A
// volume stays unmounted when its own storage, or the storage its current
// binding resolves to, was rewritten, since its unit could mount the new empty
// filesystem as if it held the old data. The error names each volume left
// unmounted and what to do next.
func (r volumeRecovery) fail(ctx context.Context, cause error) error {
	touched := r.touched()
	var facts discovery.HardwareFacts
	var checkErr error
	if len(touched) > 0 {
		// udev settles so partitions a failed command left behind are
		// visible before the stopped volumes are resolved.
		checkErr = runVolumeTool(ctx, r.run, "settle udev", "udevadm", "settle")
		if checkErr == nil {
			facts, checkErr = discoverVolumeFacts(ctx, r.devices.source(r.run))
		}
	}

	var restarted, failed, overwritten, unchecked, writers []string
	causes := map[string]error{}
	for _, name := range r.stopped {
		if slices.Contains(r.rewritten, name) {
			continue
		}
		if len(touched) > 0 {
			if checkErr != nil {
				unchecked = append(unchecked, name)
				causes[name] = checkErr
				continue
			}
			owner, err := r.rewrittenBy(facts, touched, name)
			if err != nil {
				// A binding that resolves to no single partition leaves no
				// device for its unit to mount, or an unknown one.
				unchecked = append(unchecked, name)
				causes[name] = err
				continue
			}
			if owner != "" {
				overwritten = append(overwritten, name)
				if !slices.Contains(writers, owner) {
					writers = append(writers, owner)
				}
				continue
			}
		}
		unit, err := generation.MountUnitName("/var/mnt/" + name)
		if err == nil {
			err = runVolumeTool(ctx, r.run, "start "+unit, "systemctl", "start", unit)
		}
		if err != nil {
			failed = append(failed, name)
		} else {
			restarted = append(restarted, name)
		}
	}

	err := cause
	if len(restarted) > 0 {
		err = fmt.Errorf("%w; volumes %s were stopped for this apply and have been mounted again", err, strings.Join(restarted, ", "))
	}
	if len(failed) > 0 {
		units := make([]string, 0, len(failed))
		for _, name := range failed {
			unit, _ := generation.MountUnitName("/var/mnt/" + name)
			units = append(units, unit)
		}
		err = fmt.Errorf("%w; volumes %s were stopped for this apply and could not be mounted again; once their disks are attached, run systemctl start %s on the node", err, strings.Join(failed, ", "), strings.Join(units, " "))
	}
	if len(overwritten) > 0 {
		err = fmt.Errorf("%w; volumes %s were stopped for this apply and left unmounted, because the storage they are bound to was repartitioned or formatted for volumes %s, so the data they held may be gone; check that storage before mounting them again", err, strings.Join(overwritten, ", "), strings.Join(writers, ", "))
	}
	if len(unchecked) > 0 {
		details := make([]string, 0, len(unchecked))
		for _, name := range unchecked {
			details = append(details, fmt.Sprintf("%s (%v)", name, causes[name]))
		}
		err = fmt.Errorf("%w; volumes %s were stopped for this apply and left unmounted, because their storage could not be checked against the volumes being rewritten: %s; check their disks, then retry the apply", err, strings.Join(unchecked, ", "), strings.Join(details, "; "))
	}
	if len(r.rewritten) > 0 {
		err = fmt.Errorf("%w; volumes %s were being repartitioned or formatted when the apply stopped, so they may hold incomplete filesystems; a rewritten volume stays unmounted until the apply is retried, which finishes preparing it once the cause is fixed", err, strings.Join(r.rewritten, ", "))
	}
	return err
}
