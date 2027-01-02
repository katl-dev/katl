package configbundle

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/externalworker"
	installer "github.com/katl-dev/katl/internal/installer"
	"github.com/katl-dev/katl/internal/installer/clusterplan"
	"github.com/katl-dev/katl/internal/installer/controlplaneendpoint"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/kubernetesbundle"
	"github.com/katl-dev/katl/internal/installer/kubernetescompat"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/managementidentity"
	"gopkg.in/yaml.v3"
)

const (
	APIVersion = "config.katl.dev/v1alpha1"
	Kind       = "ClusterConfig"

	BundleManifestMediaType = "application/vnd.katl.config.bundle.v1+json"
	BundleArtifactType      = "application/vnd.katl.config.bundle.v1"

	DefaultKubernetesVersion = "v1.36.1"
)

type BuildRequest struct {
	Context                   context.Context
	ResolveSystemExtension    func(context.Context, systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error)
	SystemExtensionAdmissions map[string][]extensionprovenance.Record
	// ExtensionAdmitter makes PlanConfiguration and BuildArchive admit bundle
	// selections. Nil performs no admission. BuildArchive replaces
	// SystemExtensionAdmissions with the records it admits.
	ExtensionAdmitter ExtensionAdmitter
	SourcePath        string
	KatlctlVersion    string
	KatlctlCommit     string
	CreatedBy         string
	Planning          PlanningInputs
}

// PlanningInputs are operation-scoped mechanisms supplied by Katl, not
// operator-authored cluster intent.
type PlanningInputs struct {
	ExtensionLayoutURLs  map[string]string
	Nodes                []string
	ExtensionReleases    map[string]extensionrelease.Manifest
	KatlosImage          manifest.KatlosImage
	KubernetesBundle     string
	BootstrapAccess      map[string]inventory.Access
	ManagementIdentities map[string]manifest.ManagementIdentity
}

type Result struct {
	Digest      string
	Manifest    BundleManifest
	ArchiveSize int64
	Warnings    []CompilationWarning
	// SystemExtensionReport lists the admission of each selection, when
	// BuildArchive admitted them.
	SystemExtensionReport []ExtensionReportEntry
}

type CompilationWarning struct {
	Code           string `json:"code" yaml:"code"`
	Path           string `json:"path" yaml:"path"`
	Node           string `json:"node" yaml:"node"`
	Message        string `json:"message" yaml:"message"`
	SuggestedValue string `json:"suggestedValue,omitempty" yaml:"suggestedValue,omitempty"`
}

type SourceConfig struct {
	APIVersion string     `yaml:"apiVersion" json:"apiVersion"`
	Kind       string     `yaml:"kind" json:"kind"`
	Metadata   Metadata   `yaml:"metadata" json:"metadata"`
	Spec       SourceSpec `yaml:"spec" json:"spec"`
}

type Metadata struct {
	Name string `yaml:"name" json:"name"`
}

type SourceSpec struct {
	SystemExtensionPolicy    extensionprovenance.Policy        `yaml:"systemExtensionPolicy,omitempty" json:"systemExtensionPolicy,omitzero"`
	ManagementAuthentication managementidentity.Authentication `yaml:"managementAuthentication,omitempty" json:"managementAuthentication,omitempty"`
	ManagementIdentity       string                            `yaml:"managementIdentity,omitempty" json:"managementIdentity,omitempty"`
	ControlPlaneEndpoint     *controlplaneendpoint.Config      `yaml:"controlPlaneEndpoint,omitempty" json:"controlPlaneEndpoint,omitempty"`
	Kubernetes               SourceKubernetesCluster           `yaml:"kubernetes,omitempty" json:"kubernetes,omitempty"`
	Defaults                 SourceNodeLayer                   `yaml:"defaults,omitempty" json:"defaults,omitempty"`
	Nodes                    []SourceNode                      `yaml:"nodes" json:"nodes"`
}

type SourceNode struct {
	GenerationRetention *generation.Retention             `json:"generationRetention,omitempty" yaml:"generationRetention,omitempty"`
	TimeSync            *manifest.TimeSync                `json:"timeSync,omitempty" yaml:"timeSync,omitempty"`
	Name                string                            `yaml:"name" json:"name"`
	ControlPlane        bool                              `yaml:"controlPlane,omitempty" json:"controlPlane,omitempty"`
	Access              SourceAccess                      `yaml:"access,omitempty" json:"access,omitempty"`
	Kernel              *SourceKernelConfig               `yaml:"kernel,omitempty" json:"kernel,omitempty"`
	HostConfiguration   SourceHostConfiguration           `yaml:"hostConfiguration,omitempty" json:"hostConfiguration,omitempty"`
	SystemExtensions    Optional[[]SourceSystemExtension] `yaml:"systemExtensions,omitempty" json:"systemExtensions,omitzero"`
	Install             SourceInstallLayer                `yaml:"install,omitempty" json:"install,omitempty"`
	Storage             SourceStorageLayer                `yaml:"storage,omitempty" json:"storage,omitempty"`
	Kubernetes          SourceKubernetesLayer             `yaml:"kubernetes,omitempty" json:"kubernetes,omitempty"`
	Management          SourceManagementLayer             `yaml:"management,omitempty" json:"management,omitempty"`
}

type SourceNodeLayer struct {
	GenerationRetention *generation.Retention             `json:"generationRetention,omitempty" yaml:"generationRetention,omitempty"`
	TimeSync            *manifest.TimeSync                `json:"timeSync,omitempty" yaml:"timeSync,omitempty"`
	Access              SourceAccess                      `yaml:"access,omitempty" json:"access,omitempty"`
	Kernel              *SourceKernelConfig               `yaml:"kernel,omitempty" json:"kernel,omitempty"`
	HostConfiguration   SourceHostConfiguration           `yaml:"hostConfiguration,omitempty" json:"hostConfiguration,omitempty"`
	SystemExtensions    Optional[[]SourceSystemExtension] `yaml:"systemExtensions,omitempty" json:"systemExtensions,omitzero"`
	Install             SourceInstallLayer                `yaml:"install,omitempty" json:"install,omitempty"`
	Storage             SourceStorageLayer                `yaml:"storage,omitempty" json:"storage,omitempty"`
	Kubernetes          SourceKubernetesLayer             `yaml:"kubernetes,omitempty" json:"kubernetes,omitempty"`
}

type SourceManagementLayer struct {
	Address string `yaml:"address,omitempty" json:"address,omitempty"`
}

type SourceAccess struct {
	SSH SourceSSHAccess `yaml:"ssh,omitempty" json:"ssh,omitempty"`
}

type SourceSSHAccess struct {
	AuthorizedKeys Optional[[]string] `yaml:"authorizedKeys,omitempty" json:"authorizedKeys,omitzero"`
}

type SourceKernelConfig struct {
	CommandLine Optional[[]string] `yaml:"commandLine,omitempty" json:"commandLine,omitzero"`
}

type SourceHostConfiguration struct {
	EnabledUnits     Optional[[]string]                                  `yaml:"enabledUnits,omitempty" json:"enabledUnits,omitzero"`
	MaskedUnits      Optional[[]string]                                  `yaml:"maskedUnits,omitempty" json:"maskedUnits,omitzero"`
	PreservedNetdevs Optional[[]string]                                  `yaml:"preservedNetdevs,omitempty" json:"preservedNetdevs,omitzero"`
	Sysfs            Optional[[]SourceHostConfigurationSysfsSetting]     `yaml:"sysfs,omitempty" json:"sysfs,omitzero"`
	FileSets         Optional[map[string]SourceHostConfigurationFileSet] `yaml:"fileSets,omitempty" json:"fileSets,omitzero"`
	// SecretFiles keeps source references only: it is never resolved into the
	// bundle, so no bundle member or digest holds secret content.
	SecretFiles Optional[map[string]SourceHostConfigurationSecretSet] `yaml:"secretFiles,omitempty" json:"secretFiles,omitzero"`
}

type SourceHostConfigurationSecretSet struct {
	State string                              `yaml:"state,omitempty" json:"state,omitempty"`
	Files []SourceHostConfigurationSecretFile `yaml:"files,omitempty" json:"files,omitempty"`
}

type SourceHostConfigurationSecretFile struct {
	Name   string                              `yaml:"name" json:"name"`
	Source SourceHostConfigurationSecretSource `yaml:"source" json:"source"`
	Mode   string                              `yaml:"mode,omitempty" json:"mode,omitempty"`
}

type SourceHostConfigurationSecretSource struct {
	Env  string `yaml:"env,omitempty" json:"env,omitempty"`
	File string `yaml:"file,omitempty" json:"file,omitempty"`
}

type SourceHostConfigurationSysfsSetting struct {
	Path  string `yaml:"path" json:"path"`
	Value string `yaml:"value" json:"value"`
}

type SourceHostConfigurationFileSet struct {
	Directory   string                                  `yaml:"directory,omitempty" json:"directory,omitempty"`
	Destination string                                  `yaml:"destination,omitempty" json:"destination,omitempty"`
	State       string                                  `yaml:"state,omitempty" json:"state,omitempty"`
	Files       []manifest.HostConfigurationFile        `yaml:"files,omitempty" json:"files,omitempty"`
	OnChange    manifest.HostConfigurationNotifications `yaml:"onChange,omitempty" json:"onChange,omitempty"`
}

type SourceSystemExtension struct {
	Release       string                                `yaml:"release,omitempty" json:"release,omitempty"`
	State         string                                `yaml:"state,omitempty" json:"state,omitempty"`
	Bundle        string                                `yaml:"bundle,omitempty" json:"bundle,omitempty"`
	Configuration manifest.SystemExtensionConfiguration `yaml:"configuration,omitempty" json:"configuration,omitempty"`
	Units         []manifest.SystemExtensionUnit        `yaml:"units,omitempty" json:"units,omitempty"`
	resolved      *manifest.SystemExtension
}

type SourceInstallLayer struct {
	SystemDisk *SourceSystemDiskSelector `yaml:"systemDisk,omitempty" json:"systemDisk,omitempty"`
}

type SourceStorageLayer struct {
	State   manifest.StateConfig            `yaml:"state,omitempty" json:"state,omitzero"`
	Volumes Optional[[]SourceStorageVolume] `yaml:"volumes,omitempty" json:"volumes,omitzero"`
}

type SourceStorageVolume struct {
	Name       string                `yaml:"name" json:"name"`
	State      string                `yaml:"state,omitempty" json:"state,omitempty"`
	Selector   *SourceVolumeSelector `yaml:"selector,omitempty" json:"selector,omitempty"`
	Filesystem Optional[string]      `yaml:"filesystem,omitempty" json:"filesystem,omitzero"`
	Wipe       Optional[bool]        `yaml:"wipe,omitempty" json:"wipe,omitzero"`
	Encryption *manifest.Encryption  `yaml:"encryption,omitempty" json:"encryption,omitempty"`
}

type SourceVolumeSelector struct {
	Disk      *SourceDiskSelector      `yaml:"disk,omitempty" json:"disk,omitempty"`
	Partition *SourcePartitionSelector `yaml:"partition,omitempty" json:"partition,omitempty"`
}

type SourceDiskSelector struct {
	ByID       Optional[string] `yaml:"byID,omitempty" json:"byID,omitzero"`
	WWN        Optional[string] `yaml:"wwn,omitempty" json:"wwn,omitzero"`
	Serial     Optional[string] `yaml:"serial,omitempty" json:"serial,omitzero"`
	MinSizeMiB Optional[uint64] `yaml:"minSizeMiB,omitempty" json:"minSizeMiB,omitzero"`
}

// SourceSystemDiskSelector selects the system disk. Every set criterion must
// match, and together they must match exactly one whole disk.
type SourceSystemDiskSelector struct {
	ByID       Optional[string] `yaml:"byID,omitempty" json:"byID,omitzero"`
	WWN        Optional[string] `yaml:"wwn,omitempty" json:"wwn,omitzero"`
	Serial     Optional[string] `yaml:"serial,omitempty" json:"serial,omitzero"`
	ByPath     Optional[string] `yaml:"byPath,omitempty" json:"byPath,omitzero"`
	GPTGUID    Optional[string] `yaml:"gptGUID,omitempty" json:"gptGUID,omitzero"`
	Name       Optional[string] `yaml:"name,omitempty" json:"name,omitzero"`
	Model      Optional[string] `yaml:"model,omitempty" json:"model,omitzero"`
	Size       Optional[string] `yaml:"size,omitempty" json:"size,omitzero"`
	Type       Optional[string] `yaml:"type,omitempty" json:"type,omitzero"`
	MinSizeMiB Optional[uint64] `yaml:"minSizeMiB,omitempty" json:"minSizeMiB,omitzero"`
}

type SourcePartitionSelector struct {
	ByID           Optional[string] `yaml:"byID,omitempty" json:"byID,omitzero"`
	PartUUID       Optional[string] `yaml:"partUUID,omitempty" json:"partUUID,omitzero"`
	FilesystemUUID Optional[string] `yaml:"filesystemUUID,omitempty" json:"filesystemUUID,omitzero"`
	ByVolumeName   Optional[bool]   `yaml:"byVolumeName,omitempty" json:"byVolumeName,omitzero"`
}

type SourceKubernetesCluster struct {
	External *SourceExternalKubernetes `yaml:"external,omitempty" json:"external,omitempty"`
	Version  string                    `yaml:"version,omitempty" json:"version,omitempty"`
	Kubeadm  *SourceKubeadmInput       `yaml:"kubeadm,omitempty" json:"kubeadm,omitempty"`
}

type SourceExternalKubernetes struct {
	Endpoint string `yaml:"endpoint" json:"endpoint"`
}

type SourceKubeadmInput struct {
	ConfigFile string `yaml:"configFile,omitempty" json:"configFile,omitempty"`
	PatchesDir string `yaml:"patchesDir,omitempty" json:"patchesDir,omitempty"`
}

type SourceKubernetesLayer struct {
	Address string                         `yaml:"address,omitempty" json:"address,omitempty"`
	Labels  Optional[map[string]string]    `yaml:"labels,omitempty" json:"labels,omitzero"`
	Taints  Optional[[]manifest.NodeTaint] `yaml:"taints,omitempty" json:"taints,omitzero"`
	Kubelet *SourceKubeletConfig           `yaml:"kubelet,omitempty" json:"kubelet,omitempty"`
}

type SourceKubeletConfig struct {
	ConfigFile string `yaml:"configFile" json:"configFile"`
}

type BundleManifest struct {
	APIVersion          string        `json:"apiVersion"`
	Kind                string        `json:"kind"`
	ArtifactKind        string        `json:"artifactKind"`
	ArtifactVersion     string        `json:"artifactVersion"`
	BundleSchemaVersion int           `json:"bundleSchemaVersion"`
	ClusterName         string        `json:"clusterName"`
	CreatedAt           string        `json:"createdAt"`
	Compatibility       Compatibility `json:"compatibility"`
	Source              SourceRecord  `json:"source"`
	Cluster             ClusterRecord `json:"cluster"`
	Nodes               []NodeRecord  `json:"nodes"`
	Descriptors         []Descriptor  `json:"descriptors"`
	Provenance          Provenance    `json:"provenance"`
}

type Compatibility struct {
	SupportedArchitectures           []string `json:"supportedArchitectures,omitempty"`
	SupportedKatlOSRuntimeInterfaces []string `json:"supportedKatlOSRuntimeInterfaces,omitempty"`
	RequiredInstallerFeatures        []string `json:"requiredInstallerFeatures,omitempty"`
	RequiredKatlcFeatures            []string `json:"requiredKatlcFeatures,omitempty"`
	InstallMaterialSchemaVersion     string   `json:"installMaterialSchemaVersion"`
	ClusterPlanSchemaVersion         string   `json:"clusterPlanSchemaVersion"`
	KubeadmAPIVersions               []string `json:"kubeadmAPIVersions,omitempty"`
}

type SourceRecord struct {
	NormalizedConfig Descriptor `json:"normalizedConfig"`
	SourceDigest     string     `json:"sourceDigest"`
}

type ClusterRecord struct {
	ResolvedPlan       Descriptor                    `json:"resolvedPlan"`
	BootstrapInventory inventory.Inventory           `json:"bootstrapInventory"`
	KubernetesPayloads []KubernetesPayloadRecord     `json:"kubernetesPayloads"`
	SystemExtensions   []SystemExtensionBundleRecord `json:"systemExtensions,omitempty"`
}

type SystemExtensionBundleRecord struct {
	Reference                  string       `json:"reference"`
	OCIManifestDigest          string       `json:"ociManifestDigest"`
	BundleManifestDigest       string       `json:"bundleManifestDigest"`
	ArtifactVersion            string       `json:"artifactVersion"`
	PayloadVersion             string       `json:"payloadVersion"`
	Architecture               string       `json:"architecture"`
	SupportedRuntimeInterfaces []string     `json:"supportedRuntimeInterfaces"`
	BundleManifest             Descriptor   `json:"bundleManifest"`
	Payloads                   []Descriptor `json:"payloads"`
	Metadata                   []Descriptor `json:"metadata,omitempty"`
}

type KubernetesPayloadRecord struct {
	RequestedVersion           string   `json:"requestedVersion,omitempty"`
	ResolvedPayloadVersion     string   `json:"resolvedPayloadVersion,omitempty"`
	Source                     string   `json:"source,omitempty"`
	Ref                        string   `json:"ref,omitempty"`
	BundleManifestDigest       string   `json:"bundleManifestDigest,omitempty"`
	OCIManifestDigest          string   `json:"ociManifestDigest,omitempty"`
	ArtifactVersion            string   `json:"artifactVersion,omitempty"`
	Architecture               string   `json:"architecture,omitempty"`
	SupportedRuntimeInterfaces []string `json:"supportedRuntimeInterfaces,omitempty"`
	ResolverVersion            string   `json:"resolverVersion"`
}

type NodeRecord struct {
	Name                      string                       `json:"name"`
	SystemRole                string                       `json:"systemRole"`
	Architecture              string                       `json:"architecture,omitempty"`
	NodeMaterial              Descriptor                   `json:"nodeMaterial"`
	InstallMaterial           Descriptor                   `json:"installMaterial"`
	NativeConfig              Descriptor                   `json:"nativeConfig"`
	KubeadmInputs             []Descriptor                 `json:"kubeadmInputs,omitempty"`
	SystemExtensionPayloads   []Descriptor                 `json:"systemExtensionPayloads,omitempty"`
	SystemExtensionAdmissions []extensionprovenance.Record `json:"systemExtensionAdmissions,omitempty"`
	ResolvedDigests           []Descriptor                 `json:"resolvedDigests,omitempty"`
}

type Descriptor struct {
	Role        string            `json:"role"`
	Node        string            `json:"node,omitempty"`
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	SizeBytes   int               `json:"sizeBytes"`
	FileName    string            `json:"fileName"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type Provenance struct {
	KatlctlVersion        string `json:"katlctlVersion,omitempty"`
	KatlctlCommit         string `json:"katlctlCommit,omitempty"`
	CompilerSchemaVersion string `json:"compilerSchemaVersion"`
	SourceDigest          string `json:"sourceDigest"`
	RenderedDigest        string `json:"renderedDigest"`
	CreatedBy             string `json:"createdBy,omitempty"`
}

type member struct {
	descriptor Descriptor
	data       []byte
}

func compileSource(request BuildRequest, deferExtensions bool) (compiledSource, error) {
	sourcePath := strings.TrimSpace(request.SourcePath)
	if sourcePath == "" {
		return compiledSource{}, fmt.Errorf("source path is required")
	}
	sourcePath, sourceData, err := readSourceConfig(sourcePath)
	if err != nil {
		return compiledSource{}, err
	}
	source, err := DecodeSource(bytes.NewReader(sourceData))
	if err != nil {
		return compiledSource{}, err
	}
	source, err = normalizeSource(source)
	if err != nil {
		return compiledSource{}, err
	}
	files, err := newSourceFiles(sourcePath, source)
	if err != nil {
		return compiledSource{}, err
	}
	source, err = resolveHostConfigurationSources(files, source)
	if err != nil {
		return compiledSource{}, err
	}
	// Preserve complete operator intent even when only selected nodes acquire
	// payloads. Resolution metadata belongs to node material, not source YAML.
	authentication, err := source.ManagementAuthentication()
	if err != nil {
		return compiledSource{}, err
	}
	source.Spec.ManagementAuthentication = authentication
	source.Spec.ManagementIdentity = ""
	normalized, err := marshalCanonical(source)
	if err != nil {
		return compiledSource{}, err
	}
	buildContext := request.Context
	if buildContext == nil {
		buildContext = context.Background()
	}
	var extensionBundles map[string]systemextensionbundle.Resolved
	var selections map[string][]systemextensionbundle.Selection
	var admitted admissions
	if deferExtensions {
		source, selections, err = configurationSelections(source)
	} else {
		fetch := request.ResolveSystemExtension
		if request.ExtensionAdmitter != nil {
			admitted, fetch, err = admitAcquisition(buildContext, request.ExtensionAdmitter, source, request.Planning.Nodes, fetch)
			if err != nil {
				return compiledSource{}, err
			}
		}
		source, extensionBundles, err = resolveSystemExtensionBundles(buildContext, source, request.Planning, fetch)
	}
	if err != nil {
		return compiledSource{}, err
	}
	kubeadmConfigs, kubeadmSourceInputs, err := resolveKubeadmConfigs(files, source.Spec.Kubernetes.Kubeadm, selectedKubernetesVersion(source))
	if err != nil {
		return compiledSource{}, err
	}
	kubeadmConfigs, nodeKubeletInputs, err := resolveNodeKubeletConfigs(files, source, kubeadmConfigs)
	if err != nil {
		return compiledSource{}, err
	}
	kubeadmSourceInputs = append(kubeadmSourceInputs, nodeKubeletInputs...)
	sourceDigest := digestSourceInputs(normalized, kubeadmSourceInputs)
	planning := request.Planning
	if authentication == managementidentity.TrustedNetwork {
		planning.ManagementIdentities = make(map[string]manifest.ManagementIdentity, len(source.Spec.Nodes))
		for _, node := range source.Spec.Nodes {
			planning.ManagementIdentities[node.Name] = manifest.ManagementIdentity{Authentication: managementidentity.TrustedNetwork}
		}
	}
	if strings.TrimSpace(planning.KubernetesBundle) == "" {
		selection, err := kubernetescompat.ResolveAvailable(buildContext, kubernetescompat.Request{
			KubernetesVersion: selectedKubernetesVersion(source),
			Architecture:      planning.KatlosImage.Architecture,
			RuntimeInterface:  planning.KatlosImage.RuntimeInterface,
		})
		if err != nil {
			return compiledSource{}, fmt.Errorf("resolve spec.kubernetes.version: %w", err)
		}
		planning.KubernetesBundle = selection.Bundle
	} else {
		image, err := kubernetesbundle.ParseImageReference(planning.KubernetesBundle)
		if err != nil {
			return compiledSource{}, fmt.Errorf("resolve Kubernetes bundle: %w", err)
		}
		if payloadbundle.ManifestDigest(image) != "" {
			planning.KubernetesBundle = image.Name() + "@" + payloadbundle.ManifestDigest(image)
		} else {
			selection, err := kubernetescompat.ResolveImage(buildContext, image, kubernetescompat.Request{
				KubernetesVersion: selectedKubernetesVersion(source),
				Architecture:      planning.KatlosImage.Architecture,
				RuntimeInterface:  planning.KatlosImage.RuntimeInterface,
			})
			if err != nil {
				return compiledSource{}, fmt.Errorf("resolve Kubernetes bundle: %w", err)
			}
			planning.KubernetesBundle = selection.Bundle
		}
	}
	if err := validateResolvedSourceNodes(source); err != nil {
		return compiledSource{}, err
	}
	config, err := LowerSource(source, planning)
	if err != nil {
		return compiledSource{}, err
	}
	warnings := systemExtensionReferenceWarnings(config)
	plan, err := clusterplan.Compile(clusterplan.CompileRequest{
		Config:               config,
		KubeadmConfigs:       kubeadmConfigs,
		ManagementIdentities: planning.ManagementIdentities,
	})
	if err != nil {
		return compiledSource{}, publicClusterPlanError(source, err)
	}
	for _, warning := range plan.Warnings {
		warnings = append(warnings, CompilationWarning{Code: warning.Code, Path: warning.Path, Node: warning.Node, Message: warning.Message})
	}
	sort.Slice(warnings, func(i, j int) bool { return warnings[i].Path < warnings[j].Path })
	if len(planning.Nodes) > 0 {
		for _, name := range planning.Nodes {
			if !slices.ContainsFunc(plan.Nodes, func(node clusterplan.NodeMaterial) bool { return node.Name == name }) {
				return compiledSource{}, fmt.Errorf("selected node %q is not in ClusterConfig", name)
			}
		}
		plan.Nodes = slices.DeleteFunc(plan.Nodes, func(node clusterplan.NodeMaterial) bool { return !slices.Contains(planning.Nodes, node.Name) })
	}
	return compiledSource{
		source:           source,
		normalized:       normalized,
		sourceDigest:     sourceDigest,
		plan:             plan,
		kubeadmConfigs:   kubeadmConfigs,
		extensionBundles: extensionBundles,
		selections:       selections,
		admitted:         admitted,
		warnings:         warnings,
	}, nil
}

type compiledSource struct {
	source           SourceConfig
	normalized       []byte
	sourceDigest     string
	plan             clusterplan.Plan
	kubeadmConfigs   map[string]kubeadmconfig.Plan
	extensionBundles map[string]systemextensionbundle.Resolved
	selections       map[string][]systemextensionbundle.Selection
	admitted         admissions
	warnings         []CompilationWarning
}

func BuildArchive(request BuildRequest) ([]byte, Result, error) {
	compiled, err := compileSource(request, false)
	if err != nil {
		return nil, Result{}, err
	}
	if request.ExtensionAdmitter != nil {
		request.SystemExtensionAdmissions = compiled.admitted.records
	}
	members, manifest, err := buildMembers(compiled.source, compiled.normalized, compiled.sourceDigest, compiled.plan, compiled.kubeadmConfigs, compiled.extensionBundles, request)
	if err != nil {
		return nil, Result{}, err
	}
	renderedDigest, err := renderedDigest(members)
	if err != nil {
		return nil, Result{}, err
	}
	manifest.ArtifactVersion = renderedDigest
	manifest.Provenance.RenderedDigest = renderedDigest
	manifestBytes, err := marshalCanonical(manifest)
	if err != nil {
		return nil, Result{}, err
	}
	manifestDigest := digestBytes(manifestBytes)
	members = append(members, member{
		descriptor: Descriptor{
			Role:      "bundle-manifest",
			MediaType: BundleManifestMediaType,
			Digest:    manifestDigest,
			SizeBytes: len(manifestBytes),
			FileName:  "bundle/manifest.json",
		},
		data: manifestBytes,
	})
	archive, err := writeOCIArchive(manifestDigest, members)
	if err != nil {
		return nil, Result{}, err
	}
	return archive, Result{Digest: manifestDigest, Manifest: manifest, ArchiveSize: int64(len(archive)), Warnings: compiled.warnings, SystemExtensionReport: compiled.admitted.report}, nil
}

func systemExtensionReferenceWarnings(config clusterplan.Config) []CompilationWarning {
	var warnings []CompilationWarning
	for _, node := range config.Spec.Nodes {
		warnings = append(warnings, mutableReferenceWarnings(node.Name, node.Overrides.SystemExtensions)...)
	}
	sort.Slice(warnings, func(i, j int) bool { return warnings[i].Path < warnings[j].Path })
	return warnings
}

func mutableReferenceWarnings(node string, extensions []manifest.SystemExtension) []CompilationWarning {
	var warnings []CompilationWarning
	for _, extension := range extensions {
		if extension.State == manifest.SystemExtensionAbsent || strings.TrimSpace(extension.Bundle) == "" {
			continue
		}
		parsed, err := payloadbundle.ParseReference(extension.Bundle)
		_, pinnedReference := parsed.(reference.Digested)
		if err != nil || pinnedReference || strings.TrimSpace(extension.OCIManifestDigest) == "" {
			continue
		}
		pinned := parsed.String() + "@" + extension.OCIManifestDigest
		warnings = append(warnings, CompilationWarning{
			Code:           "mutable-system-extension-reference",
			Path:           fmt.Sprintf("spec.nodes[%q].systemExtensions[repository=%q].bundle", node, extension.Repository()),
			Node:           node,
			Message:        fmt.Sprintf("mutable system-extension reference %q resolved to %s; use the suggested digest-pinned value to make later compilations select the same payload", extension.Bundle, extension.OCIManifestDigest),
			SuggestedValue: pinned,
		})
	}
	return warnings
}

func WriteArchive(path string, request BuildRequest) (Result, error) {
	archive, result, err := BuildArchive(request)
	if err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(path) == "" {
		return Result{}, fmt.Errorf("output path is required")
	}
	if err := writeArchiveFile(path, archive); err != nil {
		return Result{}, fmt.Errorf("write config bundle: %w", err)
	}
	return result, nil
}

func writeArchiveFile(path string, archive []byte) error {
	path = strings.TrimSpace(path)
	dir := filepath.Dir(path)
	temporary, err := os.CreateTemp(dir, ".katl-config-bundle-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return err
	}
	if _, err := temporary.Write(archive); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, path)
}

func DecodeSource(reader io.Reader) (SourceConfig, error) {
	data, err := io.ReadAll(reader)
	if err != nil {
		return SourceConfig{}, fmt.Errorf("read cluster config: %w", err)
	}
	var document yaml.Node
	nodeDecoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := nodeDecoder.Decode(&document); err != nil {
		return SourceConfig{}, fmt.Errorf("decode cluster config: %w", err)
	}
	var trailing yaml.Node
	if err := nodeDecoder.Decode(&trailing); err != io.EOF {
		return SourceConfig{}, fmt.Errorf("decode cluster config: multiple YAML documents")
	}
	if err := validateSourceFields(&document); err != nil {
		return SourceConfig{}, fmt.Errorf("decode cluster config: %w", err)
	}

	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var config SourceConfig
	if err := decoder.Decode(&config); err != nil {
		return SourceConfig{}, fmt.Errorf("decode cluster config: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return SourceConfig{}, fmt.Errorf("decode cluster config: multiple YAML documents")
	}
	if config.APIVersion != APIVersion {
		return SourceConfig{}, fmt.Errorf("apiVersion must be %s", APIVersion)
	}
	if config.Kind != Kind {
		return SourceConfig{}, fmt.Errorf("kind must be %s", Kind)
	}
	return config, nil
}

func LowerSource(source SourceConfig, planning PlanningInputs) (clusterplan.Config, error) {
	var err error
	source, err = normalizeSource(source)
	if err != nil {
		return clusterplan.Config{}, err
	}
	if len(source.Spec.Nodes) == 0 {
		return clusterplan.Config{}, fmt.Errorf("spec.nodes must not be empty")
	}
	selection, err := lowerKubernetesSelection(source, planning.KubernetesBundle)
	if err != nil {
		return clusterplan.Config{}, err
	}
	nodes := make([]clusterplan.Node, 0, len(source.Spec.Nodes))
	hasControlPlane := false
	for i, node := range source.Spec.Nodes {
		role := sourceNodeRole(node)
		if role == inventory.RoleControlPlane {
			hasControlPlane = true
		}
		resolved, err := mergeSourceNodeLayer(source.Spec.Defaults, sourceNodeLayer(node))
		if err != nil {
			return clusterplan.Config{}, fmt.Errorf("%s: %w", sourceNodePath(node, i), err)
		}
		layer := topologyLayer(node, lowerNodeLayer(resolved))
		if access, ok := planning.BootstrapAccess[node.Name]; ok {
			layer.Bootstrap.Access = access
		}
		layer.Kubernetes.KubeadmConfigRef = defaultKubeadmConfigRef(role)
		if resolved.Kubernetes.Kubelet != nil {
			layer.Kubernetes.KubeadmConfigRef = nodeKubeadmConfigRef(node.Name)
		}
		nodes = append(nodes, clusterplan.Node{
			Name:       node.Name,
			SystemRole: role,
			Overrides:  layer,
		})
	}
	if !hasControlPlane && source.Spec.Kubernetes.External == nil {
		return clusterplan.Config{}, fmt.Errorf("spec.nodes must include at least one node with controlPlane: true")
	}
	return clusterplan.Config{
		APIVersion: clusterplan.APIVersion,
		Kind:       clusterplan.Kind,
		Metadata:   clusterplan.Metadata{Name: source.Metadata.Name},
		Spec: clusterplan.Spec{
			SystemExtensionPolicy: source.Spec.SystemExtensionPolicy,
			ControlPlaneEndpoint:  source.Spec.ControlPlaneEndpoint,
			Kubernetes:            selection,
			KatlosImage:           planning.KatlosImage,
			WipeTarget:            true,
			Nodes:                 nodes,
		},
	}, nil
}

func validateResolvedSourceNodes(source SourceConfig) error {
	return newValidationErrors(validationIssuesFromErrors(validateResolvedSourceNodeIssues(source), nil))
}

func validateResolvedSourceNodeIssues(source SourceConfig) []error {
	var errs []error
	for i, node := range source.Spec.Nodes {
		resolved, err := mergeSourceNodeLayer(source.Spec.Defaults, sourceNodeLayer(node))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", sourceNodePath(node, i), err))
			continue
		}
		// Defaults may narrow a node's system disk but never choose it.
		if resolved.Install.SystemDisk != nil && !node.Install.SystemDisk.hasCriterion() {
			errs = append(errs, fmt.Errorf("%s.install.systemDisk must set at least one criterion of its own; spec.defaults.install.systemDisk only narrows each node's selection", sourceNodePath(node, i)))
			continue
		}
		errs = append(errs, validateResolvedSourceNodeLayerIssues(sourceNodePath(node, i), resolved)...)
	}
	return errs
}

func lowerKubernetesSelection(source SourceConfig, bundle string) (clusterplan.KubernetesSelection, error) {
	version := strings.TrimSpace(source.Spec.Kubernetes.Version)
	out := clusterplan.KubernetesSelection{PayloadVersion: version}
	if external := source.Spec.Kubernetes.External; external != nil {
		endpoint, err := parseSourceExternalEndpoint(external.Endpoint)
		if err != nil {
			return clusterplan.KubernetesSelection{}, err
		}
		out.ExternalEndpoint = endpoint.String()
	}
	if bundle = strings.TrimSpace(bundle); bundle != "" {
		image, err := kubernetesbundle.ParseImageReference(bundle)
		if err != nil {
			return clusterplan.KubernetesSelection{}, fmt.Errorf("operation Kubernetes bundle: %w", err)
		}
		out.BundleSource = payloadbundle.Source(image)
		out.BundleRef = image.String()
	}
	return out, nil
}

func parseSourceExternalEndpoint(value string) (inventory.HostPort, error) {
	endpoint, err := externalworker.Endpoint(value)
	if err != nil {
		return inventory.HostPort{}, fmt.Errorf("spec.kubernetes.external.endpoint: %w", err)
	}
	return endpoint, nil
}

func lowerNodeLayer(layer SourceNodeLayer) clusterplan.NodeLayer {
	return clusterplan.NodeLayer{
		SSH:                 lowerSSHAccess(layer.Access.SSH),
		Kernel:              lowerKernelConfig(layer.Kernel),
		GenerationRetention: layer.GenerationRetention,
		TimeSync:            layer.TimeSync,
		HostConfiguration:   lowerHostConfiguration(layer.HostConfiguration),
		SystemExtensions:    lowerSystemExtensions(layer.SystemExtensions),
		Install: clusterplan.InstallLayer{
			TargetDisk: lowerSystemDiskSelector(layer.Install.SystemDisk),
			State:      layer.Storage.State,
			Volumes:    lowerStorageVolumes(layer.Storage.Volumes),
		},
		Kubernetes: clusterplan.KubernetesLayer{
			Address:    strings.TrimSpace(layer.Kubernetes.Address),
			NodeLabels: lowerLabels(layer.Kubernetes.Labels),
			NodeTaints: lowerTaints(layer.Kubernetes.Taints),
		},
	}
}

func sourceNodeLayer(node SourceNode) SourceNodeLayer {
	return SourceNodeLayer{
		Access:              node.Access,
		Kernel:              cloneSourceKernelConfig(node.Kernel),
		GenerationRetention: node.GenerationRetention,
		TimeSync:            node.TimeSync,
		HostConfiguration:   node.HostConfiguration,
		SystemExtensions:    cloneOptionalSourceSystemExtensions(node.SystemExtensions),
		Install:             node.Install,
		Storage:             node.Storage,
		Kubernetes:          node.Kubernetes,
	}
}

func ResolveNodeLayer(defaults SourceNodeLayer, node SourceNode) (clusterplan.NodeLayer, error) {
	resolved, err := mergeSourceNodeLayer(defaults, sourceNodeLayer(node))
	if err != nil {
		return clusterplan.NodeLayer{}, err
	}
	return lowerNodeLayer(resolved), nil
}

func sourceNodeRole(node SourceNode) inventory.SystemRole {
	if node.ControlPlane {
		return inventory.RoleControlPlane
	}
	return inventory.RoleWorker
}

func defaultKubeadmConfigRef(role inventory.SystemRole) string {
	switch role {
	case inventory.RoleControlPlane:
		return "control-plane"
	case inventory.RoleWorker:
		return "worker"
	default:
		return ""
	}
}

func selectedKubernetesVersion(source SourceConfig) string {
	return strings.TrimSpace(source.Spec.Kubernetes.Version)
}

func normalizeSource(source SourceConfig) (SourceConfig, error) {
	source, errs := normalizeSourceIssues(source)
	if err := newValidationErrors(validationIssuesFromErrors(errs, nil)); err != nil {
		return SourceConfig{}, err
	}
	return source, nil
}

func normalizeSourceIssues(source SourceConfig) (SourceConfig, []error) {
	var errs []error
	if err := source.Spec.SystemExtensionPolicy.Validate(extensionrelease.ValidateRepository); err != nil {
		errs = append(errs, fmt.Errorf("spec.systemExtensionPolicy: %w", err))
	}
	if _, err := source.ManagementAuthentication(); err != nil {
		errs = append(errs, err)
	}
	if strings.TrimSpace(source.Metadata.Name) == "" {
		errs = append(errs, fmt.Errorf("metadata.name is required"))
	}
	if strings.TrimSpace(source.Spec.Kubernetes.Version) == "" {
		errs = append(errs, fmt.Errorf("spec.kubernetes.version is required; set an exact version such as %s", DefaultKubernetesVersion))
	}
	source.Spec.Nodes = slices.Clone(source.Spec.Nodes)
	seenNodes := make(map[string]struct{}, len(source.Spec.Nodes))
	for i, node := range source.Spec.Nodes {
		name := strings.TrimSpace(node.Name)
		path := sourceNodePath(node, i)
		if name == "" {
			errs = append(errs, fmt.Errorf("%s.name is required", path))
			continue
		}
		if !manifest.ValidHostname(name) {
			errs = append(errs, fmt.Errorf("%s.name %q must be a single DNS-style label", path, node.Name))
		}
		if _, exists := seenNodes[name]; exists {
			errs = append(errs, fmt.Errorf("%s.name %q duplicates another node", path, name))
		}
		seenNodes[name] = struct{}{}
	}
	if len(source.Spec.Nodes) == 0 {
		errs = append(errs, fmt.Errorf("spec.nodes must not be empty"))
	} else {
		hasControlPlane := false
		for _, node := range source.Spec.Nodes {
			if node.ControlPlane {
				hasControlPlane = true
				break
			}
		}
		if !hasControlPlane && source.Spec.Kubernetes.External == nil {
			errs = append(errs, fmt.Errorf("spec.nodes must include at least one node with controlPlane: true"))
		}
	}
	if external := source.Spec.Kubernetes.External; external != nil {
		if _, err := parseSourceExternalEndpoint(external.Endpoint); err != nil {
			errs = append(errs, err)
		}
		if source.Spec.Kubernetes.Kubeadm != nil || source.Spec.ControlPlaneEndpoint != nil {
			errs = append(errs, fmt.Errorf("spec.kubernetes.external cannot be combined with kubernetes.kubeadm or controlPlaneEndpoint"))
		}
		for i, node := range source.Spec.Nodes {
			if node.ControlPlane {
				errs = append(errs, fmt.Errorf("%s.controlPlane must be false for an external cluster", sourceNodePath(node, i)))
			}
			kubelet := node.Kubernetes.Kubelet
			if kubelet == nil {
				kubelet = source.Spec.Defaults.Kubernetes.Kubelet
			}
			if kubelet == nil {
				errs = append(errs, fmt.Errorf("%s.kubernetes.kubelet.configFile is required for an external cluster; set its cluster DNS and domain", sourceNodePath(node, i)))
			}
		}
	}
	if strings.TrimSpace(source.Spec.Defaults.Kubernetes.Address) != "" {
		errs = append(errs, fmt.Errorf("spec.defaults.kubernetes.address is not allowed; Kubernetes address must be set per node"))
	}
	if kubelet := source.Spec.Defaults.Kubernetes.Kubelet; kubelet != nil && strings.TrimSpace(kubelet.ConfigFile) == "" {
		errs = append(errs, fmt.Errorf("spec.defaults.kubernetes.kubelet.configFile is required"))
	}
	if source.Spec.Defaults.Kernel != nil {
		if err := manifest.ValidateKernelConfig(*lowerKernelConfig(source.Spec.Defaults.Kernel)); err != nil {
			errs = append(errs, fmt.Errorf("spec.defaults.kernel: %w", err))
		}
	}
	for i := range source.Spec.Nodes {
		path := sourceNodePath(source.Spec.Nodes[i], i)
		if _, err := inventory.ParseKubernetesAddress(source.Spec.Nodes[i].Kubernetes.Address); err != nil {
			errs = append(errs, fmt.Errorf("%s.kubernetes.address: %w", path, err))
		}
		if kubelet := source.Spec.Nodes[i].Kubernetes.Kubelet; kubelet != nil && strings.TrimSpace(kubelet.ConfigFile) == "" {
			errs = append(errs, fmt.Errorf("%s.kubernetes.kubelet.configFile is required", path))
		}
		if source.Spec.Nodes[i].Kernel != nil {
			if err := manifest.ValidateKernelConfig(*lowerKernelConfig(source.Spec.Nodes[i].Kernel)); err != nil {
				errs = append(errs, fmt.Errorf("%s.kernel: %w", path, err))
			}
		}
	}
	if err := validateSourceHostConfiguration("spec.defaults.hostConfiguration", source.Spec.Defaults.HostConfiguration); err != nil {
		errs = append(errs, err)
	}
	for i := range source.Spec.Nodes {
		if err := validateSourceHostConfiguration(sourceNodePath(source.Spec.Nodes[i], i)+".hostConfiguration", source.Spec.Nodes[i].HostConfiguration); err != nil {
			errs = append(errs, err)
		}
	}
	if err := validateSourceSystemExtensions("spec.defaults.systemExtensions", source.Spec.Defaults.SystemExtensions); err != nil {
		errs = append(errs, err)
	}
	for i := range source.Spec.Nodes {
		if err := validateSourceSystemExtensions(sourceNodePath(source.Spec.Nodes[i], i)+".systemExtensions", source.Spec.Nodes[i].SystemExtensions); err != nil {
			errs = append(errs, err)
		}
	}
	if err := validateDefaultSystemDisk(source.Spec.Defaults.Install.SystemDisk); err != nil {
		errs = append(errs, fmt.Errorf("spec.defaults.install.systemDisk: %w", err))
	}
	if err := validateDefaultStorageVolumes(source.Spec.Defaults.Storage.Volumes); err != nil {
		errs = append(errs, err)
	}
	if err := validateSourceStorageVolumes("spec.defaults.storage.volumes", source.Spec.Defaults.Storage.Volumes, false); err != nil {
		errs = append(errs, err)
	}
	for i := range source.Spec.Nodes {
		if err := validateSourceStorageVolumes(sourceNodePath(source.Spec.Nodes[i], i)+".storage.volumes", source.Spec.Nodes[i].Storage.Volumes, false); err != nil {
			errs = append(errs, err)
		}
	}
	if source.Spec.ControlPlaneEndpoint == nil {
		return source, errs
	}
	plan, err := controlplaneendpoint.Normalize(*source.Spec.ControlPlaneEndpoint)
	if err != nil {
		errs = append(errs, fmt.Errorf("spec.controlPlaneEndpoint: %w", err))
	} else {
		source.Spec.ControlPlaneEndpoint = &plan.Config
	}
	return source, errs
}

func resolveHostConfigurationSources(files sourceFiles, source SourceConfig) (SourceConfig, error) {
	resolve := func(field string, config *SourceHostConfiguration) error {
		fileSets, ok := config.FileSets.Get()
		if !ok {
			return nil
		}
		fileSets = maps.Clone(fileSets)
		setNames := make([]string, 0, len(fileSets))
		for name := range fileSets {
			setNames = append(setNames, name)
		}
		sort.Strings(setNames)
		for _, setName := range setNames {
			set := fileSets[setName]
			if set.Directory != "" {
				files, err := expandHostDirectory(files, set.Directory, set.Destination)
				if err != nil {
					return fmt.Errorf("%s.fileSets[%q]: %w", field, setName, err)
				}
				set.Files = files
				set.Directory, set.Destination = "", ""
			}
			for i := range set.Files {
				file := &set.Files[i]
				if strings.TrimSpace(file.Source) == "" {
					continue
				}
				data, err := files.read(file.Source)
				if err != nil {
					return fmt.Errorf("%s.fileSets[%q].files[%d].source: %w", field, setName, i, err)
				}
				content := string(data)
				file.Content = &content
				file.Source = ""
			}
			fileSets[setName] = set
		}
		config.FileSets = supplied(fileSets)
		return nil
	}
	if err := resolve("spec.defaults.hostConfiguration", &source.Spec.Defaults.HostConfiguration); err != nil {
		return SourceConfig{}, err
	}
	for i := range source.Spec.Nodes {
		if err := resolve(sourceNodePath(source.Spec.Nodes[i], i)+".hostConfiguration", &source.Spec.Nodes[i].HostConfiguration); err != nil {
			return SourceConfig{}, err
		}
	}
	resolveExtensions := func(field string, extensions *Optional[[]SourceSystemExtension]) error {
		values, ok := extensions.Get()
		if !ok {
			return nil
		}
		values = cloneSourceSystemExtensions(values)
		for i := range values {
			extension := &values[i]
			for j := range extension.Configuration.Files {
				file := &extension.Configuration.Files[j]
				if strings.TrimSpace(file.Source) == "" {
					continue
				}
				data, err := files.read(file.Source)
				if err != nil {
					return fmt.Errorf("%s[%d].configuration.files[%d].source: %w", field, i, j, err)
				}
				content := string(data)
				file.Content = &content
				file.Source = ""
			}
			for j := range extension.Units {
				for k := range extension.Units[j].DropIns {
					dropIn := &extension.Units[j].DropIns[k]
					if strings.TrimSpace(dropIn.Source) == "" {
						continue
					}
					data, err := files.read(dropIn.Source)
					if err != nil {
						return fmt.Errorf("%s[%d].units[%d].dropIns[%d].source: %w", field, i, j, k, err)
					}
					content := string(data)
					dropIn.Content = &content
					dropIn.Source = ""
				}
			}
		}
		*extensions = supplied(values)
		return nil
	}
	if err := resolveExtensions("spec.defaults.systemExtensions", &source.Spec.Defaults.SystemExtensions); err != nil {
		return SourceConfig{}, err
	}
	for i := range source.Spec.Nodes {
		if err := resolveExtensions(sourceNodePath(source.Spec.Nodes[i], i)+".systemExtensions", &source.Spec.Nodes[i].SystemExtensions); err != nil {
			return SourceConfig{}, err
		}
	}
	return source, nil
}

func sourceNodePath(node SourceNode, index int) string {
	if name := strings.TrimSpace(node.Name); name != "" {
		return fmt.Sprintf("spec.nodes[%q]", name)
	}
	return fmt.Sprintf("spec.nodes[%d]", index)
}

// cleanHostSourcePath applies the lexical source-root rules: relative,
// normalized and non-escaping.
func cleanHostSourcePath(source string) (string, error) {
	if filepath.IsAbs(source) {
		return "", fmt.Errorf("%q must be relative to the ClusterConfig source root", source)
	}
	cleaned := filepath.Clean(source)
	normalizedSource := source
	if strings.HasPrefix(normalizedSource, "."+string(filepath.Separator)) {
		normalizedSource = strings.TrimPrefix(normalizedSource, "."+string(filepath.Separator))
	}
	if normalizedSource != cleaned || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%q must be a normalized, non-escaping relative path", source)
	}
	return cleaned, nil
}

func hostSourcePath(sourceRoot, source string) (string, error) {
	cleaned, err := cleanHostSourcePath(source)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(sourceRoot, cleaned)
	relative, err := filepath.Rel(sourceRoot, candidate)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%q escapes the ClusterConfig source root", source)
	}
	current := sourceRoot
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return "", fmt.Errorf("inspect %q: %w", source, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%q must not traverse a symbolic link", source)
		}
	}
	return candidate, nil
}

func readHostConfigurationSource(sourceRoot, source string) ([]byte, error) {
	candidate, err := hostSourcePath(sourceRoot, source)
	if err != nil {
		return nil, err
	}

	info, err := os.Stat(candidate)
	if err != nil {
		return nil, fmt.Errorf("inspect %q: %w", source, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q must be a regular file", source)
	}
	if info.Size() > manifest.MaxHostConfigurationFileBytes {
		return nil, fmt.Errorf("%q exceeds %d bytes", source, manifest.MaxHostConfigurationFileBytes)
	}
	data, err := os.ReadFile(candidate)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", source, err)
	}
	return data, nil
}

func defaultKubeadmInitConfig() string {
	return "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n---\napiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\nnetworking:\n  podSubnet: 10.244.0.0/16\n  serviceSubnet: 10.96.0.0/12\n" + defaultKubeletConfig()
}

func defaultKubeadmJoinConfig() string {
	return "apiVersion: kubeadm.k8s.io/v1beta4\nkind: JoinConfiguration\n" + defaultKubeletConfig()
}

func defaultKubeletConfig() string {
	return "---\napiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\n"
}

func defaultKubeadmConfigs(kubernetesVersion string) (map[string]kubeadmconfig.Plan, error) {
	documents, err := defaultKubeadmDocuments()
	if err != nil {
		return nil, err
	}
	if err := provideKubeadmDefaults(documents, kubernetesVersion); err != nil {
		return nil, err
	}
	roles := []struct {
		name      string
		documents []map[string]any
	}{
		{name: "control-plane", documents: []map[string]any{documents["InitConfiguration"], documents["ClusterConfiguration"], documents["KubeletConfiguration"]}},
		{name: "worker", documents: []map[string]any{documents["JoinConfiguration"], documents["KubeletConfiguration"]}},
	}
	configs := make(map[string]kubeadmconfig.Plan, len(roles))
	for _, role := range roles {
		content, err := encodeKubeadmDocuments(role.documents, role.name, false)
		if err != nil {
			return nil, err
		}
		plan, err := kubeadmconfig.PlanFromRenderedFiles(role.name, []kubeadmconfig.File{{
			RenderPath: kubeadmconfig.ConfigPath(role.name),
			Content:    content,
		}})
		if err != nil {
			return nil, fmt.Errorf("select internal kubeadm profile %s: %w", role.name, err)
		}
		configs[role.name] = plan
	}
	return configs, nil
}

func buildMembers(source SourceConfig, normalized []byte, sourceDigest string, plan clusterplan.Plan, kubeadmConfigs map[string]kubeadmconfig.Plan, extensionBundles map[string]systemextensionbundle.Resolved, request BuildRequest) ([]member, BundleManifest, error) {
	var members []member
	descriptors := []Descriptor{}
	add := func(role, node, mediaType, fileName string, value any, annotations map[string]string) (Descriptor, error) {
		data, err := marshalCanonical(value)
		if err != nil {
			return Descriptor{}, err
		}
		return addBytes(&members, &descriptors, role, node, mediaType, fileName, data, annotations), nil
	}
	extensionRecords, extensionDescriptors, err := addSystemExtensionBundles(&members, &descriptors, extensionBundles)
	if err != nil {
		return nil, BundleManifest{}, err
	}
	sourceDesc := addBytes(&members, &descriptors, "source-normalized", "", "application/vnd.katl.cluster-config.v1+yaml", "source/cluster.normalized.yaml", normalized, nil)
	_, err = add("source-provenance", "", "application/vnd.katl.source-provenance.v1+json", "source/provenance.json", map[string]string{"sourceDigest": sourceDigest}, nil)
	if err != nil {
		return nil, BundleManifest{}, err
	}
	planDesc, err := add("cluster-plan", "", "application/vnd.katl.cluster-plan.v1+json", "cluster/plan.json", plan, nil)
	if err != nil {
		return nil, BundleManifest{}, err
	}
	payloads := kubernetesPayloads(plan)
	_, err = add("kubernetes-payloads", "", "application/vnd.katl.kubernetes.payload.resolution.v1+json", "cluster/kubernetes-payloads.json", payloads, nil)
	if err != nil {
		return nil, BundleManifest{}, err
	}
	_, err = add("bundle-provenance", "", "application/vnd.katl.bundle-provenance.v1+json", "bundle/provenance.json", Provenance{
		KatlctlVersion:        request.KatlctlVersion,
		KatlctlCommit:         request.KatlctlCommit,
		CompilerSchemaVersion: "config-bundle-v1",
		SourceDigest:          sourceDigest,
		CreatedBy:             firstNonEmpty(request.CreatedBy, "katlctl config bundle"),
	}, nil)
	if err != nil {
		return nil, BundleManifest{}, err
	}
	nodeRecords := make([]NodeRecord, 0, len(plan.Nodes))
	requiredFeatures := []string{"config-bundle-v1"}
	for _, node := range plan.Nodes {
		if node.InstallManifest.Install.RequiresEncryption() && !slices.Contains(requiredFeatures, manifest.EncryptionFeature) {
			requiredFeatures = append(requiredFeatures, manifest.EncryptionFeature)
		}
		admissions := request.SystemExtensionAdmissions[node.Name]
		if err := systemextensionbundle.ValidateAdmissions(node.InstallManifest.Node, admissions); err != nil {
			return nil, BundleManifest{}, fmt.Errorf("node %q: %w", node.Name, err)
		}
		materialDesc, err := add("node-material", node.Name, "application/vnd.katl.node-material.v1+json", "nodes/"+node.Name+"/material.json", node, nil)
		if err != nil {
			return nil, BundleManifest{}, err
		}
		installDesc, err := add("node-install-material", node.Name, "application/vnd.katl.node-install-material.v1+json", "nodes/"+node.Name+"/install/material.json", node.InstallManifest, nil)
		if err != nil {
			return nil, BundleManifest{}, err
		}
		intent, err := installer.BuildClusterIntent(installer.ClusterIntentRequest{
			Manifest:          node.InstallManifest,
			KubeadmConfigs:    kubeadmConfigs,
			KubernetesVersion: plan.KubernetesVersion,
			GenerationID:      "0",
			RequestDigest:     sourceDigest,
			InstalledAt:       time.Unix(0, 0).UTC(),
		})
		if err != nil {
			return nil, BundleManifest{}, err
		}
		intentDesc, err := add("node-cluster-intent", node.Name, "application/vnd.katl.node-cluster-intent.v1+json", "nodes/"+node.Name+"/cluster/intent.json", intent, nil)
		if err != nil {
			return nil, BundleManifest{}, err
		}
		nativeDesc, err := add("node-native-config", node.Name, "application/vnd.katl.node-native-config.v1+json", "nodes/"+node.Name+"/config/native.json", node.NativeEtcFiles, nil)
		if err != nil {
			return nil, BundleManifest{}, err
		}
		kubeadmDescs, err := addNodeKubeadmInputs(&members, &descriptors, node, kubeadmConfigs)
		if err != nil {
			return nil, BundleManifest{}, err
		}
		for _, input := range kubeadmDescs {
			if input.Annotations["dev.katl.kubeadm.shared-kubelet-base"] == "true" && !slices.Contains(requiredFeatures, kubeadmconfig.SharedKubeletBaseFeature) {
				requiredFeatures = append(requiredFeatures, kubeadmconfig.SharedKubeletBaseFeature)
			}
		}
		systemExtensionDescs, err := selectedSystemExtensionDescriptors(node.InstallManifest.Node.SystemExtensions, extensionDescriptors)
		if err != nil {
			return nil, BundleManifest{}, fmt.Errorf("node %s: %w", node.Name, err)
		}
		digests := []Descriptor{materialDesc, installDesc, intentDesc, nativeDesc}
		digests = append(digests, kubeadmDescs...)
		digests = append(digests, systemExtensionDescs...)
		digestDesc, err := add("node-digests", node.Name, "application/vnd.katl.node-digests.v1+json", "nodes/"+node.Name+"/digests.json", digests, nil)
		if err != nil {
			return nil, BundleManifest{}, err
		}
		nodeRecords = append(nodeRecords, NodeRecord{
			Name:                      node.Name,
			SystemRole:                string(node.SystemRole),
			Architecture:              plan.KatlosImage.Architecture,
			NodeMaterial:              materialDesc,
			InstallMaterial:           installDesc,
			NativeConfig:              nativeDesc,
			KubeadmInputs:             kubeadmDescs,
			SystemExtensionPayloads:   systemExtensionDescs,
			SystemExtensionAdmissions: admissions,
			ResolvedDigests:           append(digests, digestDesc),
		})
	}
	manifest := BundleManifest{
		APIVersion:          APIVersion,
		Kind:                "KatlConfigBundle",
		ArtifactKind:        "katl.config.bundle.v1",
		BundleSchemaVersion: 1,
		ClusterName:         source.Metadata.Name,
		CreatedAt:           time.Unix(0, 0).UTC().Format(time.RFC3339),
		Compatibility: Compatibility{
			SupportedArchitectures:           nonEmptyStrings(plan.KatlosImage.Architecture),
			SupportedKatlOSRuntimeInterfaces: nonEmptyStrings(plan.KatlosImage.RuntimeInterface),
			RequiredInstallerFeatures:        requiredFeatures,
			InstallMaterialSchemaVersion:     manifest.APIVersion,
			ClusterPlanSchemaVersion:         clusterplan.APIVersion,
			KubeadmAPIVersions:               kubeadmAPIVersions(kubeadmConfigs),
		},
		Source: SourceRecord{
			NormalizedConfig: sourceDesc,
			SourceDigest:     sourceDigest,
		},
		Cluster: ClusterRecord{
			ResolvedPlan:       planDesc,
			BootstrapInventory: plan.BootstrapInventory,
			KubernetesPayloads: payloads,
			SystemExtensions:   extensionRecords,
		},
		Nodes:       nodeRecords,
		Descriptors: descriptors,
		Provenance: Provenance{
			KatlctlVersion:        request.KatlctlVersion,
			KatlctlCommit:         request.KatlctlCommit,
			CompilerSchemaVersion: "config-bundle-v1",
			SourceDigest:          sourceDigest,
			CreatedBy:             firstNonEmpty(request.CreatedBy, "katlctl config bundle"),
		},
	}
	if len(payloads) == 1 {
		if len(manifest.Compatibility.SupportedArchitectures) == 0 {
			manifest.Compatibility.SupportedArchitectures = nonEmptyStrings(payloads[0].Architecture)
		}
		if len(manifest.Compatibility.SupportedKatlOSRuntimeInterfaces) == 0 {
			manifest.Compatibility.SupportedKatlOSRuntimeInterfaces = append([]string(nil), payloads[0].SupportedRuntimeInterfaces...)
		}
	}
	return members, manifest, nil
}

func addNodeKubeadmInputs(members *[]member, descriptors *[]Descriptor, node clusterplan.NodeMaterial, configs map[string]kubeadmconfig.Plan) ([]Descriptor, error) {
	ref := strings.TrimSpace(node.KubeadmConfig.Ref)
	if ref == "" {
		return nil, nil
	}
	input, err := nodeKubeadmConfig(node, configs)
	if err != nil {
		return nil, err
	}
	plan := input.Plan()
	var out []Descriptor
	files := append([]kubeadmconfig.File{plan.Config}, plan.Patches...)
	for _, file := range files {
		rel := strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(file.RenderPath), kubeadmconfig.InputDir(ref)+"/"), "/")
		desc := addBytes(members, descriptors, "kubeadm-input", node.Name, "application/vnd.katl.kubeadm.input.v1+yaml", "nodes/"+node.Name+"/kubernetes/kubeadm/"+rel, file.Content, map[string]string{
			"dev.katl.kubeadm.resolved-id":         ref,
			"dev.katl.kubeadm.intent":              string(node.KubeadmConfig.Intent),
			"dev.katl.kubeadm.api-versions":        strings.Join(kubeadmAPIVersions(map[string]kubeadmconfig.Plan{ref: plan}), ","),
			"dev.katl.kubeadm.node-local-kubelet":  strconv.FormatBool(plan.NodeLocalKubelet),
			"dev.katl.kubeadm.shared-kubelet-base": strconv.FormatBool(plan.SharedKubeletBase),
		})
		out = append(out, desc)
	}
	return out, nil
}

func addSystemExtensionBundles(members *[]member, descriptors *[]Descriptor, bundles map[string]systemextensionbundle.Resolved) ([]SystemExtensionBundleRecord, map[string]Descriptor, error) {
	refs := make([]string, 0, len(bundles))
	for ref := range bundles {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	byDigest := make(map[string]Descriptor)
	records := make([]SystemExtensionBundleRecord, 0, len(refs))
	for _, ref := range refs {
		resolved := bundles[ref]
		if got := digestBytes(resolved.BundleManifest); got != resolved.BundleManifestDigest {
			return nil, nil, fmt.Errorf("system extension bundle %q custom manifest digest got %s want %s", ref, got, resolved.BundleManifestDigest)
		}
		custom := addBytes(
			members, descriptors,
			"system-extension-bundle-manifest", "",
			systemextensionbundle.ConfigMediaType,
			"extensions/bundles/"+strings.TrimPrefix(resolved.BundleManifestDigest, "sha256:")+".json",
			resolved.BundleManifest,
			map[string]string{"dev.katl.system-extension.reference": ref, "dev.katl.oci.manifest.digest": resolved.OCIManifestDigest},
		)
		record := SystemExtensionBundleRecord{
			Reference:                  ref,
			OCIManifestDigest:          resolved.OCIManifestDigest,
			BundleManifestDigest:       resolved.BundleManifestDigest,
			ArtifactVersion:            resolved.Bundle.ArtifactVersion,
			PayloadVersion:             resolved.Bundle.PayloadVersion,
			Architecture:               resolved.Bundle.Architecture,
			SupportedRuntimeInterfaces: append([]string(nil), resolved.Bundle.SupportedRuntimeInterfaces...),
			BundleManifest:             custom,
		}
		addContent := func(role string, payload systemextensionbundle.Payload) Descriptor {
			if existing, ok := byDigest[payload.Descriptor.Digest]; ok {
				return existing
			}
			desc := addBytes(
				members, descriptors,
				role, "", payload.Descriptor.MediaType,
				"extensions/blobs/sha256/"+strings.TrimPrefix(payload.Descriptor.Digest, "sha256:"),
				payload.Data,
				map[string]string{
					"dev.katl.payload.role":     payload.Descriptor.Role,
					"dev.katl.payload.fileName": payload.Descriptor.FileName,
				},
			)
			byDigest[payload.Descriptor.Digest] = desc
			return desc
		}
		for _, payload := range resolved.Payloads {
			if got := digestBytes(payload.Data); got != payload.Descriptor.Digest || len(payload.Data) != int(payload.Descriptor.SizeBytes) {
				return nil, nil, fmt.Errorf("system extension bundle %q payload %q bytes do not match its descriptor", ref, payload.Descriptor.FileName)
			}
			record.Payloads = append(record.Payloads, addContent("system-extension-payload", payload))
		}
		for _, metadata := range resolved.Metadata {
			if got := digestBytes(metadata.Data); got != metadata.Descriptor.Digest || len(metadata.Data) != int(metadata.Descriptor.SizeBytes) {
				return nil, nil, fmt.Errorf("system extension bundle %q metadata %q bytes do not match its descriptor", ref, metadata.Descriptor.FileName)
			}
			record.Metadata = append(record.Metadata, addContent("system-extension-metadata", metadata))
		}
		records = append(records, record)
	}
	return records, byDigest, nil
}

func selectedSystemExtensionDescriptors(extensions []manifest.SystemExtension, byDigest map[string]Descriptor) ([]Descriptor, error) {
	var out []Descriptor
	seen := make(map[string]struct{})
	for _, extension := range extensions {
		for _, payload := range extension.Payloads {
			if _, ok := seen[payload.Digest]; ok {
				continue
			}
			desc, ok := byDigest[payload.Digest]
			if !ok {
				return nil, fmt.Errorf("system extension %q payload %s was not embedded", extension.Repository(), payload.Digest)
			}
			seen[payload.Digest] = struct{}{}
			out = append(out, desc)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Digest < out[j].Digest })
	return out, nil
}

func addBytes(members *[]member, descriptors *[]Descriptor, role, node, mediaType, fileName string, data []byte, annotations map[string]string) Descriptor {
	desc := Descriptor{
		Role:        role,
		Node:        node,
		MediaType:   mediaType,
		Digest:      digestBytes(data),
		SizeBytes:   len(data),
		FileName:    fileName,
		Annotations: annotations,
	}
	*members = append(*members, member{descriptor: desc, data: slices.Clone(data)})
	*descriptors = append(*descriptors, desc)
	return desc
}

func kubernetesPayloads(plan clusterplan.Plan) []KubernetesPayloadRecord {
	record := KubernetesPayloadRecord{
		RequestedVersion:           plan.KubernetesVersion,
		ResolvedPayloadVersion:     plan.KubernetesVersion,
		Source:                     plan.KubernetesBundleSource,
		Ref:                        plan.KubernetesBundleRef,
		Architecture:               plan.KatlosImage.Architecture,
		SupportedRuntimeInterfaces: nonEmptyStrings(plan.KatlosImage.RuntimeInterface),
		ResolverVersion:            "config-bundle-v1",
	}
	if selected, err := kubernetescompat.Resolve(kubernetescompat.Request{KubernetesVersion: plan.KubernetesVersion}); err == nil && selected.Bundle == plan.KubernetesBundleRef {
		record.ResolverVersion = "release-compatibility-v1"
		record.SupportedRuntimeInterfaces = append([]string(nil), selected.RuntimeInterfaces...)
		if record.Architecture == "" && len(selected.Architectures) == 1 {
			record.Architecture = selected.Architectures[0]
		}
	}
	if image, err := kubernetesbundle.ParseImageReference(plan.KubernetesBundleRef); err == nil {
		record.OCIManifestDigest = payloadbundle.ManifestDigest(image)
	} else if _, digest, ok := strings.Cut(plan.KubernetesBundleRef, "@"); ok {
		record.BundleManifestDigest = digest
	}
	return []KubernetesPayloadRecord{record}
}

func renderedDigest(members []member) (string, error) {
	type renderedMember struct {
		Descriptor Descriptor `json:"descriptor"`
		Digest     string     `json:"digest"`
	}
	rendered := make([]renderedMember, 0, len(members))
	for _, member := range members {
		rendered = append(rendered, renderedMember{Descriptor: member.descriptor, Digest: digestBytes(member.data)})
	}
	sort.Slice(rendered, func(i, j int) bool {
		return rendered[i].Descriptor.FileName < rendered[j].Descriptor.FileName
	})
	data, err := marshalCanonical(rendered)
	if err != nil {
		return "", err
	}
	return digestBytes(data), nil
}

func writeOCIArchive(manifestDigest string, members []member) ([]byte, error) {
	blobs := map[string][]byte{}
	for _, member := range members {
		blobs[member.descriptor.Digest] = member.data
	}
	index := map[string]any{
		"schemaVersion": 2,
		"manifests": []map[string]any{{
			"mediaType":    BundleManifestMediaType,
			"artifactType": BundleArtifactType,
			"digest":       manifestDigest,
			"size":         len(blobs[manifestDigest]),
		}},
	}
	indexBytes, err := marshalCanonical(index)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := writeTarFile(tw, "oci-layout", []byte("{\"imageLayoutVersion\":\"1.0.0\"}\n"), 0o644); err != nil {
		return nil, err
	}
	if err := writeTarFile(tw, "index.json", indexBytes, 0o644); err != nil {
		return nil, err
	}
	digests := make([]string, 0, len(blobs))
	for digest := range blobs {
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	for _, digest := range digests {
		hexValue := strings.TrimPrefix(digest, "sha256:")
		if err := writeTarFile(tw, "blobs/sha256/"+hexValue, blobs[digest], 0o644); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("close bundle archive: %w", err)
	}
	return buf.Bytes(), nil
}

func writeTarFile(tw *tar.Writer, name string, data []byte, mode fs.FileMode) error {
	header := &tar.Header{
		Name:    name,
		Mode:    int64(mode.Perm()),
		Size:    int64(len(data)),
		ModTime: time.Unix(0, 0).UTC(),
		Uid:     0,
		Gid:     0,
	}
	if err := tw.WriteHeader(header); err != nil {
		return fmt.Errorf("write tar header %s: %w", name, err)
	}
	if _, err := tw.Write(data); err != nil {
		return fmt.Errorf("write tar file %s: %w", name, err)
	}
	return nil
}

func marshalCanonical(value any) ([]byte, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func digestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func digestSourceInputs(config []byte, kubeadmInputs []kubeadmSourceInput) string {
	if len(kubeadmInputs) == 0 {
		return digestBytes(config)
	}
	inputs := append([]kubeadmSourceInput(nil), kubeadmInputs...)
	sort.Slice(inputs, func(i, j int) bool { return inputs[i].Name < inputs[j].Name })
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "cluster-config:%d\n", len(config))
	_, _ = hash.Write(config)
	for _, input := range inputs {
		_, _ = fmt.Fprintf(hash, "kubeadm-input:%d:%s:%d\n", len(input.Name), input.Name, len(input.Content))
		_, _ = hash.Write(input.Content)
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil))
}

func copyLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}
	out := make(map[string]string, len(labels))
	for key, value := range labels {
		out[key] = value
	}
	return out
}

func kubeadmAPIVersions(configs map[string]kubeadmconfig.Plan) []string {
	seen := map[string]struct{}{}
	for _, config := range configs {
		for _, doc := range config.Documents {
			if strings.TrimSpace(doc.APIVersion) != "" {
				seen[doc.APIVersion] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for value := range seen {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func nonEmptyStrings(values ...string) []string {
	var out []string
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			out = append(out, strings.TrimSpace(value))
		}
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// errManagementAuthenticationRequired refuses a config that states neither a
// management authentication mode nor a management identity.
var errManagementAuthenticationRequired = errors.New("spec.managementAuthentication is required: to keep managing nodes installed with trusted-network management, add `managementAuthentication: trusted-network` under spec, and run `katlctl management enable-mtls --config CONFIG` to move them to mTLS; for a new mTLS cluster add `managementAuthentication: mtls` and run `katlctl management identity create --config CONFIG`")

// ManagementAuthentication resolves the management mode a config selects
// without consulting workstation state. An explicit value wins, and a
// management identity reference implies mTLS. A config that states neither is
// an error rather than a mode, because the mode of the nodes it manages cannot
// be inferred offline.
func (source SourceConfig) ManagementAuthentication() (managementidentity.Authentication, error) {
	if source.Spec.ManagementAuthentication != "" {
		if err := source.Spec.ManagementAuthentication.Validate(); err != nil {
			return "", err
		}
		return source.Spec.ManagementAuthentication, nil
	}
	if source.Spec.ManagementIdentity != "" {
		return managementidentity.MutualTLS, nil
	}
	return "", errManagementAuthenticationRequired
}

// nodeKubeadmConfig returns the kubeadm input that node installs and that its
// generations store: the shared config with the node's registration. Every
// workstation path that renders node configuration must use it, so an
// unedited config compares equal to the input a node already holds.
func nodeKubeadmConfig(node clusterplan.NodeMaterial, configs map[string]kubeadmconfig.Plan) (kubeadmconfig.NodeInput, error) {
	ref := strings.TrimSpace(node.KubeadmConfig.Ref)
	plan, ok := configs[ref]
	if !ok {
		return kubeadmconfig.NodeInput{}, fmt.Errorf("node %s kubeadm config %q was not resolved", node.Name, ref)
	}
	input, err := kubeadmconfig.ForNode(plan, node.InstallManifest.Node)
	if err != nil {
		return kubeadmconfig.NodeInput{}, fmt.Errorf("node %s kubeadm config %q: %w", node.Name, ref, err)
	}
	return input, nil
}
