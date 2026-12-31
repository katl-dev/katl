package systemdunit

import (
	"slices"
	"strings"
)

const TargetName = "katl-configured-units.target"

// BootHealthSettledTarget is reached when boot health has finished for a boot.
const BootHealthSettledTarget = "katl-boot-health-settled.target"

type Activation struct {
	Enabled  []string
	Required []string
}

func (a Activation) Target() string {
	// Waiting for ordinary wanted units would deadlock units ordered after
	// multi-user.target. Only explicit boot-health requirements hold the target.
	return "[Unit]\nDescription=Configured Katl systemd units\nDefaultDependencies=no\n" +
		"Wants=" + strings.Join(a.Enabled, " ") + "\n" +
		"Requires=" + strings.Join(a.Required, " ") + "\n" +
		"After=" + strings.Join(a.Required, " ") + "\n"
}

// TargetUnits returns the units a rendered activation target wants or requires.
func TargetUnits(content []byte) []string {
	var units []string
	for line := range strings.Lines(string(content)) {
		key, value, _ := strings.Cut(line, "=")
		if key == "Wants" || key == "Requires" {
			units = append(units, strings.Fields(value)...)
		}
	}
	slices.Sort(units)
	return slices.Compact(units)
}
