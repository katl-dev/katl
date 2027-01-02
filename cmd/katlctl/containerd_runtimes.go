package main

import (
	"fmt"

	"github.com/katl-dev/katl/internal/installer/configapply"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

// containerdRuntimeLines renders the containerd handler report of a plan,
// apply, install or host upgrade.
func containerdRuntimeLines(fields []configapply.RuntimeField) []string {
	var lines []string
	for _, field := range fields {
		line := fmt.Sprintf("containerd handler %s: %s = %s from %s", field.Handler, field.Field, field.Value, field.Source)
		if field.OverriddenBy != "" {
			line += fmt.Sprintf(" (overridden by %s)", field.OverriddenBy)
		}
		lines = append(lines, line)
	}
	return lines
}

// containerdRuntimeReport lowers the agent's report to the shape that every
// katlctl command prints and encodes.
func containerdRuntimeReport(fields []*agentapi.ContainerdRuntimeField) []configapply.RuntimeField {
	if len(fields) == 0 {
		return nil
	}
	report := make([]configapply.RuntimeField, len(fields))
	for i, field := range fields {
		report[i] = configapply.RuntimeField{
			Handler: field.GetHandler(), Field: field.GetField(), Value: field.GetValue(),
			Source: field.GetSource(), OverriddenBy: field.GetOverriddenBy(),
		}
	}
	return report
}
