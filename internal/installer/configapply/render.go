package configapply

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/apiproxy"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/controlplaneendpoint"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"gopkg.in/yaml.v3"
)

// OperationKindExtensionAdmission is advertised by agents that read
// systemExtensionPolicy and systemExtensionAdmissions in a node configuration
// change. Released agents decode requests strictly and refuse both fields.
const OperationKindExtensionAdmission = "extension-admission/v1"

// OperationKindEncryptedVolumes is advertised by agents that create and
// unlock encrypted data volumes.
const OperationKindEncryptedVolumes = "encrypted-volumes/v1"

// OperationKindTimeSyncProvider is advertised by agents that read timeSync in
// a node configuration change. Released agents decode requests strictly and
// refuse the field.
const OperationKindTimeSyncProvider = "time-sync-provider/v1"

type RenderNodeRequest struct {
	SystemExtensionSelections *[]systemextensionbundle.Selection
	// SystemExtensionBundles is the content of selections, keyed by bundle
	// reference, for a preparation that cannot reach their registries.
	SystemExtensionBundles    map[string]payloadbundle.Supplied
	NodeName                  string
	Manifest                  manifest.Manifest
	Kubeadm                   kubeadmconfig.NodeInput
	SourceID                  string
	DesiredVersion            string
	ApplyMode                 string
	KubeadmOnly               bool
	SystemExtensionPayloads   []SystemExtensionPayload
	SystemExtensionAdmissions []extensionprovenance.Record
	APIProxy                  apiproxy.Config
	// ExtensionAdmission, StorageEncryption and TimeSyncProvider record what
	// the receiving agent advertises; ForAgent and ForThisRelease set them.
	ExtensionAdmission bool
	StorageEncryption  bool
	TimeSyncProvider   bool
}

// ForAgent limits the rendering to what an agent that advertises
// operationKinds reads and can carry out.
func (r *RenderNodeRequest) ForAgent(operationKinds []string) {
	r.ExtensionAdmission = slices.Contains(operationKinds, OperationKindExtensionAdmission)
	r.StorageEncryption = slices.Contains(operationKinds, OperationKindEncryptedVolumes)
	r.TimeSyncProvider = slices.Contains(operationKinds, OperationKindTimeSyncProvider)
}

// ForThisRelease renders for an agent of this release, when there is no node
// to ask.
func (r *RenderNodeRequest) ForThisRelease() {
	r.ForAgent([]string{OperationKindExtensionAdmission, OperationKindEncryptedVolumes, OperationKindTimeSyncProvider})
}

type renderedNodeConfigurationChange struct {
	APIVersion string                              `yaml:"apiVersion"`
	Kind       string                              `yaml:"kind"`
	Metadata   renderedNodeConfigurationMetadata   `yaml:"metadata"`
	Apply      Apply                               `yaml:"apply"`
	Spec       renderedNodeConfigurationChangeSpec `yaml:"spec"`
}

type renderedNodeConfigurationMetadata struct {
	SourceID       string `yaml:"sourceID"`
	DesiredVersion string `yaml:"desiredVersion"`
}

type renderedNodeConfigurationChangeSpec struct {
	SystemExtensionSelections *[]systemextensionbundle.Selection          `yaml:"systemExtensionSelections,omitempty"`
	NodeOverrides             map[string]renderedNodeConfigurationOverlay `yaml:"nodeOverrides"`
	KubeadmConfigs            map[string]inlineKubeadmConfig              `yaml:"kubeadmConfigs,omitempty"`
	SystemExtensionPayloads   []SystemExtensionPayload                    `yaml:"systemExtensionPayloads,omitempty"`
	SystemExtensionAdmissions *admissionRecords                           `yaml:"systemExtensionAdmissions,omitempty"`
	SystemExtensionPolicy     *renderedExtensionPolicy                    `yaml:"systemExtensionPolicy,omitempty"`
	SystemExtensionBundles    []suppliedExtensionBundle                   `yaml:"systemExtensionBundles,omitempty"`
}

// renderedExtensionPolicy drops Policy's IsZero, which omitempty would
// consult, so the default policy is still rendered explicitly.
type renderedExtensionPolicy extensionprovenance.Policy

type renderedNodeConfigurationOverlay struct {
	ExternalEndpoint     *string                      `yaml:"externalEndpoint,omitempty"`
	GenerationRetention  *generation.Retention        `yaml:"generationRetention"`
	Identity             *renderedNodeIdentity        `yaml:"identity,omitempty"`
	SystemRole           string                       `yaml:"systemRole,omitempty"`
	Kernel               *manifest.KernelConfig       `yaml:"kernel"`
	HostConfiguration    *manifest.HostConfiguration  `yaml:"hostConfiguration"`
	TimeSync             *manifest.TimeSync           `yaml:"timeSync,omitempty"`
	SystemExtensions     *[]manifest.SystemExtension  `yaml:"systemExtensions,omitempty"`
	Volumes              *[]manifest.Volume           `yaml:"volumes"`
	Kubernetes           *manifest.KubernetesConfig   `yaml:"kubernetes,omitempty"`
	ControlPlaneEndpoint *controlPlaneEndpointOverlay `yaml:"controlPlaneEndpoint,omitempty"`
	APIProxy             *apiproxy.Config             `yaml:"apiProxy,omitempty"`
	KubernetesMetadata   *kubernetesMetadata          `yaml:"kubernetesMetadata,omitempty"`
}

type renderedNodeIdentity struct {
	Hostname       string   `yaml:"hostname"`
	AuthorizedKeys []string `yaml:"authorizedKeys"`
}

func RenderNodeConfigurationChange(request RenderNodeRequest) ([]byte, error) {
	nodeName := strings.TrimSpace(request.NodeName)
	if nodeName == "" {
		return nil, fmt.Errorf("selected node name is required")
	}
	sourceID, err := cleanAuditSegment("sourceID", request.SourceID)
	if err != nil {
		return nil, err
	}
	desiredVersion, err := cleanDesiredVersion(request.DesiredVersion)
	if err != nil {
		return nil, err
	}
	applyMode, err := normalizeRequestedMode(request.ApplyMode)
	if err != nil {
		return nil, err
	}

	node := request.Manifest.Node
	if node.GenerationRetention == nil {
		node.GenerationRetention = &generation.Retention{}
	}
	systemExtensions := slices.Clone(node.SystemExtensions)
	volumes := slices.Clone(request.Manifest.Install.Volumes)
	kernel := manifest.KernelConfig{CommandLine: slices.Clone(node.Kernel.CommandLine)}
	kubeadmConfigs, err := renderKubeadmConfigs(node.Kubernetes.Kubeadm.ConfigRef, request.Kubeadm)
	if err != nil {
		return nil, err
	}
	overlay := renderedNodeConfigurationOverlay{
		Identity: &renderedNodeIdentity{
			Hostname:       node.Identity.Hostname,
			AuthorizedKeys: slices.Clone(node.Identity.SSH.AuthorizedKeys),
		},
		SystemRole:           node.SystemRole,
		Kernel:               &kernel,
		HostConfiguration:    &node.HostConfiguration,
		GenerationRetention:  node.GenerationRetention,
		SystemExtensions:     &systemExtensions,
		Volumes:              &volumes,
		Kubernetes:           &node.Kubernetes,
		ControlPlaneEndpoint: renderedControlPlaneEndpoint(node.ControlPlaneEndpoint),
	}
	if !request.APIProxy.IsZero() {
		config, err := apiproxy.Normalize(request.APIProxy)
		if err != nil {
			return nil, fmt.Errorf("API proxy: %w", err)
		}
		overlay.APIProxy = &config
	}
	if request.KubeadmOnly {
		overlay = renderedNodeConfigurationOverlay{Kubernetes: &node.Kubernetes}
	}
	if node.Bootstrap != nil && (len(node.Bootstrap.Labels) > 0 || len(node.Bootstrap.Taints) > 0) {
		overlay.KubernetesMetadata = &kubernetesMetadata{Labels: node.Bootstrap.Labels, Taints: node.Bootstrap.Taints}
	}
	if node.Kubernetes.External && node.Bootstrap != nil {
		endpoint := node.Bootstrap.ControlPlaneEndpoint
		overlay.ExternalEndpoint = &endpoint
	}
	if request.SystemExtensionSelections != nil {
		if len(node.SystemExtensions) != 0 || len(request.SystemExtensionPayloads) != 0 {
			return nil, fmt.Errorf("extension selections cannot be rendered with resolved artifacts")
		}
		if len(*request.SystemExtensionSelections) == 0 {
			empty := []manifest.SystemExtension{}
			overlay.SystemExtensions = &empty
			request.SystemExtensionSelections = nil
		} else {
			overlay.SystemExtensions = nil
		}
	}
	if len(request.SystemExtensionBundles) != 0 && request.SystemExtensionSelections == nil {
		return nil, fmt.Errorf("system extension bundles require extension selections")
	}
	document := renderedNodeConfigurationChange{
		APIVersion: NodeConfigurationChangeAPIVersion,
		Kind:       NodeConfigurationChangeKind,
		Metadata: renderedNodeConfigurationMetadata{
			SourceID:       sourceID,
			DesiredVersion: desiredVersion,
		},
		Apply: Apply{Mode: applyMode},
		Spec: renderedNodeConfigurationChangeSpec{
			SystemExtensionSelections: request.SystemExtensionSelections,
			KubeadmConfigs:            kubeadmConfigs,
			SystemExtensionPayloads:   slices.Clone(request.SystemExtensionPayloads),
			SystemExtensionBundles:    renderSuppliedBundles(request.SystemExtensionBundles),
			NodeOverrides: map[string]renderedNodeConfigurationOverlay{
				nodeName: overlay,
			},
		},
	}
	if !request.KubeadmOnly {
		if err := renderTimeSync(document.Spec.NodeOverrides, nodeName, node, request.TimeSyncProvider); err != nil {
			return nil, err
		}
		if err := checkVolumeEncryption(nodeName, volumes, request.StorageEncryption); err != nil {
			return nil, err
		}
		if err := renderExtensionAdmission(&document.Spec, nodeName, node.SystemExtensionPolicy, request.SystemExtensionAdmissions, request.ExtensionAdmission); err != nil {
			return nil, err
		}
	}
	data, err := yaml.Marshal(document)
	if err != nil {
		return nil, fmt.Errorf("marshal node configuration change: %w", err)
	}
	return data, nil
}

// renderTimeSync owns which agents receive the time service setting. An agent
// that advertises OperationKindTimeSyncProvider always receives it, so
// dropping the provider reverts it there. A released agent refuses the field,
// so it receives none and cannot be asked for a provider.
func renderTimeSync(overrides map[string]renderedNodeConfigurationOverlay, nodeName string, node manifest.NodeConfig, supported bool) error {
	if !supported {
		if len(node.Replacers()) == 0 {
			return nil
		}
		return fmt.Errorf("node %s does not support timeSync.provider; upgrade %s to a release that supports it first, then apply this configuration", nodeName, nodeName)
	}
	overlay := overrides[nodeName]
	overlay.TimeSync = &node.TimeSync
	overrides[nodeName] = overlay
	return nil
}

// renderSuppliedBundles orders the content so that equal inputs render equally.
func renderSuppliedBundles(bundles map[string]payloadbundle.Supplied) []suppliedExtensionBundle {
	var rendered []suppliedExtensionBundle
	for _, reference := range slices.Sorted(maps.Keys(bundles)) {
		bundle := suppliedExtensionBundle{
			Reference: reference,
			Manifest:  bundles[reference].Manifest,
		}
		for _, digest := range slices.Sorted(maps.Keys(bundles[reference].Blobs)) {
			bundle.Blobs = append(bundle.Blobs, suppliedBlob{
				Digest: digest,
				Data:   bundles[reference].Blobs[digest],
			})
		}
		rendered = append(rendered, bundle)
	}
	return rendered
}

// renderExtensionAdmission owns which agents receive the extension policy and
// admissions. An agent that advertises OperationKindExtensionAdmission always
// receives both, so dropping a policy reverts it there. A released agent
// refuses both fields, so it receives neither. Under the default policy that
// loses only the records, which it could not store; a node refuses nothing on
// them but an invalid verdict, which the workstation has already refused.
func renderExtensionAdmission(spec *renderedNodeConfigurationChangeSpec, nodeName string, policy extensionprovenance.Policy, admissions []extensionprovenance.Record, supported bool) error {
	if !supported {
		if policy.IsZero() {
			return nil
		}
		return fmt.Errorf("node %s does not support extension admission, which this configuration's systemExtensionPolicy or extension admission records require; upgrade %s to a release that supports extension admission first, then apply this configuration", nodeName, nodeName)
	}
	if policy.Provenance == "" {
		policy.Provenance = extensionprovenance.Report
	}
	records := admissionRecords(slices.Clone(admissions))
	if records == nil {
		records = admissionRecords{}
	}
	rendered := renderedExtensionPolicy(policy)
	spec.SystemExtensionPolicy = &rendered
	spec.SystemExtensionAdmissions = &records
	return nil
}

// checkVolumeEncryption owns which agents receive encrypted volumes. An agent
// that does not advertise OperationKindEncryptedVolumes can neither create nor
// unlock one.
func checkVolumeEncryption(nodeName string, volumes []manifest.Volume, supported bool) error {
	if supported {
		return nil
	}
	var names []string
	for _, volume := range volumes {
		if volume.Encrypted() {
			names = append(names, volume.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("node %s runs a KatlOS release that cannot encrypt data volumes, which volume %s requires; upgrade it to the release matching this katlctl with 'katlctl node upgrade %s --config CLUSTER.yaml --version VERSION' without --apply-config, then apply this configuration with 'katlctl cluster apply --config CLUSTER.yaml --node %s', or remove encryption from the volume", nodeName, strings.Join(names, ", "), nodeName, nodeName)
}

func renderedControlPlaneEndpoint(config *controlplaneendpoint.Config) *controlPlaneEndpointOverlay {
	return &controlPlaneEndpointOverlay{Managed: config != nil, Config: config}
}

func renderKubeadmConfigs(ref string, input kubeadmconfig.NodeInput) (map[string]inlineKubeadmConfig, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || input.IsZero() {
		return nil, nil
	}
	if input.Name() != ref {
		return nil, fmt.Errorf("selected kubeadm config %q was not resolved", ref)
	}
	plan := input.Plan()
	patches := make(map[string]string, len(plan.Patches))
	for _, patch := range plan.Patches {
		name, err := plan.PatchRelativePath(patch)
		if err != nil {
			return nil, err
		}
		if _, exists := patches[name]; exists {
			return nil, fmt.Errorf("selected kubeadm config %q contains duplicate patch name %q", ref, name)
		}
		patches[name] = string(patch.Content)
	}
	if len(patches) == 0 {
		patches = nil
	}
	return map[string]inlineKubeadmConfig{
		ref: {Config: string(plan.Config.Content), Patches: patches, NodeLocalKubelet: plan.NodeLocalKubelet, SharedKubeletBase: plan.SharedKubeletBase},
	}, nil
}
