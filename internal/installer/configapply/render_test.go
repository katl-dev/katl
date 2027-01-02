package configapply

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/apiproxy"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/controlplaneendpoint"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"gopkg.in/yaml.v3"
)

func TestRenderNodeConfigurationChange(t *testing.T) {
	data, err := RenderNodeConfigurationChange(RenderNodeRequest{
		NodeName: "cp-1",
		Manifest: manifest.Manifest{
			Install: manifest.InstallConfig{Volumes: []manifest.Volume{{
				Name: "local-hostpath", Selector: manifest.VolumeSelector{Partition: &manifest.PartitionSelector{}}, Filesystem: "xfs",
			}}},
			Node: manifest.NodeConfig{
				Identity: manifest.NodeIdentity{
					Hostname: "cp-1",
					SSH: manifest.SSHIdentity{AuthorizedKeys: []string{
						"ssh-ed25519 AAAA katl@example",
					}},
				},
				SystemRole: "control-plane",
				Kernel: manifest.KernelConfig{
					CommandLine: []string{"intel_iommu=on", "iommu=pt"},
				},
				HostConfiguration:    testHostConfiguration("lan", "/etc/systemd/network/10-lan.network", "[Network]\nDHCP=yes\n"),
				Kubernetes:           manifest.KubernetesConfig{Kubeadm: manifest.KubeadmReference{ConfigRef: "control-plane"}},
				ControlPlaneEndpoint: managedEndpoint("192.0.2.1"),
			},
		},
		SourceID:       "lab",
		DesiredVersion: "2",
		ApplyMode:      "auto",
		APIProxy: apiproxy.Config{
			TLSName:   "api.katl.test",
			Listeners: []apiproxy.Listener{{Address: "127.0.0.1:7445", Exposure: apiproxy.ExposureNodeLocal}},
			Backends:  []apiproxy.Backend{{Name: "cp-1", Address: "192.0.2.10:6443", Local: true}},
		},
	})
	if err != nil {
		t.Fatalf("RenderNodeConfigurationChange() error = %v", err)
	}
	request, err := DecodeNodeConfigurationChange(strings.NewReader(string(data)), TrustedBundleRequest{})
	if err != nil {
		t.Fatalf("DecodeNodeConfigurationChange() error = %v\n%s", err, data)
	}
	overlay := request.NodeOverrides["cp-1"]
	if request.SourceID != "lab" || request.DesiredVersion != "2" || request.ApplyMode != "auto" {
		t.Fatalf("rendered metadata = source %q version %q mode %q", request.SourceID, request.DesiredVersion, request.ApplyMode)
	}
	if overlay.Identity == nil || overlay.Identity.Hostname != "cp-1" || len(overlay.Identity.AuthorizedKeys) != 1 {
		t.Fatalf("rendered identity = %#v", overlay.Identity)
	}
	if overlay.HostConfiguration == nil || len(overlay.HostConfiguration.Sets["lan"].Files) != 1 {
		t.Fatalf("rendered host configuration = %#v", overlay.HostConfiguration)
	}
	if overlay.SystemRole != "control-plane" || overlay.Kubernetes == nil || overlay.Kubernetes.Kubeadm.ConfigRef != "control-plane" {
		t.Fatalf("rendered operation fields = role %q kubernetes %#v", overlay.SystemRole, overlay.Kubernetes)
	}
	if overlay.Kernel == nil || !slices.Equal(overlay.Kernel.CommandLine, []string{"intel_iommu=on", "iommu=pt"}) {
		t.Fatalf("rendered kernel config = %#v", overlay.Kernel)
	}
	if !overlay.ControlPlaneEndpointSet || overlay.ControlPlaneEndpoint == nil || overlay.ControlPlaneEndpoint.Advertisement == nil {
		t.Fatalf("rendered control-plane endpoint = %#v, set=%t", overlay.ControlPlaneEndpoint, overlay.ControlPlaneEndpointSet)
	}
	if overlay.Volumes == nil || len(*overlay.Volumes) != 1 || (*overlay.Volumes)[0].Name != "local-hostpath" {
		t.Fatalf("rendered volumes = %#v", overlay.Volumes)
	}
	if overlay.APIProxy == nil || overlay.APIProxy.CanonicalEndpoint != "api.katl.test:6443" || len(overlay.APIProxy.Backends) != 1 {
		t.Fatalf("rendered API proxy = %#v", overlay.APIProxy)
	}
	if strings.Contains(string(data), "install:") {
		t.Fatalf("rendered change contains install fields:\n%s", data)
	}
}

func TestRenderNodeConfigurationChangeCarriesExternalEndpointOwnership(t *testing.T) {
	data, err := RenderNodeConfigurationChange(RenderNodeRequest{
		NodeName: "cp-1",
		Manifest: manifest.Manifest{Node: manifest.NodeConfig{
			Identity:             manifest.NodeIdentity{Hostname: "cp-1"},
			ControlPlaneEndpoint: nil,
		}},
		SourceID:       "lab",
		DesiredVersion: "2",
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := DecodeNodeConfigurationChange(strings.NewReader(string(data)), TrustedBundleRequest{})
	if err != nil {
		t.Fatalf("DecodeNodeConfigurationChange() error = %v\n%s", err, data)
	}
	overlay := request.NodeOverrides["cp-1"]
	if !overlay.ControlPlaneEndpointSet || overlay.ControlPlaneEndpoint != nil {
		t.Fatalf("external endpoint overlay = %#v, set=%t", overlay.ControlPlaneEndpoint, overlay.ControlPlaneEndpointSet)
	}
	if !strings.Contains(string(data), "controlPlaneEndpoint:\n                managed: false") {
		t.Fatalf("rendered change omitted external endpoint ownership:\n%s", data)
	}
}

func managedEndpoint(_ string) *controlplaneendpoint.Config {
	return &controlplaneendpoint.Config{
		Host:          "192.0.2.10",
		Advertisement: &controlplaneendpoint.Advertisement{VIP: "192.0.2.10"},
	}
}

func TestRenderNodeConfigurationChangeCarriesSelectedKubeadmInput(t *testing.T) {
	plan, err := kubeadmconfig.PlanFromRenderedFiles("control-plane", []kubeadmconfig.File{
		{
			RenderPath: "/etc/katl/kubeadm/control-plane/config.yaml",
			Content:    []byte("apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\nkubernetesVersion: v1.36.1\n"),
		},
		{
			RenderPath: "/etc/katl/kubeadm/control-plane/patches/kube-apiserver0+merge.yaml",
			Content:    []byte("metadata:\n  labels:\n    katl.dev/profile: homelab\n"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	plan.NodeLocalKubelet = true
	plan.SharedKubeletBase = true
	data, err := RenderNodeConfigurationChange(RenderNodeRequest{
		NodeName: "cp-1",
		Manifest: manifest.Manifest{Node: manifest.NodeConfig{
			Identity:   manifest.NodeIdentity{Hostname: "cp-1"},
			SystemRole: "control-plane",
			Kubernetes: manifest.KubernetesConfig{Kubeadm: manifest.KubeadmReference{ConfigRef: "control-plane"}},
		}},
		Kubeadm:        nodeInput(t, plan),
		SourceID:       "lab",
		DesiredVersion: "2",
	})
	if err != nil {
		t.Fatalf("RenderNodeConfigurationChange() error = %v", err)
	}
	request, err := DecodeNodeConfigurationChange(strings.NewReader(string(data)), TrustedBundleRequest{})
	if err != nil {
		t.Fatalf("DecodeNodeConfigurationChange() error = %v\n%s", err, data)
	}
	resolved := request.KubeadmConfigs["control-plane"]
	if !strings.Contains(string(resolved.Config.Content), "kubernetesVersion: v1.36.1") || !resolved.NodeLocalKubelet || !resolved.SharedKubeletBase || len(resolved.Patches) != 1 {
		t.Fatalf("resolved kubeadm input = %#v", resolved)
	}
	if !request.NodeOverrides["cp-1"].KubeadmChanged {
		t.Fatal("rendered kubeadm input was not planned as an operation-only change")
	}
}

func TestRenderedKubeadmPatchPaths(t *testing.T) {
	plan, err := kubeadmconfig.PlanFromRenderedFiles("control-plane", []kubeadmconfig.File{
		{RenderPath: "/etc/katl/kubeadm/control-plane/config.yaml", Content: []byte("apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\n")},
		{RenderPath: "/etc/katl/kubeadm/control-plane/patches/00-native/early/kubeletconfiguration+merge.yaml", Content: []byte("maxPods: 121\n")},
		{RenderPath: "/etc/katl/kubeadm/control-plane/patches/00-native/late/kubeletconfiguration+merge.yaml", Content: []byte("maxPods: 122\n")},
		{RenderPath: "/etc/katl/kubeadm/control-plane/patches/10-node/kubeletconfiguration+merge.yaml", Content: []byte("healthzPort: 0\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := RenderNodeConfigurationChange(RenderNodeRequest{
		NodeName: "cp-1", SourceID: "lab", DesiredVersion: "2",
		Manifest: manifest.Manifest{Node: manifest.NodeConfig{
			Kubernetes: manifest.KubernetesConfig{Kubeadm: manifest.KubeadmReference{ConfigRef: "control-plane"}},
		}},
		Kubeadm: nodeInput(t, plan),
	})
	if err != nil {
		t.Fatal(err)
	}

	var document struct {
		Spec struct {
			KubeadmConfigs map[string]struct {
				Patches map[string]string `yaml:"patches"`
			} `yaml:"kubeadmConfigs"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"00-native/early/kubeletconfiguration+merge.yaml": "maxPods: 121\n",
		"00-native/late/kubeletconfiguration+merge.yaml":  "maxPods: 122\n",
		"10-node/kubeletconfiguration+merge.yaml":         "healthzPort: 0\n",
	}
	if got := document.Spec.KubeadmConfigs["control-plane"].Patches; !reflect.DeepEqual(got, want) {
		t.Fatalf("rendered patch tree = %#v, want %#v", got, want)
	}
}

func TestRenderNodeConfigurationChangeCanSelectOnlyKubeadmInput(t *testing.T) {
	plan, err := kubeadmconfig.PlanFromRenderedFiles("control-plane", []kubeadmconfig.File{{
		RenderPath: "/etc/katl/kubeadm/control-plane/config.yaml",
		Content:    []byte("apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := RenderNodeConfigurationChange(RenderNodeRequest{
		NodeName: "cp-1",
		Manifest: manifest.Manifest{Node: manifest.NodeConfig{
			Identity:   manifest.NodeIdentity{Hostname: "cp-1"},
			Kubernetes: manifest.KubernetesConfig{Kubeadm: manifest.KubeadmReference{ConfigRef: "control-plane"}},
		}},
		Kubeadm:  nodeInput(t, plan),
		SourceID: "lab", DesiredVersion: "2", ApplyMode: generation.ApplyModeAuto, KubeadmOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, absent := range []string{"identity:", "networkd:", "controlPlaneEndpoint:"} {
		if strings.Contains(text, absent) {
			t.Fatalf("kubeadm-only change contains %q:\n%s", absent, text)
		}
	}
	request, err := DecodeNodeConfigurationChange(strings.NewReader(text), TrustedBundleRequest{})
	if err != nil {
		t.Fatal(err)
	}
	overlay := request.NodeOverrides["cp-1"]
	if overlay.Kubernetes == nil || overlay.Kubernetes.Kubeadm.ConfigRef != "control-plane" || len(request.KubeadmConfigs) != 1 {
		t.Fatalf("decoded request = %#v", request)
	}
}

func TestRenderNodeConfigurationChangePreservesEmptyAuthorizedKeys(t *testing.T) {
	data, err := RenderNodeConfigurationChange(RenderNodeRequest{
		NodeName: "worker-1",
		Manifest: manifest.Manifest{Node: manifest.NodeConfig{
			Identity: manifest.NodeIdentity{Hostname: "worker-1"},
		}},
		SourceID:       "lab",
		DesiredVersion: "3",
	})
	if err != nil {
		t.Fatalf("RenderNodeConfigurationChange() error = %v", err)
	}
	request, err := DecodeNodeConfigurationChange(strings.NewReader(string(data)), TrustedBundleRequest{})
	if err != nil {
		t.Fatalf("DecodeNodeConfigurationChange() error = %v\n%s", err, data)
	}
	keys := request.NodeOverrides["worker-1"].Identity.AuthorizedKeys
	if keys == nil || len(keys) != 0 {
		t.Fatalf("authorized keys = %#v, want explicit empty list", keys)
	}
}

func TestRenderedNodeConfigurationDoesNotPlanUnchangedDomains(t *testing.T) {
	desired := manifest.Manifest{Node: manifest.NodeConfig{
		Identity: manifest.NodeIdentity{
			Hostname: "worker-1",
			SSH:      manifest.SSHIdentity{AuthorizedKeys: []string{"ssh-ed25519 AAAA katl@example"}},
		},
		HostConfiguration: testHostConfiguration("lan", "/etc/systemd/network/10-lan.network", "[Network]\nDHCP=yes\n"),
	}}
	data, err := RenderNodeConfigurationChange(RenderNodeRequest{
		NodeName:       "worker-1",
		Manifest:       desired,
		SourceID:       "lab",
		DesiredVersion: "4",
	})
	if err != nil {
		t.Fatalf("RenderNodeConfigurationChange() error = %v", err)
	}
	request, err := DecodeNodeConfigurationChange(strings.NewReader(string(data)), TrustedBundleRequest{
		NodeName:        "worker-1",
		CurrentManifest: desired,
	})
	if err != nil {
		t.Fatalf("DecodeNodeConfigurationChange() error = %v", err)
	}
	if _, _, _, _, err := mergeRuntimeConfig(request); !errors.Is(err, ErrNoChanges) {
		t.Fatalf("mergeRuntimeConfig() error = %v, want unchanged desired state", err)
	}
}

func TestRenderedNodeConfigurationClearsDesiredDomains(t *testing.T) {
	current := manifest.Manifest{Node: manifest.NodeConfig{
		Identity: manifest.NodeIdentity{
			Hostname: "worker-1",
			SSH:      manifest.SSHIdentity{AuthorizedKeys: []string{"ssh-ed25519 AAAA katl@example"}},
		},
		Kernel:            manifest.KernelConfig{CommandLine: []string{"intel_iommu=on"}},
		HostConfiguration: testHostConfiguration("lan", "/etc/systemd/network/10-lan.network", "[Network]\nDHCP=yes\n"),
		SystemExtensions:  []manifest.SystemExtension{{Bundle: "registry.example/tools:v1"}},
	}, Install: manifest.InstallConfig{Volumes: []manifest.Volume{{
		Name:       "data",
		Selector:   manifest.VolumeSelector{Partition: &manifest.PartitionSelector{}},
		Filesystem: "xfs",
	}}}}
	desired := current
	desired.Node.Kernel = manifest.KernelConfig{}
	desired.Node.HostConfiguration = manifest.HostConfiguration{}
	desired.Node.SystemExtensions = []manifest.SystemExtension{}
	desired.Install.Volumes = []manifest.Volume{}

	data, err := RenderNodeConfigurationChange(RenderNodeRequest{
		NodeName:       "worker-1",
		Manifest:       desired,
		SourceID:       "lab",
		DesiredVersion: "5",
	})
	if err != nil {
		t.Fatalf("RenderNodeConfigurationChange() error = %v", err)
	}
	request, err := DecodeNodeConfigurationChange(strings.NewReader(string(data)), TrustedBundleRequest{
		NodeName:        "worker-1",
		CurrentManifest: current,
	})
	if err != nil {
		t.Fatalf("DecodeNodeConfigurationChange() error = %v", err)
	}
	merged, changes, _, _, err := mergeRuntimeConfig(request)
	if err != nil {
		t.Fatalf("mergeRuntimeConfig() error = %v", err)
	}
	if len(merged.Node.Kernel.CommandLine) != 0 ||
		!merged.Node.HostConfiguration.IsZero() ||
		len(merged.Node.SystemExtensions) != 0 ||
		len(merged.Install.Volumes) != 0 {
		t.Fatalf("cleared manifest = %#v", merged)
	}
	domains := map[string]bool{}
	for _, change := range changes {
		domains[change.Domain] = true
	}
	for _, domain := range []string{DomainKernelCommandLine, DomainHostConfiguration, DomainSystemExtensions, DomainVolumes} {
		if !domains[domain] {
			t.Fatalf("changed domains = %#v, missing %s", domains, domain)
		}
	}
}

// releasedNodeConfigurationChange is the request schema of agents released
// before system extension policy and admissions, which decode strictly.
type releasedNodeConfigurationChange struct {
	APIVersion string                          `yaml:"apiVersion"`
	Kind       string                          `yaml:"kind"`
	Metadata   nodeConfigurationChangeMetadata `yaml:"metadata"`
	Apply      Apply                           `yaml:"apply"`
	Spec       struct {
		SystemExtensionSelections *[]systemextensionbundle.Selection  `yaml:"systemExtensionSelections,omitempty"`
		ClusterDefaults           nodeConfigurationOverlay            `yaml:"clusterDefaults,omitempty"`
		SystemRoleOverrides       map[string]nodeConfigurationOverlay `yaml:"systemRoleOverrides,omitempty"`
		NodeOverrides             map[string]nodeConfigurationOverlay `yaml:"nodeOverrides,omitempty"`
		KubeadmConfigs            map[string]inlineKubeadmConfig      `yaml:"kubeadmConfigs,omitempty"`
		SystemExtensionPayloads   []SystemExtensionPayload            `yaml:"systemExtensionPayloads,omitempty"`
	} `yaml:"spec"`
}

func TestRenderedRequestReadableByReleasedAgent(t *testing.T) {
	for _, tc := range []struct {
		name       string
		policy     extensionprovenance.Policy
		admissions []extensionprovenance.Record
	}{
		{name: "absent"},
		{name: "explicit defaults", policy: extensionprovenance.Policy{Provenance: extensionprovenance.Report, Sources: []extensionprovenance.Source{}}, admissions: []extensionprovenance.Record{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := RenderNodeConfigurationChange(extensionPolicyRender(tc.policy, tc.admissions, false))
			if err != nil {
				t.Fatal(err)
			}

			var released releasedNodeConfigurationChange
			decoder := yaml.NewDecoder(bytes.NewReader(data))
			decoder.KnownFields(true)
			if err := decoder.Decode(&released); err != nil {
				t.Fatalf("released agent refuses request: %v\n%s", err, data)
			}
		})
	}
}

func TestRenderRefusesExtensionAdmissionForReleasedAgent(t *testing.T) {
	for _, tc := range []struct {
		name       string
		policy     extensionprovenance.Policy
		admissions []extensionprovenance.Record
	}{
		{name: "required", policy: extensionprovenance.Policy{Provenance: extensionprovenance.Required}},
		{name: "sources", policy: extensionprovenance.Policy{Sources: []extensionprovenance.Source{{Repository: "registry.example/driver", GitHub: "team/driver"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := RenderNodeConfigurationChange(extensionPolicyRender(tc.policy, tc.admissions, false))
			if err == nil || !strings.Contains(err.Error(), "upgrade cp-1 to a release that supports extension admission first") {
				t.Fatalf("render error = %v, want upgrade guidance naming cp-1", err)
			}
		})
	}
}

func TestRenderSendsDefaultExtensionPolicyToAdmissionAgent(t *testing.T) {
	data, err := RenderNodeConfigurationChange(extensionPolicyRender(extensionprovenance.Policy{}, nil, true))
	if err != nil {
		t.Fatal(err)
	}

	var document struct {
		Spec map[string]any `yaml:"spec"`
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	if got, want := document.Spec["systemExtensionPolicy"], map[string]any{"provenance": "report"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("systemExtensionPolicy = %#v, want %#v\n%s", got, want, data)
	}
	if got, ok := document.Spec["systemExtensionAdmissions"].([]any); !ok || len(got) != 0 {
		t.Fatalf("systemExtensionAdmissions = %#v, want an empty list\n%s", document.Spec["systemExtensionAdmissions"], data)
	}
}

func TestRenderOmitsRecordsForReleasedAgentUnderDefaultPolicy(t *testing.T) {
	records := []extensionprovenance.Record{{Repository: "registry.example/driver"}}
	data, err := RenderNodeConfigurationChange(extensionPolicyRender(extensionprovenance.Policy{}, records, false))
	if err != nil {
		t.Fatal(err)
	}
	// A released agent refuses both fields.
	for _, field := range []string{"systemExtensionPolicy", "systemExtensionAdmissions"} {
		if strings.Contains(string(data), field) {
			t.Fatalf("released agent is sent %s:\n%s", field, data)
		}
	}
}

func extensionPolicyRender(policy extensionprovenance.Policy, admissions []extensionprovenance.Record, extensionAdmission bool) RenderNodeRequest {
	return RenderNodeRequest{
		NodeName: "cp-1", SourceID: "lab", DesiredVersion: "2",
		Manifest: manifest.Manifest{Node: manifest.NodeConfig{
			Identity:              manifest.NodeIdentity{Hostname: "cp-1"},
			SystemRole:            "control-plane",
			SystemExtensionPolicy: policy,
		}},
		SystemExtensionAdmissions: admissions,
		ExtensionAdmission:        extensionAdmission,
	}
}

// An agent that reads the setting always receives it, so that dropping a
// provider reverts it there. An older agent refuses the field.
func TestRenderTimeProvider(t *testing.T) {
	for _, test := range []struct {
		name      string
		provider  string
		supported bool
		want      any
		refused   bool
	}{
		{name: "provider", provider: "chronyd.service", supported: true, want: map[string]any{"provider": "chronyd.service"}},
		{name: "unset", supported: true, want: map[string]any{}},
		{name: "unset for an older agent"},
		{name: "timesyncd for an older agent", provider: "systemd-timesyncd.service"},
		{name: "provider for an older agent", provider: "chronyd.service", refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := extensionPolicyRender(extensionprovenance.Policy{}, nil, false)
			request.Manifest.Node.TimeSync.Provider = test.provider
			request.TimeSyncProvider = test.supported

			data, err := RenderNodeConfigurationChange(request)

			if test.refused {
				if err == nil || !strings.Contains(err.Error(), "upgrade cp-1 to a release that supports it first") {
					t.Fatalf("render error = %v, want upgrade guidance naming cp-1", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var document struct {
				Spec struct {
					NodeOverrides map[string]map[string]any `yaml:"nodeOverrides"`
				} `yaml:"spec"`
			}
			if err := yaml.Unmarshal(data, &document); err != nil {
				t.Fatal(err)
			}
			if got := document.Spec.NodeOverrides["cp-1"]["timeSync"]; !reflect.DeepEqual(got, test.want) {
				t.Fatalf("timeSync = %#v, want %#v\n%s", got, test.want, data)
			}
		})
	}
}
