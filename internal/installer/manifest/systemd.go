package manifest

import (
	"slices"

	"github.com/katl-dev/katl/internal/systemdunit"
)

// timeSyncUnit keeps the node clock synchronised. A generation wants it unless
// the configuration masks it. The image carries no preset or enablement link
// for it, so this activation alone decides whether it runs.
const timeSyncUnit = "systemd-timesyncd.service"

// UnitActivation is the units a generation of this node enables: the default
// time service, the configured units and the enabled extension units.
func (node NodeConfig) UnitActivation() systemdunit.Activation {
	activation := systemdunit.Activation{
		Enabled: slices.Clone(node.HostConfiguration.EnabledUnits),
	}
	if !slices.Contains(node.HostConfiguration.MaskedUnits, timeSyncUnit) {
		activation.Enabled = append(activation.Enabled, timeSyncUnit)
	}
	for _, extension := range node.SystemExtensions {
		if extension.State == SystemExtensionAbsent {
			continue
		}
		for _, unit := range extension.Units {
			if slices.Contains(node.HostConfiguration.MaskedUnits, unit.Name) {
				continue
			}
			if unit.Enable {
				activation.Enabled = append(activation.Enabled, unit.Name)
			}
			if unit.RequiredForBootHealth {
				activation.Required = append(activation.Required, unit.Name)
			}
		}
	}
	slices.Sort(activation.Enabled)
	activation.Enabled = slices.Compact(activation.Enabled)
	slices.Sort(activation.Required)
	activation.Required = slices.Compact(activation.Required)
	return activation
}
