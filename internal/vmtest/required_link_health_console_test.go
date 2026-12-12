package vmtest

import (
	"testing"

	"github.com/katl-dev/katl/internal/managementnetwork"
)

// consoleRecoveryNoticeOnly is the rendered console of a run of
// TestInstalledRuntimeRequiredLinkHealth that an earlier predicate wrongly
// rejected: the node is healthy and shows a one-time recovery notice for the
// primary link while the tested link enp7s0 is up. Trimmed from its failure
// output.
const consoleRecoveryNoticeOnly = `
State:            Waiting for cluster  │State:            Waiting for cluster
                  bootstrap            │                  bootstrap
Node:             cp-1                 │Kubelet:          Not installed
Network:          enp1s0:              │Next action:      From your workstation:
                  10.206.87.2/24       │                  katlctl cluster
                  enp7s0: 192.0.2.10/32│                  bootstrap --config
                                       │                  <cluster.yaml>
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

// consoleOutageInPane is the rendered console of a run in which the outage
// diagnostic wraps inside the Node pane beside the Kubernetes pane, so its
// rows interleave with the other pane's. Trimmed from its failure output.
const consoleOutageInPane = `
State:            Unhealthy            │State:            Waiting for cluster
Node:             cp-1                 │                  bootstrap
KatlOS:           0.0.0-dev            │Kubelet:          Not installed
Network:          enp1s0:              │Next action:      From your workstation:
                  10.200.149.2/24      │                  katlctl cluster
Boot health:      management network   │                  bootstrap --config
                  unavailable:         │                  <cluster.yaml>
                  systemd-networkd     │Control plane:    api.katl.test:6443
                  reports required link│API server:       Not started
                  enp7s0 not online    │Controller:       Not started
                  (carrier: no-carrier,│Scheduler:        Not started
                  address: off) (kernel│etcd:             Not started
                  carrier: down). Check│
                  the link and the     │
                  node's network       │
                  configuration, then  │
                  run 'katlctl node    │
                  status <node>' again │
`

func TestRequiredLinkConsoleMatches(t *testing.T) {
	const bootstrap = "Waiting for cluster bootstrap"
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
		{"outage diagnostic wrapped in its pane matches", consoleOutageInPane, "Unhealthy", true, true},
		{"outage diagnostic wrapped in its pane fails", consoleOutageInPane, "Unhealthy", false, false},
		{"recovery notice is not the outage diagnostic", consoleRecoveryNoticeOnly, bootstrap, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := requiredLinkConsoleMatches(tt.console, tt.state, "enp7s0", tt.diagnostic); got != tt.want {
				t.Fatalf("matches = %t, want %t", got, tt.want)
			}
		})
	}

	// Every readiness reason of the product names an outage of its link.
	for _, reason := range []string{
		managementnetwork.NotOnlineReason("enp7s0"),
		managementnetwork.NoCarrierReason("enp7s0"),
		managementnetwork.LacksAddressReason("enp7s0"),
	} {
		console := "State:            Waiting for cluster bootstrap\nBoot health:      " + reason + ".\n"
		if requiredLinkConsoleMatches(console, bootstrap, "enp7s0", false) {
			t.Fatalf("console with %q passed the no-outage predicate", reason)
		}
		if !requiredLinkConsoleMatches(console, bootstrap, "enp9s0", false) {
			t.Fatalf("console with %q failed the predicate for another link", reason)
		}
	}

	// An outage diagnostic about a different link must not count.
	if !requiredLinkConsoleMatches(consoleOutageWithRecovery, bootstrap, "enp9s0", false) {
		t.Fatal("outage of enp7s0 failed the predicate for enp9s0")
	}
}
