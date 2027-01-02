package manifest

import (
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/systemdunit"
)

// timeSyncUnit keeps the node clock synchronised. A generation wants it unless
// the configuration masks it. The image carries no preset or enablement link
// for it, so this activation alone decides whether it runs.
const timeSyncUnit = "systemd-timesyncd.service"

// TimeSync selects what keeps the node clock synchronised.
type TimeSync struct {
	// Provider is the unit of a selected extension that replaces
	// systemd-timesyncd.service, or empty for systemd-timesyncd.service.
	Provider string `json:"provider,omitempty" yaml:"provider,omitempty"`
}

// Validate reports whether the setting names a unit that can keep time beside
// the units that the configuration masks.
func (t TimeSync) Validate(maskedUnits []string) error {
	provider := t.Provider
	if provider == "" {
		return nil
	}
	if !ValidSystemdUnitName(provider) || !strings.HasSuffix(provider, ".service") || strings.Contains(provider, "@") {
		return fmt.Errorf("timeSync.provider %q is not a service unit name, such as chronyd.service", provider)
	}
	if slices.Contains(maskedUnits, provider) {
		return fmt.Errorf("timeSync.provider %q is also in hostConfiguration.maskedUnits. Remove one", provider)
	}
	if provider == timeSyncUnit {
		return nil
	}
	if ProtectedSystemdUnit(provider) {
		return fmt.Errorf("timeSync.provider %q is a unit that KatlOS manages. Name the time service of a selected extension", provider)
	}
	// The provider's replacement masks timesyncd, so the entry would only keep
	// it off if the provider were removed again.
	if slices.Contains(maskedUnits, timeSyncUnit) {
		return fmt.Errorf("timeSync.provider %q replaces %s, which KatlOS masks for it. Remove %q from hostConfiguration.maskedUnits", provider, timeSyncUnit, timeSyncUnit)
	}
	return nil
}

// Replacers maps each base unit that the configuration replaces to the unit it
// names in its place.
func (node NodeConfig) Replacers() map[string]string {
	replacers := make(map[string]string)
	if provider := node.TimeSync.Provider; provider != "" && provider != timeSyncUnit {
		replacers[timeSyncUnit] = provider
	}
	return replacers
}

// ReplacerSetting returns the configuration field that names the replacement of
// base, and that field set to unit. Both are empty for a base unit that no
// configuration can replace.
func ReplacerSetting(base, unit string) (field, setting string) {
	if base == timeSyncUnit {
		return "timeSync.provider", "timeSync: {provider: " + unit + "}"
	}
	return "", ""
}

// UnmountedReplacers returns the configured replacements of base units that
// replaced, the base units that mounted extensions replace, does not hold.
// Their unit files may be missing, so they are not enabled.
func (node NodeConfig) UnmountedReplacers(replaced []string) []string {
	var units []string
	for base, unit := range node.Replacers() {
		if !slices.Contains(replaced, base) {
			units = append(units, unit)
		}
	}
	slices.Sort(units)
	return units
}

// UnitActivation is the units a generation of this node enables: the default
// time service, the units that replace a base unit, the configured units and the
// enabled extension units. A replaced base unit stays listed: it is masked only
// while its replacement is mounted, and takes over again when it is not.
func (node NodeConfig) UnitActivation() systemdunit.Activation {
	activation := systemdunit.Activation{
		Enabled: slices.Clone(node.HostConfiguration.EnabledUnits),
	}
	if !slices.Contains(node.HostConfiguration.MaskedUnits, timeSyncUnit) {
		activation.Enabled = append(activation.Enabled, timeSyncUnit)
	}
	for _, unit := range node.Replacers() {
		if !slices.Contains(node.HostConfiguration.MaskedUnits, unit) {
			activation.Enabled = append(activation.Enabled, unit)
		}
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
