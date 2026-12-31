package agent

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/operation"
)

// volumeRestoreTimeout bounds mounting the stopped volumes of a failed apply,
// which runs even when the apply was cancelled.
const volumeRestoreTimeout = 2 * time.Minute

// volumeRecovery owns what a live apply has done to each volume. It records each
// step before the step runs, so an interrupted operation can name the volumes,
// and when the apply fails it mounts what is still intact and describes the
// rest. The zero value has changed nothing.
type volumeRecovery struct {
	run     ToolRunner
	devices volumeDevices
	// bindings are the current generation's volume bindings, which the
	// stopped volumes' mount units mount.
	bindings map[string]generation.VolumeBinding
	// prepared are the plans of the volumes the apply prepares, set once it
	// may have written or mounted anything for them.
	prepared []disk.VolumePlan
	// mapped are the volumes whose encrypted mapping may be open on storage
	// other than what the current binding names.
	mapped []string
	// stopped are the volumes whose mount units the apply stopped and has not
	// started again.
	stopped []string
	// rewritten are the volumes a destructive command was started on.
	rewritten []string
	// record persists the progress; nil when the apply has no operation.
	record func([]operation.VolumeProgress) error
}

func (r *volumeRecovery) save() error {
	if r.record == nil {
		return nil
	}
	var progress []operation.VolumeProgress
	names := uniqueSorted(append(slices.Clone(r.stopped), r.rewritten...))
	for _, name := range names {
		progress = append(progress, operation.VolumeProgress{
			Name: name, Stopped: slices.Contains(r.stopped, name), Rewritten: slices.Contains(r.rewritten, name),
		})
	}
	if err := r.record(progress); err != nil {
		return fmt.Errorf("record volume progress: %w", err)
	}
	return nil
}

// stop stops a volume's mount unit.
func (r *volumeRecovery) stop(ctx context.Context, name string) error {
	unit, err := generation.MountUnitName("/var/mnt/" + name)
	if err != nil {
		return err
	}
	before := r.stopped
	r.stopped = append(slices.Clone(before), name)
	if err := r.save(); err != nil {
		r.stopped = before
		return err
	}
	result := r.run(ctx, []string{"systemctl", "stop", unit}, nil)
	// Exit status 5 means the unit is not loaded, so nothing was mounted
	// and there is nothing to start again.
	if result.Err == nil && result.ExitStatus == 5 {
		r.stopped = before
		return nil
	}
	if result.Err != nil || result.ExitStatus != 0 {
		r.stopped = before
		return fmt.Errorf("stop volume %s: %s; stop workloads using /var/mnt/%s and retry", name, toolFailure(result), name)
	}
	return nil
}

// rewriting records, before preparation, every volume whose storage it may
// write.
func (r *volumeRecovery) rewriting(plans []disk.VolumePlan) error {
	for _, plan := range plans {
		if plan.Destructive() {
			r.rewritten = append(r.rewritten, plan.Name)
		}
	}
	if err := r.save(); err != nil {
		r.rewritten = nil
		return err
	}
	return nil
}

// settleRewritten narrows the rewritten volumes to those preparation wrote.
func (r *volumeRecovery) settleRewritten(names []string) {
	r.rewritten = names
	r.saveNarrowed()
}

// saveNarrowed persists progress that is less than what was last recorded. A
// failed write leaves the record overstating the change, which is safe.
func (r *volumeRecovery) saveNarrowed() {
	if err := r.save(); err != nil {
		log.Print(err)
	}
}

// changed reports whether the apply leaves any volume other than as it was.
func (r *volumeRecovery) changed() bool {
	return len(r.stopped) > 0 || len(r.rewritten) > 0
}

// nextAction adds what to do about volumes left unmounted to next.
func (r *volumeRecovery) nextAction(next string) string {
	if len(r.stopped) == 0 {
		return next
	}
	return next + "; " + volumeNextAction(r.stopped)
}

func volumeNextAction(names []string) string {
	return fmt.Sprintf("check 'katlctl node status' for volumes %s, then run the same 'katlctl cluster apply' again, or reboot the node to mount the previous volumes whose storage is intact", strings.Join(names, ", "))
}

func rewrittenVolumes(names []string) string {
	return fmt.Sprintf("the storage selected for volumes %s was repartitioned or formatted by this apply and may hold incomplete filesystems; retrying the apply finishes preparing them once the cause is fixed", strings.Join(names, ", "))
}

func unmountedVolumes(names []string) string {
	return fmt.Sprintf("volumes %s were stopped for this apply and may not be mounted", strings.Join(names, ", "))
}

// abandon describes the volumes of a failed apply that may have left its own
// configuration in use. The mount units on the node may then be the rejected
// ones, so none is started.
func (r *volumeRecovery) abandon(cause error) error {
	err := cause
	if len(r.stopped) > 0 {
		err = fmt.Errorf("%w; %s", err, unmountedVolumes(r.stopped))
	}
	if len(r.rewritten) > 0 {
		err = fmt.Errorf("%w; %s", err, rewrittenVolumes(r.rewritten))
	}
	return err
}

// describeInterruptedVolumes adds the volumes an interrupted apply changed to
// its failure reason and next action.
func describeInterruptedVolumes(progress []operation.VolumeProgress, readErr error, reason, next string) (string, string) {
	if readErr != nil {
		return fmt.Sprintf("%s; which volumes it changed is unknown: %v", reason, readErr), next + "; check 'katlctl node status' for volumes that are not mounted"
	}
	var stopped, rewritten []string
	for _, volume := range progress {
		if volume.Stopped {
			stopped = append(stopped, volume.Name)
		}
		if volume.Rewritten {
			rewritten = append(rewritten, volume.Name)
		}
	}
	if len(stopped) > 0 {
		reason += "; " + unmountedVolumes(stopped)
		next = volumeNextAction(stopped)
	}
	if len(rewritten) > 0 {
		reason += "; " + rewrittenVolumes(rewritten)
	}
	return reason, next
}

// volumeStorage is a disk, by kernel attachment sequence, or one partition on
// it; partition 0 is the whole disk.
type volumeStorage struct {
	diskSeq   uint64
	partition uint64
}

// touched lists the storage the rewritten volumes' commands write.
func (r *volumeRecovery) touched() map[volumeStorage]string {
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
func (r *volumeRecovery) rewrittenBy(facts discovery.HardwareFacts, touched map[volumeStorage]string, name string) (string, error) {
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

// unmount takes down what the apply may have mounted or mapped for a volume it
// prepared. Without it a later start succeeds without mounting anything, leaving
// the replacement where the previous volume belongs.
func (r *volumeRecovery) unmount(ctx context.Context, name string) error {
	if !slices.ContainsFunc(r.prepared, func(plan disk.VolumePlan) bool { return plan.Name == name }) {
		return nil
	}
	unit, err := generation.MountUnitName("/var/mnt/" + name)
	if err != nil {
		return err
	}
	result := r.run(ctx, []string{"systemctl", "stop", unit}, nil)
	// Exit status 5 means the unit is not loaded.
	if result.ExitStatus != 5 && (result.Err != nil || result.ExitStatus != 0) {
		return fmt.Errorf("stop %s: %s", unit, toolFailure(result))
	}
	if !slices.Contains(r.mapped, name) {
		return nil
	}
	return lockVolumeMapping(ctx, r.run, disk.VolumeMapping(name))
}

// restore starts the mount units of the stopped volumes whose storage was not
// rewritten; the previous configuration's units must be the ones loaded. A
// volume that cannot first be unmounted is not started. A volume stays unmounted when the storage its current binding resolves to was
// rewritten, since its unit could mount the new empty filesystem as if it held
// the old data. The error names each volume left unmounted and what to do next.
func (r *volumeRecovery) restore(ctx context.Context, cause error) error {
	if !r.changed() {
		return cause
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), volumeRestoreTimeout)
	defer cancel()

	var held, stopped []string
	causes := map[string]error{}
	for _, name := range r.stopped {
		if err := r.unmount(ctx, name); err != nil {
			held = append(held, name)
			causes[name] = err
			continue
		}
		stopped = append(stopped, name)
	}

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

	var restarted, failed, replaced, overwritten, unchecked, writers []string
	unmounted := slices.Clone(held)
	for _, name := range stopped {
		if len(touched) > 0 {
			if checkErr != nil {
				unchecked = append(unchecked, name)
				causes[name] = checkErr
				unmounted = append(unmounted, name)
				continue
			}
			owner, err := r.rewrittenBy(facts, touched, name)
			// A rewritten volume's binding no longer resolves when its own
			// storage is what was written.
			if owner == name || err != nil && slices.Contains(r.rewritten, name) {
				replaced = append(replaced, name)
				unmounted = append(unmounted, name)
				continue
			}
			if err != nil {
				// A binding that resolves to no single partition leaves no
				// device for its unit to mount, or an unknown one.
				unchecked = append(unchecked, name)
				causes[name] = err
				unmounted = append(unmounted, name)
				continue
			}
			if owner != "" {
				overwritten = append(overwritten, name)
				unmounted = append(unmounted, name)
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
			unmounted = append(unmounted, name)
		} else {
			restarted = append(restarted, name)
		}
	}
	r.stopped = unmounted
	r.saveNarrowed()

	err := cause
	for _, name := range held {
		err = fmt.Errorf("%w; volume %s was stopped for this apply and may be mounted from the storage the apply prepared, not the storage that held its data: %w; stop workloads using /var/mnt/%s, then reboot the node", err, name, causes[name], name)
	}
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
	if len(replaced) > 0 {
		err = fmt.Errorf("%w; volumes %s were stopped for this apply and left unmounted, because the storage they are bound to was repartitioned or formatted", err, strings.Join(replaced, ", "))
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
		err = fmt.Errorf("%w; %s", err, rewrittenVolumes(r.rewritten))
	}
	return err
}
