package main

import (
	"io"
	"regexp"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

// The commands that operator messages suggest must be ones katlctl accepts as
// printed.
func TestSuggestedCommandsParse(t *testing.T) {
	unit := &agentapi.SystemExtensionUnitStatus{Name: "chrony.service", ReplacesUnit: "systemd-timesyncd.service", ActiveState: "failed"}
	quoted := regexp.MustCompile(`'katlctl ([^']+)'`)
	for _, message := range []string{
		generation.CandidateRemovalSteps(t.TempDir(), "gen1", true),
		"'" + generation.NodeCommand("cp-1", "node generations list") + "'",
		"'" + generation.NodeCommand("cp-1", "node generations select", "OTHER") + "'",
		replacementWarning("registry.example/chrony", managementTargetOptions{clusterConfigPath: "cluster.yaml"}.nodeFlags("cp-1"), unit),
	} {
		commands := quoted.FindAllStringSubmatch(message, -1)
		if len(commands) == 0 {
			t.Fatalf("no command in %q", message)
		}
		for _, command := range commands {
			found, rest, err := newKatlctlCommand(t.Context(), io.Discard, io.Discard).Find(strings.Fields(command[1]))
			if err == nil {
				err = found.ParseFlags(rest)
			}
			if err == nil {
				err = found.ValidateArgs(found.Flags().Args())
			}
			if err != nil || !found.Runnable() || found.Flags().Lookup("config").Value.String() != "cluster.yaml" {
				t.Errorf("%s: %v", command[0], err)
			}
		}
	}
}
