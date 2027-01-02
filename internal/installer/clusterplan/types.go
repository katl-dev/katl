package clusterplan

import (
	"github.com/katl-dev/katl/internal/apiproxy"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/confext"
	"github.com/katl-dev/katl/internal/installer/controlplaneendpoint"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/sysextcatalog"
)

const (
	APIVersion = "cluster.katl.dev/v1alpha1"
	Kind       = "ClusterPlan"
)

type Config struct {
	APIVersion string   `yaml:"apiVersion" json:"apiVersion"`
	Kind       string   `yaml:"kind" json:"kind"`
	Metadata   Metadata `yaml:"metadata" json:"metadata"`
	Spec       Spec     `yaml:"spec" json:"spec"`
}

type Metadata struct {
	Name string `yaml:"name" json:"name"`
}

type Spec struct {
	SystemExtensionPolicy extensionprovenance.Policy   `yaml:"systemExtensionPolicy,omitempty" json:"systemExtensionPolicy,omitzero"`
	ControlPlaneEndpoint  *controlplaneendpoint.Config `yaml:"controlPlaneEndpoint,omitempty" json:"controlPlaneEndpoint,omitempty"`
	Kubernetes            KubernetesSelection          `yaml:"kubernetes" json:"kubernetes"`
	KatlosImage           manifest.KatlosImage         `yaml:"katlosImage" json:"katlosImage"`
	WipeTarget            bool                         `yaml:"wipeTarget" json:"wipeTarget"`
	Defaults              NodeLayer                    `yaml:"defaults,omitempty" json:"defaults,omitempty"`
	Nodes                 []Node                       `yaml:"nodes" json:"nodes"`
}

type KubernetesSelection struct {
	ExternalEndpoint string `yaml:"externalEndpoint,omitempty" json:"externalEndpoint,omitempty"`
	PayloadVersion   string `yaml:"payloadVersion,omitempty" json:"payloadVersion,omitempty"`
	CatalogRef       string `yaml:"catalogRef,omitempty" json:"catalogRef,omitempty"`
	BundleSource     string `yaml:"bundleSource,omitempty" json:"bundleSource,omitempty"`
	BundleRef        string `yaml:"bundleRef,omitempty" json:"bundleRef,omitempty"`
}

type Node struct {
	Name       string               `yaml:"name" json:"name"`
	SystemRole inventory.SystemRole `yaml:"systemRole" json:"systemRole"`
	Overrides  NodeLayer            `yaml:"overrides,omitempty" json:"overrides,omitempty"`
}

type NodeLayer struct {
	GenerationRetention *generation.Retention      `json:"generationRetention,omitempty" yaml:"generationRetention,omitempty"`
	TimeSync            *manifest.TimeSync         `json:"timeSync,omitempty" yaml:"timeSync,omitempty"`
	Hostname            string                     `yaml:"hostname,omitempty" json:"hostname,omitempty"`
	SSH                 manifest.SSHIdentity       `yaml:"ssh,omitempty" json:"ssh,omitempty"`
	Kernel              *manifest.KernelConfig     `yaml:"kernel,omitempty" json:"kernel,omitempty"`
	HostConfiguration   manifest.HostConfiguration `yaml:"hostConfiguration,omitempty" json:"hostConfiguration,omitempty"`
	SystemExtensions    []manifest.SystemExtension `yaml:"systemExtensions,omitempty" json:"systemExtensions,omitempty"`
	Install             InstallLayer               `yaml:"install,omitempty" json:"install,omitempty"`
	Kubernetes          KubernetesLayer            `yaml:"kubernetes,omitempty" json:"kubernetes,omitempty"`
	Bootstrap           BootstrapLayer             `yaml:"bootstrap,omitempty" json:"bootstrap,omitempty"`
}

type InstallLayer struct {
	TargetDisk         *manifest.DiskSelector `yaml:"targetDisk,omitempty" json:"targetDisk,omitempty"`
	TargetDiskDefaults *manifest.DiskSelector `yaml:"targetDiskDefaults,omitempty" json:"targetDiskDefaults,omitempty"`
	State              manifest.StateConfig   `yaml:"state,omitempty" json:"state,omitzero"`
	Volumes            []manifest.Volume      `yaml:"volumes,omitempty" json:"volumes,omitempty"`
}

type KubernetesLayer struct {
	Address          string               `yaml:"address,omitempty" json:"address,omitempty"`
	KubeadmConfigRef string               `yaml:"kubeadmConfigRef,omitempty" json:"kubeadmConfigRef,omitempty"`
	NodeLabels       map[string]string    `yaml:"nodeLabels,omitempty" json:"nodeLabels,omitempty"`
	NodeTaints       []manifest.NodeTaint `yaml:"nodeTaints,omitempty" json:"nodeTaints,omitempty"`
}

type BootstrapLayer struct {
	Address string           `yaml:"address,omitempty" json:"address,omitempty"`
	Access  inventory.Access `yaml:"access,omitempty" json:"access,omitempty"`
}

type CompileRequest struct {
	Config                     Config
	KubeadmConfigs             map[string]kubeadmconfig.Plan
	KubernetesCatalog          sysextcatalog.Catalog
	KubernetesArtifactBasePath string
	KubernetesActivationPath   string
	AddressOverrides           map[string]string
	ManagementIdentities       map[string]manifest.ManagementIdentity
}

type Plan struct {
	ControlPlaneEndpoint   string                      `json:"controlPlaneEndpoint,omitempty"`
	EndpointPlan           *controlplaneendpoint.Plan  `json:"endpointPlan,omitempty"`
	KubernetesVersion      string                      `json:"kubernetesVersion,omitempty"`
	KubernetesCatalogRef   string                      `json:"kubernetesCatalogRef,omitempty"`
	KubernetesBundleSource string                      `json:"kubernetesBundleSource,omitempty"`
	KubernetesBundleRef    string                      `json:"kubernetesBundleRef,omitempty"`
	KubernetesSysext       *generation.ExtensionRef    `json:"kubernetesSysext,omitempty"`
	KatlosImage            manifest.KatlosImage        `json:"katlosImage"`
	Nodes                  []NodeMaterial              `json:"nodes"`
	BootstrapInventory     inventory.Inventory         `json:"bootstrapInventory"`
	AddressOverrides       []inventory.AddressOverride `json:"addressOverrides,omitempty"`
	// Warnings describe accepted configuration that the operator should
	// correct.
	Warnings []Warning `json:"-"`
}

type NodeMaterial struct {
	Name                   string                   `json:"name"`
	SystemRole             inventory.SystemRole     `json:"systemRole"`
	BootstrapAddress       string                   `json:"bootstrapAddress,omitempty"`
	InstallManifest        manifest.Manifest        `json:"installManifest"`
	NativeEtcFiles         []confext.NativeEtcFile  `json:"nativeEtcFiles,omitempty"`
	APIProxy               apiproxy.Config          `json:"apiProxy,omitempty,omitzero"`
	KubeadmConfig          inventory.KubeadmConfig  `json:"kubeadmConfig,omitempty"`
	NodeLabels             map[string]string        `json:"nodeLabels,omitempty"`
	NodeTaints             []manifest.NodeTaint     `json:"nodeTaints,omitempty"`
	KubernetesVersion      string                   `json:"kubernetesVersion,omitempty"`
	KubernetesCatalogRef   string                   `json:"kubernetesCatalogRef,omitempty"`
	KubernetesBundleSource string                   `json:"kubernetesBundleSource,omitempty"`
	KubernetesBundleRef    string                   `json:"kubernetesBundleRef,omitempty"`
	KubernetesSysext       *generation.ExtensionRef `json:"kubernetesSysext,omitempty"`
}
