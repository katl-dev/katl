package configapply

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionmount"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/imagemount"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

// A unit that is not running this long after it started fails the change. A
// simple service reports its start before its program can fail.
const extensionSettle = "5"

// ExtensionSwitch changes the mounted extensions of a running node from those of
// one generation to those of another. Rolling back and recovering from an
// interruption are the same change in the other direction, and repeating it
// changes nothing but restarting the units.
type ExtensionSwitch struct {
	From, To string
}

type generationExtensions struct {
	mounted map[string]generation.MountedExtension
	// selections and ids are the selected extensions and the IDs they are
	// mounted under, by repository.
	selections map[string]manifest.SystemExtension
	ids        map[string]string
	replaced   []string
	units      map[string][]string
	enabled    []string
}

// switchExtensions stops the units of the changed extensions, replaces their
// entries and starts the units of the new payloads. started reports whether it
// reached the running units and entries, so that a failure before that, such as
// an image that cannot be mounted, leaves nothing to reverse.
func (e Executor) switchExtensions(ctx context.Context, change ExtensionSwitch) (started bool, err error) {
	from, err := readGenerationExtensions(e.Root, change.From)
	if err != nil {
		return false, err
	}
	to, err := readGenerationExtensions(e.Root, change.To)
	if err != nil {
		return false, err
	}
	changed := changedExtensions(from, to)
	if len(changed) == 0 {
		return false, nil
	}

	// Both images of every changed extension are mounted before a unit stops.
	commands := mountCommands{e}
	var withdrawals []extensionmount.Withdrawal
	for _, id := range changed {
		previous, installed := from.mounted[id]
		next, selected := to.mounted[id]
		var replacement *generation.MountedExtension
		if selected {
			replacement = &next
		}
		// An extension that is being installed has nothing to withdraw. Planning
		// it against itself mounts and checks its image.
		if !installed {
			previous = next
		}
		withdrawal, err := extensionmount.PlanWithdrawal(ctx, e.Root, previous, replacement, commands)
		if err != nil {
			return false, fmt.Errorf("prepare extension %s: %w", id, err)
		}
		withdrawals = append(withdrawals, withdrawal)
	}

	var old, provided []string
	for _, id := range changed {
		old = append(old, from.units[id]...)
		provided = append(provided, to.units[id]...)
	}
	// A newly replaced base unit stops before the extension's units start, and a
	// released one is started again.
	newlyReplaced := unitDifference(to.replaced, from.replaced)
	released := unitDifference(from.replaced, to.replaced)

	stop, active, starting, failed, err := e.runningUnits(ctx, slices.Concat(old, newlyReplaced))
	if err != nil {
		return false, err
	}
	// The transaction below refuses to cancel a queued start, such as that of a
	// oneshot that is still waiting.
	if len(starting) > 0 {
		if err := e.runCommands(ctx, []Command{{Name: "systemd-units-cancel-start", Argv: append([]string{"systemctl", "stop"}, starting...)}}); err != nil {
			return true, err
		}
	}
	// One transaction, so that no socket, timer or path restarts its service.
	if err := e.runCommands(ctx, unitCommands("stop", stop)); err != nil {
		return true, err
	}
	for _, unit := range failed {
		if err := e.runCommands(ctx, []Command{{Name: "systemd-reset-failed-" + unit, Argv: []string{"systemctl", "reset-failed", unit}}}); err != nil {
			return true, err
		}
	}
	disable := providedBy(from.enabled, slices.Concat(old, newlyReplaced))
	if err := e.runCommands(ctx, runtimeDisableCommands(disable)); err != nil {
		return true, err
	}

	for _, withdrawal := range withdrawals {
		if err := withdrawal.Remove(); err != nil {
			return true, fmt.Errorf("withdraw extension entries: %w", err)
		}
	}
	if err := extensionmount.ActivateExtensions(ctx, e.Root, change.To, changed, commands); err != nil {
		return true, err
	}
	// Nothing starts from an extension that is not provided as selected.
	if err := extensionmount.CheckRunning(e.Root, change.To, changed); err != nil {
		return true, err
	}
	var activation HostConfigurationActivationPlan
	activation.addCommand("systemd-daemon-reload", "reload", "systemd manager", "systemctl", "daemon-reload")
	enable := providedBy(to.enabled, slices.Concat(provided, released))
	activation.addUnitEnablement(enable)
	if len(enable) > 0 {
		activation.addCommand("systemd-enable-reload", "reload", "systemd manager", "systemctl", "daemon-reload")
	}
	if err := e.runCommands(ctx, activation.Commands); err != nil {
		return true, err
	}

	restart := slices.Clone(enable)
	for _, unit := range active {
		if provides(provided, unit) && !slices.Contains(restart, unit) {
			restart = append(restart, unit)
		}
	}
	// A template has no job of its own.
	restart = slices.DeleteFunc(restart, isTemplate)
	if len(restart) == 0 {
		return true, nil
	}
	// A oneshot such as chrony-wait can wait on the network without limit, so it
	// is started without being waited for and only its failure reverses the
	// change. One that a service requires still starts with that service.
	var services, oneshots []string
	for _, unit := range restart {
		kind, err := e.systemdProperty(ctx, unit, "Type")
		if err != nil {
			return true, err
		}
		if kind == "oneshot" {
			oneshots = append(oneshots, unit)
		} else {
			services = append(services, unit)
		}
	}
	commandsToStart := unitCommands("restart", services)
	if len(oneshots) > 0 {
		commandsToStart = append(commandsToStart, Command{Name: "systemd-oneshots-restart", Argv: append([]string{"systemctl", "restart", "--no-block"}, oneshots...)})
	}
	if err := e.runCommands(ctx, commandsToStart); err != nil {
		return true, err
	}
	return true, e.verifyUnits(ctx, services, oneshots)
}

func (e Executor) verifyUnits(ctx context.Context, services, oneshots []string) error {
	if err := e.runCommands(ctx, []Command{{Name: "systemd-units-settle", Argv: []string{"/usr/bin/sleep", extensionSettle}}}); err != nil {
		return err
	}
	for _, unit := range slices.Concat(services, oneshots) {
		state, err := e.systemdProperty(ctx, unit, "ActiveState")
		if err != nil {
			return err
		}
		if state == "failed" || state == "activating" && slices.Contains(services, unit) {
			return fmt.Errorf("systemd unit %s is %s after the change; inspect 'journalctl -u %s'", unit, state, unit)
		}
	}
	return nil
}

// runningUnits returns the units to stop: those of units that are not inactive,
// with the instances of each template. active are those that were running,
// starting those whose start has not finished, and failed those whose failure
// must be cleared.
func (e Executor) runningUnits(ctx context.Context, units []string) (stop, active, starting, failed []string, err error) {
	var names []string
	for _, unit := range units {
		if !isTemplate(unit) {
			names = append(names, unit)
			continue
		}
		prefix, suffix, _ := strings.Cut(unit, "@")
		command := Command{
			Name:    "systemd-instances-" + unit,
			Argv:    []string{"systemctl", "list-units", "--all", "--plain", "--no-legend", "--full", prefix + "@*" + suffix},
			Timeout: e.timeout(),
		}
		result, err := e.Runner.Run(ctx, command)
		if err == nil && !commandSucceeded(command, result) {
			err = commandFailure(command, result)
		}
		if err != nil {
			return nil, nil, nil, nil, err
		}
		for line := range strings.Lines(result.Stdout) {
			if fields := strings.Fields(line); len(fields) > 0 {
				names = append(names, fields[0])
			}
		}
	}
	slices.Sort(names)
	for _, unit := range slices.Compact(names) {
		state, err := e.systemdProperty(ctx, unit, "ActiveState")
		if err != nil {
			return nil, nil, nil, nil, err
		}
		switch state {
		case "inactive":
			continue
		case "failed":
			failed = append(failed, unit)
		case "activating":
			starting = append(starting, unit)
			active = append(active, unit)
		default:
			active = append(active, unit)
		}
		stop = append(stop, unit)
	}
	return stop, active, starting, failed, nil
}

func (e Executor) runCommands(ctx context.Context, commands []Command) error {
	for _, command := range withDefaults(commands, e.timeout()) {
		result, err := e.Runner.Run(ctx, command)
		if err == nil && !commandSucceeded(command, result) {
			err = commandFailure(command, result)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", command.Name, err)
		}
	}
	return nil
}

// RevertExtensions restores the generation configuration and extensions of the
// generation change.To after an apply of change.From that changed the domains
// was interrupted.
//
// It changes nothing when another of the domains has actions, which only a
// running apply can replay. The candidate then stays linked, which keeps it and
// tells the operator what to run. A merge that differs from the selection of
// change.To, or a reverse switch that fails, links the candidate again for the
// same reason, since its images can still be mounted.
func (e Executor) RevertExtensions(ctx context.Context, change ExtensionSwitch, domains []string) error {
	for _, domain := range domains {
		commands, err := e.commandsForDomain(domain)
		if err != nil {
			return err
		}
		if len(commands) > 0 {
			return nil
		}
	}
	err := e.relinkConfexts(ctx, change.To)
	if err == nil {
		_, err = e.switchExtensions(ctx, change)
	}
	if err != nil {
		return errors.Join(err, e.relinkConfexts(ctx, change.From))
	}
	return nil
}

// DetachReplaced drops the mounts of the payloads that the change replaced. Call
// it only once the change can no longer be reversed, since reversing it reads
// them.
func (e Executor) DetachReplaced(ctx context.Context, change ExtensionSwitch) error {
	from, err := readGenerationExtensions(e.Root, change.From)
	if err != nil {
		return err
	}
	to, err := readGenerationExtensions(e.Root, change.To)
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range changedExtensions(from, to) {
		// A change of configuration alone leaves the running image mounted.
		if previous, ok := from.mounted[id]; ok && to.mounted[id].Ref.SHA256 != previous.Ref.SHA256 {
			mount := filepath.Join(e.Root, extensionmount.MountPoint(previous))
			if _, err := os.Stat(mount); errors.Is(err, os.ErrNotExist) {
				continue
			}
			failures = append(failures, imagemount.DissectDetach(mountCommands{e}, mount))
		}
	}
	return errors.Join(failures...)
}

func readGenerationExtensions(root, id string) (generationExtensions, error) {
	spec, _, err := generation.ReadGeneration(root, id)
	if err != nil {
		return generationExtensions{}, err
	}
	mounted, err := generation.MountedExtensions(root, id, spec.Sysexts)
	if err != nil {
		return generationExtensions{}, err
	}
	node, err := ReadGenerationManifest(root, id)
	if err != nil {
		return generationExtensions{}, err
	}
	extensions := generationExtensions{
		mounted:  make(map[string]generation.MountedExtension, len(mounted)),
		replaced: generation.ReplacedUnits(mounted),
		units:    make(map[string][]string, len(mounted)),

		selections: selectionsByRepository(node.Node.SystemExtensions),
		ids:        make(map[string]string, len(mounted)),
	}
	activation := node.Node.UnitActivation()
	extensions.enabled = enablable(slices.Concat(activation.Enabled, activation.Required), extensions.replaced)
	slices.Sort(extensions.enabled)
	extensions.enabled = slices.Compact(extensions.enabled)

	records, err := generation.ReadExtensionRecords(root, id)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return generationExtensions{}, err
	}
	for _, extension := range mounted {
		extensions.mounted[extension.ID] = extension
		for _, entry := range records.Extensions {
			for _, payload := range entry.Payloads {
				if payload.SHA256 == extension.Ref.SHA256 {
					extensions.units[extension.ID] = providedUnits(entry.Record)
					extensions.ids[entry.Repository] = extension.ID
				}
			}
		}
	}
	return extensions, nil
}

// changedExtensions returns the IDs of the mounted extensions whose selection
// changes.
func changedExtensions(from, to generationExtensions) []string {
	var changed []string
	for _, repository := range changedSelections(from.selections, to.selections) {
		for _, side := range []generationExtensions{from, to} {
			if id, ok := side.ids[repository]; ok {
				changed = append(changed, id)
			}
		}
	}
	slices.Sort(changed)
	return slices.Compact(changed)
}

func isTemplate(unit string) bool {
	return strings.Contains(unit, "@.")
}

// templateOf returns the template that unit is an instance of, or unit.
func templateOf(unit string) string {
	prefix, rest, instance := strings.Cut(unit, "@")
	if !instance {
		return unit
	}
	return prefix + "@" + rest[strings.LastIndex(rest, "."):]
}

// mountCommands runs the mount owners' commands through the executor's runner.
type mountCommands struct{ executor Executor }

func (c mountCommands) Run(ctx context.Context, name string, args ...string) error {
	command := withDefaults([]Command{{Name: name, Argv: append([]string{name}, args...)}}, c.executor.timeout())[0]
	result, err := c.executor.Runner.Run(ctx, command)
	if err == nil && !commandSucceeded(command, result) {
		// The mount owner reads the exit status of the commands it runs.
		err = mountCommandError{error: commandFailure(command, result), status: result.ExitStatus}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

type mountCommandError struct {
	error
	status int
}

func (e mountCommandError) ExitCode() int { return e.status }
