package main

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

func TestHostUpgradeCombinedPlan(t *testing.T) {
	fake := readyHostUpgradeClient()
	fake.nodeStatus.InventoryNodeName = "cp-1"
	fake.nodeStatus.SupportedOperationKinds = append(fake.nodeStatus.SupportedOperationKinds, "host-upgrade-handoff")
	installKatlcDial(t, func(string) {}, fake)

	err := run(context.Background(), []string{
		"node", "upgrade", "cp-1", "--version", "2026.7.0-dev.13",
		"--config", writeClusterConfig(t), "--apply-config", "--plan",
	}, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.submitRequests) != 1 {
		t.Fatalf("requests = %d, want one complete combined preflight", len(fake.submitRequests))
	}
	if fake.submitRequests[0].OperationKind != "host-upgrade-handoff" {
		t.Fatalf("operation kind = %q, want target-owned handoff", fake.submitRequests[0].OperationKind)
	}
	for _, request := range fake.submitRequests {
		if !request.DryRun {
			t.Fatal("plan submitted a mutation")
		}
	}
	if fake.submitRequests[0].HostUpgrade.ResolveTargetOnly {
		t.Fatal("combined plan omitted configuration validation")
	}
	change, err := configapply.DecodeNodeConfigurationChange(strings.NewReader(fake.submitRequest.HostUpgrade.ConfigYaml), configapply.TrustedBundleRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := strconv.ParseUint(change.DesiredVersion, 10, 64); err != nil {
		t.Fatalf("configuration revision is not numeric: %q", change.DesiredVersion)
	}
	if change.ApplyMode != generation.ApplyModeNextBoot {
		t.Fatalf("combined configuration mode = %s", change.ApplyMode)
	}
	if len(fake.rebootRequests) != 0 {
		t.Fatal("plan rebooted the node")
	}
}

// A node that refuses the configuration still answers a plan, and the plan
// shows what would change, which changes cannot ride an OS upgrade, and the
// commands that apply the two separately. The refusal must not start an upgrade.
func TestHostUpgradePlanShowsRefusedConfiguration(t *testing.T) {
	for _, plan := range []bool{true, false} {
		t.Run(map[bool]string{true: "plan", false: "upgrade"}[plan], func(t *testing.T) {
			fake := readyHostUpgradeClient()
			fake.nodeStatus.InventoryNodeName = "cp-1"
			fake.nodeStatus.SupportedOperationKinds = append(fake.nodeStatus.SupportedOperationKinds, "host-upgrade-handoff")
			fake.upgradePreview = &agentapi.HostUpgradePreview{
				Version: "2026.7.0-dev.13", Refusal: "--apply-config cannot combine kubeadm-config with an OS upgrade",
				ChangedDomains: []string{"host-configuration", "kubeadm-config", "kernel-command-line"},
				// The node names what it refused. The kernel command line is a
				// change the client would not carry, yet the node did not refuse
				// it, so the client must not mark it.
				RefusedDomains: []string{"kubeadm-config"},
				DomainActions: []*agentapi.ConfigApplyDomainAction{
					{Domain: "host-configuration", Paths: []string{"/etc/new.conf"}, PathKinds: map[string]string{"/etc/new.conf": "added"}},
					{Domain: "kubeadm-config", Paths: []string{"/etc/kubeadm.yaml"}, PathKinds: map[string]string{"/etc/kubeadm.yaml": "changed"}},
					{Domain: "kernel-command-line", Paths: []string{"/etc/cmdline"}, PathKinds: map[string]string{"/etc/cmdline": "changed"}},
				},
			}
			installKatlcDial(t, func(string) {}, fake)
			config := writeClusterConfig(t)
			args := []string{"node", "upgrade", "cp-1", "--version", "2026.7.0-dev.13", "--config", config, "--apply-config", "--endpoint", "10.0.0.7", "--flavour", "lts", "--timeout", "5m"}
			if plan {
				args = append(args, "--plan")
			}

			var stdout, stderr bytes.Buffer
			err := run(context.Background(), args, &stdout, &stderr)

			if err == nil {
				t.Fatal("a refused configuration succeeded")
			}
			upgradeCmd := "katlctl node upgrade cp-1 --config " + config + " --endpoint 10.0.0.7 --flavour lts --timeout 5m0s"
			upgradeCmd += " --version 2026.7.0-dev.13"
			for _, want := range []string{"kubeadm-config", upgradeCmd, "katlctl cluster apply --node cp-1 --config " + config + " --endpoint 10.0.0.7"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error lacks %q: %v", want, err)
				}
			}
			for _, unwanted := range []string{"--plan", "--apply-config"} {
				if strings.Contains(err.Error(), unwanted) {
					t.Fatalf("next command keeps %s: %v", unwanted, err)
				}
			}
			if strings.Contains(err.Error(), "host-configuration") || strings.Contains(err.Error(), "kernel-command-line") {
				t.Fatalf("error names a change the upgrade carries: %v", err)
			}
			shown := stdout.String()
			if !plan {
				shown = stderr.String()
			}
			for _, want := range []string{"cannot upgrade", "/etc/new.conf", "/etc/kubeadm.yaml"} {
				if !strings.Contains(shown, want) {
					t.Fatalf("plan lacks %q:\n%s", want, shown)
				}
			}
			for _, line := range strings.Split(shown, "\n") {
				if conflict := strings.Contains(line, "[conflict"); conflict != strings.Contains(line, "kubeadm-config (") {
					t.Fatalf("conflict marker on the wrong change: %q\n%s", line, shown)
				}
			}
			if !fake.submitRequests[0].HostUpgrade.ReportRefusal {
				t.Fatal("the request did not ask for the refusal as a plan")
			}
			for _, request := range fake.submitRequests {
				if !request.DryRun {
					t.Fatal("a refused configuration submitted a mutation")
				}
			}
			if len(fake.rebootRequests) != 0 {
				t.Fatal("a refused configuration rebooted the node")
			}
		})
	}
}
