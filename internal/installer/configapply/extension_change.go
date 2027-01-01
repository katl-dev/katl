package configapply

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/pathinventory"
)

const imageUnitPrefix = "usr/lib/systemd/system/"

// extensionChange says how an apply that changes extension payloads takes
// effect. The running node switches payloads only when every changed extension
// can.
type extensionChange struct {
	// live is false when any changed extension waits for the next boot.
	live    bool
	effects []generation.ConfigApplyEffect
	// names are the changed extensions that could change now.
	names []string
	// reasons say why the others cannot.
	reasons []string
	// replaced are the base units that the candidate's extensions replace.
	replaced []string
}

// planExtensionChange compares the extensions of the running generation with
// those of the candidate that records describes.
//
// The switch replaces the entries of the changed extensions and restarts the
// units they provide, which is all it applies. An apply that changes a changed
// extension's image together with any other units or host files stages as a
// whole, so that none of them is accepted and then left unapplied.
func (request TrustedBundleRequest) planExtensionChange(node manifest.NodeConfig, records generation.ExtensionRecords) (extensionChange, error) {
	source, err := request.sourceGeneration()
	if err != nil {
		return extensionChange{}, err
	}
	var running []generation.ExtensionEntry
	if source.Records != nil {
		running = source.Records.Extensions
	}
	var change extensionChange
	if !hostConfigurationsEqual(manifest.NormalizeHostConfiguration(request.CurrentManifest.Node.HostConfiguration), manifest.NormalizeHostConfiguration(node.HostConfiguration)) {
		change.reasons = append(change.reasons, "the apply also changes the host configuration, which does not apply together with an extension image")
	}
	for _, replacement := range systemextensionbundle.Replacements(node, records.Extensions) {
		change.replaced = append(change.replaced, replacement.Unit)
	}

	before := selectionsByRepository(request.CurrentManifest.Node.SystemExtensions)
	after := selectionsByRepository(node.SystemExtensions)
	repositories := slices.Sorted(maps.Keys(before))
	for repository := range after {
		if _, ok := before[repository]; !ok {
			repositories = append(repositories, repository)
		}
	}
	slices.Sort(repositories)
	changed := changedSelections(before, after)

	for _, repository := range repositories {
		old, wasSelected := before[repository]
		next, selected := after[repository]
		if !slices.Contains(changed, repository) {
			if len(changedUnitEntries(old, next)) > 0 || len(changedFiles(old, next)) > 0 {
				change.reasons = append(change.reasons, fmt.Sprintf("the apply also changes the units or configuration of system extension %q, which does not apply together with another extension's image", repository))
			}
			continue
		}

		var previous, candidate *generation.ExtensionEntry
		var blockers []string
		for _, side := range []struct {
			present bool
			entries []generation.ExtensionEntry
			entry   **generation.ExtensionEntry
		}{{wasSelected, running, &previous}, {selected, records.Extensions, &candidate}} {
			if !side.present {
				continue
			}
			index := slices.IndexFunc(side.entries, func(entry generation.ExtensionEntry) bool { return entry.Repository == repository })
			if index < 0 {
				blockers = append(blockers, "it has no inspection record")
				continue
			}
			*side.entry = &side.entries[index]
			if blocker := nextBootOnly(side.entries[index].Record); blocker != "" {
				blockers = append(blockers, blocker)
			}
		}
		if len(blockers) == 0 {
			blockers = outsideSwitch(old, next, previous, candidate)
		}
		if len(blockers) > 0 {
			slices.Sort(blockers)
			change.reasons = append(change.reasons, fmt.Sprintf("system extension %q changes at the next boot: %s", repository, strings.Join(slices.Compact(blockers), "; ")))
			continue
		}

		change.names = append(change.names, repository)
		action := "update"
		switch {
		case previous == nil:
			action = "install"
		case candidate == nil:
			action = "remove"
		}
		change.effects = append(change.effects, plannedEffect(action, "system extension "+repository))

		units := make(map[string]string)
		activation := node.UnitActivation()
		enabled := slices.Concat(activation.Enabled, activation.Required)
		var instances []string
		if previous != nil {
			running := request.CurrentManifest.Node.UnitActivation()
			provided := providedUnits(previous.Record)
			instances = providedBy(slices.Concat(running.Enabled, running.Required), provided)
			for _, unit := range slices.Concat(provided, instances) {
				units[unit] = "stop"
			}
		}
		if candidate != nil {
			provided := providedUnits(candidate.Record)
			// A running instance of a template restarts whether or not it is
			// enabled, so the instances of both selections are listed.
			for _, unit := range slices.Concat(provided, providedBy(slices.Concat(instances, enabled), provided)) {
				switch {
				case slices.Contains(enabled, unit):
					units[unit] = cmp.Or(map[string]string{"stop": "restart", "restart": "restart"}[units[unit]], "start")
				case units[unit] == "stop":
					units[unit] = "restart-if-active"
				}
			}
			for _, unit := range candidate.Record.ReplacedUnits() {
				if previous == nil || !slices.Contains(previous.Record.ReplacedUnits(), unit) {
					units[unit] = "stop"
				}
			}
		}
		if previous != nil {
			for _, unit := range previous.Record.ReplacedUnits() {
				if !slices.Contains(change.replaced, unit) && slices.Contains(node.UnitActivation().Enabled, unit) {
					units[unit] = "start"
				}
			}
		}
		for _, unit := range slices.Sorted(maps.Keys(units)) {
			change.effects = append(change.effects, plannedEffect(units[unit], "systemd unit "+unit))
		}
	}
	change.live = len(change.names) > 0 && len(change.reasons) == 0
	return change, nil
}

// outsideSwitch says what the selection of a changed extension changes beyond
// what restarting the units it provides applies, or nothing.
func outsideSwitch(old, next manifest.SystemExtension, previous, candidate *generation.ExtensionEntry) []string {
	var provided []string
	for _, entry := range []*generation.ExtensionEntry{previous, candidate} {
		if entry != nil {
			provided = append(provided, providedUnits(entry.Record)...)
		}
	}
	var blockers []string
	for _, name := range changedUnitEntries(old, next) {
		if !provides(provided, name) {
			blockers = append(blockers, fmt.Sprintf("it configures unit %s, which it does not provide", name))
		}
	}
	for _, file := range changedFiles(old, next) {
		if dropIn, ok := strings.CutPrefix(file, "/etc/systemd/system/"); ok {
			if unit, _, nested := strings.Cut(dropIn, ".d/"); nested && provides(provided, unit) {
				continue
			}
		}
		if isSysctlPath(file) || slices.ContainsFunc(hostAppliedDirectories, func(directory string) bool { return strings.HasPrefix(file, directory) }) {
			blockers = append(blockers, fmt.Sprintf("it changes %s, which restarting its units does not apply", file))
		}
	}
	return blockers
}

// hostAppliedDirectories hold files that take effect through a host
// configuration action rather than a restart of the unit that ships them.
var hostAppliedDirectories = []string{
	"/etc/systemd/", "/etc/udev/", "/etc/tmpfiles.d/", "/etc/modules-load.d/", "/etc/modprobe.d/", "/etc/containerd/",
}

func changedUnitEntries(old, next manifest.SystemExtension) []string {
	return changedByKey(old.Units, next.Units, func(unit manifest.SystemExtensionUnit) string { return unit.Name })
}

// changedFiles returns the paths under /etc that the two selections state
// differently, including unit drop-ins.
func changedFiles(old, next manifest.SystemExtension) []string {
	return changedByKey(old.EtcFiles(), next.EtcFiles(), func(file manifest.HostConfigurationFile) string { return file.Path })
}

// changedByKey returns, sorted, the keys whose values differ between old and next.
func changedByKey[T any](old, next []T, key func(T) string) []string {
	values := func(list []T) map[string]T {
		byKey := make(map[string]T, len(list))
		for _, value := range list {
			byKey[key(value)] = value
		}
		return byKey
	}
	before, after := values(old), values(next)
	var changed []string
	for name, value := range before {
		if other, ok := after[name]; !ok || !reflect.DeepEqual(value, other) {
			changed = append(changed, name)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			changed = append(changed, name)
		}
	}
	slices.Sort(changed)
	return changed
}

// nextBootOnly says why an extension with this record cannot change on a
// running node, or nothing. Daemons and commands can; anything containerd reads
// or runs, and anything that is merged, waits for a boot.
func nextBootOnly(record extensionfacts.Record) string {
	if record.ArtifactKind != extensionfacts.ABIArtifactKind {
		return "its bundle is merged into the OS, not mounted"
	}
	// Units are hooked files too. Only a containerd drop-in keeps its content.
	if slices.ContainsFunc(record.HookedFiles, func(file extensionfacts.HookedFile) bool { return len(file.Content) > 0 }) ||
		slices.ContainsFunc(record.Claims, func(claim extensionfacts.Claim) bool { return claim.Kind == "containerd.runtime" }) {
		return "it configures containerd"
	}
	for _, image := range record.Images {
		if image.Class != extensionrecord.Sysext && image.Class != extensionrecord.Confext {
			return "it has a kernel image"
		}
		if image.Uninventoried != "" {
			return "its image contents are not recorded"
		}
		for name := range image.Paths {
			if strings.HasPrefix(name, "usr/bin/containerd-shim-") {
				return "it provides a containerd shim"
			}
		}
	}
	return ""
}

// providedUnits returns the unit files of the extension's images. A template is
// listed by its own name.
func providedUnits(record extensionfacts.Record) []string {
	var units []string
	for _, image := range record.Images {
		for name, entry := range image.Paths {
			unit, found := strings.CutPrefix(name, imageUnitPrefix)
			// A file in a subdirectory is a drop-in, not a unit.
			if found && path.Base(unit) == unit && entry.Type == pathinventory.File {
				units = append(units, unit)
			}
		}
	}
	slices.Sort(units)
	return units
}

func selectionsByRepository(extensions []manifest.SystemExtension) map[string]manifest.SystemExtension {
	selected := make(map[string]manifest.SystemExtension, len(extensions))
	for _, extension := range extensions {
		if extension.State != manifest.SystemExtensionAbsent {
			selected[extension.Repository()] = extension
		}
	}
	return selected
}

// changedSelections returns, sorted, the repositories whose payloads differ
// between two selections, including those installed or removed. Planning and
// switching both take the changed extensions from it.
func changedSelections(before, after map[string]manifest.SystemExtension) []string {
	var changed []string
	for repository, old := range before {
		if next, ok := after[repository]; !ok || !reflect.DeepEqual(old.Payloads, next.Payloads) {
			changed = append(changed, repository)
		}
	}
	for repository := range after {
		if _, ok := before[repository]; !ok {
			changed = append(changed, repository)
		}
	}
	slices.Sort(changed)
	return changed
}

// provides reports whether one of the unit files in provided defines unit,
// either by its name or as the template it is an instance of.
func provides(provided []string, unit string) bool {
	return slices.Contains(provided, unit) || slices.Contains(provided, templateOf(unit))
}

// providedBy returns the units that the unit files in provided define.
func providedBy(units, provided []string) []string {
	return slices.DeleteFunc(slices.Clone(units), func(unit string) bool { return !provides(provided, unit) })
}

// applyTo states the extension change on the planner's domain change, so that
// the matrix decides the mode of the whole apply from it.
func (c extensionChange) applyTo(changes []Change) {
	for i := range changes {
		if changes[i].Domain != DomainSystemExtensions {
			continue
		}
		changes[i].LivePreflightOK = c.live
		changes[i].Effects = c.effects
		changes[i].NextBootNotices = c.reasons
		changes[i].Message = strings.Join(c.reasons, "; ")
	}
}

// explain adds, to an apply that stages extensions which could change now, the
// change that causes it.
func (c extensionChange) explain(decision *Decision) {
	if decision.AcceptedMode != generation.ApplyModeNextBoot || len(c.names) == 0 {
		return
	}
	var causes []string
	for _, diagnostic := range decision.Diagnostics {
		if diagnostic.Domain != DomainSystemExtensions && diagnostic.Decision != DecisionAccepted {
			causes = append(causes, diagnostic.Domain)
		}
	}
	causes = append(causes, c.reasons...)
	if len(causes) == 0 {
		return
	}
	for _, name := range c.names {
		decision.Warnings = append(decision.Warnings, fmt.Sprintf("system extension %q could change now, but waits for the next boot because the apply stages as a whole: %s", name, strings.Join(causes, "; ")))
	}
}
