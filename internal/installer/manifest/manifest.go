package manifest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/controlplaneendpoint"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/hostpaths"
	"github.com/katl-dev/katl/internal/installer/networkdconfig"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/kernelcmdline"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/managementidentity"
	"github.com/katl-dev/katl/internal/recoverykey"
	"github.com/katl-dev/katl/internal/targetfacts"
	"gopkg.in/yaml.v3"
)

const (
	APIVersion = "install.katl.dev/v1alpha1"
	Kind       = "InstallManifest"
)

var localRefRE = regexp.MustCompile(`^[A-Za-z0-9._+-]+(/[A-Za-z0-9._+-]+)*$`)
var (
	labelDNSPattern       = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	secretFileNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9._]*[a-z0-9])?$`)
	labelNamePattern      = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`)
	bootstrapTokenPattern = regexp.MustCompile(`\b[a-z0-9]{6}\.[a-z0-9]{16}\b`)
)

type Manifest struct {
	APIVersion  string        `json:"apiVersion" yaml:"apiVersion"`
	Kind        string        `json:"kind" yaml:"kind"`
	Node        NodeConfig    `json:"node" yaml:"node"`
	Install     InstallConfig `json:"install" yaml:"install"`
	KatlosImage KatlosImage   `json:"katlosImage" yaml:"katlosImage"`
}

type NodeConfig struct {
	GenerationRetention   *generation.Retention        `json:"generationRetention,omitempty" yaml:"generationRetention,omitempty"`
	Identity              NodeIdentity                 `json:"identity" yaml:"identity"`
	SystemRole            string                       `json:"systemRole" yaml:"systemRole"`
	Kernel                KernelConfig                 `json:"kernel,omitempty,omitzero" yaml:"kernel,omitempty"`
	HostConfiguration     HostConfiguration            `json:"hostConfiguration,omitempty,omitzero" yaml:"hostConfiguration,omitempty"`
	TimeSync              TimeSync                     `json:"timeSync,omitzero" yaml:"timeSync,omitempty"`
	SystemExtensions      []SystemExtension            `json:"systemExtensions,omitempty" yaml:"systemExtensions,omitempty"`
	SystemExtensionPolicy extensionprovenance.Policy   `json:"systemExtensionPolicy,omitzero" yaml:"systemExtensionPolicy,omitempty"`
	Kubernetes            KubernetesConfig             `json:"kubernetes,omitempty" yaml:"kubernetes,omitempty"`
	ControlPlaneEndpoint  *controlplaneendpoint.Config `json:"controlPlaneEndpoint,omitempty" yaml:"controlPlaneEndpoint,omitempty"`
	Bootstrap             *BootstrapIntent             `json:"bootstrap,omitempty" yaml:"bootstrap,omitempty"`
}

// KubernetesHost returns the node's Kubernetes host using its recorded
// bootstrap address when no Kubernetes address was specified.
func (n NodeConfig) KubernetesHost() (inventory.Host, error) {
	address, err := inventory.ParseKubernetesAddress(n.Kubernetes.Address)
	if err != nil {
		return inventory.Host{}, err
	}
	node := inventory.Node{KubernetesAddress: address}
	if n.Bootstrap != nil {
		node.Address = inventory.DecodeManagementAddress(n.Bootstrap.NodeAddress)
	}
	return node.KubernetesHost(), nil
}

// ClusterEndpoint returns the node's stored control-plane endpoint and VIP.
func (n NodeConfig) ClusterEndpoint() (inventory.HostPort, string, error) {
	var recorded string
	if n.Bootstrap != nil {
		recorded = n.Bootstrap.ControlPlaneEndpoint
	}
	return inventory.ResolveStoredControlPlaneEndpoint(n.ControlPlaneEndpoint, recorded)
}

type KernelConfig struct {
	CommandLine []string `json:"commandLine,omitempty" yaml:"commandLine,omitempty"`
}

func (config KernelConfig) IsZero() bool {
	return len(config.CommandLine) == 0
}

type NodeIdentity struct {
	Hostname   string             `json:"hostname" yaml:"hostname"`
	SSH        SSHIdentity        `json:"ssh" yaml:"ssh"`
	Management ManagementIdentity `json:"management,omitempty,omitzero" yaml:"management,omitempty"`
}

type SSHIdentity struct {
	AuthorizedKeys []string `json:"authorizedKeys" yaml:"authorizedKeys"`
}

// ManagementIdentity is per-node install material issued by katlctl. The
// private key is not part of operator-authored ClusterConfig desired state.
type ManagementIdentity struct {
	Authentication    managementidentity.Authentication `json:"authentication,omitempty" yaml:"authentication,omitempty"`
	CACertificate     string                            `json:"caCertificate,omitempty" yaml:"caCertificate,omitempty"`
	ServerCertificate string                            `json:"serverCertificate,omitempty" yaml:"serverCertificate,omitempty"`
	ServerPrivateKey  string                            `json:"serverPrivateKey,omitempty" yaml:"serverPrivateKey,omitempty"`
}

func (identity ManagementIdentity) Empty() bool {
	return identity.Authentication == "" && strings.TrimSpace(identity.CACertificate) == "" &&
		strings.TrimSpace(identity.ServerCertificate) == "" &&
		strings.TrimSpace(identity.ServerPrivateKey) == ""
}

func (identity ManagementIdentity) IsZero() bool { return identity.Empty() }

const (
	HostConfigurationPresent = "present"
	HostConfigurationAbsent  = "absent"
)

type HostConfiguration struct {
	EnabledUnits []string `json:"enabledUnits,omitempty" yaml:"enabledUnits,omitempty"`
	MaskedUnits  []string `json:"maskedUnits,omitempty" yaml:"maskedUnits,omitempty"`
	// PreservedNetdevs names netdevs that keep plain networkd behaviour: Katl
	// never deletes them when their .netdev is removed.
	PreservedNetdevs []string                        `json:"preservedNetdevs,omitempty" yaml:"preservedNetdevs,omitempty"`
	Sysfs            []HostConfigurationSysfsSetting `json:"sysfs,omitempty" yaml:"sysfs,omitempty"`
	Sets             map[string]HostConfigurationSet `json:"sets,omitempty" yaml:"sets,omitempty"`
	// SecretFiles declares the persistent secret file sets a generation uses.
	// It holds names and modes only: content never enters a manifest.
	SecretFiles map[string]HostConfigurationSecretSet `json:"secretFiles,omitempty" yaml:"secretFiles,omitempty"`
}

func (config HostConfiguration) IsZero() bool {
	return len(config.EnabledUnits) == 0 && len(config.MaskedUnits) == 0 && len(config.PreservedNetdevs) == 0 && len(config.Sysfs) == 0 && len(config.Sets) == 0 && len(config.SecretFiles) == 0
}

func NormalizeHostConfiguration(config HostConfiguration) HostConfiguration {
	if len(config.EnabledUnits) == 0 && len(config.MaskedUnits) == 0 && len(config.PreservedNetdevs) == 0 && config.Sysfs == nil && len(config.Sets) == 0 && len(config.SecretFiles) == 0 {
		return HostConfiguration{}
	}
	sysfs := slices.Clone(config.Sysfs)
	if config.Sysfs != nil && sysfs == nil {
		sysfs = []HostConfigurationSysfsSetting{}
	}
	sort.Slice(sysfs, func(i, j int) bool { return sysfs[i].Name < sysfs[j].Name })
	sets := make(map[string]HostConfigurationSet, len(config.Sets))
	for name, set := range config.Sets {
		if strings.TrimSpace(set.State) == HostConfigurationAbsent {
			continue
		}
		set.State = HostConfigurationPresent
		set.Files = slices.Clone(set.Files)
		for i := range set.Files {
			if set.Files[i].Mode == 0 {
				set.Files[i].Mode = 0o644
			}
		}
		sort.Slice(set.Files, func(i, j int) bool { return set.Files[i].Path < set.Files[j].Path })
		set.Notify.Systemd = slices.Clone(set.Notify.Systemd)
		sort.Slice(set.Notify.Systemd, func(i, j int) bool {
			if set.Notify.Systemd[i].Unit != set.Notify.Systemd[j].Unit {
				return set.Notify.Systemd[i].Unit < set.Notify.Systemd[j].Unit
			}
			return set.Notify.Systemd[i].Action < set.Notify.Systemd[j].Action
		})
		if len(set.Notify.Systemd) == 0 {
			set.Notify.Systemd = nil
		}
		sets[name] = set
	}
	if len(sets) == 0 {
		sets = nil
	}
	secretFiles := make(map[string]HostConfigurationSecretSet, len(config.SecretFiles))
	for name, set := range config.SecretFiles {
		if strings.TrimSpace(set.State) == HostConfigurationAbsent {
			continue
		}
		set.State = HostConfigurationPresent
		set.Files = slices.Clone(set.Files)
		for i := range set.Files {
			if set.Files[i].Mode == 0 {
				set.Files[i].Mode = SecretFileDefaultMode
			}
		}
		sort.Slice(set.Files, func(i, j int) bool { return set.Files[i].Name < set.Files[j].Name })
		secretFiles[name] = set
	}
	if len(secretFiles) == 0 {
		secretFiles = nil
	}
	maskedUnits := append([]string(nil), config.MaskedUnits...)
	slices.Sort(maskedUnits)
	enabledUnits := append([]string(nil), config.EnabledUnits...)
	slices.Sort(enabledUnits)
	preservedNetdevs := append([]string(nil), config.PreservedNetdevs...)
	slices.Sort(preservedNetdevs)
	return HostConfiguration{EnabledUnits: enabledUnits, MaskedUnits: maskedUnits, PreservedNetdevs: preservedNetdevs, Sysfs: sysfs, Sets: sets, SecretFiles: secretFiles}
}

type HostConfigurationSysfsSetting struct {
	Name  string `json:"name" yaml:"name"`
	Value string `json:"value" yaml:"value"`
}

type HostConfigurationSet struct {
	State  string                         `json:"state,omitempty" yaml:"state,omitempty"`
	Files  []HostConfigurationFile        `json:"files,omitempty" yaml:"files,omitempty"`
	Notify HostConfigurationNotifications `json:"notify,omitempty,omitzero" yaml:"notify,omitempty"`
}

// HostConfigurationSecretSet is the compiled descriptor of a secret file set.
type HostConfigurationSecretSet struct {
	State string                        `json:"state,omitempty" yaml:"state,omitempty"`
	Files []HostConfigurationSecretFile `json:"files,omitempty" yaml:"files,omitempty"`
}

type HostConfigurationSecretFile struct {
	Name string `json:"name" yaml:"name"`
	Mode uint32 `json:"mode,omitempty" yaml:"mode,omitempty"`
}

const (
	SecretFileDefaultMode = 0o400
	// MaxSecretFileBytes and MaxSecretFilesNodeBytes bound one file and one
	// node's secret content.
	MaxSecretFileBytes      = 64 << 10
	MaxSecretFilesNodeBytes = 1 << 20
)

type HostConfigurationFile struct {
	Path    string  `json:"path" yaml:"path"`
	Content *string `json:"content,omitempty" yaml:"content,omitempty"`
	Source  string  `json:"source,omitempty" yaml:"source,omitempty"`
	Mode    uint32  `json:"mode,omitempty" yaml:"mode,omitempty"`
}

type HostConfigurationNotifications struct {
	Systemd []HostConfigurationSystemdNotification `json:"systemd,omitempty" yaml:"systemd,omitempty"`
}

func (notifications HostConfigurationNotifications) IsZero() bool {
	return len(notifications.Systemd) == 0
}

type HostConfigurationSystemdNotification struct {
	Unit   string `json:"unit" yaml:"unit"`
	Action string `json:"action" yaml:"action"`
}

const (
	SystemExtensionPresent             = "present"
	SystemExtensionAbsent              = "absent"
	HostConfigurationSysfsTmpfilesPath = "/etc/tmpfiles.d/80-katl-sysfs.conf"
)

// SystemExtension is the resolved, generation-scoped desired state for an
// opaque system extension selected by repository. Payload bytes are carried separately in
// the self-contained config bundle and never persisted in the install
// manifest.
type SystemExtension struct {
	Release                    string                       `json:"release,omitempty" yaml:"release,omitempty"`
	ResolvedBundle             string                       `json:"resolvedBundle,omitempty" yaml:"resolvedBundle,omitempty"`
	ReleaseTarget              *extensionrelease.Target     `json:"releaseTarget,omitempty" yaml:"releaseTarget,omitempty"`
	Kernel                     *kernelmodule.Contract       `json:"kernel,omitempty" yaml:"kernel,omitempty"`
	State                      string                       `json:"state,omitempty" yaml:"state,omitempty"`
	Bundle                     string                       `json:"bundle,omitempty" yaml:"bundle,omitempty"`
	OCIManifestDigest          string                       `json:"ociManifestDigest,omitempty" yaml:"ociManifestDigest,omitempty"`
	BundleManifestDigest       string                       `json:"bundleManifestDigest,omitempty" yaml:"bundleManifestDigest,omitempty"`
	ArtifactVersion            string                       `json:"artifactVersion,omitempty" yaml:"artifactVersion,omitempty"`
	PayloadVersion             string                       `json:"payloadVersion,omitempty" yaml:"payloadVersion,omitempty"`
	Architecture               string                       `json:"architecture,omitempty" yaml:"architecture,omitempty"`
	SupportedRuntimeInterfaces []string                     `json:"supportedRuntimeInterfaces,omitempty" yaml:"supportedRuntimeInterfaces,omitempty"`
	Configuration              SystemExtensionConfiguration `json:"configuration,omitempty" yaml:"configuration,omitempty"`
	Units                      []SystemExtensionUnit        `json:"units,omitempty" yaml:"units,omitempty"`
	Payloads                   []SystemExtensionPayloadRef  `json:"payloads,omitempty" yaml:"payloads,omitempty"`
}

type SystemExtensionConfiguration struct {
	Files []HostConfigurationFile `json:"files,omitempty" yaml:"files,omitempty"`
}

// Repository is the stable selection identity across artifact and OS upgrades.
// Validation rejects malformed selectors before this identity is used for execution.
func (extension SystemExtension) Repository() string {
	if extension.Release != "" {
		return extension.Release
	}
	ref, err := payloadbundle.ParseReference(extension.Bundle)
	if err != nil {
		return extension.Bundle
	}
	return ref.Name()
}

// EtcFiles returns the files that the selection places under /etc: its
// configuration files and the drop-ins of its units.
func (extension SystemExtension) EtcFiles() []HostConfigurationFile {
	files := slices.Clone(extension.Configuration.Files)
	for _, unit := range extension.Units {
		for _, dropIn := range unit.DropIns {
			files = append(files, HostConfigurationFile{
				Path:    "/etc/systemd/system/" + unit.Name + ".d/" + dropIn.Name,
				Content: dropIn.Content, Source: dropIn.Source,
			})
		}
	}
	return files
}

// OperatorFile is a file that a node's configuration places under /etc.
type OperatorFile struct {
	// Origin names the part of the configuration that states the file.
	Origin string
	Path   string
	// HostConfiguration is set for a file of a host configuration set.
	HostConfiguration bool
	// Content is nil until the file's source is resolved.
	Content *string
}

// OperatorFiles returns the files that the host configuration and the selected
// extensions of node place under /etc.
func (node NodeConfig) OperatorFiles() []OperatorFile {
	var files []OperatorFile
	add := func(origin string, hostConfiguration bool, declared []HostConfigurationFile) {
		for _, file := range declared {
			files = append(files, OperatorFile{Origin: origin, Path: file.Path, HostConfiguration: hostConfiguration, Content: file.Content})
		}
	}
	sets := NormalizeHostConfiguration(node.HostConfiguration).Sets
	for _, name := range slices.Sorted(maps.Keys(sets)) {
		add(fmt.Sprintf("hostConfiguration set %q", name), true, sets[name].Files)
	}
	for _, extension := range node.SystemExtensions {
		if extension.State != SystemExtensionAbsent {
			add(fmt.Sprintf("system extension %q", extension.Repository()), false, extension.EtcFiles())
		}
	}
	return files
}

// PayloadID identifies a repository-owned image in a generation, not a filesystem
// path. OCI repositories cannot contain the separator.
func (extension SystemExtension) PayloadID(name string) string {
	return extension.Repository() + "#" + name
}

type SystemExtensionUnit struct {
	Name                  string                      `json:"name" yaml:"name"`
	Enable                bool                        `json:"enable,omitempty" yaml:"enable,omitempty"`
	RequiredForBootHealth bool                        `json:"requiredForBootHealth,omitempty" yaml:"requiredForBootHealth,omitempty"`
	DropIns               []SystemExtensionUnitDropIn `json:"dropIns,omitempty" yaml:"dropIns,omitempty"`
}

type SystemExtensionUnitDropIn struct {
	Name    string  `json:"name" yaml:"name"`
	Content *string `json:"content,omitempty" yaml:"content,omitempty"`
	Source  string  `json:"source,omitempty" yaml:"source,omitempty"`
}

type SystemExtensionPayloadRef struct {
	Name      string `json:"name" yaml:"name"`
	Role      string `json:"role" yaml:"role"`
	MediaType string `json:"mediaType" yaml:"mediaType"`
	Digest    string `json:"digest" yaml:"digest"`
	SizeBytes int64  `json:"sizeBytes" yaml:"sizeBytes"`
}

type KubernetesConfig struct {
	External bool             `json:"external,omitempty" yaml:"external,omitempty"`
	Address  string           `json:"address,omitempty" yaml:"address,omitempty"`
	Kubeadm  KubeadmReference `json:"kubeadm,omitempty" yaml:"kubeadm,omitempty"`
}

type KubeadmReference struct {
	ConfigRef string `json:"configRef,omitempty" yaml:"configRef,omitempty"`
}

type BootstrapIntent struct {
	ClusterName          string            `json:"clusterName,omitempty" yaml:"clusterName,omitempty"`
	InventoryNodeName    string            `json:"inventoryNodeName,omitempty" yaml:"inventoryNodeName,omitempty"`
	NodeAddress          string            `json:"nodeAddress,omitempty" yaml:"nodeAddress,omitempty"`
	ControlPlaneEndpoint string            `json:"controlPlaneEndpoint,omitempty" yaml:"controlPlaneEndpoint,omitempty"`
	BootstrapProfileRef  string            `json:"bootstrapProfileRef,omitempty" yaml:"bootstrapProfileRef,omitempty"`
	ProfileResolvedID    string            `json:"profileResolvedID,omitempty" yaml:"profileResolvedID,omitempty"`
	KubernetesCatalogRef string            `json:"kubernetesCatalogRef,omitempty" yaml:"kubernetesCatalogRef,omitempty"`
	KubernetesBundle     string            `json:"kubernetesBundle,omitempty" yaml:"kubernetesBundle,omitempty"`
	KubernetesVersion    string            `json:"kubernetesVersion,omitempty" yaml:"kubernetesVersion,omitempty"`
	Access               BootstrapAccess   `json:"access,omitempty" yaml:"access,omitempty"`
	Labels               map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`
	Taints               []NodeTaint       `json:"taints,omitempty" yaml:"taints,omitempty"`
}

type BootstrapAccess struct {
	Method        string `json:"method,omitempty" yaml:"method,omitempty"`
	User          string `json:"user,omitempty" yaml:"user,omitempty"`
	CredentialRef string `json:"credentialRef,omitempty" yaml:"credentialRef,omitempty"`
}

type NodeTaint struct {
	Key    string `json:"key" yaml:"key"`
	Value  string `json:"value,omitempty" yaml:"value,omitempty"`
	Effect string `json:"effect" yaml:"effect"`
}

type InstallConfig struct {
	WipeTarget bool         `json:"wipeTarget" yaml:"wipeTarget"`
	TargetDisk DiskSelector `json:"targetDisk" yaml:"targetDisk"`
	Volumes    []Volume     `json:"volumes,omitempty" yaml:"volumes,omitempty"`
	State      StateConfig  `json:"state,omitzero" yaml:"state,omitempty"`
}

// DiskSelector selects a whole disk. Volume disks accept only one of byID, wwn,
// or serial; the system disk accepts any combination of criteria.
type DiskSelector struct {
	ByID       string `json:"byID,omitempty" yaml:"byID,omitempty"`
	WWN        string `json:"wwn,omitempty" yaml:"wwn,omitempty"`
	Serial     string `json:"serial,omitempty" yaml:"serial,omitempty"`
	ByPath     string `json:"byPath,omitempty" yaml:"byPath,omitempty"`
	GPTGUID    string `json:"gptGUID,omitempty" yaml:"gptGUID,omitempty"`
	Name       string `json:"name,omitempty" yaml:"name,omitempty"`
	Model      string `json:"model,omitempty" yaml:"model,omitempty"`
	Size       string `json:"size,omitempty" yaml:"size,omitempty"`
	Type       string `json:"type,omitempty" yaml:"type,omitempty"`
	MinSizeMiB uint64 `json:"minSizeMiB,omitempty" yaml:"minSizeMiB,omitempty"`
}

// Target returns the discovery selector with the same criteria.
func (s DiskSelector) Target() discovery.TargetDiskSelector {
	return discovery.TargetDiskSelector{
		ByID:       s.ByID,
		WWN:        s.WWN,
		Serial:     s.Serial,
		ByPath:     s.ByPath,
		GPTGUID:    s.GPTGUID,
		Name:       s.Name,
		Model:      s.Model,
		Size:       s.Size,
		Type:       s.Type,
		MinSizeMiB: s.MinSizeMiB,
	}
}

type PartitionSelector struct {
	ByID           string `json:"byID,omitempty" yaml:"byID,omitempty"`
	PartUUID       string `json:"partUUID,omitempty" yaml:"partUUID,omitempty"`
	FilesystemUUID string `json:"filesystemUUID,omitempty" yaml:"filesystemUUID,omitempty"`
}

type VolumeSelector struct {
	Disk      *DiskSelector      `json:"disk,omitempty" yaml:"disk,omitempty"`
	Partition *PartitionSelector `json:"partition,omitempty" yaml:"partition,omitempty"`
}

type Volume struct {
	Name       string         `json:"name" yaml:"name"`
	Selector   VolumeSelector `json:"selector" yaml:"selector"`
	Filesystem string         `json:"filesystem" yaml:"filesystem"`
	Wipe       bool           `json:"wipe,omitempty" yaml:"wipe,omitempty"`
	Encryption *Encryption    `json:"encryption,omitempty" yaml:"encryption,omitempty"`
}

type KatlosImage struct {
	ExtensionRelease *extensionrelease.Manifest `json:"extensionRelease,omitempty" yaml:"extensionRelease,omitempty"`
	Flavour          string                     `json:"flavour,omitempty" yaml:"flavour,omitempty"`
	URL              string                     `json:"url,omitempty" yaml:"url,omitempty"`
	LocalRef         string                     `json:"localRef,omitempty" yaml:"localRef,omitempty"`
	SHA256           string                     `json:"sha256" yaml:"sha256"`
	SizeBytes        uint64                     `json:"sizeBytes" yaml:"sizeBytes"`
	Version          string                     `json:"version" yaml:"version"`
	Architecture     string                     `json:"architecture" yaml:"architecture"`
	RuntimeInterface string                     `json:"runtimeInterface,omitempty" yaml:"runtimeInterface,omitempty"`
	Role             string                     `json:"role" yaml:"role"`
}

// Equal compares image selection values, including decoded release metadata.
// It must not depend on whether callers share the same metadata allocation.
func (image KatlosImage) Equal(other KatlosImage) bool {
	return reflect.DeepEqual(image, other)
}

type RootDiskProfile struct {
	ESPSizeMiB      uint64
	XBOOTLDRSizeMiB uint64
	RootSlotSizeMiB uint64
	StateFilesystem string
	StateMinSizeMiB uint64
	InitialRootSlot disk.RootSlot
}

func Decode(reader io.Reader) (Manifest, error) {
	manifest, _, err := DecodeWithDefaultImage(reader, KatlosImage{})
	return manifest, err
}

func DecodeWithDefaultImage(reader io.Reader, defaultImage KatlosImage) (Manifest, bool, error) {
	return DecodeWithOptions(reader, DecodeOptions{DefaultKatlosImage: defaultImage})
}

type DecodeOptions struct {
	DefaultKatlosImage      KatlosImage
	AllowMissingKatlosImage bool
}

func DecodeWithOptions(reader io.Reader, options DecodeOptions) (Manifest, bool, error) {
	decoder := yaml.NewDecoder(reader)
	decoder.KnownFields(true)

	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return Manifest{}, false, fmt.Errorf("decode install manifest: %w", normalizeDecodeError(err))
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return Manifest{}, false, fmt.Errorf("decode install manifest: multiple YAML documents")
		}
		return Manifest{}, false, fmt.Errorf("decode install manifest: %w", normalizeDecodeError(err))
	}
	if manifest.APIVersion != APIVersion {
		return Manifest{}, false, fmt.Errorf("apiVersion must be %s", APIVersion)
	}
	if manifest.Kind != Kind {
		return Manifest{}, false, fmt.Errorf("kind must be %s", Kind)
	}
	defaulted := false
	if KatlosImageEmpty(manifest.KatlosImage) && !KatlosImageEmpty(options.DefaultKatlosImage) {
		manifest.KatlosImage = options.DefaultKatlosImage
		defaulted = true
	}
	if err := ValidateWithOptions(manifest, ValidateOptions{AllowMissingKatlosImage: options.AllowMissingKatlosImage}); err != nil {
		return Manifest{}, false, err
	}
	return manifest, defaulted, nil
}

func KatlosImageEmpty(image KatlosImage) bool {
	return image == (KatlosImage{})
}

func normalizeDecodeError(err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "field ") && strings.Contains(err.Error(), " not found in type ") {
		return fmt.Errorf("unknown field: %w", err)
	}
	return err
}

func Validate(manifest Manifest) error {
	return ValidateWithOptions(manifest, ValidateOptions{})
}

type ValidateOptions struct {
	AllowMissingKatlosImage bool
}

func ValidateWithOptions(manifest Manifest, options ValidateOptions) error {
	if !manifest.Install.WipeTarget {
		return fmt.Errorf("install.wipeTarget must be true")
	}
	if strings.TrimSpace(manifest.Node.Identity.Hostname) == "" {
		return fmt.Errorf("node.identity.hostname is required")
	}
	if !ValidHostname(manifest.Node.Identity.Hostname) {
		return fmt.Errorf("node.identity.hostname %q is invalid", manifest.Node.Identity.Hostname)
	}
	if err := validateSystemRole(manifest.Node.SystemRole); err != nil {
		return err
	}
	if manifest.Node.Kubernetes.External && (manifest.Node.SystemRole != "worker" || manifest.Node.Bootstrap == nil || manifest.Node.Bootstrap.ControlPlaneEndpoint == "" || manifest.Node.ControlPlaneEndpoint != nil) {
		return fmt.Errorf("external Kubernetes requires a worker with an external bootstrap endpoint and no managed endpoint")
	}
	if endpoint := manifest.Node.ControlPlaneEndpoint; endpoint != nil {
		plan, err := controlplaneendpoint.Normalize(*endpoint)
		if err != nil {
			return fmt.Errorf("node.controlPlaneEndpoint: %w", err)
		}
		if plan.Config.Advertisement == nil {
			return fmt.Errorf("node.controlPlaneEndpoint must contain managed advertisement intent")
		}
		if manifest.Node.SystemRole != "control-plane" {
			return fmt.Errorf("node.controlPlaneEndpoint is supported only on control-plane nodes")
		}
	}
	if len(manifest.Node.Identity.SSH.AuthorizedKeys) == 0 {
		return fmt.Errorf("node.identity.ssh.authorizedKeys must not be empty")
	}
	for i, key := range manifest.Node.Identity.SSH.AuthorizedKeys {
		if !ValidAuthorizedKey(key) {
			return fmt.Errorf("node.identity.ssh.authorizedKeys[%d] must be an SSH public key", i)
		}
	}
	if identity := manifest.Node.Identity.Management; !identity.Empty() {
		if err := identity.Authentication.Validate(); err != nil {
			return err
		}
		if identity.Authentication == managementidentity.TrustedNetwork {
			if identity.CACertificate != "" || identity.ServerCertificate != "" || identity.ServerPrivateKey != "" {
				return fmt.Errorf("trusted-network management must not include TLS credentials")
			}
		} else {
			if strings.TrimSpace(identity.CACertificate) == "" || strings.TrimSpace(identity.ServerCertificate) == "" || strings.TrimSpace(identity.ServerPrivateKey) == "" {
				return fmt.Errorf("node.identity.management must contain caCertificate, serverCertificate, and serverPrivateKey together")
			}
		}
	}
	if manifest.Node.GenerationRetention != nil {
		if _, _, err := manifest.Node.GenerationRetention.Limits(); err != nil {
			return fmt.Errorf("node.generationRetention: %w", err)
		}
	}
	if err := ValidateKernelConfig(manifest.Node.Kernel); err != nil {
		return fmt.Errorf("node.kernel: %w", err)
	}
	if err := ValidateHostConfiguration(manifest.Node.HostConfiguration, false); err != nil {
		return fmt.Errorf("node.hostConfiguration: %w", err)
	}
	if err := manifest.Node.TimeSync.Validate(manifest.Node.HostConfiguration.MaskedUnits); err != nil {
		return fmt.Errorf("node.%w", err)
	}
	if err := manifest.Node.SystemExtensionPolicy.Validate(extensionrelease.ValidateRepository); err != nil {
		return fmt.Errorf("node.systemExtensionPolicy: %w", err)
	}
	if err := ValidateSystemExtensions(manifest.Node.SystemExtensions, false); err != nil {
		return fmt.Errorf("node.systemExtensions: %w", err)
	}
	for _, extension := range manifest.Node.SystemExtensions {
		for _, unit := range extension.Units {
			if slices.Contains(manifest.Node.HostConfiguration.EnabledUnits, unit.Name) {
				return fmt.Errorf("node.hostConfiguration.enabledUnits: %q is already managed by system extension %q", unit.Name, extension.Repository())
			}
			if unit.RequiredForBootHealth && slices.Contains(manifest.Node.HostConfiguration.MaskedUnits, unit.Name) {
				return fmt.Errorf("node.hostConfiguration.maskedUnits: %q is required for boot health by system extension %q", unit.Name, extension.Repository())
			}
		}
	}
	if _, err := inventory.ParseKubernetesAddress(manifest.Node.Kubernetes.Address); err != nil {
		return fmt.Errorf("node.kubernetes.address: %w", err)
	}
	if err := validateNameRef("node.kubernetes.kubeadm.configRef", manifest.Node.Kubernetes.Kubeadm.ConfigRef); err != nil {
		return err
	}
	if manifest.Node.Bootstrap != nil {
		if err := validateBootstrapIntent(*manifest.Node.Bootstrap); err != nil {
			return err
		}
	}
	if err := manifest.Install.State.Validate(); err != nil {
		return fmt.Errorf("install.state.%w", err)
	}
	if err := validateTargetDisk(manifest.Install.TargetDisk); err != nil {
		return fmt.Errorf("install.targetDisk: %w", err)
	}
	if !(options.AllowMissingKatlosImage && KatlosImageEmpty(manifest.KatlosImage)) {
		if err := validateKatlosImage(manifest.KatlosImage); err != nil {
			return err
		}
	}
	if err := ValidateVolumes(manifest.Install.Volumes); err != nil {
		return err
	}
	return nil
}

func ValidateVolumes(volumes []Volume) error {
	volumeNames := make(map[string]struct{}, len(volumes))
	for i, volume := range volumes {
		field := fmt.Sprintf("install.volumes[%d]", i)
		if volume.Name == "" {
			return fmt.Errorf("%s.name is required", field)
		}
		if err := validateNameRef(field+".name", volume.Name); err != nil {
			return err
		}
		if _, exists := volumeNames[volume.Name]; exists {
			return fmt.Errorf("%s.name %q is duplicated", field, volume.Name)
		}
		volumeNames[volume.Name] = struct{}{}
		if err := volume.Encryption.validate(); err != nil {
			return fmt.Errorf("%s.%w", field, err)
		}
		if volume.Encrypted() {
			// Recovery keys are held by volume name, and this one names the
			// state partition's.
			if volume.Name == recoverykey.StateVolume {
				return fmt.Errorf("%s.name %q is reserved for the state partition; rename the encrypted volume", field, volume.Name)
			}
			// A partition selector grants no authority to repartition the
			// disk, which encrypting a volume needs.
			if volume.Selector.Partition != nil {
				return fmt.Errorf("%s.encryption requires a disk selector, because an existing partition cannot be encrypted in place; select the whole disk with selector.disk, or remove encryption", field)
			}
		}
		switch {
		case volume.Selector.Disk != nil && volume.Selector.Partition != nil:
			return fmt.Errorf("%s.selector must set exactly one of disk or partition", field)
		case volume.Selector.Disk != nil:
			if err := validateDiskSelector(field+".selector.disk", *volume.Selector.Disk); err != nil {
				return err
			}
		case volume.Selector.Partition != nil:
			if err := validatePartitionSelector(field+".selector.partition", *volume.Selector.Partition); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s.selector must set exactly one of disk or partition", field)
		}
		switch {
		case volume.Filesystem == "":
			return fmt.Errorf("%s.filesystem is required", field)
		case !disk.IsSupportedVolumeFilesystem(volume.Filesystem):
			return fmt.Errorf("%s.filesystem %q is unsupported", field, volume.Filesystem)
		}
	}
	return nil
}

func validatePartitionSelector(field string, selector PartitionSelector) error {
	count := 0
	for _, value := range []string{selector.ByID, selector.PartUUID, selector.FilesystemUUID} {
		if strings.TrimSpace(value) != "" {
			count++
		}
	}
	if count > 1 {
		return fmt.Errorf("%s must use exactly one stable identity", field)
	}
	if selector.ByID != "" && (!strings.HasPrefix(selector.ByID, "/dev/disk/by-id/") || path.Clean(selector.ByID) != selector.ByID) {
		return fmt.Errorf("%s.byID must be an absolute /dev/disk/by-id path", field)
	}
	return nil
}

func ValidateKernelConfig(config KernelConfig) error {
	return kernelcmdline.ValidateConfigured(config.CommandLine)
}

func validateBootstrapIntent(intent BootstrapIntent) error {
	for field, value := range map[string]string{
		"node.bootstrap.clusterName":          intent.ClusterName,
		"node.bootstrap.inventoryNodeName":    intent.InventoryNodeName,
		"node.bootstrap.nodeAddress":          intent.NodeAddress,
		"node.bootstrap.controlPlaneEndpoint": intent.ControlPlaneEndpoint,
		"node.bootstrap.bootstrapProfileRef":  intent.BootstrapProfileRef,
		"node.bootstrap.profileResolvedID":    intent.ProfileResolvedID,
		"node.bootstrap.kubernetesCatalogRef": intent.KubernetesCatalogRef,
		"node.bootstrap.kubernetesBundle":     intent.KubernetesBundle,
		"node.bootstrap.access.method":        intent.Access.Method,
		"node.bootstrap.access.user":          intent.Access.User,
		"node.bootstrap.access.credentialRef": intent.Access.CredentialRef,
	} {
		if strings.TrimSpace(value) != value {
			return fmt.Errorf("%s %q must not contain leading or trailing whitespace", field, value)
		}
	}
	if err := validateBootstrapAccess(intent.Access); err != nil {
		return err
	}
	labelKeys := make([]string, 0, len(intent.Labels))
	for key := range intent.Labels {
		labelKeys = append(labelKeys, key)
	}
	sort.Strings(labelKeys)
	for _, key := range labelKeys {
		value := intent.Labels[key]
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("node.bootstrap.labels contains an empty key")
		}
		if strings.TrimSpace(key) != key {
			return fmt.Errorf("node.bootstrap.labels key %q must not contain leading or trailing whitespace", key)
		}
		if !validLabelKey(key) {
			return fmt.Errorf("node.bootstrap.labels key %q is invalid", key)
		}
		if strings.TrimSpace(value) != value {
			return fmt.Errorf("node.bootstrap.labels[%q] value must not contain leading or trailing whitespace", key)
		}
		if value != "" && !validLabelName(value) {
			return fmt.Errorf("node.bootstrap.labels[%q] value %q is invalid", key, value)
		}
	}
	for i, taint := range intent.Taints {
		field := fmt.Sprintf("node.bootstrap.taints[%d]", i)
		if strings.TrimSpace(taint.Key) == "" {
			return fmt.Errorf("%s.key is required", field)
		}
		if strings.TrimSpace(taint.Key) != taint.Key {
			return fmt.Errorf("%s.key %q must not contain leading or trailing whitespace", field, taint.Key)
		}
		if !validLabelKey(taint.Key) {
			return fmt.Errorf("%s.key %q is invalid", field, taint.Key)
		}
		if strings.TrimSpace(taint.Value) != taint.Value {
			return fmt.Errorf("%s.value must not contain leading or trailing whitespace", field)
		}
		if taint.Value != "" && !validLabelName(taint.Value) {
			return fmt.Errorf("%s.value %q is invalid", field, taint.Value)
		}
		switch taint.Effect {
		case "NoSchedule", "PreferNoSchedule", "NoExecute":
		default:
			return fmt.Errorf("%s.effect %q is unsupported", field, taint.Effect)
		}
	}
	return nil
}

// ValidateKubernetesMetadata validates operator-authored node labels and
// taints without requiring the rest of a compiled bootstrap intent. Nodes
// register with their labels through kubelet, so labels are limited to those
// kubelet may set on its own Node.
func ValidateKubernetesMetadata(labels map[string]string, taints []NodeTaint) error {
	if err := validateBootstrapIntent(BootstrapIntent{Labels: labels, Taints: taints}); err != nil {
		return err
	}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if !kubeletSettableLabel(key) {
			return fmt.Errorf("node.bootstrap.labels key %q is reserved by Kubernetes and cannot be set when kubelet registers the node; remove it and run 'kubectl label node NODE %s=VALUE' after the node joins", key, key)
		}
	}
	return nil
}

// kubeletLabels and kubeletLabelNamespaces mirror the labels kubelet accepts
// in --node-labels; any other kubernetes.io or k8s.io label stops kubelet
// from starting, and NodeRestriction forbids kubelet from setting it.
var kubeletLabels = map[string]struct{}{
	"kubernetes.io/hostname":                   {},
	"kubernetes.io/os":                         {},
	"kubernetes.io/arch":                       {},
	"beta.kubernetes.io/os":                    {},
	"beta.kubernetes.io/arch":                  {},
	"beta.kubernetes.io/instance-type":         {},
	"node.kubernetes.io/instance-type":         {},
	"topology.kubernetes.io/region":            {},
	"topology.kubernetes.io/zone":              {},
	"failure-domain.beta.kubernetes.io/region": {},
	"failure-domain.beta.kubernetes.io/zone":   {},
}

var kubeletLabelNamespaces = []string{"kubelet.kubernetes.io", "node.kubernetes.io"}

func kubeletSettableLabel(key string) bool {
	namespace, _, prefixed := strings.Cut(key, "/")
	if !prefixed || !(inLabelNamespace(namespace, "kubernetes.io") || inLabelNamespace(namespace, "k8s.io")) {
		return true
	}
	if _, ok := kubeletLabels[key]; ok {
		return true
	}
	for _, allowed := range kubeletLabelNamespaces {
		if inLabelNamespace(namespace, allowed) {
			return true
		}
	}
	return false
}

func inLabelNamespace(namespace, domain string) bool {
	return namespace == domain || strings.HasSuffix(namespace, "."+domain)
}

func validateBootstrapAccess(access BootstrapAccess) error {
	if access.Method == "" && access.User == "" && access.CredentialRef == "" {
		return nil
	}
	switch access.Method {
	case "ssh", "vsock", "agent":
	case "":
		return fmt.Errorf("node.bootstrap.access.method is required")
	default:
		return fmt.Errorf("node.bootstrap.access.method %q is unsupported", access.Method)
	}
	if access.Method != "agent" && access.CredentialRef == "" {
		return fmt.Errorf("node.bootstrap.access.credentialRef is required")
	}
	if strings.ContainsAny(access.CredentialRef, "\n\r") {
		return fmt.Errorf("node.bootstrap.access.credentialRef must be a single line")
	}
	if strings.Contains(access.CredentialRef, "-----BEGIN ") || bootstrapTokenPattern.MatchString(access.CredentialRef) {
		return fmt.Errorf("node.bootstrap.access.credentialRef must reference credentials, not inline secret material")
	}
	return nil
}

func validLabelKey(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	prefix, name, hasPrefix := strings.Cut(key, "/")
	if hasPrefix {
		if !validDNSSubdomain(prefix) {
			return false
		}
		key = name
	}
	return validLabelName(key)
}

func validDNSSubdomain(value string) bool {
	if value == "" || len(value) > 253 {
		return false
	}
	for _, part := range strings.Split(value, ".") {
		if !validDNSLabel(part) {
			return false
		}
	}
	return true
}

func validDNSLabel(value string) bool {
	if value == "" || len(value) > 63 {
		return false
	}
	return labelDNSPattern.MatchString(value)
}

func ValidHostname(value string) bool {
	return validDNSLabel(strings.TrimSpace(value))
}

func ValidAuthorizedKey(key string) bool {
	fields := strings.Fields(key)
	if len(fields) < 2 {
		return false
	}
	keyType := fields[0]
	blob, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return false
	}
	return validAuthorizedKeyBlob(keyType, blob)
}

func validAuthorizedKeyBlob(keyType string, blob []byte) bool {
	embedded, rest, ok := sshWireString(blob)
	if !ok || embedded != keyType {
		return false
	}
	switch keyType {
	case "ssh-ed25519":
		key, rest, ok := sshWireString(rest)
		return ok && len(key) == 32 && len(rest) == 0
	default:
		return false
	}
}

func sshWireString(blob []byte) (string, []byte, bool) {
	data, rest, ok := sshWireBytes(blob)
	if !ok {
		return "", nil, false
	}
	return string(data), rest, true
}

func sshWireBytes(blob []byte) ([]byte, []byte, bool) {
	if len(blob) < 4 {
		return nil, nil, false
	}
	size := binary.BigEndian.Uint32(blob[:4])
	if size > uint32(len(blob)-4) {
		return nil, nil, false
	}
	end := 4 + int(size)
	return blob[4:end], blob[end:], true
}

func validLabelName(value string) bool {
	if value == "" || len(value) > 63 {
		return false
	}
	return labelNamePattern.MatchString(value)
}

func validateSystemRole(value string) error {
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("node.systemRole %q must not contain leading or trailing whitespace", value)
	}
	switch value {
	case "":
		return fmt.Errorf("node.systemRole is required")
	case "control-plane", "worker":
		return nil
	default:
		return fmt.Errorf("node.systemRole %q is unsupported", value)
	}
}

const (
	MaxHostConfigurationFileBytes  = 1 << 20
	MaxHostConfigurationTotalBytes = 4 << 20
)

// ValidateHostConfiguration validates the native-file ownership boundary.
// allowSource is used only while compiling ClusterConfig; installed manifests
// must contain embedded content and never retain authoring-time file paths.
func ValidateHostConfiguration(config HostConfiguration, allowSource bool) error {
	enabledUnits := make(map[string]struct{}, len(config.EnabledUnits))
	for i, unit := range config.EnabledUnits {
		if !ValidSystemdUnitName(unit) || strings.Contains(unit, "@.") {
			return fmt.Errorf("enabledUnits[%d] %q must name a concrete systemd unit", i, unit)
		}
		if ProtectedSystemdUnit(unit) {
			return fmt.Errorf("enabledUnits[%d] %q is release-critical and cannot be managed", i, unit)
		}
		if _, exists := enabledUnits[unit]; exists {
			return fmt.Errorf("enabledUnits[%d] %q duplicates another unit", i, unit)
		}
		enabledUnits[unit] = struct{}{}
	}
	maskedUnits := make(map[string]struct{}, len(config.MaskedUnits))
	for i, unit := range config.MaskedUnits {
		if _, enabled := enabledUnits[unit]; enabled {
			return fmt.Errorf("maskedUnits[%d] %q conflicts with enabledUnits", i, unit)
		}
		if !ValidSystemdUnitName(unit) {
			return fmt.Errorf("maskedUnits[%d] %q must be a systemd unit name", i, unit)
		}
		if strings.Contains(unit, "@.") {
			return fmt.Errorf("maskedUnits[%d] %q must name a concrete unit instance", i, unit)
		}
		if ProtectedSystemdUnit(unit) {
			return fmt.Errorf("maskedUnits[%d] %q is release-critical and cannot be masked", i, unit)
		}
		if _, exists := maskedUnits[unit]; exists {
			return fmt.Errorf("maskedUnits[%d] %q duplicates another mask", i, unit)
		}
		maskedUnits[unit] = struct{}{}
	}
	preservedNetdevs := make(map[string]struct{}, len(config.PreservedNetdevs))
	for i, name := range config.PreservedNetdevs {
		if !validInterfaceName(name) {
			return fmt.Errorf("preservedNetdevs[%d] %q must be a network interface name", i, name)
		}
		if _, exists := preservedNetdevs[name]; exists {
			return fmt.Errorf("preservedNetdevs[%d] %q duplicates another netdev", i, name)
		}
		preservedNetdevs[name] = struct{}{}
	}
	sysfsNames := make(map[string]struct{}, len(config.Sysfs))
	for i, setting := range config.Sysfs {
		field := fmt.Sprintf("sysfs[%d]", i)
		if setting.Name != strings.TrimSpace(setting.Name) || path.Clean(setting.Name) != setting.Name || !strings.HasPrefix(setting.Name, "/sys/") {
			return fmt.Errorf("%s.name %q must be a normalized path below /sys", field, setting.Name)
		}
		if strings.IndexFunc(setting.Name, unicode.IsSpace) >= 0 || strings.ContainsAny(setting.Name, "%\\\x00") || !utf8.ValidString(setting.Name) {
			return fmt.Errorf("%s.name %q must not contain whitespace, specifiers, or escapes", field, setting.Name)
		}
		if _, err := path.Match(setting.Name, setting.Name); err != nil {
			return fmt.Errorf("%s.name %q has invalid glob syntax: %w", field, setting.Name, err)
		}
		if _, exists := sysfsNames[setting.Name]; exists {
			return fmt.Errorf("%s.name %q duplicates another sysfs setting", field, setting.Name)
		}
		sysfsNames[setting.Name] = struct{}{}
		if setting.Value == "" || setting.Value != strings.TrimSpace(setting.Value) || strings.ContainsAny(setting.Value, "\r\n\x00") || !utf8.ValidString(setting.Value) {
			return fmt.Errorf("%s.value must be a non-empty single-line UTF-8 value without leading or trailing whitespace", field)
		}
	}
	setNames := make([]string, 0, len(config.Sets))
	for name := range config.Sets {
		setNames = append(setNames, name)
	}
	sort.Strings(setNames)
	paths := make(map[string]string)
	systemdNotifications := make(map[string]string)
	totalBytes := 0
	for _, name := range setNames {
		if err := validateHostConfigurationSetName(name); err != nil {
			return err
		}
		set := config.Sets[name]
		state := strings.TrimSpace(set.State)
		if state == "" {
			state = HostConfigurationPresent
		}
		switch state {
		case HostConfigurationPresent:
			if len(set.Files) == 0 {
				return fmt.Errorf("sets[%q].files must not be empty", name)
			}
		case HostConfigurationAbsent:
			if len(set.Files) != 0 || len(set.Notify.Systemd) != 0 {
				return fmt.Errorf("sets[%q] with state absent must not declare files or notifications", name)
			}
			continue
		default:
			return fmt.Errorf("sets[%q].state %q is unsupported", name, set.State)
		}
		for i, file := range set.Files {
			field := fmt.Sprintf("sets[%q].files[%d]", name, i)
			cleaned, err := validateHostConfigurationPath(file.Path)
			if err != nil {
				return fmt.Errorf("%s.path: %w", field, err)
			}
			if strings.HasPrefix(cleaned, "/etc/tmpfiles.d/") {
				return fmt.Errorf("%s.path %q is Katl-owned; configure sysfs writes through hostConfiguration.sysfs", field, cleaned)
			}
			if _, masked := maskedUnits[strings.TrimPrefix(cleaned, "/etc/systemd/system/")]; masked {
				return fmt.Errorf("%s.path %q conflicts with maskedUnits", field, cleaned)
			}
			if owner, exists := paths[cleaned]; exists {
				return fmt.Errorf("%s.path %q is already owned by set %q", field, cleaned, owner)
			}
			paths[cleaned] = name
			hasContent := file.Content != nil
			hasSource := strings.TrimSpace(file.Source) != ""
			if hasContent == hasSource {
				return fmt.Errorf("%s must declare exactly one of content or source", field)
			}
			if hasSource && !allowSource {
				return fmt.Errorf("%s.source must be resolved before installation", field)
			}
			if hasContent {
				// containerd does not start with a drop-in that it cannot
				// parse, whatever else is configured.
				if targetfacts.ContainerdImports(cleaned) {
					if _, _, err := targetfacts.DecodeContainerdConfig([]byte(*file.Content)); err != nil && !errors.Is(err, targetfacts.ErrNoContainerdVersion) {
						return fmt.Errorf("%s: set %q file %s is not a containerd configuration that containerd can read: %w. Fix the file or remove it", field, name, cleaned, err)
					}
				}
				if !utf8.ValidString(*file.Content) {
					return fmt.Errorf("%s.content must be valid UTF-8", field)
				}
				if strings.ContainsRune(*file.Content, '\x00') {
					return fmt.Errorf("%s.content must not contain NUL bytes", field)
				}
				if len(*file.Content) > MaxHostConfigurationFileBytes {
					return fmt.Errorf("%s.content exceeds %d bytes", field, MaxHostConfigurationFileBytes)
				}
				if networkdconfig.IsPath(cleaned) && strings.TrimSpace(*file.Content) == "" {
					return fmt.Errorf("%s.content is required for a networkd file", field)
				}
				totalBytes += len(*file.Content)
			}
			switch file.Mode {
			case 0, 0o600, 0o640, 0o644:
			default:
				return fmt.Errorf("%s.mode %#o is unsupported; use 0600, 0640, or 0644", field, file.Mode)
			}
		}
		if err := validateHostConfigurationNotifications(name, set.Notify); err != nil {
			return err
		}
		for _, notification := range set.Notify.Systemd {
			if _, masked := maskedUnits[notification.Unit]; masked {
				return fmt.Errorf("sets[%q].notify.systemd unit %q conflicts with maskedUnits", name, notification.Unit)
			}
			if action, exists := systemdNotifications[notification.Unit]; exists && action != notification.Action {
				return fmt.Errorf("sets[%q].notify.systemd conflicts with action %q declared by another set for %q", name, action, notification.Unit)
			}
			systemdNotifications[notification.Unit] = notification.Action
		}
	}
	if totalBytes > MaxHostConfigurationTotalBytes {
		return fmt.Errorf("file content exceeds the %d-byte host configuration limit", MaxHostConfigurationTotalBytes)
	}
	return validateSecretFileSets(config.SecretFiles)
}

func validateSecretFileSets(sets map[string]HostConfigurationSecretSet) error {
	names := make([]string, 0, len(sets))
	for name := range sets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if len(name) > 63 || !labelDNSPattern.MatchString(name) {
			return fmt.Errorf("secretFiles[%q] name must be a lowercase DNS label of 63 characters or fewer", name)
		}
		set := sets[name]
		switch state := strings.TrimSpace(set.State); state {
		case "", HostConfigurationPresent:
			if len(set.Files) == 0 {
				return fmt.Errorf("secretFiles[%q].files must not be empty", name)
			}
		case HostConfigurationAbsent:
			if len(set.Files) != 0 {
				return fmt.Errorf("secretFiles[%q] with state absent must not declare files", name)
			}
		default:
			return fmt.Errorf("secretFiles[%q].state %q is unsupported", name, set.State)
		}
		seen := make(map[string]struct{}, len(set.Files))
		for i, file := range set.Files {
			field := fmt.Sprintf("secretFiles[%q].files[%d]", name, i)
			if len(file.Name) > 63 || !secretFileNamePattern.MatchString(file.Name) {
				return fmt.Errorf("%s.name %q must be 63 characters or fewer of lowercase letters, digits, '-', '.' and '_', starting and ending with a letter or digit", field, file.Name)
			}
			if _, exists := seen[file.Name]; exists {
				return fmt.Errorf("%s.name %q duplicates another file in the set", field, file.Name)
			}
			seen[file.Name] = struct{}{}
			switch file.Mode {
			case 0, 0o400, 0o600:
			default:
				return fmt.Errorf("%s.mode %#o is unsupported; use 0400 or 0600", field, file.Mode)
			}
		}
	}
	return nil
}

// ValidateSystemExtensions validates only the generic ownership and
// generation mechanics Katl understands. It deliberately does not inspect the
// application or its configuration syntax.
func ValidateSystemExtensions(extensions []SystemExtension, allowSource bool) error {
	seen := make(map[string]struct{}, len(extensions))
	for i, extension := range extensions {
		field := fmt.Sprintf("[%d]", i)
		if (extension.Bundle == "") == (extension.Release == "") {
			return fmt.Errorf("%s must declare exactly one of release or bundle", field)
		}
		if extension.Release != "" {
			if err := extensionrelease.ValidateRepository(extension.Release); err != nil {
				return fmt.Errorf("%s.release: %w", field, err)
			}
		} else if err := validateSystemExtensionOCIReference(extension.Bundle); err != nil {
			return fmt.Errorf("%s.bundle: %w", field, err)
		}
		repository := extension.Repository()
		if _, ok := seen[repository]; ok {
			return fmt.Errorf("%s repository %q duplicates another system extension", field, repository)
		}
		seen[repository] = struct{}{}
		state := strings.TrimSpace(extension.State)
		if state == "" {
			state = SystemExtensionPresent
		}
		switch state {
		case SystemExtensionAbsent:
			if extension.ResolvedBundle != "" || extension.ReleaseTarget != nil || extension.Kernel != nil || len(extension.Configuration.Files) != 0 || len(extension.Units) != 0 || len(extension.Payloads) != 0 {
				return fmt.Errorf("%s with state absent must not declare resolved metadata, configuration, units, or payloads", field)
			}
			continue
		case SystemExtensionPresent:
		default:
			return fmt.Errorf("%s.state %q is unsupported", field, extension.State)
		}
		if err := validateSystemExtensionFiles(extension.Configuration.Files, allowSource); err != nil {
			return fmt.Errorf("%s.configuration: %w", field, err)
		}
		if err := validateSystemExtensionUnits(extension.Repository(), extension.Units, allowSource); err != nil {
			return fmt.Errorf("%s.units: %w", field, err)
		}
		if !allowSource {
			if err := validateResolvedSystemExtension(field, extension); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateSystemExtensionOCIReference(value string) error {
	_, err := payloadbundle.ParseReference(value)
	return err
}

func validateSystemExtensionFiles(files []HostConfigurationFile, allowSource bool) error {
	if len(files) == 0 {
		return nil
	}
	config := HostConfiguration{Sets: map[string]HostConfigurationSet{
		"extension": {Files: files},
	}}
	return ValidateHostConfiguration(config, allowSource)
}

func validateSystemExtensionUnits(extensionName string, units []SystemExtensionUnit, allowSource bool) error {
	seenUnits := make(map[string]struct{}, len(units))
	for i, unit := range units {
		field := fmt.Sprintf("[%d]", i)
		if strings.TrimSpace(unit.Name) == "" || unit.Name != strings.TrimSpace(unit.Name) || !ValidSystemdUnitName(unit.Name) {
			return fmt.Errorf("%s.name %q must be a single systemd unit name", field, unit.Name)
		}
		if ProtectedSystemdUnit(unit.Name) {
			return fmt.Errorf("%s.name %q is release-critical and cannot be managed by extension %q", field, unit.Name, extensionName)
		}
		if _, ok := seenUnits[unit.Name]; ok {
			return fmt.Errorf("%s.name %q duplicates another declared unit", field, unit.Name)
		}
		seenUnits[unit.Name] = struct{}{}
		seenDropIns := make(map[string]struct{}, len(unit.DropIns))
		for j, dropIn := range unit.DropIns {
			dropField := fmt.Sprintf("%s.dropIns[%d]", field, j)
			name := strings.TrimSpace(dropIn.Name)
			if name == "" || name != dropIn.Name || filepath.Base(name) != name || !strings.HasSuffix(name, ".conf") || strings.Contains(name, "..") {
				return fmt.Errorf("%s.name %q must be a safe basename ending in .conf", dropField, dropIn.Name)
			}
			if _, ok := seenDropIns[name]; ok {
				return fmt.Errorf("%s.name %q duplicates another drop-in", dropField, name)
			}
			seenDropIns[name] = struct{}{}
			hasContent := dropIn.Content != nil
			hasSource := strings.TrimSpace(dropIn.Source) != ""
			if hasContent == hasSource {
				return fmt.Errorf("%s must declare exactly one of content or source", dropField)
			}
			if hasSource && !allowSource {
				return fmt.Errorf("%s.source must be resolved before installation", dropField)
			}
			if hasContent {
				if !utf8.ValidString(*dropIn.Content) || strings.ContainsRune(*dropIn.Content, '\x00') {
					return fmt.Errorf("%s.content must be valid UTF-8 without NUL bytes", dropField)
				}
				if len(*dropIn.Content) > MaxHostConfigurationFileBytes {
					return fmt.Errorf("%s.content exceeds %d bytes", dropField, MaxHostConfigurationFileBytes)
				}
			}
		}
	}
	return nil
}

func validateResolvedSystemExtension(field string, extension SystemExtension) error {
	if extension.Release != "" {
		if extension.ReleaseTarget == nil {
			return fmt.Errorf("%s.releaseTarget is required for a release selection", field)
		}
		if err := extension.ReleaseTarget.Validate(); err != nil {
			return fmt.Errorf("%s.releaseTarget: %w", field, err)
		}
		ref, err := payloadbundle.ParseReference(extension.ResolvedBundle)
		if err != nil || payloadbundle.ManifestDigest(ref) != extension.OCIManifestDigest || extension.OCIManifestDigest == "" {
			return fmt.Errorf("%s.resolvedBundle must pin the resolved OCI manifest digest", field)
		}
		if ref.Name() != extension.Release {
			return fmt.Errorf("%s.resolvedBundle must belong to the selected release repository", field)
		}
	} else if extension.ReleaseTarget != nil {
		return fmt.Errorf("%s explicit bundle must not carry a release selection", field)
	}
	if extension.Kernel != nil {
		if err := extension.Kernel.Validate(); err != nil {
			return fmt.Errorf("%s.kernel: %w", field, err)
		}
	}
	for name, digestValue := range map[string]string{
		"ociManifestDigest":    extension.OCIManifestDigest,
		"bundleManifestDigest": extension.BundleManifestDigest,
	} {
		if !validSHA256Digest(digestValue) {
			return fmt.Errorf("%s.%s must be a sha256 OCI digest", field, name)
		}
	}
	if strings.TrimSpace(extension.ArtifactVersion) == "" || strings.TrimSpace(extension.PayloadVersion) == "" || strings.TrimSpace(extension.Architecture) == "" {
		return fmt.Errorf("%s resolved artifactVersion, payloadVersion, and architecture are required", field)
	}
	if len(extension.SupportedRuntimeInterfaces) == 0 {
		return fmt.Errorf("%s supportedRuntimeInterfaces must not be empty", field)
	}
	if len(extension.Payloads) == 0 {
		return fmt.Errorf("%s must contain at least one payload", field)
	}
	seen := make(map[string]struct{}, len(extension.Payloads))
	sysexts := 0
	for i, payload := range extension.Payloads {
		payloadField := fmt.Sprintf("%s.payloads[%d]", field, i)
		if payload.Name == "" || filepath.Base(payload.Name) != payload.Name {
			return fmt.Errorf("%s.name %q must be a safe extension image name", payloadField, payload.Name)
		}
		if payload.Name == kernelmodule.IndexExtensionName+".raw" {
			return fmt.Errorf("%s.name %q is reserved for generation-owned module indexes", payloadField, payload.Name)
		}
		if _, ok := seen[payload.Name]; ok {
			return fmt.Errorf("%s.name %q duplicates another payload", payloadField, payload.Name)
		}
		seen[payload.Name] = struct{}{}
		switch payload.Role {
		case "systemd-sysext":
			sysexts++
		case "systemd-confext":
		default:
			return fmt.Errorf("%s.role %q is unsupported", payloadField, payload.Role)
		}
		if !validSHA256Digest(payload.Digest) || payload.SizeBytes <= 0 || strings.TrimSpace(payload.MediaType) == "" {
			return fmt.Errorf("%s descriptor digest, mediaType, and positive sizeBytes are required", payloadField)
		}
	}
	if sysexts == 0 {
		return fmt.Errorf("%s must contain at least one systemd-sysext payload", field)
	}
	return nil
}

func validSHA256Digest(value string) bool {
	if !strings.HasPrefix(value, "sha256:") || len(value) != len("sha256:")+sha256.Size*2 {
		return false
	}
	hexValue := strings.TrimPrefix(value, "sha256:")
	if hexValue != strings.ToLower(hexValue) {
		return false
	}
	_, err := hex.DecodeString(hexValue)
	return err == nil
}

func validateHostConfigurationSetName(name string) error {
	if name == "" || name != strings.TrimSpace(name) {
		return fmt.Errorf("host configuration set name %q must not be empty or contain surrounding whitespace", name)
	}
	if len(name) > 63 || !labelDNSPattern.MatchString(name) {
		return fmt.Errorf("host configuration set name %q must be a lowercase DNS label of 63 characters or fewer", name)
	}
	return nil
}

func validateHostConfigurationPath(value string) (string, error) {
	if strings.ContainsRune(value, '\x00') {
		return "", fmt.Errorf("must not contain NUL bytes")
	}
	if !strings.HasPrefix(value, "/") {
		return "", fmt.Errorf("%q must be absolute", value)
	}
	cleaned := path.Clean(value)
	if value != cleaned {
		return "", fmt.Errorf("%q must be normalized as %q", value, cleaned)
	}
	if cleaned == "/etc" || !strings.HasPrefix(cleaned, "/etc/") {
		return "", fmt.Errorf("%q must name a regular file below /etc", value)
	}
	if err := CheckProtectedEtcPath(cleaned); err != nil {
		return "", err
	}
	if err := networkdconfig.ValidatePath(cleaned); err != nil {
		return "", err
	}
	return cleaned, nil
}

// CheckProtectedEtcPath rejects a clean absolute path owned by KatlOS.
func CheckProtectedEtcPath(value string) error {
	if owner, prefix := hostpaths.Protected(value); owner != hostpaths.Unprotected {
		if prefix == "" {
			return fmt.Errorf("%q is owned by KatlOS", value)
		}
		return fmt.Errorf("%q is below KatlOS-owned prefix %q", value, prefix)
	}
	if protectedSystemdPath(value) {
		return fmt.Errorf("%q is protected systemd configuration", value)
	}
	return nil
}

// ValidSystemdUnitName checks the unit name syntax accepted by Katl.
func ValidSystemdUnitName(name string) bool {
	return len(name) <= 255 && systemdNotificationUnitPattern.MatchString(name)
}

func protectedSystemdPath(value string) bool {
	const prefix = "/etc/systemd/system/"
	if !strings.HasPrefix(value, prefix) {
		return false
	}
	relative := strings.TrimPrefix(value, prefix)
	unit := strings.Split(relative, "/")[0]
	if strings.HasSuffix(unit, ".wants") || strings.HasSuffix(unit, ".requires") {
		return true
	}
	unit = strings.TrimSuffix(unit, ".d")
	return ProtectedSystemdUnit(unit)
}

// ProtectedSystemdUnit reports whether KatlOS reserves a unit name.
func ProtectedSystemdUnit(unit string) bool {
	if strings.HasPrefix(unit, "katl") {
		return true
	}
	switch unit {
	case "containerd.service", "efi.mount", "etc-kubernetes.mount", "kubelet.service",
		"sshd.service", "systemd-boot-check-no-failures.service",
		"systemd-boot-system-token.service", "systemd-confext.service",
		"systemd-hostnamed.service", "systemd-networkd.service",
		"systemd-resolved.service", "systemd-sysext.service", "var.mount":
		return true
	default:
		return false
	}
}

func validateHostConfigurationNotifications(setName string, notifications HostConfigurationNotifications) error {
	seen := make(map[string]string)
	for i, notification := range notifications.Systemd {
		field := fmt.Sprintf("sets[%q].notify.systemd[%d]", setName, i)
		unit := strings.TrimSpace(notification.Unit)
		if unit == "" || unit != notification.Unit || !ValidSystemdUnitName(unit) {
			return fmt.Errorf("%s.unit %q must be a single systemd unit name", field, notification.Unit)
		}
		if ProtectedSystemdUnit(unit) {
			return fmt.Errorf("%s.unit %q is release-critical and cannot be notified", field, unit)
		}
		switch notification.Action {
		case "reload", "restart", "reload-or-restart", "try-reload-or-restart", "try-restart":
		default:
			return fmt.Errorf("%s.action %q is unsupported", field, notification.Action)
		}
		if action, exists := seen[unit]; exists && action != notification.Action {
			return fmt.Errorf("%s conflicts with action %q already declared for %q", field, action, unit)
		}
		seen[unit] = notification.Action
	}
	return nil
}

var systemdNotificationUnitPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:_.@-]*\.(?:service|socket|target|timer|path|mount|automount|slice|scope|device|swap)$`)

func validateNameRef(field string, value string) error {
	if value == "" {
		return nil
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("%s %q must not contain leading or trailing whitespace", field, value)
	}
	if value != filepath.Base(value) || value == "." || value == ".." {
		return fmt.Errorf("%s %q must be a single path segment", field, value)
	}
	if len(value) > 63 {
		return fmt.Errorf("%s %q must be 63 characters or fewer", field, value)
	}
	if !isLowercaseLetterOrDigit(rune(value[0])) || !isLowercaseLetterOrDigit(rune(value[len(value)-1])) {
		return fmt.Errorf("%s %q must start and end with a lowercase letter or digit", field, value)
	}
	for _, r := range value {
		ok := isLowercaseLetterOrDigit(r) || r == '-'
		if !ok {
			return fmt.Errorf("%s %q must contain only lowercase letters, digits, and dashes", field, value)
		}
	}
	return nil
}

func isLowercaseLetterOrDigit(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= '0' && r <= '9'
}

// validateTargetDisk checks the system disk selector. byID, wwn, and serial keep
// the presence-only validation persisted manifests were accepted with; the
// installer still matches them exactly.
func validateTargetDisk(selector DiskSelector) error {
	target := selector.Target()
	stable := target.Stable()
	target.ByID, target.WWN, target.Serial = "", "", ""
	err := target.Validate()
	if stable && errors.Is(err, discovery.ErrMissingTargetDiskSelector) {
		return nil
	}
	return err
}

func validateDiskSelector(field string, selector DiskSelector) error {
	if selector.ByPath != "" || selector.GPTGUID != "" || selector.Name != "" || selector.Model != "" || selector.Size != "" || selector.Type != "" {
		return fmt.Errorf("%s supports only byID, wwn, or serial; byPath, gptGUID, name, model, size, and type select only the system disk", field)
	}
	selected := 0
	for _, value := range []string{selector.ByID, selector.WWN, selector.Serial} {
		if strings.TrimSpace(value) != "" {
			selected++
		}
	}
	if selected != 1 {
		return fmt.Errorf("%s must set exactly one of byID, wwn, or serial", field)
	}
	return nil
}

// MissingKatlosImage is the validation failure of a manifest that names no
// KatlOS image where none comes from the installer.
const MissingKatlosImage = "katlosImage must set url or localRef"

func validateKatlosImage(image KatlosImage) error {
	const field = "katlosImage"
	urlValue := strings.TrimSpace(image.URL)
	localRef := strings.TrimSpace(image.LocalRef)
	if image.URL != urlValue {
		return fmt.Errorf("%s.url must not contain leading or trailing whitespace", field)
	}
	if image.LocalRef != localRef {
		return fmt.Errorf("%s.localRef must not contain leading or trailing whitespace", field)
	}
	switch {
	case urlValue == "" && localRef == "":
		return errors.New(MissingKatlosImage)
	case urlValue != "" && localRef != "":
		return fmt.Errorf("%s must not set both url and localRef", field)
	}
	if urlValue != "" {
		parsed, err := url.Parse(urlValue)
		if err != nil {
			return fmt.Errorf("%s.url is invalid: %w", field, err)
		}
		if parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("%s.url must be absolute", field)
		}
	}
	if localRef != "" {
		if filepath.IsAbs(localRef) || filepath.Clean(localRef) != localRef || !localRefRE.MatchString(localRef) {
			return fmt.Errorf("%s.localRef %q must be a clean relative path", field, localRef)
		}
		for _, segment := range strings.Split(localRef, "/") {
			if segment == "." || segment == ".." {
				return fmt.Errorf("%s.localRef %q must not contain dot segments", field, localRef)
			}
		}
	}
	if strings.TrimSpace(image.SHA256) == "" {
		return fmt.Errorf("%s.sha256 is required", field)
	}
	if err := validateSHA256(image.SHA256); err != nil {
		return fmt.Errorf("%s.sha256 is invalid: %w", field, err)
	}
	if image.SizeBytes == 0 {
		return fmt.Errorf("%s.sizeBytes is required", field)
	}
	if strings.TrimSpace(image.Version) == "" {
		return fmt.Errorf("%s.version is required", field)
	}
	if strings.TrimSpace(image.Architecture) == "" {
		return fmt.Errorf("%s.architecture is required", field)
	}
	if image.Role != "install" {
		return fmt.Errorf("%s.role must be install", field)
	}
	return nil
}

func validateSHA256(value string) error {
	if len(value) != sha256.Size*2 {
		return fmt.Errorf("must be %d lowercase hex characters", sha256.Size*2)
	}
	if value != strings.ToLower(value) {
		return fmt.Errorf("must be lowercase hex")
	}
	if _, err := hex.DecodeString(value); err != nil {
		return err
	}
	return nil
}

func DefaultRootDiskProfile() RootDiskProfile {
	return RootDiskProfile{
		ESPSizeMiB:      disk.DefaultESPSizeMiB,
		RootSlotSizeMiB: 8192,
		StateFilesystem: "ext4",
		StateMinSizeMiB: 8192,
		InitialRootSlot: disk.RootSlotA,
	}
}

func BuildDiskLayoutRequest(manifest Manifest, profile RootDiskProfile, runtimeRootSizeMiB uint64) (disk.DiskLayoutRequest, error) {
	if profile.ESPSizeMiB == 0 {
		profile.ESPSizeMiB = disk.DefaultESPSizeMiB
	}
	if profile.RootSlotSizeMiB == 0 {
		profile.RootSlotSizeMiB = 8192
	}
	if profile.StateFilesystem == "" {
		profile.StateFilesystem = "ext4"
	}
	if profile.StateMinSizeMiB == 0 {
		profile.StateMinSizeMiB = 8192
	}
	if profile.InitialRootSlot == "" {
		profile.InitialRootSlot = disk.RootSlotA
	}

	volumes := BuildVolumeRequests(manifest.Install.Volumes)

	return disk.DiskLayoutRequest{
		TargetDisk:         manifest.Install.TargetDisk.Target(),
		ESPSizeMiB:         profile.ESPSizeMiB,
		XBOOTLDRSizeMiB:    profile.XBOOTLDRSizeMiB,
		RootA:              disk.RootSlotRequest{SizeMiB: profile.RootSlotSizeMiB},
		RootB:              disk.RootSlotRequest{SizeMiB: profile.RootSlotSizeMiB},
		State:              disk.StatePartitionRequest{Filesystem: profile.StateFilesystem, MinSizeMiB: profile.StateMinSizeMiB, Encrypted: manifest.Install.State.Encrypted()},
		Volumes:            volumes,
		InitialRootSlot:    profile.InitialRootSlot,
		RuntimeRootSizeMiB: runtimeRootSizeMiB,
	}, nil
}

func BuildVolumeRequests(volumes []Volume) []disk.VolumeRequest {
	requests := make([]disk.VolumeRequest, 0, len(volumes))
	for _, volume := range volumes {
		request := disk.VolumeRequest{
			Name:       volume.Name,
			Filesystem: volume.Filesystem,
			Wipe:       volume.Wipe,
			Encrypted:  volume.Encrypted(),
		}
		if volume.Selector.Disk != nil {
			selector := volume.Selector.Disk.Target()
			request.Disk = &selector
		} else {
			selector := partitionSelector(volume.Name, *volume.Selector.Partition)
			request.Partition = &selector
		}
		requests = append(requests, request)
	}
	return requests
}

func partitionSelector(name string, selector PartitionSelector) discovery.PartitionSelector {
	out := discovery.PartitionSelector{
		ByID:           selector.ByID,
		PartUUID:       selector.PartUUID,
		FilesystemUUID: selector.FilesystemUUID,
	}
	if out.ByID == "" && out.PartUUID == "" && out.FilesystemUUID == "" {
		out.PartLabel = "u-" + name
	}
	return out
}

// validInterfaceName follows the kernel's interface name rules.
func validInterfaceName(name string) bool {
	if name == "" || len(name) > 15 || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, "/: \t\n\x00")
}
