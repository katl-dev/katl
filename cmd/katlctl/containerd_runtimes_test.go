package main

import (
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
)

func TestClusterPlanPrintsContainerdHandlers(t *testing.T) {
	var out strings.Builder
	err := writeClusterApplyReport(&out, "text", clusterApplyReport{Result: "planned", NodePlans: []clusterConfigNodePlan{{
		Node: "cp-1", ApplyMode: generation.ApplyModeNextBoot,
		ContainerdRuntimes: []configapply.RuntimeField{
			{Handler: "runsc", Field: "options.BinaryName", Value: `"/usr/bin/runsc"`, Source: `extension "registry.example/gvisor"`, OverriddenBy: "host configuration 90-x.toml"},
			{Handler: "runsc", Field: "options.BinaryName", Value: `"/opt/runsc"`, Source: "host configuration"},
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		`cp-1: containerd handler runsc: options.BinaryName = "/usr/bin/runsc" from extension "registry.example/gvisor" (overridden by host configuration 90-x.toml)` + "\n",
		`cp-1: containerd handler runsc: options.BinaryName = "/opt/runsc" from host configuration` + "\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report = %q, want the line %q", out.String(), want)
		}
	}
}
