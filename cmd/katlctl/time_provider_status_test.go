package main

import (
	"bytes"
	"strings"
	"testing"

	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

// A time provider that is not running leaves the node without time sync, which
// neither status command may pass over. Systemd reports a stopped unit as
// successful, so the unit's result cannot decide this.
func TestStatusShowsATimeProviderThatIsNotRunning(t *testing.T) {
	const provider = "chronyd.service"

	for _, test := range []struct {
		name        string
		active, sub string
		wantNoticed bool
	}{
		{name: "running", active: "active", sub: "running"},
		{name: "stopped", active: "inactive", sub: "dead", wantNoticed: true},
		{name: "restarting", active: "activating", sub: "auto-restart", wantNoticed: true},
		{name: "failed", active: "failed", sub: "failed", wantNoticed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := healthyHostClient("machine-a", "agent-a", "generation-0")
			fake.nodeStatus.SystemExtensions = []*agentapi.SystemExtensionStatus{{
				Name: "registry.example/extensions/chrony",
				Units: []*agentapi.SystemExtensionUnitStatus{{
					Name: provider, LoadState: "loaded", ActiveState: test.active, SubState: test.sub, Result: "success",
					ReplacesUnit: "systemd-timesyncd.service",
				}},
			}}
			installKatlcDial(t, nil, fake)

			for _, command := range [][]string{{"node", "status", "node-a"}, {"system-extension", "status", "--node", "node-a"}} {
				var stdout, stderr bytes.Buffer
				if err := run(t.Context(), append(command, "--endpoint", "node-a.test:9443"), &stdout, &stderr); err != nil {
					t.Fatalf("%v: %v\n%s", command, err, stderr.String())
				}
				if noticed := strings.Contains(stdout.String(), provider); noticed != test.wantNoticed {
					t.Fatalf("%v mentions %s: %t, want %t\n%s", command, provider, noticed, test.wantNoticed, stdout.String())
				}
			}
		})
	}
}
