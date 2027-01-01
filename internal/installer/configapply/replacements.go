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

// replacementWarnings states what the candidate's extensions replace, and which
// operator files configure a replaced unit.
func replacementWarnings(node manifest.NodeConfig, records []generation.ExtensionEntry) []string {
	config := effectiveHostConfiguration(node)
	var warnings []string
	for _, replaced := range systemextensionbundle.Replacements(node, records) {
		warnings = append(warnings, fmt.Sprintf("system extension %q replaces %s, which is masked while the extension is selected", replaced.Repository, replaced.Unit))

		var files []string
		for _, set := range config.Sets {
			if set.State == manifest.HostConfigurationAbsent {
				continue
			}
			for _, file := range set.Files {
				if configuresUnit(file.Path, replaced.Unit) {
					files = append(files, file.Path)
				}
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
