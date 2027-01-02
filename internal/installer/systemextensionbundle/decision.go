package systemextensionbundle

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// Decide returns why the runtime that a candidate generation boots does not
// admit the extension selection of node, its configuration, joining every
// reason. records holds the record
// of each selection that is not absent, as CandidateRecords returns them, so a
// kept selection is judged by the same rules as a new one.
//
// Operator files derive no claims, and typed path conflicts are CheckPaths'.
func Decide(runtime Runtime, node manifest.NodeConfig, records []generation.ExtensionEntry) error {
	selections := node.SystemExtensions
	stored := generation.ExtensionRecords{Extensions: records}
	var measured targetfacts.Facts
	var measureErr error
	read := false
	owners := map[extensionfacts.Claim]string{}
	replacers := node.Replacers()
	claimed := map[string]bool{} // base units that a selected extension claims
	var failures []error
	for _, selection := range selections {
		if absent(selection) {
			continue
		}
		repository := selection.Repository()
		refuse := func(format string, args ...any) {
			failures = append(failures, fmt.Errorf("system extension %q: "+format, append([]any{repository}, args...)...))
		}
		if err := CheckBinding(runtime.Root, selection); err != nil {
			failures = append(failures, err)
		}
		entry, found := stored.Lookup(SelectionBinding(selection))
		if !found {
			refuse("the candidate holds no record of it")
			continue
		}
		record := entry.Record

		// Claims are compared across the whole selection, whatever its kinds.
		for _, claim := range record.Claims {
			if owner, claimed := owners[claim]; claimed {
				if claim.Kind == "containerd.runtime" {
					failures = append(failures, fmt.Errorf("containerd.runtime/%s is defined by extensions %q and %q. Select only one of them", claim.Name, owner, repository))
					continue
				}
				if claim.Kind == extensionfacts.ReplacesUnitClaim {
					failures = append(failures, fmt.Errorf("system extensions %q and %q both replace %s. Deselect one", owner, repository, claim.Name))
					continue
				}
				failures = append(failures, fmt.Errorf("system extensions %q and %q both claim %s %q. Deselect one, or rebuild one bundle with another name", owner, repository, claim.Kind, claim.Name))
				continue
			}
			owners[claim] = repository
			if claim.Kind == extensionfacts.ReplacesUnitClaim {
				claimed[claim.Name] = true
			}
		}
		if record.ArtifactKind != ABIArtifactKind {
			continue
		}

		// The facts are read only for a selection that is judged against them.
		if !read {
			measured, measureErr = runtime.TargetFacts()
			read = true
		}
		if measureErr != nil {
			refuse("runtime %s advertises no extension facts that this release can read (%w). Upgrade the host to a release that does, or select a legacy bundle", runtime.Root.RuntimeVersion, measureErr)
			continue
		}
		facts := abiFacts(runtime.Root.RuntimeVersion)
		facts.Interfaces = RequirementFacts(measured).Interfaces
		if err := Evaluate(record.Requires, facts); err != nil {
			refuse("%w", err)
		}
		for _, claim := range record.Claims {
			if claim.Kind == extensionfacts.ReplacesUnitClaim {
				unit := record.Replacers[claim.Name]
				field, setting := manifest.ReplacerSetting(claim.Name, unit)
				switch {
				case !slices.Contains(measured.Policy.ReplaceableUnits, claim.Name):
					refuse("runtime %s does not let an extension replace %s (it lists %q). Deselect the extension, or upgrade the host to a release that lists the unit", runtime.Root.RuntimeVersion, claim.Name, measured.Policy.ReplaceableUnits)
				case field == "":
					refuse("can replace %s, but this release has no setting that selects a replacement of it. Deselect the extension", claim.Name)
				case unit == "":
					refuse("can replace %s, but its record does not name the replacing unit. Select a newer bundle of the extension", claim.Name)
				case replacers[claim.Name] != unit:
					refuse("can replace %s, but %s does not name its unit. Add %q to the node or to spec.defaults, or deselect the extension", claim.Name, field, setting)
				}
			}
			if slices.Contains(reservedNames(measured.Policy, claim.Kind), claim.Name) {
				refuse("claim %s %q is reserved by the target. Rebuild the bundle with an unused name", claim.Kind, claim.Name)
			}
		}
		for _, id := range recordIDs(record) {
			for _, reason := range idRefusals(measured, id) {
				refuse("extension id %q: %s", id, reason.reason)
			}
		}
	}
	for _, base := range slices.Sorted(maps.Keys(replacers)) {
		if !claimed[base] {
			field, _ := manifest.ReplacerSetting(base, replacers[base])
			setting, _, _ := strings.Cut(field, ".")
			failures = append(failures, fmt.Errorf("%s %q: no selected extension provides it as a replacement for %s. Select the extension that does, or remove %s", field, replacers[base], base, setting))
		}
	}
	failures = append(failures, replacementContradictions(node, records)...)
	return errors.Join(failures...)
}

// Replacement is a base unit that a selected extension replaces.
type Replacement struct{ Unit, Repository string }

// Replacements returns what the selected extensions of node replace.
func Replacements(node manifest.NodeConfig, records []generation.ExtensionEntry) []Replacement {
	stored := generation.ExtensionRecords{Extensions: records}
	var replacements []Replacement
	for _, selection := range node.SystemExtensions {
		if absent(selection) {
			continue
		}
		entry, found := stored.Lookup(SelectionBinding(selection))
		if !found {
			continue
		}
		for _, unit := range entry.Record.ReplacedUnits() {
			replacements = append(replacements, Replacement{Unit: unit, Repository: selection.Repository()})
		}
	}
	return replacements
}

// replacementContradictions refuses a configuration that asks for a unit that a
// selected extension replaces. Katl masks it under /run, so the configuration
// cannot have it enabled, and a unit file under /etc would override the mask.
func replacementContradictions(node manifest.NodeConfig, records []generation.ExtensionEntry) []error {
	config := manifest.NormalizeHostConfiguration(node.HostConfiguration)
	var failures []error
	for _, replaced := range Replacements(node, records) {
		refuse := func(format string, args ...any) {
			failures = append(failures, fmt.Errorf("system extension %q replaces %s: "+format, append([]any{replaced.Repository, replaced.Unit}, args...)...))
		}
		if slices.Contains(config.EnabledUnits, replaced.Unit) {
			refuse("remove %q from hostConfiguration.enabledUnits", replaced.Unit)
		}
		for _, selection := range node.SystemExtensions {
			for _, unit := range selection.Units {
				if !absent(selection) && unit.Name == replaced.Unit && (unit.Enable || unit.RequiredForBootHealth) {
					refuse("remove %q from the units of system extension %q", replaced.Unit, selection.Repository())
				}
			}
		}
		for _, file := range node.OperatorFiles() {
			if file.Path == "/etc/systemd/system/"+replaced.Unit {
				refuse("remove the file %s from %s", file.Path, file.Origin)
			}
		}
	}
	return failures
}

// CheckBinding compares the architecture, runtime interface and kernel that a
// selection declares with the runtime's.
func CheckBinding(root generation.RootSelection, selection manifest.SystemExtension) error {
	var failures []error
	if selection.Kernel != nil {
		if err := selection.Kernel.ValidateRuntime(root.RuntimeArtifactSHA256); err != nil {
			failures = append(failures, fmt.Errorf("system extension %q: %w", selection.Repository(), err))
		}
	}
	if err := checkPlatform(root.Architecture, root.RuntimeInterface, selection.Architecture, selection.SupportedRuntimeInterfaces); err != nil {
		failures = append(failures, fmt.Errorf("system extension %q %w", selection.Repository(), err))
	}
	return errors.Join(failures...)
}

// checkPlatform is the legacy binding of declared values to a target. An empty
// target value is unknown to the caller and is not compared.
func checkPlatform(targetArchitecture, targetInterface, architecture string, interfaces []string) error {
	if targetArchitecture != "" && architecture != targetArchitecture {
		return fmt.Errorf("architecture %q is incompatible with runtime architecture %q", architecture, targetArchitecture)
	}
	if targetInterface != "" && !contains(interfaces, targetInterface) {
		return fmt.Errorf("does not support runtime interface %q (it supports %q)", targetInterface, interfaces)
	}
	return nil
}

// reservedNames returns the names that a target keeps claims of a kind from
// taking. The state directory names apply to all four directory kinds.
func reservedNames(policy targetfacts.Policy, kind string) []string {
	switch kind {
	case "containerd.runtime":
		return policy.ReservedHandlerNames
	case extensionfacts.ReplacesUnitClaim:
		// A target lists what may be replaced instead of reserving names.
		return nil
	}
	return policy.ReservedStateDirectoryNames
}

type idRefusal struct{ subject, reason string }

// idRefusals returns why a target does not let a v3 extension take id.
func idRefusals(facts targetfacts.Facts, id string) []idRefusal {
	var refusals []idRefusal
	if slices.Contains(facts.Policy.ReservedExtensionIDs, id) {
		refusals = append(refusals, idRefusal{"manifest.name", fmt.Sprintf("%q is a reserved integration name on the target. Choose an unused id", id)})
	}
	for _, conflict := range facts.ExtensionIDConflicts(id) {
		refusals = append(refusals, idRefusal{conflict, "the target base already owns this prefix. Choose an unused id"})
	}
	return refusals
}

// recordIDs returns the id of a v3 record, which names its images: <id>.raw for
// the sysext and <id>-conf.raw for the confext.
func recordIDs(record extensionfacts.Record) []string {
	var ids []string
	for _, image := range record.Images {
		id := strings.TrimSuffix(path.Base(image.FileName), ".raw")
		if image.Class == extensionrecord.Confext {
			id = strings.TrimSuffix(id, "-conf")
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}
