package networkdconfig

import (
	"path"
	"sort"
	"strings"
)

// stackingKeys are the [Network] settings that make networkd create or
// enslave a netdev when it configures the matching link.
var stackingKeys = map[string]bool{
	"VLAN": true, "MACVLAN": true, "MACVTAP": true, "IPVLAN": true, "IPVTAP": true,
	"VXLAN": true, "Tunnel": true, "Bond": true, "Bridge": true, "VRF": true,
}

// Reference is a .network unit that stacks or enslaves a netdev.
type Reference struct {
	// Key is the [Network] setting, such as VLAN or Bond.
	Key string
	// Names are the unit's [Match] Name= patterns. They are empty when the
	// unit matches links by anything other than name, so Katl cannot tell
	// which links it applies to.
	Names []string
}

// References returns, per netdev name, the .network units that reference it.
func References(files map[string]string) map[string][]Reference {
	references := map[string][]Reference{}
	for _, unit := range mergedUnits(files, ".network") {
		settings := unit.settings
		names, nameOnly := matchNames(settings)
		for _, name := range names {
			nameOnly = nameOnly && !strings.HasPrefix(name, "!")
		}
		if !nameOnly {
			names = nil
		}
		for _, setting := range settings {
			assignment, ok := strings.CutPrefix(setting, "[Network]")
			if !ok {
				continue
			}
			key, value, _ := strings.Cut(assignment, "=")
			if !stackingKeys[key] {
				continue
			}
			for _, name := range strings.Fields(value) {
				references[name] = append(references[name], Reference{Key: key, Names: names})
			}
		}
	}
	return references
}

// matchNames returns the [Match] Name= patterns of a merged unit's settings,
// and whether [Match] sets nothing besides Name=. An empty assignment resets
// the list.
func matchNames(settings []string) (names []string, byNameOnly bool) {
	byNameOnly = true
	for _, setting := range settings {
		if value, ok := strings.CutPrefix(setting, "[Match]Name="); ok {
			if value == "" {
				names = nil
			}
			names = append(names, strings.Fields(value)...)
		} else if strings.HasPrefix(setting, "[Match]") {
			byNameOnly = false
		}
	}
	return names, byNameOnly
}

// MatchesName reports whether a link name matches one of the patterns.
func MatchesName(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if matched, _ := path.Match(pattern, name); matched {
			return true
		}
	}
	return false
}

type mergedUnit struct {
	path     string
	settings []string
}

// mergedUnits returns each top-level unit with the given suffix, its settings
// flattened with those of its drop-ins, in networkd's file-name order.
func mergedUnits(files map[string]string, suffix string) []mergedUnit {
	var units []string
	dropIns := map[string][]string{}
	for filePath := range files {
		if !IsPath(filePath) {
			continue
		}
		relative := strings.TrimPrefix(filePath, Directory+"/")
		directory, name, nested := strings.Cut(relative, "/")
		switch {
		case !nested && strings.HasSuffix(relative, suffix):
			units = append(units, filePath)
		case nested && strings.HasSuffix(directory, suffix+".d") && strings.HasSuffix(name, ".conf"):
			unit := strings.TrimSuffix(directory, ".d")
			dropIns[unit] = append(dropIns[unit], filePath)
		}
	}
	sort.Slice(units, func(i, j int) bool { return path.Base(units[i]) < path.Base(units[j]) })
	out := make([]mergedUnit, 0, len(units))
	for _, unit := range units {
		paths := dropIns[path.Base(unit)]
		sort.Slice(paths, func(i, j int) bool { return path.Base(paths[i]) < path.Base(paths[j]) })
		var settings []string
		for _, filePath := range append([]string{unit}, paths...) {
			settings = append(settings, unitSettings(files[filePath])...)
		}
		out = append(out, mergedUnit{path: unit, settings: settings})
	}
	return out
}
