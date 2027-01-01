package systemextensionbundle

import (
	"fmt"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// LegacyWarning returns the warning that ADR-020, Legacy transition, puts on
// every plan and status that includes a legacy userspace bundle, or "" when
// selection is none or policy, the policy of the target that the selection is
// judged against, states nothing to warn about. records are the records of the
// generation that holds the selection.
func LegacyWarning(policy targetfacts.Policy, selection manifest.SystemExtension, records []generation.ExtensionEntry) string {
	series, warns := policy.LegacyRefusal()
	if !warns || absent(selection) {
		return ""
	}
	stored := generation.ExtensionRecords{Extensions: records}
	if entry, found := stored.Lookup(SelectionBinding(selection)); found {
		if entry.Record.ArtifactKind != ArtifactKind {
			return ""
		}
	} else if selection.Kernel != nil {
		// A generation without records was written before any release admitted
		// v3, so what is not a kernel extension is v1.
		return ""
	}
	return fmt.Sprintf("system extension %q is a legacy %s bundle, which the KatlOS %s release series will refuse; replace it with a katl-extension-1 bundle before upgrading to that series", selection.Repository(), ArtifactKind, series)
}

// LegacyWarnings returns the LegacyWarning of every selection that has one.
func LegacyWarnings(policy targetfacts.Policy, selections []manifest.SystemExtension, records []generation.ExtensionEntry) []string {
	var warnings []string
	for _, selection := range selections {
		if warning := LegacyWarning(policy, selection, records); warning != "" {
			warnings = append(warnings, warning)
		}
	}
	return warnings
}
