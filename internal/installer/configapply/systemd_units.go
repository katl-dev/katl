package configapply

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/systemdunit"
)

// PrepareSystemdActivation runs after confext and sysext merging, before
// sysinit.target and networking. Runtime enablement honours native [Install]
// metadata without writing immutable /etc. The target lets systemd order all
// starts in one transaction, including optional extension units and oneshots
// which do not remain active. Activation only queues that transaction: units
// may order themselves after services that boot reaches later, and
// katl-configured-units-check.service waits for boot-health requirements.
// replaced names the base units that mounted extensions replace. They are masked,
// so they are not enabled; the target's Wants= on one has no effect.
func PrepareSystemdActivation(ctx context.Context, root string, node manifest.NodeConfig, replaced []string, runner CommandRunner) (HostConfigurationActivationPlan, error) {
	activation := node.UnitActivation()
	activation.Enabled = enablable(activation.Enabled, slices.Concat(replaced, node.UnmountedReplacers(replaced)))
	var plan HostConfigurationActivationPlan
	// Early services may have started before confext merging. Reapply their
	// configuration only after all extensions are visible. Units not yet active
	// consume it on their first start; never wait here for later boot targets.
	host := HostConfigurationChangePlan{unitNotifications: map[string]string{}}
	e := Executor{Runner: runner, HostConfiguration: &host}
	config := effectiveHostConfiguration(node)
	notifications := make(map[string]string)
	for _, name := range sortedHostConfigurationSetNames(config.Sets) {
		set := config.Sets[name]
		if set.State == manifest.HostConfigurationAbsent {
			continue
		}
		for _, notification := range set.Notify.Systemd {
			notifications[notification.Unit] = notification.Action
		}
		for _, file := range set.Files {
			deriveSystemdNotification(notifications, file.Path)
		}
	}
	units := slices.Collect(maps.Keys(notifications))
	slices.Sort(units)
	for _, unit := range units {
		if slices.Contains(config.MaskedUnits, unit) {
			continue
		}
		state, err := e.systemdProperty(ctx, unit, "ActiveState")
		if err != nil {
			return plan, err
		}
		if state == "active" {
			host.unitNotifications[unit] = notifications[unit]
		}
	}
	if err := e.prepareHostSystemd(ctx); err != nil {
		return plan, err
	}
	for _, command := range host.Commands {
		plan.addCommandWithOutput(command.Name, "reconfigure", "running systemd units", command.ExpectedStdout, command.Argv...)
		plan.Commands[len(plan.Commands)-1].Timeout = 2 * time.Minute
	}
	// Generations rendered since v2026.10.0 carry the target in their confext.
	// katl-configured-units-check.service requires it even when it is empty.
	if _, err := os.Stat(filepath.Join(root, "etc/systemd/system", systemdunit.TargetName)); os.IsNotExist(err) {
		return plan, fmt.Errorf("the booted generation has no /etc/systemd/system/%s because a KatlOS release older than v2026.10.0 rendered it; boot a generation rendered by v2026.10.0 or later, or upgrade the node through a v2026.10 release first", systemdunit.TargetName)
	} else if err != nil {
		return plan, fmt.Errorf("inspect configured unit target: %w", err)
	}
	plan.addUnitEnablement(activation.Enabled)
	if len(activation.Enabled) > 0 {
		plan.addCommand("systemd-daemon-reload", "reload", "systemd manager", "systemctl", "daemon-reload")
	}
	// Waiting here would deadlock any unit ordered after networking or
	// sysinit.target, both of which wait for this activation.
	plan.addCommand("systemd-units-start", "start", "configured systemd units", "systemctl", "start", "--no-block", systemdunit.TargetName)
	for i := range plan.Commands {
		plan.Commands[i].Timeout = 2 * time.Minute
	}
	return plan, nil
}

func (p *HostConfigurationActivationPlan) addUnitEnablement(units []string) {
	if len(units) == 0 {
		return
	}
	p.addCommand("systemd-units-enable", "enable", "systemd units "+strings.Join(units, " "),
		append([]string{"systemctl", "--runtime", "--no-reload", "reenable"}, units...)...)
}

func (e Executor) prepareHostSystemd(ctx context.Context) error {
	host := e.HostConfiguration
	units := slices.Concat(host.unitsToStop, host.unitsToEnable, host.unitsToDisable)
	for unit := range host.unitNotifications {
		units = append(units, unit)
	}
	slices.Sort(units)
	units = slices.Compact(units)
	var restart, reload, startRemoved, restoreStart, restoreReload, restoreStop, restoreEnable, clearStoppedFailures []string
	for _, unit := range units {
		state, err := e.systemdProperty(ctx, unit, "ActiveState")
		if err != nil {
			return err
		}
		if state != "active" && state != "inactive" && state != "failed" {
			return fmt.Errorf("systemd unit %s is transitioning (%s); retry once it settles", unit, state)
		}
		action := host.unitNotifications[unit]
		// A change that notifies a unit the configuration enables must not leave
		// it failed, so the unit is started rather than only tried.
		if state == "failed" && action != "" && slices.Contains(host.enabledUnits, unit) && !slices.Contains(host.unitsToStop, unit) {
			action = "restart"
		}
		if action == "reload" && state != "active" && !slices.Contains(host.unitsToEnable, unit) {
			return fmt.Errorf("systemd unit %s is inactive; enable it or use try-reload-or-restart for an optional notification", unit)
		}
		if state == "failed" && (slices.Contains(host.unitsToStop, unit) || slices.Contains(host.unitsToDisable, unit)) {
			clearStoppedFailures = append(clearStoppedFailures, unit)
		}
		forceStart := action == "restart" || action == "reload-or-restart"
		if (action == "try-reload-or-restart" || action == "reload-or-restart") && state == "active" {
			canReload, err := e.systemdProperty(ctx, unit, "CanReload")
			if err != nil {
				return err
			}
			if canReload == "yes" {
				action = "reload"
			} else {
				action = "try-restart"
			}
		}
		if state == "active" {
			if action == "reload" {
				restoreReload = append(restoreReload, unit)
			} else {
				restoreStart = append(restoreStart, unit)
			}
		} else {
			restoreStop = append(restoreStop, unit)
			if state == "inactive" {
				host.resetFailures = append(host.resetFailures, unit)
			}
			if action != "" && !forceStart && !slices.Contains(host.unitsToEnable, unit) {
				host.inactiveNotifications = append(host.inactiveNotifications, unit)
			}
		}
		if state == "active" && slices.Contains(host.unitsToRemove, unit) {
			startRemoved = append(startRemoved, unit)
		}
		if slices.Contains(host.unitsToEnable, unit) || action == "restart" || (state != "active" && forceStart) || (state == "active" && action == "try-restart") {
			restart = append(restart, unit)
		} else if state == "active" && action == "reload" {
			reload = append(reload, unit)
		}
		if slices.Contains(host.unitsToEnable, unit) || slices.Contains(host.unitsToDisable, unit) {
			enablement, err := e.systemdProperty(ctx, unit, "UnitFileState")
			if err != nil {
				return err
			}
			if enablement == "enabled-runtime" {
				restoreEnable = append(restoreEnable, unit)
			}
		}
	}

	// Stop removed units before their old ExecStop files disappear. Rollback
	// restores the observed runtime state, not an assumption that all units ran.
	stop := slices.Concat(host.unitsToStop, host.unitsToDisable)
	slices.Sort(stop)
	stop = slices.Compact(stop)
	host.beforeCommands = withDefaults(unitCommands("stop", stop), e.timeout())
	host.beforeCommands = append(host.beforeCommands, withDefaults(runtimeDisableCommands(host.unitsToDisable), e.timeout())...)
	for _, unit := range clearStoppedFailures {
		host.beforeCommands = append(host.beforeCommands, Command{
			Name: "systemd-clear-removed-failure-" + unit,
			Argv: []string{"systemctl", "reset-failed", unit}, Timeout: e.timeout(),
		})
	}
	var activation HostConfigurationActivationPlan
	activation.addUnitEnablement(host.unitsToEnable)
	for _, unit := range host.unitsToEnable {
		host.Commands = append(host.Commands, Command{Name: "systemd-unit-load-" + unit, Argv: []string{"systemctl", "show", "--property=LoadState", "--value", unit}, ExpectedStdout: "loaded"})
	}
	host.Commands = append(host.Commands, activation.Commands...)
	if len(host.unitsToEnable)+len(host.unitsToDisable) > 0 {
		host.Commands = append(host.Commands, Command{Name: "systemd-enable-reload", Argv: []string{"systemctl", "daemon-reload"}})
	}
	host.Commands = append(host.Commands, unitCommands("restart", restart)...)
	host.Commands = append(host.Commands, unitCommands("reload", reload)...)
	// A removed /etc unit may have overridden a vendor or template definition
	// that systemd loads in its place; run that definition as a changed one
	// would be. Exit status 5 means no definition remains.
	for _, unit := range startRemoved {
		host.Commands = append(host.Commands, Command{
			Name: "systemd-removed-unit-start-" + unit, Argv: []string{"systemctl", "start", unit}, Units: []string{unit},
			SuccessExitStatuses: []int{0, 5},
		})
	}

	var rollback HostConfigurationActivationPlan
	rollback.addUnitEnablement(restoreEnable)
	host.rollbackCommands = append(host.rollbackCommands, rollback.Commands...)
	if len(host.unitsToEnable)+len(host.unitsToDisable) > 0 {
		host.rollbackCommands = append(host.rollbackCommands, Command{Name: "systemd-enable-restore-reload", Argv: []string{"systemctl", "daemon-reload"}})
	}
	stops := unitCommands("stop", restoreStop)
	for i := range stops {
		stops[i].SuccessExitStatuses = []int{0, 5}
	}
	host.beforeRollbackCommands = withDefaults(stops, e.timeout())
	host.rollbackCommands = append(host.rollbackCommands, unitCommands("restart", restoreStart)...)
	// A reload that stopped its unit cannot be undone by reloading it.
	host.rollbackCommands = append(host.rollbackCommands, unitCommands("reload-or-restart", restoreReload)...)
	return nil
}

func (e Executor) systemdProperty(ctx context.Context, unit, property string) (string, error) {
	name := "systemd-state-" + unit
	if property != "ActiveState" {
		name += "-" + property
	}
	command := Command{Name: name, Argv: []string{"systemctl", "show", "--property=" + property, "--value", unit}, Timeout: e.timeout()}
	result, err := e.Runner.Run(ctx, command)
	if err == nil && !commandSucceeded(command, result) {
		err = commandFailure(command, result)
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(result.Stdout), nil
}

func unitCommands(action string, units []string) []Command {
	if len(units) == 0 {
		return nil
	}
	if len(units) > 1 && (action == "restart" || action == "stop") {
		// systemd 259 submits multi-argument systemctl jobs separately. Each
		// transient barrier instead builds one dependency transaction, and is
		// collected after completion without leaving propagation dependencies.
		barrier := func(name, dependency string) Command {
			// systemd-run may exit successfully on a dependency failure without
			// executing the service. Require evidence that the barrier itself ran.
			return Command{Name: name, ExpectedStdout: "katl-systemd-transaction-complete", Argv: []string{
				"systemd-run", "--quiet", "--wait", "--collect", "--pipe",
				"--property=Type=oneshot", "--property=DefaultDependencies=no",
				"--property=After=" + strings.Join(units, " "),
				"--property=" + dependency + "=" + strings.Join(units, " "), "/usr/bin/echo", "katl-systemd-transaction-complete",
			}}
		}
		if action == "stop" {
			return []Command{barrier("systemd-units-stop", "Conflicts")}
		}
		restart := barrier("systemd-units-restart", "Requires")
		restart.Units = units
		return []Command{barrier("systemd-units-stop-for-restart", "Conflicts"), restart}
	}
	command := Command{Name: "systemd-units-" + action, Argv: append([]string{"systemctl", action}, units...)}
	if action != "stop" {
		command.Units = units
	}
	return []Command{command}
}

// A unit that is not running this long after it started fails the change. A
// simple service reports its start before its program can fail.
const unitSettle = "5"

// verifyUnits fails when one of the units that a change started or reloaded is
// failed, or is a service that is still being restarted.
func (e Executor) verifyUnits(ctx context.Context, units []string) error {
	if len(units) == 0 {
		return nil
	}
	if err := e.runCommands(ctx, []Command{{Name: "systemd-units-settle", Argv: []string{"/usr/bin/sleep", unitSettle}}}); err != nil {
		return err
	}
	for _, unit := range units {
		state, err := e.systemdProperty(ctx, unit, "ActiveState")
		if err != nil {
			return err
		}
		if state == "activating" {
			kind, err := e.systemdProperty(ctx, unit, "Type")
			if err != nil {
				return err
			}
			if kind == "oneshot" {
				continue
			}
		} else if state != "failed" {
			continue
		}
		failure := fmt.Errorf("systemd unit %s is %s after the change; inspect 'journalctl -u %s'", unit, state, unit)
		return e.withUnitJournals(ctx, failure, []string{unit})
	}
	return nil
}

// withUnitJournals adds the last journal lines of each of units that did not
// start, which is where a program says why: systemctl only says that it failed,
// and the rollback that follows can remove the unit. A unit or journal that
// cannot be read leaves cause as it is.
func (e Executor) withUnitJournals(ctx context.Context, cause error, units []string) error {
	for _, unit := range units {
		state, err := e.systemdProperty(ctx, unit, "ActiveState")
		// A unit that systemd is about to restart is activating.
		if err != nil || state != "failed" && state != "activating" {
			continue
		}
		command := Command{
			Name:    "systemd-journal-" + unit,
			Argv:    []string{"journalctl", "--boot", "--unit", unit, "--lines=10", "--no-pager", "--output=cat"},
			Timeout: e.timeout(),
		}
		result, err := e.Runner.Run(ctx, command)
		if err != nil || !commandSucceeded(command, result) {
			continue
		}
		if lines := strings.TrimSpace(result.Stdout); lines != "" {
			cause = fmt.Errorf("%w\n%s journal:\n%s", cause, unit, generation.RedactConfigApplyMessage(lines))
		}
	}
	return cause
}

func runtimeDisableCommands(units []string) []Command {
	if len(units) == 0 {
		return nil
	}
	return []Command{{Name: "systemd-units-disable", Argv: append([]string{"systemctl", "--runtime", "--no-reload", "disable"}, units...)}}
}

func changedUnit(filePath string) string {
	const prefix = "/etc/systemd/system/"
	if !strings.HasPrefix(filePath, prefix) {
		return ""
	}
	rel := strings.TrimPrefix(filePath, prefix)
	unit, rest, nested := strings.Cut(rel, "/")
	if nested {
		if !strings.HasSuffix(unit, ".d") || strings.Contains(rest, "/") || !strings.HasSuffix(rest, ".conf") {
			return ""
		}
		unit = strings.TrimSuffix(unit, ".d")
	}
	// Type-wide drop-ins affect an open-ended set of units and need an explicit
	// notification; a concrete unit or instance has a bounded live action.
	if !strings.Contains(unit, ".") || strings.Contains(unit, "@.") {
		return ""
	}
	return unit
}

var systemdComponentDropInUnits = map[string]string{
	"/etc/systemd/journal-upload.conf.d": "systemd-journal-upload.service",
	"/etc/systemd/journald.conf.d":       "systemd-journald.service",
	"/etc/systemd/timesyncd.conf.d":      "systemd-timesyncd.service",
}

func changedSystemdComponent(filePath string) string {
	directory, name := filepath.Split(filePath)
	if !strings.HasSuffix(name, ".conf") {
		return ""
	}
	return systemdComponentDropInUnits[strings.TrimSuffix(directory, "/")]
}

func deriveSystemdNotification(notifications map[string]string, filePath string) {
	if filePath == "/etc/systemd/system/"+systemdunit.TargetName {
		return
	}
	if unit := changedUnit(filePath); unit != "" {
		switch notifications[unit] {
		case "restart", "reload-or-restart":
			notifications[unit] = "restart"
		default:
			notifications[unit] = "try-restart"
		}
		return
	}
	if unit := changedSystemdComponent(filePath); unit != "" && notifications[unit] == "" {
		notifications[unit] = "try-reload-or-restart"
	}
}

func unitDifference(left, right []string) []string {
	var units []string
	for _, unit := range left {
		if !slices.Contains(right, unit) {
			units = append(units, unit)
		}
	}
	slices.Sort(units)
	return units
}

// UpgradeUnitActions restates the unit changes in an OS upgrade's host
// configuration actions against source, the units the booted generation
// activates. The planner derives both sides of a change as this release does, so
// it does not report a unit this release enables by default, and it reports
// disabling one that the new configuration masks even if the booted generation
// never activated it.
func UpgradeUnitActions(actions []generation.ConfigApplyDomainAction, source []string, target manifest.NodeConfig) []generation.ConfigApplyDomainAction {
	enable := unitDifference(effectiveHostConfiguration(target).EnabledUnits, source)
	actions = slices.Clone(actions)
	index := slices.IndexFunc(actions, func(action generation.ConfigApplyDomainAction) bool {
		return action.Domain == DomainHostConfiguration
	})
	if index < 0 {
		if len(enable) == 0 {
			return actions
		}
		index = len(actions)
		actions = append(actions, domainActions(generation.ApplyModeNextBoot, []string{DomainHostConfiguration})...)
	}

	action := &actions[index]
	change := HostConfigurationChangePlan{Paths: slices.Clone(action.Paths), PathKinds: maps.Clone(action.PathKinds)}
	for _, effect := range action.Effects {
		unit, ok := strings.CutPrefix(effect.Target, "systemd unit ")
		if ok && effect.Action == "disable-and-stop" && !slices.Contains(source, unit) {
			change.Paths = slices.DeleteFunc(change.Paths, func(path string) bool { return path == "systemd:"+unit })
			delete(change.PathKinds, "systemd:"+unit)
			continue
		}
		change.Effects = append(change.Effects, effect)
	}
	for _, unit := range enable {
		effect := plannedEffect("enable-and-start", "systemd unit "+unit)
		if !slices.Contains(change.Effects, effect) {
			change.addPath("systemd:"+unit, false, true)
			change.Effects = append(change.Effects, effect)
		}
	}
	action.Paths, action.PathKinds, action.Effects = change.Paths, change.PathKinds, change.Effects
	return actions
}

// enablable returns the units that can be enabled while the replaced units are
// masked. Enabling a masked unit fails.
func enablable(units, replaced []string) []string {
	return slices.DeleteFunc(slices.Clone(units), func(unit string) bool { return slices.Contains(replaced, unit) })
}

// runningHostConfiguration is the effective configuration of node on a running
// system on which the replaced units are masked.
func runningHostConfiguration(node manifest.NodeConfig, replaced []systemextensionbundle.Replacement) manifest.HostConfiguration {
	config := effectiveHostConfiguration(node)
	replacers := node.Replacers()
	var units []string
	for _, replacement := range replaced {
		units = append(units, replacement.Unit)

		// The replacing unit reads the extension's configuration whether or not
		// the selection lists it under units.
		name := "systemExtensions[" + replacement.Repository + "]"
		set, found := config.Sets[name]
		unit := replacers[replacement.Unit]
		if !found || unit == "" || slices.Contains(config.MaskedUnits, unit) {
			continue
		}
		set.Notify.Systemd = append(set.Notify.Systemd, manifest.HostConfigurationSystemdNotification{Unit: unit, Action: "try-reload-or-restart"})
		config.Sets[name] = set
	}
	config.EnabledUnits = enablable(config.EnabledUnits, slices.Concat(units, node.UnmountedReplacers(units)))
	return config
}

func effectiveHostConfiguration(node manifest.NodeConfig) manifest.HostConfiguration {
	config := manifest.NormalizeHostConfiguration(node.HostConfiguration)
	if config.Sets == nil {
		config.Sets = make(map[string]manifest.HostConfigurationSet)
	}
	activation := node.UnitActivation()
	content := activation.Target()
	config.Sets["systemd activation"] = manifest.HostConfigurationSet{Files: []manifest.HostConfigurationFile{{
		Path: "/etc/systemd/system/" + systemdunit.TargetName, Content: &content,
	}}}
	config.EnabledUnits = slices.Concat(activation.Enabled, activation.Required)
	slices.Sort(config.EnabledUnits)
	config.EnabledUnits = slices.Compact(config.EnabledUnits)
	for _, extension := range node.SystemExtensions {
		if extension.State == manifest.SystemExtensionAbsent {
			continue
		}
		set := manifest.HostConfigurationSet{Files: extension.EtcFiles()}
		for _, unit := range extension.Units {
			if (unit.Enable || unit.RequiredForBootHealth) && !slices.Contains(config.MaskedUnits, unit.Name) {
				set.Notify.Systemd = append(set.Notify.Systemd, manifest.HostConfigurationSystemdNotification{Unit: unit.Name, Action: "try-reload-or-restart"})
			}
		}
		config.Sets["systemExtensions["+extension.Repository()+"]"] = set
	}
	return config
}

func extensionPayloadsEqual(before, after []manifest.SystemExtension) bool {
	stripConfiguration := func(extensions []manifest.SystemExtension) []manifest.SystemExtension {
		out := slices.Clone(extensions)
		for i := range out {
			out[i].Configuration = manifest.SystemExtensionConfiguration{}
			out[i].Units = nil
		}
		return out
	}
	return reflect.DeepEqual(stripConfiguration(before), stripConfiguration(after))
}
