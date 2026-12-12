package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

func planFixture(t *testing.T, validate *agentapi.ConfigValidationResult) (*fakeKatlcAgentClient, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(path, []byte(strings.Replace(configBundleSource(), "managementAuthentication: mtls", "managementAuthentication: trusted-network", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := &fakeKatlcAgentClient{
		nodeStatus:     &agentapi.NodeStatus{InventoryNodeName: "cp-1", EnrollmentId: "e", MachineId: "m", CurrentGenerationId: "generation-0"},
		validateResult: validate,
	}
	old := dialKatlcAgent
	t.Cleanup(func() { dialKatlcAgent = old })
	dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
		return katlcAgentConnection{Client: fake, Close: func() error { return nil }}, nil
	}
	t.Setenv("KATLCTL_CONFIG", filepath.Join(t.TempDir(), "context.yaml"))
	return fake, path
}

// A plan refused for mixing staged host changes with Kubernetes configuration
// must still list the changes, mark the conflict and name the way out. It
// rejects an implementation that returns the bare refusal before reporting,
// and one that prints diagnostic text, which can carry values.
func TestClusterApplyPlanRefusalListsConflictingChanges(t *testing.T) {
	fake, path := planFixture(t, &agentapi.ConfigValidationResult{
		Accepted: true, AcceptedApplyMode: "next-boot",
		ChangedDomains: []string{"host-configuration", "kubeadm-config"},
		DomainActions: []*agentapi.ConfigApplyDomainAction{
			{Domain: "host-configuration", Action: "native-host-configuration-boot-apply", Paths: []string{"/etc/sysctl.d/50-x.conf", "/etc/chrony/old.conf"},
				PathKinds:  map[string]string{"/etc/sysctl.d/50-x.conf": "added", "/etc/chrony/old.conf": "removed"},
				Diagnostic: "SECRET-VALUE-1234",
				Effects:    []*agentapi.ConfigApplyEffect{{Action: "restart", Target: "chronyd.service", Diagnostic: "SECRET-VALUE-1234"}}},
			{Domain: "kubeadm-config", Action: "kubeadm-operation-required"},
		},
	})
	for _, format := range []string{"text", "json"} {
		var out bytes.Buffer
		err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "cp-1", "--plan", "-o", format}, &out, io.Discard)
		if err == nil {
			t.Fatalf("%s: refused plan returned success", format)
		}
		for _, want := range []string{"host-configuration", "kubeadm-config", "--mode next-boot", "katlctl node reboot cp-1"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: refusal lacks %q: %v", format, want, err)
			}
		}
		if strings.Contains(out.String(), "SECRET-VALUE") || strings.Contains(err.Error(), "SECRET-VALUE") {
			t.Fatalf("%s: plan leaked diagnostic text", format)
		}
		if format == "text" {
			for _, want := range []string{"/etc/sysctl.d/50-x.conf", "/etc/chrony/old.conf", "added", "removed", "restart chronyd.service", "conflict"} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("text plan lacks %q:\n%s", want, out.String())
				}
			}
			continue
		}
		var report clusterApplyReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatalf("json plan: %v\n%s", err, out.String())
		}
		if report.Result != "refused" || len(report.NodePlans) != 1 || report.NodePlans[0].Refusal == "" {
			t.Fatalf("report %#v", report)
		}
		kinds := map[string]string{}
		conflicts := map[string]bool{}
		for _, change := range report.NodePlans[0].Changes {
			conflicts[change.Domain] = change.Conflict
			for _, p := range change.Paths {
				kinds[p.Path] = p.Kind
			}
		}
		if kinds["/etc/sysctl.d/50-x.conf"] != "added" || kinds["/etc/chrony/old.conf"] != "removed" || !conflicts["host-configuration"] || !conflicts["kubeadm-config"] {
			t.Fatalf("changes %#v", report.NodePlans[0].Changes)
		}
	}
	if fake.submitRequest != nil || fake.stageRequest != nil || fake.applyRequest != nil {
		t.Fatal("plan mutated node")
	}
}

// The same refusal outside --plan must stay an error that carries the detail,
// and must not mutate the node.
func TestClusterApplyRefusalNamesChanges(t *testing.T) {
	fake, path := planFixture(t, &agentapi.ConfigValidationResult{
		Accepted: true, AcceptedApplyMode: "next-boot",
		ChangedDomains: []string{"host-configuration", "kubeadm-config"},
		DomainActions: []*agentapi.ConfigApplyDomainAction{
			{Domain: "host-configuration", Action: "native-host-configuration-boot-apply"},
			{Domain: "kubeadm-config", Action: "kubeadm-operation-required"},
		},
	})
	err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "cp-1"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "kubeadm-config") || !strings.Contains(err.Error(), "host-configuration") {
		t.Fatalf("refusal does not name changes: %v", err)
	}
	if fake.submitRequest != nil || fake.stageRequest != nil || fake.applyRequest != nil {
		t.Fatal("refused apply mutated node")
	}
}

// A node without changes says so; it rejects a renderer that prints an empty
// section.
func TestClusterApplyPlanNoChangesSaysSo(t *testing.T) {
	_, path := planFixture(t, &agentapi.ConfigValidationResult{Accepted: true, NoChanges: true})
	var out bytes.Buffer
	if err := run(context.Background(), []string{"cluster", "apply", "--config", path, "--node", "cp-1", "--plan"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cp-1: no changes") {
		t.Fatalf("output:\n%s", out.String())
	}
}

// node apply --plan renders through the same renderer.
func TestNodeApplyPlanListsChanges(t *testing.T) {
	changes := configPlanChanges([]*agentapi.ConfigApplyDomainAction{
		{Domain: "system-extensions", Action: "stage-next-boot"},
		{Domain: "host-configuration", Paths: []string{"/etc/a"}, PathKinds: map[string]string{"/etc/a": "changed"}},
	}, "next-boot")
	var out bytes.Buffer
	if err := writeConfigPlanChanges(&out, changes); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"extensions:", "host configuration:", "changed  /etc/a", "system-extensions (next-boot)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("lacks %q:\n%s", want, got)
		}
	}
}

// node upgrade --plan lists the combined configuration's paths through the
// shared renderer and never prints diagnostic text. It rejects a preview that
// shows domain names only.
func TestHostUpgradePlanListsConfigurationChanges(t *testing.T) {
	var out bytes.Buffer
	err := writeHostUpgradeReport(&out, "text", hostUpgradeReport{
		Result: "planned", Node: "cp-1", Version: "1", Flavour: "standard",
		Plan: &agentapi.HostUpgradePreview{
			Version: "1", ChangedDomains: []string{"host-configuration"},
			DomainActions: []*agentapi.ConfigApplyDomainAction{{
				Domain: "host-configuration", Paths: []string{"/etc/new.conf"},
				PathKinds: map[string]string{"/etc/new.conf": "added"}, Diagnostic: "SECRET-VALUE",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/etc/new.conf", "added", "host configuration:"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "SECRET-VALUE") {
		t.Fatal("plan leaked diagnostic text")
	}
}

// The wipe plan says what it destroys and keeps, not only which nodes.
func TestWipePlanTextListsWipedAndPreservedState(t *testing.T) {
	var out bytes.Buffer
	if err := printWipeText(&out, wipeClusterReport{Plan: true, WipedState: []string{"boot artifacts"}, PreservedState: []string{"data volumes"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Wipes: boot artifacts") || !strings.Contains(out.String(), "Preserves: data volumes") {
		t.Fatalf("output:\n%s", out.String())
	}
}
