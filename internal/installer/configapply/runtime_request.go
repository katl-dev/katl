package configapply

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/katl-dev/katl/internal/apiproxy"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/controlplaneendpoint"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"gopkg.in/yaml.v3"
)

type nodeConfigurationChangeDocument struct {
	APIVersion string                          `json:"apiVersion" yaml:"apiVersion"`
	Kind       string                          `json:"kind" yaml:"kind"`
	Metadata   nodeConfigurationChangeMetadata `json:"metadata" yaml:"metadata"`
	Apply      Apply                           `json:"apply" yaml:"apply"`
	Spec       nodeConfigurationChangeSpec     `json:"spec" yaml:"spec"`
}

type nodeConfigurationChangeMetadata struct {
	SourceID       string `json:"sourceID" yaml:"sourceID"`
	DesiredVersion string `json:"desiredVersion" yaml:"desiredVersion"`
}

type nodeConfigurationChangeSpec struct {
	SystemExtensionSelections *[]systemextensionbundle.Selection  `json:"systemExtensionSelections,omitempty" yaml:"systemExtensionSelections,omitempty"`
	ClusterDefaults           nodeConfigurationOverlay            `json:"clusterDefaults,omitempty" yaml:"clusterDefaults,omitempty"`
	SystemRoleOverrides       map[string]nodeConfigurationOverlay `json:"systemRoleOverrides,omitempty" yaml:"systemRoleOverrides,omitempty"`
	NodeOverrides             map[string]nodeConfigurationOverlay `json:"nodeOverrides,omitempty" yaml:"nodeOverrides,omitempty"`
	KubeadmConfigs            map[string]inlineKubeadmConfig      `json:"kubeadmConfigs,omitempty" yaml:"kubeadmConfigs,omitempty"`
	SystemExtensionPayloads   []SystemExtensionPayload            `json:"systemExtensionPayloads,omitempty" yaml:"systemExtensionPayloads,omitempty"`
	SystemExtensionAdmissions admissionRecords                    `json:"systemExtensionAdmissions,omitempty" yaml:"systemExtensionAdmissions,omitempty"`
	SystemExtensionPolicy     *extensionprovenance.Policy         `json:"systemExtensionPolicy,omitempty" yaml:"systemExtensionPolicy,omitempty"`
	SystemExtensionBundles    []suppliedExtensionBundle           `json:"systemExtensionBundles,omitempty" yaml:"systemExtensionBundles,omitempty"`
}

// Admission records use the contract's JSON field names and scalar base64
// evidence in YAML too, so evidence does not expand into one node per byte.
type admissionRecords []extensionprovenance.Record

func (records admissionRecords) MarshalYAML() (any, error) {
	data, err := json.Marshal(records)
	if err != nil {
		return nil, err
	}
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		return nil, err
	}
	return node.Content[0], nil
}

func (records *admissionRecords) UnmarshalYAML(node *yaml.Node) error {
	var value []map[string]any
	if err := node.Decode(&value); err != nil {
		return err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(records)
}

type SystemExtensionPayload struct {
	Ref  manifest.SystemExtensionPayloadRef `json:"ref" yaml:"ref"`
	Data payloadData                        `json:"data" yaml:"data"`
	// BundleManifest is set only for a selection that CarriedManifest names.
	BundleManifest string `json:"bundleManifest,omitempty" yaml:"bundleManifest,omitempty"`
}

// Encode native images as one scalar, not one YAML node per byte. The latter
// consumes memory proportional to millions of parser nodes during preparation.
type payloadData []byte

func (data payloadData) MarshalYAML() (any, error) {
	return base64.StdEncoding.EncodeToString(data), nil
}

func (data *payloadData) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return fmt.Errorf("system extension payload data must be a base64 string")
	}
	decoded, err := base64.StdEncoding.DecodeString(node.Value)
	if err != nil {
		return fmt.Errorf("decode system extension payload data: %w", err)
	}
	*data = decoded
	return nil
}

// suppliedExtensionBundle is the OCI content of one pinned explicit selection,
// for a preparation that cannot reach its registry. It is input only and never
// part of a frozen document.
type suppliedExtensionBundle struct {
	Reference string         `json:"reference" yaml:"reference"`
	Manifest  payloadData    `json:"manifest" yaml:"manifest"`
	Blobs     []suppliedBlob `json:"blobs" yaml:"blobs"`
}

type suppliedBlob struct {
	Digest string      `json:"digest" yaml:"digest"`
	Data   payloadData `json:"data" yaml:"data"`
}

type inlineKubeadmConfig struct {
	Config            string            `json:"config" yaml:"config"`
	Patches           map[string]string `json:"patches,omitempty" yaml:"patches,omitempty"`
	NodeLocalKubelet  bool              `json:"nodeLocalKubelet,omitempty" yaml:"nodeLocalKubelet,omitempty"`
	SharedKubeletBase bool              `json:"sharedKubeletBase,omitempty" yaml:"sharedKubeletBase,omitempty"`
}

type nodeConfigurationOverlay struct {
	ExternalEndpoint     *string                      `json:"externalEndpoint,omitempty" yaml:"externalEndpoint,omitempty"`
	GenerationRetention  *generation.Retention        `json:"generationRetention,omitempty" yaml:"generationRetention,omitempty"`
	Identity             *IdentityOverlay             `json:"identity,omitempty" yaml:"identity,omitempty"`
	SystemRole           string                       `json:"systemRole,omitempty" yaml:"systemRole,omitempty"`
	Kernel               *manifest.KernelConfig       `json:"kernel,omitempty" yaml:"kernel,omitempty"`
	HostConfiguration    *manifest.HostConfiguration  `json:"hostConfiguration,omitempty" yaml:"hostConfiguration,omitempty"`
	TimeSync             *manifest.TimeSync           `json:"timeSync,omitempty" yaml:"timeSync,omitempty"`
	SystemExtensions     *[]manifest.SystemExtension  `json:"systemExtensions,omitempty" yaml:"systemExtensions,omitempty"`
	Volumes              *[]manifest.Volume           `json:"volumes,omitempty" yaml:"volumes,omitempty"`
	Kubernetes           *manifest.KubernetesConfig   `json:"kubernetes,omitempty" yaml:"kubernetes,omitempty"`
	ControlPlaneEndpoint *controlPlaneEndpointOverlay `json:"controlPlaneEndpoint,omitempty" yaml:"controlPlaneEndpoint,omitempty"`
	APIProxy             *apiproxy.Config             `json:"apiProxy,omitempty" yaml:"apiProxy,omitempty"`
	KubernetesMetadata   *kubernetesMetadata          `json:"kubernetesMetadata,omitempty" yaml:"kubernetesMetadata,omitempty"`
	LivePreflight        map[string]bool              `json:"livePreflight,omitempty" yaml:"livePreflight,omitempty"`
}

type controlPlaneEndpointOverlay struct {
	Managed bool                         `json:"managed" yaml:"managed"`
	Config  *controlplaneendpoint.Config `json:"config,omitempty" yaml:"config,omitempty"`
}

func DecodeNodeConfigurationChange(reader io.Reader, base TrustedBundleRequest) (TrustedBundleRequest, error) {
	document, err := decodeNodeConfigurationChange(reader)
	if err != nil {
		return TrustedBundleRequest{}, err
	}
	if document.Spec.SystemExtensionSelections != nil {
		return TrustedBundleRequest{}, fmt.Errorf("system extension selections must be resolved before planning")
	}
	if document.Spec.SystemExtensionBundles != nil {
		return TrustedBundleRequest{}, fmt.Errorf("system extension bundles must be resolved before planning")
	}
	return document.request(base)
}

func decodeNodeConfigurationChange(reader io.Reader) (nodeConfigurationChangeDocument, error) {
	decoder := yaml.NewDecoder(reader)
	decoder.KnownFields(true)
	var document nodeConfigurationChangeDocument
	if err := decoder.Decode(&document); err != nil {
		return document, fmt.Errorf("decode node configuration change: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return document, fmt.Errorf("decode node configuration change: multiple YAML documents")
	}
	if document.APIVersion != NodeConfigurationChangeAPIVersion {
		return document, fmt.Errorf("apiVersion must be %s", NodeConfigurationChangeAPIVersion)
	}
	if document.Kind != NodeConfigurationChangeKind {
		return document, fmt.Errorf("kind must be %s", NodeConfigurationChangeKind)
	}
	if err := validateEndpointOverlays(document.Spec); err != nil {
		return document, err
	}
	return document, nil
}

func (document nodeConfigurationChangeDocument) request(base TrustedBundleRequest) (TrustedBundleRequest, error) {
	request := base
	request.SourceID = document.Metadata.SourceID
	request.DesiredVersion = document.Metadata.DesiredVersion
	request.ApplyMode = document.Apply.Mode
	kubeadmConfigs, changedKubeadmConfigs, err := mergeInlineKubeadmConfigs(base.KubeadmConfigs, document.Spec.KubeadmConfigs)
	if err != nil {
		return TrustedBundleRequest{}, err
	}
	request.KubeadmConfigs = kubeadmConfigs
	request.inlineKubeadmRefs = nil
	for name := range document.Spec.KubeadmConfigs {
		if request.inlineKubeadmRefs == nil {
			request.inlineKubeadmRefs = map[string]struct{}{}
		}
		request.inlineKubeadmRefs[name] = struct{}{}
	}
	request.SystemExtensionPayloads = slices.Clone(document.Spec.SystemExtensionPayloads)
	request.SystemExtensionAdmissions = slices.Clone([]extensionprovenance.Record(document.Spec.SystemExtensionAdmissions))
	request.SystemExtensionPolicy = document.Spec.SystemExtensionPolicy
	request.ClusterDefaults = document.Spec.ClusterDefaults.nodeOverlay(changedKubeadmConfigs)
	request.SystemRoleOverrides = nodeOverlayMap(document.Spec.SystemRoleOverrides, changedKubeadmConfigs)
	request.NodeOverrides = nodeOverlayMap(document.Spec.NodeOverrides, changedKubeadmConfigs)
	return request, nil
}

func validateEndpointOverlays(spec nodeConfigurationChangeSpec) error {
	validate := func(path string, overlay nodeConfigurationOverlay) error {
		if overlay.KubernetesMetadata != nil && !strings.HasPrefix(path, "spec.nodeOverrides.") {
			return fmt.Errorf("%s.kubernetesMetadata is supported only in nodeOverrides", path)
		}
		endpoint := overlay.ControlPlaneEndpoint
		if endpoint == nil {
			return nil
		}
		if endpoint.Managed && endpoint.Config == nil {
			return fmt.Errorf("%s.controlPlaneEndpoint.config is required when managed is true", path)
		}
		if !endpoint.Managed && endpoint.Config != nil {
			return fmt.Errorf("%s.controlPlaneEndpoint.config must be omitted when managed is false", path)
		}
		return nil
	}
	if err := validate("spec.clusterDefaults", spec.ClusterDefaults); err != nil {
		return err
	}
	for name, overlay := range spec.SystemRoleOverrides {
		if err := validate("spec.systemRoleOverrides."+name, overlay); err != nil {
			return err
		}
	}
	for name, overlay := range spec.NodeOverrides {
		if err := validate("spec.nodeOverrides."+name, overlay); err != nil {
			return err
		}
	}
	return nil
}

func ApplyNodeConfigurationChange(ctx context.Context, reader io.Reader, base TrustedBundleRequest) (TrustedBundleResult, error) {
	request, err := DecodeNodeConfigurationChange(reader, base)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	return ApplyTrustedBundle(ctx, request)
}

func nodeOverlayMap(overlays map[string]nodeConfigurationOverlay, changedConfigs map[string]struct{}) map[string]NodeOverlay {
	if len(overlays) == 0 {
		return nil
	}
	out := make(map[string]NodeOverlay, len(overlays))
	for name, overlay := range overlays {
		out[name] = overlay.nodeOverlay(changedConfigs)
	}
	return out
}

func (overlay nodeConfigurationOverlay) nodeOverlay(changedConfigs map[string]struct{}) NodeOverlay {
	kubeadmChanged := false
	if overlay.Kubernetes != nil {
		_, kubeadmChanged = changedConfigs[strings.TrimSpace(overlay.Kubernetes.Kubeadm.ConfigRef)]
	}
	nodeOverlay := NodeOverlay{
		ExternalEndpoint:    overlay.ExternalEndpoint,
		Identity:            overlay.Identity,
		SystemRole:          overlay.SystemRole,
		Kernel:              overlay.Kernel,
		GenerationRetention: overlay.GenerationRetention,
		HostConfiguration:   overlay.HostConfiguration,
		TimeSync:            overlay.TimeSync,
		SystemExtensions:    overlay.SystemExtensions,
		Volumes:             overlay.Volumes,
		Kubernetes:          overlay.Kubernetes,
		KubeadmChanged:      kubeadmChanged,
		LivePreflight:       overlay.LivePreflight,
		APIProxy:            overlay.APIProxy,
	}
	if overlay.KubernetesMetadata != nil {
		nodeOverlay.NodeLabels = overlay.KubernetesMetadata.Labels
		nodeOverlay.NodeTaints = overlay.KubernetesMetadata.Taints
	}
	if overlay.ControlPlaneEndpoint != nil {
		nodeOverlay.ControlPlaneEndpointSet = true
		nodeOverlay.ControlPlaneEndpoint = overlay.ControlPlaneEndpoint.Config
	}
	return nodeOverlay
}

// ValidateInlineKubeadmConfig uses the same typed input and planning rules as apply.
func ValidateInlineKubeadmConfig(name string, reader io.Reader) error {
	decoder := yaml.NewDecoder(reader)
	decoder.KnownFields(true)
	var input inlineKubeadmConfig
	if err := decoder.Decode(&input); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("inline kubeadm config must contain one YAML document")
	}
	_, _, err := mergeInlineKubeadmConfigs(nil, map[string]inlineKubeadmConfig{name: input})
	return err
}

func mergeInlineKubeadmConfigs(installed map[string]kubeadmconfig.Plan, inline map[string]inlineKubeadmConfig) (map[string]kubeadmconfig.Plan, map[string]struct{}, error) {
	if len(inline) == 0 {
		return installed, nil, nil
	}
	configs := make(map[string]kubeadmconfig.Plan, len(installed)+len(inline))
	changed := make(map[string]struct{}, len(inline))
	for name, plan := range installed {
		configs[name] = plan
	}
	names := make([]string, 0, len(inline))
	for name := range inline {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		input := inline[name]
		files := []kubeadmconfig.File{{
			RenderPath: kubeadmconfig.ConfigPath(name),
			Content:    []byte(input.Config),
		}}
		patchNames := make([]string, 0, len(input.Patches))
		for patchName := range input.Patches {
			patchNames = append(patchNames, patchName)
		}
		sort.Strings(patchNames)
		for _, patchName := range patchNames {
			// Validate before joining: cleaning could disguise a path outside patches.
			if patchName == "." || patchName == ".." || filepath.IsAbs(patchName) || filepath.Clean(patchName) != patchName || strings.HasPrefix(patchName, "../") || strings.ContainsRune(patchName, '\x00') {
				return nil, nil, fmt.Errorf("spec.kubeadmConfigs.%s.patches: %q must be a normalized relative path within patches", name, patchName)
			}
			if strings.TrimSpace(input.Patches[patchName]) == "" {
				return nil, nil, fmt.Errorf("spec.kubeadmConfigs.%s.patches: %q must contain kubeadm patch YAML", name, patchName)
			}
			files = append(files, kubeadmconfig.File{
				RenderPath: filepath.ToSlash(filepath.Join(kubeadmconfig.PatchesDir(name), patchName)),
				Content:    []byte(input.Patches[patchName]),
			})
		}
		plan, err := kubeadmconfig.PlanFromRenderedFiles(name, files)
		if err != nil {
			return nil, nil, fmt.Errorf("spec.kubeadmConfigs.%s: %w", name, err)
		}
		plan.NodeLocalKubelet = input.NodeLocalKubelet
		plan.SharedKubeletBase = input.SharedKubeletBase
		previous, exists := installed[name]
		if !exists || !kubeadmconfig.SameSharedConfig(previous, plan) {
			changed[name] = struct{}{}
		}
		configs[name] = plan
	}
	return configs, changed, nil
}
