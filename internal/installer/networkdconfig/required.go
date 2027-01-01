package networkdconfig

import (
	"path"
	"slices"
	"strings"
)

// NamedUnit is a .network unit that requires a link it selects by name.
type NamedUnit struct {
	// Unit is the unit's file name, such as 10-lan.network.
	Unit string
	// Names are the literal [Match] Name= alternatives. A link with any of
	// them, as its name or an alternative name, matches the unit.
	Names []string
}

// RequiredNamedUnits returns, in networkd's order, the units required for
// online whose [Match] consists of literal names only. A unit that matches by
// glob, negation or another property may apply to a link Katl cannot predict,
// so it is left out.
func RequiredNamedUnits(files map[string]string) []NamedUnit {
	var out []NamedUnit
	for _, unit := range mergedUnits(files, ".network") {
		var names []string
		literal, required := true, true
		for _, setting := range unit.settings {
			if value, ok := strings.CutPrefix(setting, "[Match]Name="); ok {
				if value == "" {
					names = nil
				}
				names = append(names, strings.Fields(value)...)
				continue
			}
			if strings.HasPrefix(setting, "[Match]") {
				literal = false
			}
			if value, ok := strings.CutPrefix(setting, "[Link]RequiredForOnline="); ok {
				required = !slices.Contains([]string{"no", "n", "false", "f", "off", "0"}, strings.ToLower(value))
			}
			if value, ok := strings.CutPrefix(setting, "[Link]Unmanaged="); ok && slices.Contains([]string{"yes", "y", "true", "t", "on", "1"}, strings.ToLower(value)) {
				literal = false
			}
		}
		literal = literal && !slices.ContainsFunc(names, func(name string) bool {
			return strings.ContainsAny(name, "*?[!\"'\\")
		})
		if literal && required && len(names) > 0 {
			out = append(out, NamedUnit{Unit: path.Base(unit.path), Names: names})
		}
	}
	return out
}
