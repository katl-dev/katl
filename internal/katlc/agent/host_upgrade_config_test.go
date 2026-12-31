package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

func TestUpgradeConfigIsPreparedOffline(t *testing.T) {
	root := t.TempDir()
	writeConfigApplyBaseState(t, root)
	executor := &Executor{Root: root}
	payload := katlosimage.Payload{
		Index: katlosimage.Index{
			Version:          "2026.9.2",
			Architecture:     "x86_64",
			RuntimeInterface: "katl-runtime-1",
		},
		Runtime: katlosimage.Component{SHA256: strings.Repeat("c", 64)},
	}
	before, err := generation.ReadBootSelection(root)
	if err != nil {
		t.Fatal(err)
	}

	plan, files, domains, err := executor.planUpgradeConfig(context.Background(), "candidate", configApplyLiveYAML(), payload)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(domains, configapply.DomainHostConfiguration) {
		t.Fatalf("changed domains = %v", domains)
	}
	hostPaths := 0
	for _, action := range plan.actions {
		if action.Domain == configapply.DomainHostConfiguration {
			hostPaths = len(action.Paths)
		}
	}
	if hostPaths == 0 {
		t.Fatalf("plan actions = %#v, want host configuration paths for the upgrade preview", plan.actions)
	}
	found := false
	for _, file := range files {
		if file.Path == "/etc/sysctl.d/80-forwarding.conf" && strings.Contains(file.Content, "net.ipv4.ip_forward = 1") {
			found = true
		}
	}
	if !found {
		t.Fatal("candidate is missing the proposed host setting")
	}
	if _, err := os.Stat(filepath.Join(root, "etc/sysctl.d/80-forwarding.conf")); !os.IsNotExist(err) {
		t.Fatalf("preparation changed the live configuration: %v", err)
	}
	after, err := generation.ReadBootSelection(root)
	if err != nil || before != after {
		t.Fatalf("preparation changed boot selection: %+v, %v", after, err)
	}
}

func TestUpgradeConfigRejectsMembershipChanges(t *testing.T) {
	root := t.TempDir()
	writeConfigApplyBaseState(t, root)
	executor := &Executor{Root: root}
	document := strings.Replace(configApplyNoChangesYAML(), "systemRole: control-plane", "systemRole: worker", 1)
	_, _, _, err := executor.planUpgradeConfig(context.Background(), "candidate", document, katlosimage.Payload{
		Index: katlosimage.Index{
			Version:          "2026.9.2",
			Architecture:     "x86_64",
			RuntimeInterface: "katl-runtime-1",
		},
	})
	if err == nil {
		t.Fatal("combined upgrade accepted a role transition")
	}
}

func TestUpgradeConfigPreservesKubernetesIdentity(t *testing.T) {
	root := t.TempDir()
	writeConfigApplyBaseState(t, root)
	executor := &Executor{Root: root}
	document := strings.Replace(configApplyNoChangesYAML(), "hostname: node-a", "hostname: renamed-node", 1)
	_, _, _, err := executor.planUpgradeConfig(context.Background(), "candidate", document, katlosimage.Payload{
		Index: katlosimage.Index{
			Version:          "2026.9.2",
			Architecture:     "x86_64",
			RuntimeInterface: "katl-runtime-1",
		},
	})
	if err == nil || !strings.Contains(err.Error(), configapply.DomainNodeIdentity) {
		t.Fatalf("node identity change error = %v", err)
	}
}

func TestUpgradeConfigRejectsPrebootChanges(t *testing.T) {
	root := t.TempDir()
	writeConfigApplyBaseState(t, root)
	executor := &Executor{Root: root}
	document := strings.Replace(configApplyNoChangesYAML(), "    systemRole: control-plane", "    kernel:\n      commandLine:\n        - console=ttyS0\n    systemRole: control-plane", 1)
	_, _, _, err := executor.planUpgradeConfig(context.Background(), "candidate", document, katlosimage.Payload{
		Index: katlosimage.Index{
			Version:          "2026.9.2",
			Architecture:     "x86_64",
			RuntimeInterface: "katl-runtime-1",
		},
	})
	if err == nil || !strings.Contains(err.Error(), "upgrade without --apply-config first") {
		t.Fatalf("preboot change error = %v", err)
	}
	var refusal *upgradeConfigRefusal
	if !errors.As(err, &refusal) || !slices.Contains(refusal.domains, configapply.DomainKernelCommandLine) {
		t.Fatalf("refusal = %#v, want it to carry the planned domains for a dry run", refusal)
	}
	if !slices.Equal(refusal.refused, []string{configapply.DomainKernelCommandLine}) {
		t.Fatalf("refused = %v, want only the domain the upgrade cannot carry", refusal.refused)
	}
	planned := false
	for _, action := range refusal.actions {
		planned = planned || action.Domain == configapply.DomainKernelCommandLine
	}
	if !planned {
		t.Fatalf("refusal actions = %#v, want the kernel command line action", refusal.actions)
	}
}

// A target that already matches stays the carried one: an operator's mask must
// not be undone, and a listed time service needs no new layer.
func TestUpgradeKeepsCurrentUnitActivation(t *testing.T) {
	const timeSync = "systemd-timesyncd.service"
	for _, test := range []struct {
		name  string
		wants string
		host  manifest.HostConfiguration
	}{
		{name: "masked", host: manifest.HostConfiguration{MaskedUnits: []string{timeSync}}},
		{name: "listed", wants: timeSync, host: manifest.HostConfiguration{EnabledUnits: []string{timeSync}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			const previous, candidate = "/var/lib/katl/generations/gen0/confext", "/var/lib/katl/generations/gen1/confext"
			writeCarriedActivation(t, filepath.Join(root, previous), test.wants)
			plan := katlosimage.HostUpgradePlan{
				Spec:            generation.GenerationSpec{Confexts: []generation.GeneratedConfext{{Name: "katl-node", Path: candidate, SHA256: "carried"}}},
				PreservedAssets: []katlosimage.PreservedAsset{{Kind: "confext", SourcePath: previous, TargetPath: candidate, SHA256: "carried"}},
			}

			work, err := (&Executor{Root: root}).prepareUpgradeActivation(&plan, manifest.NodeConfig{HostConfiguration: test.host})

			if err != nil || work != "" {
				t.Fatalf("work = %q, error = %v, want the carried layer", work, err)
			}
			if plan.Spec.Confexts[0].SHA256 != "carried" || plan.PreservedAssets[0].SourcePath != previous {
				t.Fatalf("plan = %+v, want the carried layer", plan)
			}
		})
	}
}

// writeCarriedActivation writes the unit activation target of a host
// configuration layer as releases up to v2027.1.1 rendered it.
func writeCarriedActivation(t *testing.T, confextDir, wants string) {
	t.Helper()
	path := filepath.Join(confextDir, "etc/systemd/system/katl-configured-units.target")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, "[Unit]\nDescription=Configured Katl systemd units\nDefaultDependencies=no\nWants="+wants+"\nRequires=\nAfter=\n")
}
