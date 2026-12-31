package systemextensionbundle

import (
	"errors"
	"fmt"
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
// admit its extension selection, joining every reason. records holds the record
// of each selection that is not absent, as CandidateRecords returns them, so a
// kept selection is judged by the same rules as a new one.
//
// Operator files derive no claims, and typed path conflicts are CheckPaths'.
func Decide(runtime Runtime, selections []manifest.SystemExtension, records []generation.ExtensionEntry) error {
	stored := generation.ExtensionRecords{Extensions: records}
	var measured targetfacts.Facts
	var measureErr error
	read := false
	owners := map[extensionfacts.Claim]string{}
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
				failures = append(failures, fmt.Errorf("system extensions %q and %q both claim %s %q. Deselect one, or rebuild one bundle with another name", owner, repository, claim.Kind, claim.Name))
				continue
			}
			owners[claim] = repository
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
	return errors.Join(failures...)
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
	if kind == "containerd.runtime" {
		return policy.ReservedHandlerNames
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
