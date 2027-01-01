package configapply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/apiproxy"
	"github.com/katl-dev/katl/internal/extensionimage/extensionimagetest"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/apivip"
	"github.com/katl-dev/katl/internal/installer/confext"
	"github.com/katl-dev/katl/internal/installer/controlplaneendpoint"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

func TestExtensionPolicySourceChange(t *testing.T) {
	base := trustedBundleRequest(t, t.TempDir(), TrustedBundleRequest{})
	installed := extensionprovenance.Policy{
		Sources: []extensionprovenance.Source{{Repository: "registry.example/driver", GitHub: "team/driver"}},
	}
	base.CurrentManifest.Node.SystemExtensionPolicy = installed
	for _, test := range []struct {
		name string
		// desired is nil when the configuration drops the policy.
		desired            *extensionprovenance.Policy
		extensionAdmission bool
		changed            bool
	}{
		{"unchanged", &extensionprovenance.Policy{Provenance: extensionprovenance.Report, Sources: []extensionprovenance.Source{{Repository: "registry.example/driver", GitHub: "team/driver"}}}, true, false},
		{"source changed", &extensionprovenance.Policy{Provenance: extensionprovenance.Report, Sources: []extensionprovenance.Source{{Repository: "registry.example/driver", GitHub: "another-team/driver"}}}, true, true},
		{"dropped", nil, true, true},
		{"dropped by a client that predates the kind", nil, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			desired := base.CurrentManifest
			desired.Node.SystemExtensionPolicy = extensionprovenance.Policy{}
			if test.desired != nil {
				desired.Node.SystemExtensionPolicy = *test.desired
			}
			doc, err := RenderNodeConfigurationChange(RenderNodeRequest{
				NodeName: base.NodeName, SourceID: base.SourceID, DesiredVersion: base.DesiredVersion,
				Manifest: desired, ExtensionAdmission: test.extensionAdmission,
			})
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := PrepareNodeConfigurationChange(context.Background(), string(doc), base, nil)
			if err != nil {
				t.Fatal(err)
			}

			plan, err := PlanTrustedBundle(prepared.Request)
			if test.changed {
				if err != nil || plan.Plan.Decision.AcceptedMode != generation.ApplyModeLive {
					t.Fatalf("changed policy should apply live: %#v, %v", plan.Plan.Decision, err)
				}
			} else if !errors.Is(err, ErrNoChanges) {
				t.Fatalf("unchanged policy should be a no-op: %v", err)
			}
			if !test.changed {
				return
			}

			got := plan.Manifest.Node.SystemExtensionPolicy
			if test.desired == nil {
				if got.Provenance == extensionprovenance.Required || len(got.Sources) != 0 {
					t.Fatalf("dropped policy = %#v, want the default report policy with no sources", got)
				}
				return
			}
			if !slices.Equal(got.Sources, test.desired.Sources) {
				t.Fatalf("policy sources = %#v, want %#v", got.Sources, test.desired.Sources)
			}
		})
	}
}

func TestPlanTrustedBundleAppliesNetworkdLive(t *testing.T) {
	root := t.TempDir()
	result, err := PlanTrustedBundle(trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeLive,
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: networkHostConfiguration("20-uplink.network", "[Match]\nName=ens3\n[Network]\nDHCP=yes\n"),
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if result.Plan.Decision.AcceptedMode != generation.ApplyModeLive || len(result.Plan.Decision.Warnings) == 0 {
		t.Fatalf("decision = %#v, want live with a warning", result.Plan.Decision)
	}
}

func TestPlanTrustedBundleAppliesAPIProxyBackendChangesOnline(t *testing.T) {
	root := t.TempDir()
	current := testAPIProxyConfig([]apiproxy.Backend{{Name: "cp-1", Address: "192.0.2.11:6443", Local: true}})
	desired := testAPIProxyConfig([]apiproxy.Backend{
		{Name: "cp-1", Address: "192.0.2.11:6443", Local: true},
		{Name: "cp-2", Address: "192.0.2.12:6443"},
	})
	request := trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode: generation.ApplyModeAuto,
		NodeOverrides: map[string]NodeOverlay{
			"cp-1": {APIProxy: &desired},
		},
	})
	writeCurrentAPIProxy(t, root, request.CurrentRecord, current)
	result, err := PlanTrustedBundle(request)
	if err != nil {
		t.Fatalf("PlanTrustedBundle() error = %v", err)
	}
	if result.Plan.Decision.AcceptedMode != generation.ApplyModeLive || !containsDomain(result.Plan.Decision.ChangedDomains, DomainAPIProxy) {
		t.Fatalf("API proxy decision = %#v", result.Plan.Decision)
	}
	if !nativeEtcFileContains(result.Files, apiproxy.ConfigPath, `"name": "cp-2"`) {
		t.Fatalf("rendered files do not contain the added backend: %#v", result.Files)
	}
}

func TestPlanTrustedBundlePreservesAPIProxyAcrossOtherChanges(t *testing.T) {
	root := t.TempDir()
	current := testAPIProxyConfig([]apiproxy.Backend{{Name: "cp-1", Address: "192.0.2.11:6443", Local: true}})
	kernel := manifest.KernelConfig{CommandLine: []string{"iommu=pt"}}
	request := trustedBundleRequest(t, root, TrustedBundleRequest{
		NodeOverrides: map[string]NodeOverlay{"cp-1": {Kernel: &kernel}},
	})
	writeCurrentAPIProxy(t, root, request.CurrentRecord, current)
	result, err := PlanTrustedBundle(request)
	if err != nil {
		t.Fatalf("PlanTrustedBundle() error = %v", err)
	}
	want, err := apiproxy.Render(current)
	if err != nil {
		t.Fatal(err)
	}
	if !nativeEtcFileContains(result.Files, apiproxy.ConfigPath, strings.TrimSpace(want)) || containsDomain(result.Plan.Decision.ChangedDomains, DomainAPIProxy) {
		t.Fatalf("API proxy preservation = domains %#v files %#v", result.Plan.Decision.ChangedDomains, result.Files)
	}
}

func TestApplyTrustedBundleStagesKernelCommandLineReplacementForNextBoot(t *testing.T) {
	root := t.TempDir()
	current := baseManifest()
	current.Node.Kernel.CommandLine = []string{"intel_iommu=on"}
	record := currentRecord()
	record.KernelCommandLine = append(record.KernelCommandLine, "console=ttyS0,115200n8", "intel_iommu=on")
	record.ConfiguredKernelCommandLine = []string{"intel_iommu=on"}
	desired := manifest.KernelConfig{CommandLine: []string{"amd_iommu=on", "iommu=pt"}}

	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:       generation.ApplyModeAuto,
		CurrentManifest: current,
		CurrentRecord:   record,
		NodeOverrides: map[string]NodeOverlay{
			"cp-1": {Kernel: &desired},
		},
	}))
	if err != nil {
		t.Fatalf("ApplyTrustedBundle() error = %v", err)
	}
	if result.Plan.Decision.AcceptedMode != generation.ApplyModeNextBoot || !containsDomain(result.Plan.Decision.ChangedDomains, DomainKernelCommandLine) {
		t.Fatalf("kernel command-line decision = %#v", result.Plan.Decision)
	}
	for _, option := range []string{"console=ttyS0,115200n8", "amd_iommu=on", "iommu=pt"} {
		if !slices.Contains(result.Plan.GenerationRecord.KernelCommandLine, option) {
			t.Fatalf("candidate command line %q does not contain %q", result.Plan.GenerationRecord.KernelCommandLine, option)
		}
	}
	if slices.Contains(result.Plan.GenerationRecord.KernelCommandLine, "intel_iommu=on") {
		t.Fatalf("candidate command line still contains replaced option: %q", result.Plan.GenerationRecord.KernelCommandLine)
	}
	if !slices.Equal(result.Manifest.Node.Kernel.CommandLine, desired.CommandLine) {
		t.Fatalf("desired manifest kernel command line = %q", result.Manifest.Node.Kernel.CommandLine)
	}
	if !slices.Equal(result.Plan.GenerationRecord.ConfiguredKernelCommandLine, desired.CommandLine) {
		t.Fatalf("candidate configured kernel command line = %q", result.Plan.GenerationRecord.ConfiguredKernelCommandLine)
	}
	kubernetes, err := os.ReadFile(filepath.Join(root, strings.TrimPrefix(record.Sysexts[0].Path, "/")))
	if err != nil {
		t.Fatal(err)
	}
	assertLayer(t, root, result.Plan.GenerationRecord.GenerationID, fmt.Sprintf("%x", sha256.Sum256(kubernetes)))
}

func TestApplyTrustedBundleCanClearConfiguredKernelCommandLine(t *testing.T) {
	root := t.TempDir()
	current := baseManifest()
	current.Node.Kernel.CommandLine = []string{"intel_iommu=on"}
	record := currentRecord()
	record.KernelCommandLine = append(record.KernelCommandLine, "console=ttyS0,115200n8", "intel_iommu=on")
	record.ConfiguredKernelCommandLine = []string{"intel_iommu=on"}
	desired := manifest.KernelConfig{CommandLine: []string{}}

	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:       generation.ApplyModeAuto,
		CurrentManifest: current,
		CurrentRecord:   record,
		NodeOverrides: map[string]NodeOverlay{
			"cp-1": {Kernel: &desired},
		},
	}))
	if err != nil {
		t.Fatalf("ApplyTrustedBundle() error = %v", err)
	}
	if slices.Contains(result.Plan.GenerationRecord.KernelCommandLine, "intel_iommu=on") {
		t.Fatalf("candidate command line still contains cleared option: %q", result.Plan.GenerationRecord.KernelCommandLine)
	}
	if !slices.Contains(result.Plan.GenerationRecord.KernelCommandLine, "console=ttyS0,115200n8") {
		t.Fatalf("candidate command line lost inherited console option: %q", result.Plan.GenerationRecord.KernelCommandLine)
	}
	if len(result.Plan.GenerationRecord.ConfiguredKernelCommandLine) != 0 {
		t.Fatalf("candidate configured kernel command line = %q, want empty", result.Plan.GenerationRecord.ConfiguredKernelCommandLine)
	}
}

func TestControlPlaneEndpointApplyClassification(t *testing.T) {
	tests := []struct {
		name        string
		initialized bool
		current     *controlplaneendpoint.Config
		desired     *controlplaneendpoint.Config
		wantDomain  string
		wantMode    string
		wantError   string
	}{
		{
			name:        "initialized host is immutable",
			initialized: true,
			current:     managedEndpoint("192.0.2.1"),
			desired: func() *controlplaneendpoint.Config {
				endpoint := managedEndpoint("192.0.2.1")
				endpoint.Host = "192.0.2.11"
				endpoint.Advertisement.VIP = "192.0.2.11"
				return endpoint
			}(),
			wantDomain: DomainControlPlaneEndpointIdentity,
			wantError:  "control-plane-endpoint-migration",
		},
		{
			name:        "initialized ownership is immutable",
			initialized: true,
			current:     managedEndpoint("192.0.2.1"),
			desired:     nil,
			wantDomain:  DomainControlPlaneEndpointIdentity,
			wantError:   "control-plane-endpoint-migration",
		},
		{
			name:    "pre-bootstrap identity stages for next boot",
			current: managedEndpoint("192.0.2.1"),
			desired: func() *controlplaneendpoint.Config {
				endpoint := managedEndpoint("192.0.2.1")
				endpoint.Host = "192.0.2.11"
				endpoint.Advertisement.VIP = "192.0.2.11"
				return endpoint
			}(),
			wantDomain: DomainControlPlaneEndpointBootstrap,
			wantMode:   generation.ApplyModeNextBoot,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current := baseManifest()
			current.Node.ControlPlaneEndpoint = tt.current
			request := trustedBundleRequest(t, t.TempDir(), TrustedBundleRequest{
				ApplyMode:             generation.ApplyModeAuto,
				CurrentManifest:       current,
				KubernetesInitialized: tt.initialized,
				NodeOverrides: map[string]NodeOverlay{
					"cp-1": {ControlPlaneEndpointSet: true, ControlPlaneEndpoint: tt.desired},
				},
			})
			_, changes, _, _, err := mergeRuntimeConfig(request)
			if err != nil {
				t.Fatalf("mergeRuntimeConfig() error = %v", err)
			}
			if len(changes) != 1 || changes[0].Domain != tt.wantDomain {
				t.Fatalf("changes = %#v, want %q", changes, tt.wantDomain)
			}
			decision, err := Plan(request.ApplyMode, changes)
			if tt.wantError != "" {
				if err == nil || len(decision.Diagnostics) != 1 || !strings.Contains(decision.Diagnostics[0].RequiredOperation, tt.wantError) {
					t.Fatalf("Plan() error = %v, decision = %#v", err, decision)
				}
				return
			}
			if err != nil || decision.AcceptedMode != tt.wantMode {
				t.Fatalf("Plan() error = %v, decision = %#v, want mode %q", err, decision, tt.wantMode)
			}
		})
	}
}

func TestKubernetesAddressApply(t *testing.T) {
	const installedAddress = "10.254.1.1"
	for _, tc := range []struct {
		name, current, desired string
		rejected               bool
	}{
		{name: "add current address", desired: installedAddress},
		{name: "add different address", desired: "10.254.1.2", rejected: true},
		{name: "leave address unset"},
		{name: "remove current address", current: installedAddress},
		{name: "normalize mapped address", current: "::ffff:10.254.1.1", desired: installedAddress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := baseManifest()
			current.Node.Bootstrap = &manifest.BootstrapIntent{NodeAddress: installedAddress + ":9443"}
			current.Node.Kubernetes.Address = tc.current
			desired := current.Node.Kubernetes
			desired.Address = tc.desired
			request := trustedBundleRequest(t, t.TempDir(), TrustedBundleRequest{
				ApplyMode:         generation.ApplyModeAuto,
				CurrentManifest:   current,
				KubeletRegistered: true,
				NodeOverrides:     map[string]NodeOverlay{"cp-1": {Kubernetes: &desired}},
			})

			result, err := PlanTrustedBundle(request)
			if !tc.rejected {
				if !errors.Is(err, ErrNoChanges) {
					t.Fatalf("PlanTrustedBundle() error = %v, want ErrNoChanges", err)
				}
				return
			}
			diagnostics := result.Plan.Decision.Diagnostics
			if err == nil || len(diagnostics) != 1 ||
				diagnostics[0].Domain != DomainKubeletNodeIdentity ||
				diagnostics[0].RequiredOperation != "wipe, reinstall, and node join" {
				t.Fatalf("PlanTrustedBundle() error = %v, diagnostics = %#v, want kubelet identity rejection with wipe guidance", err, diagnostics)
			}
		})
	}
}

func TestPlanTrustedBundleRefreshesStaleRenderedEndpoint(t *testing.T) {
	root := t.TempDir()
	current := baseManifest()
	current.Node.ControlPlaneEndpoint = managedEndpoint("192.0.2.1")
	currentRecord := currentRecord()
	selectEndpointAdvertiser(t, root, &currentRecord)
	writeCurrentEndpointRendering(t, root, currentRecord, current)

	configPath := currentConfextFilePath(t, root, currentRecord, apivip.ConfigPath)
	if err := os.WriteFile(configPath, []byte("stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	request := trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:       generation.ApplyModeAuto,
		CurrentManifest: current,
		CurrentRecord:   currentRecord,
		NodeOverrides: map[string]NodeOverlay{
			"cp-1": {ControlPlaneEndpointSet: true, ControlPlaneEndpoint: managedEndpoint("192.0.2.1")},
		},
	})
	result, err := PlanTrustedBundle(request)
	if err != nil {
		t.Fatalf("PlanTrustedBundle() error = %v", err)
	}
	if result.Plan.Decision.AcceptedMode != generation.ApplyModeLive ||
		!containsDomain(result.Plan.Decision.ChangedDomains, DomainControlPlaneEndpointVIP) {
		t.Fatalf("decision = %#v, want live rendered endpoint refresh", result.Plan.Decision)
	}
	if !nativeEtcFileContains(result.Files, apivip.ConfigPath, "kind: APIEndpointVIP") {
		t.Fatalf("candidate API VIP config did not replace stale rendering")
	}
}

func TestPlanTrustedBundleKeepsMatchingRenderedEndpointAsNoop(t *testing.T) {
	root := t.TempDir()
	current := baseManifest()
	current.Node.ControlPlaneEndpoint = managedEndpoint("192.0.2.1")
	currentRecord := currentRecord()
	selectEndpointAdvertiser(t, root, &currentRecord)
	writeCurrentEndpointRendering(t, root, currentRecord, current)

	_, err := PlanTrustedBundle(trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:       generation.ApplyModeAuto,
		CurrentManifest: current,
		CurrentRecord:   currentRecord,
		NodeOverrides: map[string]NodeOverlay{
			"cp-1": {ControlPlaneEndpointSet: true, ControlPlaneEndpoint: managedEndpoint("192.0.2.1")},
		},
	}))
	if !errors.Is(err, ErrNoChanges) {
		t.Fatalf("PlanTrustedBundle() error = %v, want unchanged desired and rendered state", err)
	}
}

func TestApplyTrustedBundleRemovesEndpointAdvertiserBeforeBootstrap(t *testing.T) {
	root := t.TempDir()
	current := baseManifest()
	current.Node.ControlPlaneEndpoint = managedEndpoint("192.0.2.1")
	currentRecord := currentRecord()
	selectEndpointAdvertiser(t, root, &currentRecord)
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:       generation.ApplyModeAuto,
		CurrentManifest: current,
		CurrentRecord:   currentRecord,
		NodeOverrides: map[string]NodeOverlay{
			"cp-1": {ControlPlaneEndpointSet: true},
		},
	}))
	if err != nil {
		t.Fatalf("ApplyTrustedBundle() error = %v", err)
	}
	if result.Plan.Decision.AcceptedMode != generation.ApplyModeNextBoot || !containsDomain(result.Plan.Decision.ChangedDomains, DomainControlPlaneEndpointBootstrap) {
		t.Fatalf("decision = %#v", result.Plan.Decision)
	}
	for _, ref := range result.Plan.GenerationRecord.Sysexts {
		if ref.Name == "endpoint-advertiser" {
			t.Fatalf("candidate retained disabled endpoint advertiser: %#v", ref)
		}
	}
	if _, err := os.Stat(filepath.Join(result.Tree.ConfextDir, "etc/katl/apps/api-vip/ownership-enabled")); !os.IsNotExist(err) {
		t.Fatalf("disabled endpoint ownership marker = %v, want absent", err)
	}
}

func TestApplyTrustedBundleStagesEndpointAdvertiserBeforeBootstrap(t *testing.T) {
	root := t.TempDir()
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:                generation.ApplyModeAuto,
		EndpointAdvertiserSysext: testEndpointAdvertiserArtifact(t, root),
		NodeOverrides: map[string]NodeOverlay{
			"cp-1": {ControlPlaneEndpointSet: true, ControlPlaneEndpoint: managedEndpoint("192.0.2.1")},
		},
	}))
	if err != nil {
		t.Fatalf("ApplyTrustedBundle() error = %v", err)
	}
	if result.Plan.Decision.AcceptedMode != generation.ApplyModeNextBoot || !containsDomain(result.Plan.Decision.ChangedDomains, DomainControlPlaneEndpointBootstrap) {
		t.Fatalf("decision = %#v", result.Plan.Decision)
	}
	var endpoint *generation.ExtensionRef
	for i := range result.Plan.GenerationRecord.Sysexts {
		if result.Plan.GenerationRecord.Sysexts[i].Name == "endpoint-advertiser" {
			endpoint = &result.Plan.GenerationRecord.Sysexts[i]
		}
	}
	if endpoint == nil {
		t.Fatalf("candidate sysexts = %#v, want endpoint advertiser", result.Plan.GenerationRecord.Sysexts)
	}
	if _, err := os.Stat(filepath.Join(root, strings.TrimPrefix(endpoint.Path, "/"))); err != nil {
		t.Fatalf("candidate endpoint advertiser sysext: %v", err)
	}
	advertiser, err := os.ReadFile(filepath.Join(root, strings.TrimPrefix(endpoint.Path, "/")))
	if err != nil {
		t.Fatal(err)
	}
	assertLayer(t, root, result.Plan.GenerationRecord.GenerationID, fmt.Sprintf("%x", sha256.Sum256(advertiser)))
}

func TestApplyTrustedBundleExplainsMissingPreBootstrapEndpointArtifact(t *testing.T) {
	root := t.TempDir()
	_, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode: generation.ApplyModeAuto,
		NodeOverrides: map[string]NodeOverlay{
			"cp-1": {ControlPlaneEndpointSet: true, ControlPlaneEndpoint: managedEndpoint("192.0.2.1")},
		},
	}))
	if err == nil || !strings.Contains(err.Error(), "artifact retained during installation") {
		t.Fatalf("ApplyTrustedBundle() error = %v, want retained artifact recovery guidance", err)
	}
}

func TestApplyTrustedBundleRendersAndExecutesLiveSysctl(t *testing.T) {
	root := t.TempDir()
	writeKernelParameter(t, root, "net.ipv4.ip_forward", "0")
	activator := &fakeActivator{}
	runner := &fakeCommandRunner{}
	current := baseManifest()
	current.Node.HostConfiguration = hostSysctlConfiguration("0")
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:       generation.ApplyModeLive,
		GenerationID:    "2026.06.05-002",
		CurrentManifest: current,
		ClusterDefaults: NodeOverlay{
			HostConfiguration: hostConfigurationPointer(hostSysctlConfiguration("1")),
		},
		Executor: &Executor{Runner: runner, Activator: activator, Now: fixedNow},
	}))
	if err != nil {
		t.Fatalf("ApplyTrustedBundle() error = %v", err)
	}
	if result.Plan.Decision.AcceptedMode != generation.ApplyModeLive || result.Status.Phase != generation.ConfigApplyPhaseActive {
		t.Fatalf("plan/status = %#v %#v", result.Plan.Decision, result.Status)
	}
	if len(result.Status.DomainActions) != 1 ||
		!slices.Equal(result.Status.DomainActions[0].Sets, []string{"forwarding"}) ||
		!slices.Equal(result.Status.DomainActions[0].Paths, []string{"/etc/sysctl.d/80-forwarding.conf"}) {
		t.Fatalf("host configuration status detail = %#v", result.Status.DomainActions)
	}
	if activator.activated != "2026.06.05-002" {
		t.Fatalf("activated generation = %q", activator.activated)
	}
	sysctlPath := filepath.Join(result.Tree.ConfextDir, "etc/sysctl.d/80-forwarding.conf")
	data, err := os.ReadFile(sysctlPath)
	if err != nil {
		t.Fatalf("read sysctl file: %v", err)
	}
	if !strings.Contains(string(data), "net.ipv4.ip_forward = 1") {
		t.Fatalf("sysctl content = %q", data)
	}
	if got, want := strings.Join(runner.commandNames(), ","), "sysctl-snapshot-net.ipv4.ip_forward,systemd-confext-refresh,sysctl-apply-net.ipv4.ip_forward,sysctl-verify-net.ipv4.ip_forward"; got != want {
		t.Fatalf("commands = %q, want %q", got, want)
	}
	persisted, err := generation.ReadConfigApplyStatus(result.StatusPath)
	if err != nil {
		t.Fatalf("ReadConfigApplyStatus() error = %v", err)
	}
	if persisted.RequestedApplyMode != generation.ApplyModeLive || persisted.AcceptedApplyMode != generation.ApplyModeLive || persisted.Phase != generation.ConfigApplyPhaseActive {
		t.Fatalf("persisted status = %#v", persisted)
	}
	if result.Audit.SourceID != "operator" || result.Audit.DesiredVersion != "2" || result.Audit.Decision != DecisionAccepted {
		t.Fatalf("audit = %#v", result.Audit)
	}
}

func TestApplyTrustedBundleDefaultsAutoToLiveForSysctl(t *testing.T) {
	root := t.TempDir()
	writeKernelParameter(t, root, "net.ipv4.ip_forward", "0")
	runner := &fakeCommandRunner{}
	current := baseManifest()
	current.Node.HostConfiguration = hostSysctlConfiguration("0")
	request := trustedBundleRequest(t, root, TrustedBundleRequest{
		GenerationID:    "2026.06.05-002",
		CurrentManifest: current,
		ClusterDefaults: NodeOverlay{
			HostConfiguration: hostConfigurationPointer(hostSysctlConfiguration("1")),
		},
		Executor: &Executor{Runner: runner, Activator: &fakeActivator{}, Now: fixedNow},
	})
	request.ApplyMode = ""
	result, err := ApplyTrustedBundle(context.Background(), request)
	if err != nil {
		t.Fatalf("ApplyTrustedBundle() error = %v", err)
	}
	if result.Plan.Decision.RequestedMode != generation.ApplyModeAuto || result.Plan.Decision.AcceptedMode != generation.ApplyModeLive {
		t.Fatalf("decision = %#v", result.Plan.Decision)
	}
	if got, want := strings.Join(runner.commandNames(), ","), "sysctl-snapshot-net.ipv4.ip_forward,systemd-confext-refresh,sysctl-apply-net.ipv4.ip_forward,sysctl-verify-net.ipv4.ip_forward"; got != want {
		t.Fatalf("commands = %q, want %q", got, want)
	}
	persisted, err := generation.ReadConfigApplyStatus(result.StatusPath)
	if err != nil {
		t.Fatalf("ReadConfigApplyStatus() error = %v", err)
	}
	if persisted.RequestedApplyMode != generation.ApplyModeAuto || persisted.AcceptedApplyMode != generation.ApplyModeLive {
		t.Fatalf("persisted status = %#v", persisted)
	}
}

func TestApplyTrustedBundleStagesStrictNextBootSysctl(t *testing.T) {
	root := t.TempDir()
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeNextBoot,
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: hostConfigurationPointer(hostSysctlConfiguration("1")),
		},
	}))
	if err != nil {
		t.Fatalf("ApplyTrustedBundle() error = %v", err)
	}
	if result.Plan.Decision.AcceptedMode != generation.ApplyModeNextBoot || result.Status.Phase != generation.ConfigApplyPhaseNextBoot {
		t.Fatalf("plan/status = %#v %#v", result.Plan.Decision, result.Status)
	}
	if len(result.Status.DomainActions) != 1 ||
		result.Status.DomainActions[0].Action != "native-host-configuration-boot-apply" ||
		result.Status.DomainActions[0].Status != generation.ConfigApplyActionPlanned ||
		len(result.Status.DomainActions[0].Effects) != 1 {
		t.Fatalf("domain actions = %#v", result.Status.DomainActions)
	}
	if _, err := os.Stat(filepath.Join(result.Tree.ConfextDir, "etc/sysctl.d/80-forwarding.conf")); err != nil {
		t.Fatalf("stat sysctl file: %v", err)
	}
}

func TestApplyTrustedBundleDefaultsAutoToNextBootForBootOnlyFiles(t *testing.T) {
	root := t.TempDir()
	host := testHostConfiguration("modules", "/etc/modprobe.d/80-storage.conf", "options loop max_loop=64\n")
	request := trustedBundleRequest(t, root, TrustedBundleRequest{
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: &host,
		},
	})
	request.ApplyMode = ""
	result, err := ApplyTrustedBundle(context.Background(), request)
	if err != nil {
		t.Fatalf("ApplyTrustedBundle() error = %v", err)
	}
	if result.Plan.Decision.RequestedMode != generation.ApplyModeAuto || result.Plan.Decision.AcceptedMode != generation.ApplyModeNextBoot {
		t.Fatalf("decision = %#v", result.Plan.Decision)
	}
	release, err := os.ReadFile(filepath.Join(result.Tree.ConfextDir, "etc/extension-release.d/extension-release.katl-node"))
	if err != nil {
		t.Fatalf("read confext release: %v", err)
	}
	if got := string(release); got != "ID=katlos\nVERSION_ID=0.1.0\nCONFEXT_LEVEL=1\n" {
		t.Fatalf("confext release = %q", got)
	}
	record, err := generation.ReadRecord(result.MetadataPath)
	if err != nil {
		t.Fatalf("ReadRecord() error = %v", err)
	}

	if len(record.Confexts) != 1 || record.Confexts[0].Compatibility.ID != "katlos" || record.Confexts[0].Compatibility.VersionID != "0.1.0" || record.Confexts[0].Compatibility.ConfextLevel != 1 {
		t.Fatalf("confext metadata = %#v", record.Confexts)
	}
	persisted, err := generation.ReadConfigApplyStatus(result.StatusPath)
	if err != nil {
		t.Fatalf("ReadConfigApplyStatus() error = %v", err)
	}
	if persisted.RequestedApplyMode != generation.ApplyModeAuto || persisted.AcceptedApplyMode != generation.ApplyModeNextBoot {
		t.Fatalf("persisted apply decision = %#v", persisted)
	}
	if _, err := os.Stat(result.MetadataPath); !os.IsNotExist(err) {
		t.Fatalf("legacy metadata was written: %v", err)
	}

	if persisted.RequestedApplyMode != generation.ApplyModeAuto || persisted.AcceptedApplyMode != generation.ApplyModeNextBoot || persisted.Phase != generation.ConfigApplyPhaseNextBoot {
		t.Fatalf("persisted status = %#v", persisted)
	}
}

func TestApplyTrustedBundleDoesNotRestageUnchangedNetworkdDefaults(t *testing.T) {
	root := t.TempDir()
	network := "[Match]\nName=en*\n\n[Network]\nDHCP=yes\n"
	udev := "ACTION==\"add\", SUBSYSTEM==\"katl-vmtest\"\n"
	current := baseManifest()
	current.Node.HostConfiguration = manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
		"network": {
			State: manifest.HostConfigurationPresent,
			Files: []manifest.HostConfigurationFile{{
				Path:    "/etc/systemd/network/80-katl-vmtest-dhcp.network",
				Content: &network,
				Mode:    0o644,
			}},
		},
	}}
	desired := manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
		"network": {
			Files: []manifest.HostConfigurationFile{{
				Path:    "/etc/systemd/network/80-katl-vmtest-dhcp.network",
				Content: &network,
			}},
		},
		"udev": {
			Files: []manifest.HostConfigurationFile{{
				Path:    "/etc/udev/rules.d/80-katl-vmtest.rules",
				Content: &udev,
			}},
		},
	}}
	request := trustedBundleRequest(t, root, TrustedBundleRequest{
		CurrentManifest: current,
		ClusterDefaults: NodeOverlay{HostConfiguration: &desired},
		Executor: &Executor{
			Runner:    &fakeCommandRunner{},
			Activator: &fakeActivator{},
			Now:       fixedNow,
		},
	})
	request.ApplyMode = ""
	result, err := ApplyTrustedBundle(context.Background(), request)
	if err != nil {
		t.Fatalf("ApplyTrustedBundle() error = %v", err)
	}
	if result.Plan.Decision.AcceptedMode != generation.ApplyModeLive || result.Status.Phase != generation.ConfigApplyPhaseActive {
		t.Fatalf("plan/status = %#v %#v, want live apply", result.Plan.Decision, result.Status)
	}
	action := result.Status.DomainActions[0]
	if !slices.Equal(action.Paths, []string{"/etc/udev/rules.d/80-katl-vmtest.rules"}) {
		t.Fatalf("changed paths = %q, want only the new udev rule", action.Paths)
	}
}

func TestApplyTrustedBundleResolvesRoleAndNodeOverlaysForNextBoot(t *testing.T) {
	root := t.TempDir()
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeNextBoot,
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: networkHostConfiguration("10-common.network", "[Match]\nName=*\n[Network]\nDHCP=yes\n"),
		},
		SystemRoleOverrides: map[string]NodeOverlay{
			"control-plane": {
				Identity: &IdentityOverlay{AuthorizedKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl"}},
			},
		},
		NodeOverrides: map[string]NodeOverlay{
			"cp-1": {
				Identity: &IdentityOverlay{Hostname: "worker-1"},
			},
		},
	}))
	if err != nil {
		t.Fatalf("ApplyTrustedBundle() error = %v", err)
	}
	if result.Manifest.Node.SystemRole != "control-plane" || result.Manifest.Node.Identity.Hostname != "worker-1" {
		t.Fatalf("merged node = %#v", result.Manifest.Node)
	}
	for _, domain := range []string{DomainHostConfiguration, DomainNodeIdentity, DomainBootstrapNodeMetadata} {
		if !containsDomain(result.Plan.Decision.ChangedDomains, domain) {
			t.Fatalf("changed domains = %#v, missing %s", result.Plan.Decision.ChangedDomains, domain)
		}
	}
	if containsDomain(result.Plan.Decision.ChangedDomains, DomainSSHOperatorAccess) {
		t.Fatalf("unchanged SSH access reported as changed: %#v", result.Plan.Decision.ChangedDomains)
	}
	if result.Status.Phase != generation.ConfigApplyPhaseNextBoot {
		t.Fatalf("status phase = %q", result.Status.Phase)
	}
}

func TestApplyTrustedBundleStagesKubeadmInputWithoutSideEffects(t *testing.T) {
	root := t.TempDir()
	runner := &fakeCommandRunner{}
	activator := &fakeActivator{}
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeNextBoot,
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			Kubernetes: &manifest.KubernetesConfig{Kubeadm: manifest.KubeadmReference{ConfigRef: "control-plane-v2"}},
		},
		CurrentManifest: manifestWithKubeadm(),
		KubeadmConfigs: map[string]kubeadmconfig.Plan{
			"control-plane-v2": kubeadmPlan("control-plane-v2"),
		},
		Executor: &Executor{Runner: runner, Activator: activator, Now: fixedNow},
	}))
	if err != nil {
		t.Fatalf("ApplyTrustedBundle() error = %v, result = %#v", err, result)
	}
	if result.Audit.Decision != DecisionAccepted || result.Audit.AcceptedApplyMode != generation.ApplyModeNextBoot || len(result.Audit.Diagnostics) != 0 {
		t.Fatalf("audit = %#v", result.Audit)
	}
	configPath := filepath.Join(result.Tree.ConfextDir, "etc/katl/kubeadm/control-plane-v2/config.yaml")
	if _, err := os.Stat(configPath); err != nil {
		t.Fatalf("stat staged kubeadm input: %v", err)
	}
	if result.Status.GenerationID != "2026.06.05-002" || result.Status.PreviousGeneration != "2026.06.05-001" || result.Status.Phase != generation.ConfigApplyPhaseNextBoot {
		t.Fatalf("status identity/phase = %#v", result.Status)
	}
	if !result.Status.Kubeadm.Required || result.Status.Kubeadm.PreviousConfigName != "control-plane" || result.Status.Kubeadm.SelectedConfigName != "control-plane-v2" || !strings.Contains(result.Status.Kubeadm.Reason, "operator-owned") {
		t.Fatalf("kubeadm action status = %#v", result.Status.Kubeadm)
	}
	if !hasDomainAction(result.Status.DomainActions, DomainSelectedKubeadmConfig, "kubeadm-operation-required", generation.ConfigApplyActionSkipped) {
		t.Fatalf("domain actions = %#v", result.Status.DomainActions)
	}
	if len(runner.commands) != 0 || activator.activated != "" {
		t.Fatalf("normal apply executed commands %#v or activated %q", runner.commands, activator.activated)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/kubernetes")); !os.IsNotExist(err) {
		t.Fatalf("normal apply created /etc/kubernetes: %v", err)
	}
}

func TestApplyTrustedBundleReplaysSameRequestWithoutRenderingAgain(t *testing.T) {
	root := t.TempDir()
	request := trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeNextBoot,
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: networkHostConfiguration("10-common.network", "[Match]\nName=*\n[Network]\nDHCP=yes\n"),
		},
	})
	first, err := ApplyTrustedBundle(context.Background(), request)
	if err != nil {
		t.Fatalf("first ApplyTrustedBundle() error = %v", err)
	}
	data, err := os.ReadFile(first.AuditPath)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if !strings.Contains(string(data), `"recordType": "katl.config-request.decision"`) || !strings.Contains(string(data), `"payload": {`) {
		t.Fatalf("audit is not enveloped:\n%s", data)
	}
	replay, err := ApplyTrustedBundle(context.Background(), request)
	if err != nil {
		t.Fatalf("replay ApplyTrustedBundle() error = %v", err)
	}
	if replay.AuditPath != first.AuditPath || replay.Audit.RequestDigest != first.Audit.RequestDigest {
		t.Fatalf("replay audit = %#v, want %#v", replay.Audit, first.Audit)
	}
	if replay.MetadataPath != first.MetadataPath || replay.StatusPath != first.StatusPath {
		t.Fatalf("replay paths = %s %s, want %s %s", replay.MetadataPath, replay.StatusPath, first.MetadataPath, first.StatusPath)
	}
	if replay.Plan.GenerationRecord.GenerationID != first.Plan.GenerationRecord.GenerationID || replay.Status.GenerationID != first.Status.GenerationID {
		t.Fatalf("replay record/status = %#v %#v", replay.Plan.GenerationRecord, replay.Status)
	}
	if replay.Tree.ConfextDir != "" {
		t.Fatalf("replay rendered a new tree: %#v", replay.Tree)
	}
}

func TestReadAuditRejectsUnsupportedEnvelopeVersion(t *testing.T) {
	data, err := persistedrecord.MarshalEnvelope(persistedrecord.Envelope{
		RecordType:    ConfigRequestDecisionRecordType,
		RecordVersion: 2,
		Payload:       []byte("{}\n"),
	})
	if err != nil {
		t.Fatalf("MarshalEnvelope() error = %v", err)
	}
	_, err = decodeAudit(data)
	if err == nil || !strings.Contains(err.Error(), "unsupported persisted record") {
		t.Fatalf("decodeAudit() error = %v, want unsupported persisted record", err)
	}
}

func TestApplyTrustedBundleRejectsSameVersionDigestConflictBeforeRender(t *testing.T) {
	root := t.TempDir()
	first, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeNextBoot,
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: networkHostConfiguration("10-common.network", "[Match]\nName=*\n[Network]\nDHCP=yes\n"),
		},
	}))
	if err != nil {
		t.Fatalf("first ApplyTrustedBundle() error = %v", err)
	}
	conflict, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeNextBoot,
		GenerationID: "2026.06.05-003",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: networkHostConfiguration("10-common.network", "[Match]\nName=*\n[Network]\nAddress=192.0.2.10/24\n"),
		},
	}))
	if err == nil || !strings.Contains(err.Error(), "different request digest") {
		t.Fatalf("conflict ApplyTrustedBundle() error = %v, result = %#v", err, conflict)
	}
	if conflict.AuditPath != first.AuditPath || conflict.Audit.RequestDigest != first.Audit.RequestDigest {
		t.Fatalf("conflict audit = %#v, want existing audit %#v", conflict.Audit, first.Audit)
	}
	if _, statErr := os.Stat(filepath.Join(root, "var/lib/katl/generations/2026.06.05-003")); !os.IsNotExist(statErr) {
		t.Fatalf("conflicting request created generation dir: %v", statErr)
	}
}

func TestApplyTrustedBundleRejectsStaleVersionBeforeRender(t *testing.T) {
	root := t.TempDir()
	_, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		DesiredVersion: "10",
		ApplyMode:      generation.ApplyModeNextBoot,
		GenerationID:   "2026.06.05-010",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: networkHostConfiguration("10-common.network", "[Match]\nName=*\n[Network]\nDHCP=yes\n"),
		},
	}))
	if err != nil {
		t.Fatalf("newer ApplyTrustedBundle() error = %v", err)
	}
	stale, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		DesiredVersion: "2",
		ApplyMode:      generation.ApplyModeNextBoot,
		GenerationID:   "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: networkHostConfiguration("10-common.network", "[Match]\nName=*\n[Network]\nDHCP=yes\n"),
		},
	}))
	if err == nil || !strings.Contains(err.Error(), "older than recorded version 10") {
		t.Fatalf("stale ApplyTrustedBundle() error = %v, result = %#v", err, stale)
	}
	if stale.Audit.Decision != DecisionRejected || stale.Audit.FailureReason == "" {
		t.Fatalf("stale audit = %#v", stale.Audit)
	}
	if _, statErr := os.Stat(filepath.Join(root, "var/lib/katl/generations/2026.06.05-002")); !os.IsNotExist(statErr) {
		t.Fatalf("stale request created generation dir: %v", statErr)
	}
}

func TestApplyTrustedBundleRejectsRuntimeSelectionOverridesBeforeRender(t *testing.T) {
	tests := []struct {
		name       string
		override   TrustedBundleRequest
		wantReason string
	}{
		{
			name:       "kubernetes version",
			override:   TrustedBundleRequest{KubernetesVersion: "v1.37.0"},
			wantReason: "sysext version selection",
		},
		{
			name:       "activation path",
			override:   TrustedBundleRequest{KubernetesActivationPath: "/run/extensions/katl-kubernetes.raw"},
			wantReason: "raw Kubernetes sysext activation paths",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			override := tt.override
			override.ApplyMode = generation.ApplyModeNextBoot
			override.GenerationID = "2026.06.05-002"
			override.ClusterDefaults = NodeOverlay{
				HostConfiguration: networkHostConfiguration("10-common.network", "[Match]\nName=*\n[Network]\nDHCP=yes\n"),
			}
			result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, override))
			if err == nil || !strings.Contains(err.Error(), tt.wantReason) {
				t.Fatalf("ApplyTrustedBundle() error = %v, want %q; result = %#v", err, tt.wantReason, result)
			}
			if result.Audit.Decision != DecisionRejected || result.Audit.FailureReason == "" {
				t.Fatalf("audit = %#v", result.Audit)
			}
			if _, statErr := os.Stat(filepath.Join(root, "var/lib/katl/generations/2026.06.05-002")); !os.IsNotExist(statErr) {
				t.Fatalf("selection override created generation dir: %v", statErr)
			}
		})
	}
}

func TestApplyTrustedBundleRejectsRuntimeSelectionOverrideReplay(t *testing.T) {
	root := t.TempDir()
	request := trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:         generation.ApplyModeNextBoot,
		GenerationID:      "2026.06.05-002",
		KubernetesVersion: "v1.37.0",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: networkHostConfiguration("10-common.network", "[Match]\nName=*\n[Network]\nDHCP=yes\n"),
		},
	})
	audit := request.audit("operator", "2", DecisionAccepted, []Change{{Domain: DomainHostConfiguration}}, nil, nil, fixedNow())
	if _, err := writeAudit(root, "operator", "2", audit); err != nil {
		t.Fatalf("writeAudit() error = %v", err)
	}
	result, err := ApplyTrustedBundle(context.Background(), request)
	if err == nil || !strings.Contains(err.Error(), "sysext version selection") {
		t.Fatalf("ApplyTrustedBundle() error = %v, want sysext rejection; result = %#v", err, result)
	}
	if result.Audit.Decision != DecisionRejected {
		t.Fatalf("audit = %#v", result.Audit)
	}
	if _, statErr := os.Stat(filepath.Join(root, "var/lib/katl/generations/2026.06.05-002")); !os.IsNotExist(statErr) {
		t.Fatalf("selection override replay created generation dir: %v", statErr)
	}
}

func TestApplyTrustedBundleRejectsLeadingZeroDesiredVersion(t *testing.T) {
	root := t.TempDir()
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		DesiredVersion: "02",
		ApplyMode:      generation.ApplyModeNextBoot,
		GenerationID:   "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: networkHostConfiguration("10-common.network", "[Match]\nName=*\n[Network]\nDHCP=yes\n"),
		},
	}))
	if err == nil || !strings.Contains(err.Error(), "leading zeroes") {
		t.Fatalf("ApplyTrustedBundle() error = %v, want leading-zero rejection; result = %#v", err, result)
	}
	if _, statErr := os.Stat(filepath.Join(root, "var/lib/katl/generations/2026.06.05-002")); !os.IsNotExist(statErr) {
		t.Fatalf("leading-zero request created generation dir: %v", statErr)
	}
}

func TestApplyTrustedBundleRejectsNoSupportedDomainsBeforeRender(t *testing.T) {
	root := t.TempDir()
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeNextBoot,
		GenerationID: "2026.06.05-002",
	}))
	if err == nil || !strings.Contains(err.Error(), "no supported changed domains") {
		t.Fatalf("ApplyTrustedBundle() error = %v, want no-domain rejection; result = %#v", err, result)
	}
	if result.Audit.Decision != DecisionRejected || result.Audit.FailureReason == "" {
		t.Fatalf("audit = %#v", result.Audit)
	}
	assertGenerationMissing(t, root, "2026.06.05-002")
}

func TestApplyTrustedBundleRejectsWhenRejectionAuditCannotPersist(t *testing.T) {
	root := t.TempDir()
	auditDir := filepath.Join(root, "var/lib/katl/config-requests/operator")
	if err := os.MkdirAll(auditDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.Chmod(auditDir, 0o555); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	defer func() {
		if err := os.Chmod(auditDir, 0o755); err != nil {
			t.Fatalf("restore audit dir mode: %v", err)
		}
	}()
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeNextBoot,
		GenerationID: "2026.06.05-002",
	}))
	if err == nil {
		t.Fatalf("ApplyTrustedBundle() error = nil, result = %#v", result)
	}
	if !strings.Contains(err.Error(), "no supported changed domains") || !strings.Contains(err.Error(), "write config request audit") {
		t.Fatalf("ApplyTrustedBundle() error = %v, want rejection and audit persistence failure", err)
	}
	if result.Audit.Decision != DecisionRejected || result.Audit.FailureReason == "" {
		t.Fatalf("audit = %#v", result.Audit)
	}
	assertGenerationMissing(t, root, "2026.06.05-002")
}

func TestApplyTrustedBundleRejectsUnsupportedApplyModeBeforeRender(t *testing.T) {
	root := t.TempDir()
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    "immediate",
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: networkHostConfiguration("10-common.network", "[Match]\nName=*\n[Network]\nDHCP=yes\n"),
		},
	}))
	if err == nil || !strings.Contains(err.Error(), "apply mode") {
		t.Fatalf("ApplyTrustedBundle() error = %v, want apply-mode rejection; result = %#v", err, result)
	}
	if result.Audit.Decision != DecisionRejected || result.Audit.FailureReason == "" {
		t.Fatalf("audit = %#v", result.Audit)
	}
	assertGenerationMissing(t, root, "2026.06.05-002")
}

func TestApplyTrustedBundleRejectsInvalidNetworkdFileSetBeforeRender(t *testing.T) {
	root := t.TempDir()
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeNextBoot,
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: networkHostConfiguration("bad name.network", "[Match]\nName=*\n[Network]\nDHCP=yes\n"),
		},
	}))
	if err == nil || !strings.Contains(err.Error(), "must name a .network, .netdev, or .link file") {
		t.Fatalf("ApplyTrustedBundle() error = %v, want invalid networkd path rejection; result = %#v", err, result)
	}
	if result.Audit.Decision != DecisionRejected || len(result.Audit.ChangedDomains) != 0 {
		t.Fatalf("audit = %#v", result.Audit)
	}
	assertGenerationMissing(t, root, "2026.06.05-002")
}

func TestApplyTrustedBundleRejectsProtectedHostConfigurationBeforeRender(t *testing.T) {
	root := t.TempDir()
	content := "not-cp-1\n"
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeLive,
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: &manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
				"identity-takeover": {Files: []manifest.HostConfigurationFile{{Path: "/etc/hostname", Content: &content}}},
			}},
		},
		Executor: &Executor{Runner: &fakeCommandRunner{}, Activator: &fakeActivator{}, Now: fixedNow},
	}))
	if err == nil || !strings.Contains(err.Error(), "owned by KatlOS") {
		t.Fatalf("ApplyTrustedBundle() error = %v, want protected path rejection; result = %#v", err, result)
	}
	if result.Audit.Decision != DecisionRejected {
		t.Fatalf("audit = %#v", result.Audit)
	}
	assertGenerationMissing(t, root, "2026.06.05-002")
}

func TestApplyTrustedBundleRejectsDuplicateHostConfigurationOwnershipBeforeRender(t *testing.T) {
	root := t.TempDir()
	content := "net.ipv4.ip_forward = 1\n"
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeLive,
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			HostConfiguration: &manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
				"first":  {Files: []manifest.HostConfigurationFile{{Path: "/etc/sysctl.d/80-forwarding.conf", Content: &content}}},
				"second": {Files: []manifest.HostConfigurationFile{{Path: "/etc/sysctl.d/80-forwarding.conf", Content: &content}}},
			}},
		},
		Executor: &Executor{Runner: &fakeCommandRunner{}, Activator: &fakeActivator{}, Now: fixedNow},
	}))
	if err == nil || !strings.Contains(err.Error(), "already owned by set") {
		t.Fatalf("ApplyTrustedBundle() error = %v, want duplicate ownership rejection; result = %#v", err, result)
	}
	if result.Audit.Decision != DecisionRejected || len(result.Audit.ChangedDomains) != 0 {
		t.Fatalf("audit = %#v", result.Audit)
	}
	assertGenerationMissing(t, root, "2026.06.05-002")
}

func TestApplyTrustedBundleRejectsRawEtcInputBeforeRender(t *testing.T) {
	root := t.TempDir()
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeNextBoot,
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			UnsafeEtcFiles: confextFiles{{Path: "/etc/motd", Content: "raw\n"}}.native(),
		},
	}))
	if err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("ApplyTrustedBundle() error = %v, want arbitrary /etc rejection; result = %#v", err, result)
	}
	if result.Audit.Decision != DecisionRejected || !containsDomain(result.Audit.ChangedDomains, DomainArbitraryEtc) {
		t.Fatalf("audit = %#v", result.Audit)
	}
	assertGenerationMissing(t, root, "2026.06.05-002")
}

func TestApplyTrustedBundleRejectsUnsafeKubeadmRenderPath(t *testing.T) {
	root := t.TempDir()
	plan := kubeadmPlan("control-plane")
	plan.Config.RenderPath = "/etc/kubernetes/admin.conf"
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeNextBoot,
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			KubeadmChanged: true,
		},
		CurrentManifest: manifestWithKubeadm(),
		KubeadmConfigs: map[string]kubeadmconfig.Plan{
			"control-plane": plan,
		},
	}))
	if err == nil || !strings.Contains(err.Error(), "rendered kubeadm file path") {
		t.Fatalf("ApplyTrustedBundle() error = %v, want unsafe kubeadm render rejection; result = %#v", err, result)
	}
	if result.Audit.Decision != DecisionRejected || !containsDomain(result.Audit.ChangedDomains, DomainKubeadmConfig) {
		t.Fatalf("audit = %#v", result.Audit)
	}
	assertGenerationMissing(t, root, "2026.06.05-002")
}

func TestApplyTrustedBundleRejectsUnsafeEtcPathsBeforeRender(t *testing.T) {
	root := t.TempDir()
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:    generation.ApplyModeNextBoot,
		GenerationID: "2026.06.05-002",
		ClusterDefaults: NodeOverlay{
			UnsafeEtcFiles: confextFiles{{Path: "/etc/kubernetes/admin.conf", Content: "secret\n"}}.native(),
		},
	}))
	if err == nil {
		t.Fatalf("ApplyTrustedBundle() error = nil, result = %#v", result)
	}
	if !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("error = %q, want rejection", err)
	}
	if result.Tree.ConfextDir != "" {
		t.Fatalf("unsafe request rendered tree: %#v", result.Tree)
	}
	if result.Audit.Decision != DecisionRejected || !containsDomain(result.Audit.ChangedDomains, DomainArbitraryEtc) {
		t.Fatalf("audit = %#v", result.Audit)
	}
	assertGenerationMissing(t, root, "2026.06.05-002")
}

func TestApplyTrustedBundleRecordsRollbackStatusOnActivationFailure(t *testing.T) {
	root := t.TempDir()
	writeKernelParameter(t, root, "net.ipv4.ip_forward", "0")
	activator := &fakeActivator{activateErr: os.ErrPermission}
	current := baseManifest()
	current.Node.HostConfiguration = hostSysctlConfiguration("0")
	result, err := ApplyTrustedBundle(context.Background(), trustedBundleRequest(t, root, TrustedBundleRequest{
		ApplyMode:       generation.ApplyModeLive,
		GenerationID:    "2026.06.05-002",
		CurrentManifest: current,
		ClusterDefaults: NodeOverlay{
			HostConfiguration: hostConfigurationPointer(hostSysctlConfiguration("1")),
		},
		Executor: &Executor{Runner: &fakeCommandRunner{}, Activator: activator, Now: fixedNow},
	}))
	if err == nil {
		t.Fatalf("ApplyTrustedBundle() error = nil, result = %#v", result)
	}
	if result.Status.Phase != generation.ConfigApplyPhaseRolledBack || result.Status.Rollback == nil {
		t.Fatalf("status = %#v, want rollback status", result.Status)
	}
	if result.Status.Rollback.TargetGenerationID != "2026.06.05-001" {
		t.Fatalf("rollback target = %#v", result.Status.Rollback)
	}
	persisted, err := generation.ReadConfigApplyStatus(result.StatusPath)
	if err != nil {
		t.Fatalf("ReadConfigApplyStatus() error = %v", err)
	}
	if persisted.Phase != generation.ConfigApplyPhaseRolledBack {
		t.Fatalf("persisted phase = %q", persisted.Phase)
	}
}

func writeKernelParameter(t *testing.T, root, key, value string) {
	t.Helper()
	path := filepath.Join(root, "proc/sys", strings.ReplaceAll(key, ".", "/"))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func trustedBundleRequest(t *testing.T, root string, override TrustedBundleRequest) TrustedBundleRequest {
	request := TrustedBundleRequest{
		Root:            root,
		SourceID:        "operator",
		DesiredVersion:  "2",
		NodeName:        "cp-1",
		ApplyMode:       generation.ApplyModeNextBoot,
		GenerationID:    "2026.06.05-002",
		CurrentManifest: baseManifest(),
		CurrentRecord:   currentRecord(),
		Chown:           func(string, int, int) error { return nil },
		Now:             fixedNow,
	}
	if override.ApplyMode != "" {
		request.ApplyMode = override.ApplyMode
	}
	if override.GenerationID != "" {
		request.GenerationID = override.GenerationID
	}
	if override.SourceID != "" {
		request.SourceID = override.SourceID
	}
	if override.DesiredVersion != "" {
		request.DesiredVersion = override.DesiredVersion
	}
	if override.NodeName != "" {
		request.NodeName = override.NodeName
	}
	if override.CurrentManifest.Kind != "" {
		request.CurrentManifest = override.CurrentManifest
	}
	if override.CurrentRecord.Kind != "" {
		request.CurrentRecord = override.CurrentRecord
	}
	request.ClusterDefaults = override.ClusterDefaults
	request.SystemRoleOverrides = override.SystemRoleOverrides
	request.NodeOverrides = override.NodeOverrides
	request.KubeadmConfigs = override.KubeadmConfigs
	request.KubernetesVersion = override.KubernetesVersion
	request.KubernetesActivationPath = override.KubernetesActivationPath
	request.KubernetesInitialized = override.KubernetesInitialized
	request.KubeletRegistered = override.KubeletRegistered
	request.EndpointAdvertiserSysext = override.EndpointAdvertiserSysext
	request.Executor = override.Executor
	if override.Chown != nil {
		request.Chown = override.Chown
	}
	if override.Now != nil {
		request.Now = override.Now
	}
	ensureTestSysext(t, root, request.CurrentRecord)
	return request
}

// ensureTestSysext stages an image for every sysext of record that has none, and
// binds refs that carry the placeholder digest of currentRecord to it.
func ensureTestSysext(t *testing.T, root string, record generation.Record) {
	t.Helper()
	for i, ref := range record.Sysexts {
		path := filepath.Join(filepath.Clean(root), strings.TrimPrefix(ref.Path, "/"))
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			data = extensionimagetest.KatlSysext(t, strings.TrimSuffix(filepath.Base(ref.ActivationPath), ".raw"))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			err = os.WriteFile(path, data, 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
		if ref.SHA256 == strings.Repeat("b", 64) {
			record.Sysexts[i].SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
		}
	}
}

// assertLayer checks that generation id records the path inventory of the Katl
// image with digest.
func assertLayer(t *testing.T, root, id, digest string) {
	t.Helper()
	records, err := generation.ReadExtensionRecords(root, id)
	if err != nil {
		t.Fatalf("ReadExtensionRecords(%s) error = %v", id, err)
	}
	if records != nil {
		for _, layer := range records.Layers {
			if layer.SHA256 != digest {
				continue
			}
			if _, ok := layer.Image.Paths["usr/bin/kubelet"]; !ok {
				t.Fatalf("generation %s layer %s paths = %v, want usr/bin/kubelet", id, digest, layer.Image.Paths)
			}
			return
		}
	}
	t.Fatalf("generation %s records = %+v, want a layer for %s", id, records, digest)
}

func testEndpointAdvertiserArtifact(t *testing.T, root string) *generation.ExtensionRef {
	t.Helper()
	path := "/var/lib/katl/artifacts/katlos-image/katl-endpoint-advertiser.raw"
	fullPath := filepath.Join(root, strings.TrimPrefix(path, "/"))
	content, err := os.ReadFile(fullPath)
	if errors.Is(err, os.ErrNotExist) {
		content = extensionimagetest.KatlSysext(t, "katl-endpoint-advertiser")
	} else if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return &generation.ExtensionRef{
		Name:            "endpoint-advertiser",
		Path:            path,
		ActivationPath:  "/run/extensions/katl-endpoint-advertiser.raw",
		SHA256:          hex.EncodeToString(sum[:]),
		ArtifactVersion: "2026.7.0",
		PayloadVersion:  "2026.7.0",
		Architecture:    "x86_64",
		Compatibility:   generation.ExtensionCompatibility{RuntimeInterfaces: []string{"katl-runtime-1"}},
	}
}

func selectEndpointAdvertiser(t *testing.T, root string, record *generation.Record) {
	t.Helper()
	artifact := testEndpointAdvertiserArtifact(t, root)
	source := filepath.Join(root, strings.TrimPrefix(artifact.Path, "/"))
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	selected := *artifact
	selected.Path = filepath.ToSlash(filepath.Join(generation.GenerationRecordsDir, record.GenerationID, "sysext", "endpoint-advertiser.raw"))
	target := filepath.Join(root, strings.TrimPrefix(selected.Path, "/"))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, data, 0o644); err != nil {
		t.Fatal(err)
	}
	record.Sysexts = append(record.Sysexts, selected)
}

func writeCurrentEndpointRendering(t *testing.T, root string, record generation.Record, current manifest.Manifest) {
	t.Helper()
	endpoint, err := controlplaneendpoint.Normalize(*current.Node.ControlPlaneEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	config, err := apivip.FromControlPlaneEndpoint(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := apivip.RenderNativeEtcFiles(apivip.RenderRequest{
		Config:   config,
		NodeRole: current.Node.SystemRole,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range rendered.NativeEtcFiles() {
		path := currentConfextFilePath(t, root, record, file.Path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		mode := file.Mode
		if mode == 0 {
			mode = 0o644
		}
		if err := os.WriteFile(path, []byte(file.Content), mode); err != nil {
			t.Fatal(err)
		}
	}
}

func currentConfextFilePath(t *testing.T, root string, record generation.Record, path string) string {
	t.Helper()
	for _, ref := range record.Confexts {
		if ref.Name == "katl-node" {
			return filepath.Join(root, strings.TrimPrefix(ref.Path, "/"), strings.TrimPrefix(path, "/"))
		}
	}
	t.Fatal("current record has no katl-node confext")
	return ""
}

func testAPIProxyConfig(backends []apiproxy.Backend) apiproxy.Config {
	return apiproxy.Config{
		TLSName: "api.katl.test",
		Listeners: []apiproxy.Listener{
			{Address: "127.0.0.1:7445", Exposure: apiproxy.ExposureNodeLocal},
			{Address: "192.0.2.11:7445", Exposure: apiproxy.ExposureWorkstation},
		},
		Backends: backends,
	}
}

func writeCurrentAPIProxy(t *testing.T, root string, record generation.Record, config apiproxy.Config) {
	t.Helper()
	content, err := apiproxy.Render(config)
	if err != nil {
		t.Fatal(err)
	}
	path := currentConfextFilePath(t, root, record, apiproxy.ConfigPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func nativeEtcFileContains(files []confext.NativeEtcFile, path, substring string) bool {
	for _, file := range files {
		if file.Path == path {
			return strings.Contains(file.Content, substring)
		}
	}
	return false
}

func baseManifest() manifest.Manifest {
	return manifest.Manifest{
		APIVersion: manifest.APIVersion,
		Kind:       manifest.Kind,
		Node: manifest.NodeConfig{
			Identity: manifest.NodeIdentity{
				Hostname: "cp-1",
				SSH: manifest.SSHIdentity{
					AuthorizedKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl"},
				},
			},
			SystemRole: "control-plane",
		},
		Install: manifest.InstallConfig{
			WipeTarget: true,
			TargetDisk: manifest.DiskSelector{ByID: "disk/by-id/test"},
		},
		KatlosImage: manifest.KatlosImage{
			LocalRef:     "images/katlos.raw",
			SHA256:       strings.Repeat("a", 64),
			SizeBytes:    1024,
			Version:      "0.1.0",
			Architecture: "x86_64",
			Role:         "install",
		},
	}
}

func hostSysctlConfiguration(value string) manifest.HostConfiguration {
	content := "net.ipv4.ip_forward = " + value + "\n"
	return manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
		"forwarding": {
			State: manifest.HostConfigurationPresent,
			Files: []manifest.HostConfigurationFile{{
				Path:    "/etc/sysctl.d/80-forwarding.conf",
				Content: &content,
				Mode:    0o644,
			}},
		},
	}}
}

func hostConfigurationPointer(config manifest.HostConfiguration) *manifest.HostConfiguration {
	return &config
}

func networkHostConfiguration(name, content string) *manifest.HostConfiguration {
	config := testHostConfiguration("network", "/etc/systemd/network/"+name, content)
	return &config
}

func manifestWithKubeadm() manifest.Manifest {
	m := baseManifest()
	m.Node.Kubernetes.Kubeadm.ConfigRef = "control-plane"
	return m
}

func kubeadmPlan(name string) kubeadmconfig.Plan {
	return kubeadmconfig.Plan{
		Name: name,
		Config: kubeadmconfig.File{
			RenderPath: "/etc/katl/kubeadm/" + name + "/config.yaml",
			Content: []byte(strings.Join([]string{
				"apiVersion: kubeadm.k8s.io/v1beta4",
				"kind: InitConfiguration",
				"---",
				"apiVersion: kubeadm.k8s.io/v1beta4",
				"kind: ClusterConfiguration",
				"kubernetesVersion: v1.36.1",
				"",
			}, "\n")),
		},
		Documents: []kubeadmconfig.Document{
			{APIVersion: "kubeadm.k8s.io/v1beta4", Kind: "InitConfiguration"},
			{APIVersion: "kubeadm.k8s.io/v1beta4", Kind: "ClusterConfiguration", KubernetesVersion: "v1.36.1"},
		},
	}
}

func containsDomain(domains []string, want string) bool {
	for _, domain := range domains {
		if domain == want {
			return true
		}
	}
	return false
}

func hasDomainAction(actions []generation.ConfigApplyDomainAction, domain, action, status string) bool {
	for _, candidate := range actions {
		if candidate.Domain == domain && candidate.Action == action && candidate.Status == status {
			return true
		}
	}
	return false
}

func assertGenerationMissing(t *testing.T, root string, generationID string) {
	t.Helper()
	if _, statErr := os.Stat(filepath.Join(root, "var/lib/katl/generations", generationID)); !os.IsNotExist(statErr) {
		t.Fatalf("request created generation dir %s: %v", generationID, statErr)
	}
}

type confextFile struct {
	Path    string
	Content string
}

type confextFiles []confextFile

func (files confextFiles) native() []confext.NativeEtcFile {
	out := make([]confext.NativeEtcFile, 0, len(files))
	for _, file := range files {
		out = append(out, confext.NativeEtcFile{Path: file.Path, Content: file.Content})
	}
	return out
}

func TestExternalEndpointChange(t *testing.T) {
	root := t.TempDir()
	request := trustedBundleRequest(t, root, TrustedBundleRequest{GenerationID: "external-endpoint-change", ApplyMode: generation.ApplyModeLive})
	request.CurrentManifest.Node.Kubernetes.External = true
	request.CurrentManifest.Node.SystemRole = "worker"
	request.CurrentManifest.Node.Bootstrap = &manifest.BootstrapIntent{ControlPlaneEndpoint: "api.original.test:6443"}
	desired := "api.other.test:6443"
	request.ClusterDefaults.ExternalEndpoint = &desired
	if _, err := PlanTrustedBundle(request); err == nil || !strings.Contains(err.Error(), "reprovisioning") {
		t.Fatalf("endpoint change error=%v", err)
	}
}
