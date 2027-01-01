package configapply

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
)

// replacedUnits returns the base units that the extensions of the running
// generation replace. An extension changes only at the next boot, so they stay
// masked for the whole of a live apply.
func (request TrustedBundleRequest) replacedUnits() ([]string, error) {
	mounted, err := generation.MountedExtensions(request.Root, request.CurrentRecord.GenerationID, request.CurrentRecord.Sysexts)
	if err != nil {
		return nil, err
	}
	return generation.ReplacedUnits(mounted), nil
}

// replacements returns the units that replacedUnits returns, each with the
// repository of the extension that replaces it.
func (request TrustedBundleRequest) replacements() ([]systemextensionbundle.Replacement, error) {
	units, err := request.replacedUnits()
	if err != nil || len(units) == 0 {
		return nil, err
	}
	source, err := request.sourceGeneration()
	if err != nil {
		return nil, err
	}
	var records []generation.ExtensionEntry
	if source.Records != nil {
		records = source.Records.Extensions
	}
	selected := systemextensionbundle.Replacements(request.CurrentManifest.Node, records)
	replaced := make([]systemextensionbundle.Replacement, 0, len(units))
	for _, unit := range units {
		replacement := systemextensionbundle.Replacement{Unit: unit}
		if i := slices.IndexFunc(selected, func(r systemextensionbundle.Replacement) bool { return r.Unit == unit }); i >= 0 {
			replacement = selected[i]
		}
		replaced = append(replaced, replacement)
	}
	return replaced, nil
}

// replacementWarnings states what the candidate's extensions replace, and which
// operator files configure a replaced unit.
func replacementWarnings(node manifest.NodeConfig, records []generation.ExtensionEntry) []string {
	operator := node.OperatorFiles()
	var warnings []string
	for _, replaced := range systemextensionbundle.Replacements(node, records) {
		warnings = append(warnings, fmt.Sprintf("system extension %q replaces %s, which is masked while the extension is selected", replaced.Repository, replaced.Unit))

		var files []string
		for _, file := range operator {
			if configuresUnit(file.Path, replaced.Unit) {
				files = append(files, file.Path)
			}
		}
		if len(files) > 0 {
			slices.Sort(files)
			warnings = append(warnings, fmt.Sprintf("operator files %s configure %s, which system extension %q replaces; they do not configure the extension", strings.Join(slices.Compact(files), ", "), replaced.Unit, replaced.Repository))
		}
	}
	return warnings
}

// configuresUnit reports whether the file at filePath is a drop-in of unit, or
// part of the configuration that unit's component reads.
func configuresUnit(filePath, unit string) bool {
	if changedUnit(filePath) == unit || changedSystemdComponent(filePath) == unit {
		return true
	}
	// A component's main file is beside its drop-in directory.
	for directory, owner := range systemdComponentDropInUnits {
		if owner == unit && filePath == path.Clean(strings.TrimSuffix(directory, ".d")) {
			return true
		}
	}
	return false
}
