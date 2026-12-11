package vmtest

import "testing"

const consoleRecoveryNoticeOnly = `
State:            Waiting for cluster  │State:            Waiting for cluster
                  bootstrap            │                  bootstrap
Network:          enp1s0:              │Control plane:    api.katl.test:6443
                  10.206.87.2/24
                  enp7s0: 192.0.2.10/32│
Boot health:      Required link enp1s0 was reconfigured once in this boot after
                  systemd-networkd reported no carrier while sysfs reported
                  carrier up. No action is needed while the node is healthy
`

const consoleHealthy = `
State:            Waiting for cluster  │State:            Waiting for cluster
                  bootstrap            │                  bootstrap
Network:          enp1s0:              │Control plane:    api.katl.test:6443
                  10.206.87.2/24
                  enp7s0: 192.0.2.10/32│
`

const consoleOutage = `
State:            Unhealthy            │State:            Waiting for cluster
Boot health:      systemd-networkd reports required link enp7s0 not online.
                  Check the link and the node's network configuration
`

const consoleOutageWithRecovery = `
State:            Waiting for cluster  │State:            Waiting for cluster
                  bootstrap            │                  bootstrap
Boot health:      Required link enp1s0 was reconfigured once in this boot after
                  systemd-networkd reported no carrier. No action is needed
                  while the node is healthy
                  systemd-networkd reports required link enp7s0 not online.
`

func TestRequiredLinkConsoleMatches(t *testing.T) {
	const bootstrap = "Waitingforclusterbootstrap"
	tests := []struct {
		name       string
		console    string
		state      string
		diagnostic bool
		want       bool
	}{
		{"healthy console", consoleHealthy, bootstrap, false, true},
		{"recovery notice for another link is no outage", consoleRecoveryNoticeOnly, bootstrap, false, true},
		{"outage of the tested link fails", consoleOutageWithRecovery, bootstrap, false, false},
		{"outage state fails", consoleOutage, bootstrap, false, false},
		{"outage diagnostic matches", consoleOutage, "Unhealthy", true, true},
		{"recovery notice is not the outage diagnostic", consoleRecoveryNoticeOnly, bootstrap, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := requiredLinkConsoleMatches(tt.console, tt.state, "enp7s0", tt.diagnostic); got != tt.want {
				t.Fatalf("matches = %t, want %t", got, tt.want)
			}
		})
	}

	// An outage diagnostic about a different link must not count.
	if !requiredLinkConsoleMatches(consoleOutageWithRecovery, bootstrap, "enp9s0", false) {
		t.Fatal("outage of enp7s0 failed the predicate for enp9s0")
	}
}
