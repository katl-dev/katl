package configbundle

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/katl-dev/katl/internal/installer/manifest"
)

func mergeSourceNodeLayer(base, next SourceNodeLayer) (SourceNodeLayer, error) {
	out := cloneSourceNodeLayer(base)
	if next.GenerationRetention != nil {
		policy := *next.GenerationRetention
		out.GenerationRetention = &policy
	}
	if next.TimeSync != nil {
		timeSync := *next.TimeSync
		out.TimeSync = &timeSync
	}
	if keys, ok := next.Access.SSH.AuthorizedKeys.Get(); ok {
		out.Access.SSH.AuthorizedKeys = supplied(slices.Clone(keys))
	}
	if next.Kernel != nil {
		out.Kernel = cloneSourceKernelConfig(next.Kernel)
	}
	out.HostConfiguration = mergeSourceHostConfiguration(out.HostConfiguration, next.HostConfiguration)
	var err error
	out.SystemExtensions, err = mergeSourceSystemExtensions(out.SystemExtensions, next.SystemExtensions)
	if err != nil {
		return SourceNodeLayer{}, err
	}
	out.Install.SystemDisk = mergeSourceSystemDiskSelector(out.Install.SystemDisk, next.Install.SystemDisk)
	// Encryption is one value: a node's replaces the default whole, so that
	// type none inherits no unlock mechanism.
	if next.Storage.State.Encryption != nil {
		out.Storage.State = next.Storage.State
	}
	out.Storage.Volumes, err = mergeSourceStorageVolumes(out.Storage.Volumes, next.Storage.Volumes)
	if err != nil {
		return SourceNodeLayer{}, err
	}
	if strings.TrimSpace(next.Kubernetes.Address) != "" {
		out.Kubernetes.Address = strings.TrimSpace(next.Kubernetes.Address)
	}
	out.Kubernetes.Labels = mergeSourceLabels(out.Kubernetes.Labels, next.Kubernetes.Labels)
	if taints, ok := next.Kubernetes.Taints.Get(); ok {
		out.Kubernetes.Taints = supplied(slices.Clone(taints))
	}
	if next.Kubernetes.Kubelet != nil {
		out.Kubernetes.Kubelet = cloneSourceKubeletConfig(next.Kubernetes.Kubelet)
	}
	return out, nil
}

func cloneSourceNodeLayer(layer SourceNodeLayer) SourceNodeLayer {
	out := layer
	out.Access.SSH.AuthorizedKeys = cloneOptionalSlice(layer.Access.SSH.AuthorizedKeys)
	out.Kernel = cloneSourceKernelConfig(layer.Kernel)
	out.HostConfiguration = cloneSourceHostConfiguration(layer.HostConfiguration)
	out.SystemExtensions = cloneOptionalSourceSystemExtensions(layer.SystemExtensions)
	out.Install.SystemDisk = cloneSourceSystemDiskSelector(layer.Install.SystemDisk)
	out.Storage.Volumes = cloneOptionalStorageVolumes(layer.Storage.Volumes)
	out.Kubernetes.Labels = cloneOptionalMap(layer.Kubernetes.Labels)
	out.Kubernetes.Taints = cloneOptionalSlice(layer.Kubernetes.Taints)
	out.Kubernetes.Kubelet = cloneSourceKubeletConfig(layer.Kubernetes.Kubelet)
	return out
}

func cloneSourceKubeletConfig(config *SourceKubeletConfig) *SourceKubeletConfig {
	if config == nil {
		return nil
	}
	copy := *config
	return &copy
}

func mergeSourceHostConfiguration(base, next SourceHostConfiguration) SourceHostConfiguration {
	out := cloneSourceHostConfiguration(base)
	if units, ok := next.EnabledUnits.Get(); ok {
		out.EnabledUnits = supplied(slices.Clone(units))
	}
	if units, ok := next.MaskedUnits.Get(); ok {
		out.MaskedUnits = supplied(slices.Clone(units))
	}
	if netdevs, ok := next.PreservedNetdevs.Get(); ok {
		out.PreservedNetdevs = supplied(slices.Clone(netdevs))
	}
	if sysfs, ok := next.Sysfs.Get(); ok {
		out.Sysfs = supplied(slices.Clone(sysfs))
	}
	out.SecretFiles = mergeSourceSecretFiles(out.SecretFiles, next.SecretFiles)
	nextSets, ok := next.FileSets.Get()
	if !ok {
		return out
	}
	if len(nextSets) == 0 {
		out.FileSets = supplied(map[string]SourceHostConfigurationFileSet{})
		return out
	}
	sets := map[string]SourceHostConfigurationFileSet{}
	if baseSets, present := out.FileSets.Get(); present {
		for name, set := range baseSets {
			if strings.TrimSpace(set.State) != manifest.HostConfigurationAbsent {
				sets[name] = cloneSourceHostConfigurationFileSet(set)
			}
		}
	}
	for name, set := range nextSets {
		if strings.TrimSpace(set.State) == manifest.HostConfigurationAbsent {
			delete(sets, name)
			continue
		}
		sets[name] = cloneSourceHostConfigurationFileSet(set)
	}
	out.FileSets = supplied(sets)
	return out
}

func mergeSourceSecretFiles(base, next Optional[map[string]SourceHostConfigurationSecretSet]) Optional[map[string]SourceHostConfigurationSecretSet] {
	nextSets, ok := next.Get()
	if ok && len(nextSets) == 0 {
		return supplied(map[string]SourceHostConfigurationSecretSet{})
	}
	baseSets, baseOK := base.Get()
	if !ok && !baseOK {
		return base
	}
	// An inherited absent set is dropped even when the next layer says nothing.
	sets := map[string]SourceHostConfigurationSecretSet{}
	for name, set := range baseSets {
		if strings.TrimSpace(set.State) != manifest.HostConfigurationAbsent {
			sets[name] = cloneSourceSecretSet(set)
		}
	}
	for name, set := range nextSets {
		if strings.TrimSpace(set.State) == manifest.HostConfigurationAbsent {
			delete(sets, name)
			continue
		}
		sets[name] = cloneSourceSecretSet(set)
	}
	return supplied(sets)
}

func cloneSourceSecretSet(set SourceHostConfigurationSecretSet) SourceHostConfigurationSecretSet {
	set.Files = slices.Clone(set.Files)
	return set
}

func mergeSourceSystemExtensions(base, next Optional[[]SourceSystemExtension]) (Optional[[]SourceSystemExtension], error) {
	nextExtensions, ok := next.Get()
	if !ok {
		return cloneOptionalSourceSystemExtensions(base), nil
	}
	if len(nextExtensions) == 0 {
		return supplied([]SourceSystemExtension{}), nil
	}
	entries := map[string]SourceSystemExtension{}
	if baseExtensions, present := base.Get(); present {
		for _, extension := range baseExtensions {
			if strings.TrimSpace(extension.State) != manifest.SystemExtensionAbsent {
				entries[extension.repository()] = cloneSourceSystemExtension(extension)
			}
		}
	}
	seen := map[string]struct{}{}
	for _, extension := range nextExtensions {
		if _, exists := seen[extension.repository()]; exists {
			return Optional[[]SourceSystemExtension]{}, fmt.Errorf("systemExtensions contains duplicate repository %q", extension.repository())
		}
		seen[extension.repository()] = struct{}{}
		if strings.TrimSpace(extension.State) == manifest.SystemExtensionAbsent {
			delete(entries, extension.repository())
			continue
		}
		entries[extension.repository()] = cloneSourceSystemExtension(extension)
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	values := make([]SourceSystemExtension, 0, len(names))
	for _, name := range names {
		values = append(values, entries[name])
	}
	return supplied(values), nil
}

// VolumesWithoutDisk returns the data volumes the cluster defaults give node for
// which neither they nor its entry identify a disk or partition. Defaults cannot
// identify one, so the node's entry has to.
func (source SourceConfig) VolumesWithoutDisk(node SourceNode) ([]SourceStorageVolume, error) {
	resolved, err := mergeSourceNodeLayer(source.Spec.Defaults, sourceNodeLayer(node))
	if err != nil {
		return nil, err
	}
	volumes, _ := resolved.Storage.Volumes.Get()
	var missing []SourceStorageVolume
	for _, volume := range volumes {
		if strings.TrimSpace(volume.State) == manifest.SystemExtensionAbsent {
			continue
		}
		selector := lowerVolumeSelector(volume.Selector)
		if selector.Partition != nil {
			continue
		}
		if disk := selector.Disk; disk == nil || disk.ByID == "" && disk.WWN == "" && disk.Serial == "" {
			missing = append(missing, volume)
		}
	}
	return missing, nil
}

func mergeSourceStorageVolumes(base, next Optional[[]SourceStorageVolume]) (Optional[[]SourceStorageVolume], error) {
	nextDisks, ok := next.Get()
	if !ok {
		return cloneOptionalStorageVolumes(base), nil
	}
	if len(nextDisks) == 0 {
		return supplied([]SourceStorageVolume{}), nil
	}
	entries := map[string]SourceStorageVolume{}
	if baseDisks, present := base.Get(); present {
		for _, disk := range baseDisks {
			if strings.TrimSpace(disk.State) != manifest.SystemExtensionAbsent {
				entries[disk.Name] = cloneSourceStorageVolume(disk)
			}
		}
	}
	seen := map[string]struct{}{}
	for _, disk := range nextDisks {
		name := strings.TrimSpace(disk.Name)
		if _, exists := seen[name]; exists {
			return Optional[[]SourceStorageVolume]{}, fmt.Errorf("storage.volumes contains duplicate name %q", name)
		}
		seen[name] = struct{}{}
		if strings.TrimSpace(disk.State) == manifest.SystemExtensionAbsent {
			delete(entries, name)
			continue
		}
		disk.Name = name
		if inherited, exists := entries[name]; exists {
			disk = mergeSourceStorageVolume(inherited, disk)
		}
		entries[name] = cloneSourceStorageVolume(disk)
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	values := make([]SourceStorageVolume, 0, len(names))
	for _, name := range names {
		values = append(values, entries[name])
	}
	return supplied(values), nil
}

func mergeSourceStorageVolume(base, next SourceStorageVolume) SourceStorageVolume {
	out := cloneSourceStorageVolume(base)
	out.Name = next.Name
	out.State = next.State
	out.Selector = mergeSourceVolumeSelector(out.Selector, next.Selector)
	if value, ok := next.Filesystem.Get(); ok {
		out.Filesystem = supplied(value)
	}
	if value, ok := next.Wipe.Get(); ok {
		out.Wipe = supplied(value)
	}
	// Encryption is one value, as it is for state.
	if next.Encryption != nil {
		out.Encryption = next.Encryption
	}
	return out
}

func mergeSourceVolumeSelector(base, next *SourceVolumeSelector) *SourceVolumeSelector {
	if next == nil {
		return cloneSourceVolumeSelector(base)
	}
	out := cloneSourceVolumeSelector(base)
	if out == nil {
		out = &SourceVolumeSelector{}
	}
	switch {
	case next.Disk != nil:
		if out.Partition != nil {
			out.Disk = nil
		}
		out.Disk = mergeSourceDiskSelector(out.Disk, next.Disk)
		out.Partition = nil
	case next.Partition != nil:
		if out.Disk != nil {
			out.Partition = nil
		}
		out.Partition = mergeSourcePartitionSelector(out.Partition, next.Partition)
		out.Disk = nil
	}
	return out
}

func mergeSourceDiskSelector(base, next *SourceDiskSelector) *SourceDiskSelector {
	if next == nil {
		return cloneSourceDiskSelector(base)
	}
	out := cloneSourceDiskSelector(base)
	if out == nil {
		out = &SourceDiskSelector{}
	}
	if value, ok := next.ByID.Get(); ok {
		out.ByID = supplied(value)
	}
	if value, ok := next.WWN.Get(); ok {
		out.WWN = supplied(value)
	}
	if value, ok := next.Serial.Get(); ok {
		out.Serial = supplied(value)
	}
	if value, ok := next.MinSizeMiB.Get(); ok {
		out.MinSizeMiB = supplied(value)
	}
	return out
}

func mergeSourceSystemDiskSelector(base, next *SourceSystemDiskSelector) *SourceSystemDiskSelector {
	if next == nil {
		return cloneSourceSystemDiskSelector(base)
	}
	out := cloneSourceSystemDiskSelector(base)
	if out == nil {
		out = &SourceSystemDiskSelector{}
	}
	for _, field := range []struct{ out, next *Optional[string] }{
		{&out.ByID, &next.ByID}, {&out.WWN, &next.WWN}, {&out.Serial, &next.Serial},
		{&out.ByPath, &next.ByPath}, {&out.GPTGUID, &next.GPTGUID}, {&out.Name, &next.Name},
		{&out.Model, &next.Model}, {&out.Size, &next.Size}, {&out.Type, &next.Type},
	} {
		if value, ok := field.next.Get(); ok {
			*field.out = supplied(value)
		}
	}
	if value, ok := next.MinSizeMiB.Get(); ok {
		out.MinSizeMiB = supplied(value)
	}
	return out
}

func mergeSourcePartitionSelector(base, next *SourcePartitionSelector) *SourcePartitionSelector {
	if next == nil {
		return cloneSourcePartitionSelector(base)
	}
	out := cloneSourcePartitionSelector(base)
	if out == nil {
		out = &SourcePartitionSelector{}
	}
	if value, ok := next.ByID.Get(); ok {
		out.ByID = supplied(value)
	}
	if value, ok := next.PartUUID.Get(); ok {
		out.PartUUID = supplied(value)
	}
	if value, ok := next.FilesystemUUID.Get(); ok {
		out.FilesystemUUID = supplied(value)
	}
	if value, ok := next.ByVolumeName.Get(); ok {
		out.ByVolumeName = supplied(value)
	}
	return out
}

func mergeSourceLabels(base, next Optional[map[string]string]) Optional[map[string]string] {
	nextLabels, ok := next.Get()
	if !ok {
		return cloneOptionalMap(base)
	}
	if len(nextLabels) == 0 {
		return supplied(map[string]string{})
	}
	values := map[string]string{}
	if baseLabels, present := base.Get(); present {
		values = maps.Clone(baseLabels)
	}
	maps.Copy(values, nextLabels)
	return supplied(values)
}

func lowerSSHAccess(access SourceSSHAccess) manifest.SSHIdentity {
	keys, ok := access.AuthorizedKeys.Get()
	if !ok {
		return manifest.SSHIdentity{}
	}
	return manifest.SSHIdentity{AuthorizedKeys: slices.Clone(keys)}
}

func lowerKernelConfig(config *SourceKernelConfig) *manifest.KernelConfig {
	if config == nil {
		return nil
	}
	commandLine, _ := config.CommandLine.Get()
	return &manifest.KernelConfig{CommandLine: slices.Clone(commandLine)}
}

func lowerHostConfiguration(config SourceHostConfiguration) manifest.HostConfiguration {
	var sysfs []manifest.HostConfigurationSysfsSetting
	if settings, ok := config.Sysfs.Get(); ok {
		sysfs = make([]manifest.HostConfigurationSysfsSetting, 0, len(settings))
		for _, setting := range settings {
			sysfs = append(sysfs, manifest.HostConfigurationSysfsSetting{Name: setting.Path, Value: setting.Value})
		}
	}
	var sets map[string]manifest.HostConfigurationSet
	if fileSets, ok := config.FileSets.Get(); ok {
		sets = make(map[string]manifest.HostConfigurationSet, len(fileSets))
		for name, set := range fileSets {
			sets[name] = manifest.HostConfigurationSet{
				State: set.State,
				Files: slices.Clone(set.Files),
				Notify: manifest.HostConfigurationNotifications{
					Systemd: slices.Clone(set.OnChange.Systemd),
				},
			}
		}
	}
	var secretFiles map[string]manifest.HostConfigurationSecretSet
	if sourceSets, ok := config.SecretFiles.Get(); ok {
		secretFiles = make(map[string]manifest.HostConfigurationSecretSet, len(sourceSets))
		for name, set := range sourceSets {
			secretFiles[name] = lowerSecretSet(set)
		}
	}
	return manifest.HostConfiguration{EnabledUnits: slices.Clone(config.EnabledUnits.Value()), MaskedUnits: slices.Clone(config.MaskedUnits.Value()), PreservedNetdevs: slices.Clone(config.PreservedNetdevs.Value()), Sysfs: sysfs, Sets: sets, SecretFiles: secretFiles}
}

// lowerSecretSet drops source references: nodes never resolve them.
func lowerSecretSet(set SourceHostConfigurationSecretSet) manifest.HostConfigurationSecretSet {
	out := manifest.HostConfigurationSecretSet{State: set.State}
	for _, file := range set.Files {
		var mode uint32 // source validation reports an unsupported mode
		switch file.Mode {
		case "", "0400":
			mode = 0o400
		case "0600":
			mode = 0o600
		}
		out.Files = append(out.Files, manifest.HostConfigurationSecretFile{Name: file.Name, Mode: mode})
	}
	return out
}

func lowerDiskSelector(selector *SourceDiskSelector) *manifest.DiskSelector {
	if selector == nil {
		return nil
	}
	return &manifest.DiskSelector{
		ByID:       selector.ByID.Value(),
		WWN:        selector.WWN.Value(),
		Serial:     selector.Serial.Value(),
		MinSizeMiB: selector.MinSizeMiB.Value(),
	}
}

func lowerSystemDiskSelector(selector *SourceSystemDiskSelector) *manifest.DiskSelector {
	if selector == nil {
		return nil
	}
	return &manifest.DiskSelector{
		ByID:       selector.ByID.Value(),
		WWN:        selector.WWN.Value(),
		Serial:     selector.Serial.Value(),
		ByPath:     selector.ByPath.Value(),
		GPTGUID:    selector.GPTGUID.Value(),
		Name:       selector.Name.Value(),
		Model:      selector.Model.Value(),
		Size:       selector.Size.Value(),
		Type:       selector.Type.Value(),
		MinSizeMiB: selector.MinSizeMiB.Value(),
	}
}

func lowerStorageVolumes(disks Optional[[]SourceStorageVolume]) []manifest.Volume {
	values, ok := disks.Get()
	if !ok {
		return nil
	}
	out := make([]manifest.Volume, 0, len(values))
	for _, disk := range values {
		if strings.TrimSpace(disk.State) == manifest.SystemExtensionAbsent {
			continue
		}
		out = append(out, manifest.Volume{
			Name:       strings.TrimSpace(disk.Name),
			Selector:   lowerVolumeSelector(disk.Selector),
			Filesystem: disk.Filesystem.Value(),
			Wipe:       disk.Wipe.Value(),
			Encryption: requestedEncryption(disk.Encryption),
		})
	}
	return out
}

// requestedEncryption drops a volume's type none, which only overrides a
// default, so that a node without encryption is configured in a form every
// runtime reads. An invalid value is kept for validation to refuse.
func requestedEncryption(encryption *manifest.Encryption) *manifest.Encryption {
	if encryption != nil && *encryption == (manifest.Encryption{Type: manifest.EncryptionNone}) {
		return nil
	}
	return encryption
}

func lowerVolumeSelector(selector *SourceVolumeSelector) manifest.VolumeSelector {
	if selector == nil {
		return manifest.VolumeSelector{}
	}
	out := manifest.VolumeSelector{Disk: lowerDiskSelector(selector.Disk)}
	if selector.Partition != nil {
		out.Partition = &manifest.PartitionSelector{
			ByID:           selector.Partition.ByID.Value(),
			PartUUID:       selector.Partition.PartUUID.Value(),
			FilesystemUUID: selector.Partition.FilesystemUUID.Value(),
		}
	}
	return out
}

func lowerLabels(labels Optional[map[string]string]) map[string]string {
	values, ok := labels.Get()
	if !ok {
		return nil
	}
	return maps.Clone(values)
}

func lowerTaints(taints Optional[[]manifest.NodeTaint]) []manifest.NodeTaint {
	values, ok := taints.Get()
	if !ok {
		return nil
	}
	return slices.Clone(values)
}

func validateDefaultSystemDisk(selector *SourceSystemDiskSelector) error {
	if selector == nil {
		return nil
	}
	for _, value := range []Optional[string]{selector.ByID, selector.WWN, selector.Serial, selector.ByPath, selector.GPTGUID, selector.Name} {
		if configured, ok := value.Get(); ok && strings.TrimSpace(configured) != "" {
			return fmt.Errorf("identifying selectors byID, wwn, serial, byPath, gptGUID, and name must be set per node; defaults may set model, size, type, and minSizeMiB")
		}
	}
	return nil
}

func validateDefaultStorageVolumes(disks Optional[[]SourceStorageVolume]) error {
	values, ok := disks.Get()
	if !ok {
		return nil
	}
	var errs []error
	for i, volume := range values {
		field := fmt.Sprintf("spec.defaults.storage.volumes[%d]", i)
		if wipe, supplied := volume.Wipe.Get(); supplied && wipe {
			errs = append(errs, fmt.Errorf("%s.wipe must not be true in defaults; set destructive authority on a concrete node volume", field))
		}
		if volume.Selector == nil {
			continue
		}
		if volume.Selector.Partition != nil {
			errs = append(errs, fmt.Errorf("%s.selector.partition identifies a target and must be set on a concrete node volume", field))
		}
		if volume.Selector.Disk == nil {
			continue
		}
		for _, identity := range []struct {
			name  string
			value Optional[string]
		}{
			{name: "byID", value: volume.Selector.Disk.ByID},
			{name: "wwn", value: volume.Selector.Disk.WWN},
			{name: "serial", value: volume.Selector.Disk.Serial},
		} {
			if configured, supplied := identity.value.Get(); supplied && strings.TrimSpace(configured) != "" {
				errs = append(errs, fmt.Errorf("%s.selector.disk.%s identifies a target and must be set on a concrete node volume", field, identity.name))
			}
		}
	}
	return newValidationErrors(validationIssuesFromErrors(errs, nil))
}

func validateSourceStorageVolumes(field string, disks Optional[[]SourceStorageVolume], requireComplete bool) error {
	values, ok := disks.Get()
	if !ok {
		return nil
	}
	var errs []error
	seen := map[string]struct{}{}
	for i, disk := range values {
		name := strings.TrimSpace(disk.Name)
		if name == "" {
			errs = append(errs, fmt.Errorf("%s[%d].name is required", field, i))
		} else if _, exists := seen[name]; exists {
			errs = append(errs, fmt.Errorf("%s[%d].name %q duplicates another volume", field, i, name))
		} else {
			seen[name] = struct{}{}
		}
		switch state := strings.TrimSpace(disk.State); state {
		case "", manifest.SystemExtensionPresent, manifest.SystemExtensionAbsent:
		default:
			errs = append(errs, fmt.Errorf("%s[%d].state must be %q or %q", field, i, manifest.SystemExtensionPresent, manifest.SystemExtensionAbsent))
		}
		if strings.TrimSpace(disk.State) == manifest.SystemExtensionAbsent {
			continue
		}
		if disk.Selector != nil && disk.Selector.Disk != nil && disk.Selector.Partition != nil {
			errs = append(errs, fmt.Errorf("%s[%d].selector must set exactly one of disk or partition", field, i))
		}
		if disk.Selector != nil && disk.Selector.Partition != nil {
			selected := 0
			for _, identity := range []Optional[string]{
				disk.Selector.Partition.ByID,
				disk.Selector.Partition.PartUUID,
				disk.Selector.Partition.FilesystemUUID,
			} {
				if value, supplied := identity.Get(); supplied && strings.TrimSpace(value) != "" {
					selected++
				}
			}
			if byVolumeName, supplied := disk.Selector.Partition.ByVolumeName.Get(); supplied && byVolumeName {
				selected++
			}
			if selected > 1 || requireComplete && selected != 1 {
				errs = append(errs, fmt.Errorf("%s[%d].selector.partition must set exactly one of byID, partUUID, filesystemUUID, or byVolumeName: true", field, i))
			}
		}
		if !requireComplete {
			continue
		}
		volume := lowerStorageVolumes(supplied([]SourceStorageVolume{disk}))
		if err := manifest.ValidateVolumes(volume); err != nil {
			message := strings.Replace(err.Error(), "install.volumes[0]", fmt.Sprintf("%s[%d]", field, i), 1)
			errs = append(errs, fmt.Errorf("%s", message))
		}
	}
	return newValidationErrors(validationIssuesFromErrors(errs, nil))
}

func validateResolvedSourceNode(path string, layer SourceNodeLayer) error {
	return newValidationErrors(validationIssuesFromErrors(validateResolvedSourceNodeLayerIssues(path, layer), nil))
}

func validateResolvedSourceNodeLayerIssues(path string, layer SourceNodeLayer) []error {
	var errs []error
	if keys, ok := layer.Access.SSH.AuthorizedKeys.Get(); !ok || len(keys) == 0 {
		errs = append(errs, fmt.Errorf("%s.access.ssh.authorizedKeys must not be empty", path))
	} else {
		for i, key := range keys {
			if !manifest.ValidAuthorizedKey(key) {
				errs = append(errs, fmt.Errorf("%s.access.ssh.authorizedKeys[%d] must be an SSH public key", path, i))
			}
		}
	}
	if layer.Install.SystemDisk == nil {
		errs = append(errs, fmt.Errorf("%s.install.systemDisk is required", path))
	} else {
		if err := lowerSystemDiskSelector(layer.Install.SystemDisk).Target().Validate(); err != nil {
			errs = append(errs, fmt.Errorf("%s.install.systemDisk: %w", path, err))
		}
	}
	if err := layer.Storage.State.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("%s.storage.state.%w", path, err))
	}
	if err := validateSourceStorageVolumes(path+".storage.volumes", layer.Storage.Volumes, true); err != nil {
		errs = append(errs, err)
	}
	if layer.GenerationRetention != nil {
		if _, _, err := layer.GenerationRetention.Limits(); err != nil {
			errs = append(errs, fmt.Errorf("%s.generationRetention: %w", path, err))
		}
	}
	if layer.TimeSync != nil {
		// The masked units are merged later; the manifest checks the two together.
		if err := layer.TimeSync.Validate(nil); err != nil {
			errs = append(errs, fmt.Errorf("%s.%w", path, err))
		}
	}
	if err := validateSourceHostConfiguration(path+".hostConfiguration", layer.HostConfiguration); err != nil {
		errs = append(errs, err)
	}
	if err := validateSourceSystemExtensions(path+".systemExtensions", layer.SystemExtensions); err != nil {
		errs = append(errs, err)
	}
	labels, _ := layer.Kubernetes.Labels.Get()
	labelKeys := make([]string, 0, len(labels))
	for key := range labels {
		labelKeys = append(labelKeys, key)
	}
	sort.Strings(labelKeys)
	for _, key := range labelKeys {
		if err := manifest.ValidateKubernetesMetadata(map[string]string{key: labels[key]}, nil); err != nil {
			errs = append(errs, fmt.Errorf("%s.%s", path, publicManifestMessage(err.Error())))
		}
	}
	taints, _ := layer.Kubernetes.Taints.Get()
	for i, taint := range taints {
		if err := manifest.ValidateKubernetesMetadata(nil, []manifest.NodeTaint{taint}); err != nil {
			message := strings.Replace(publicManifestMessage(err.Error()), "kubernetes.taints[0]", fmt.Sprintf("kubernetes.taints[%d]", i), 1)
			errs = append(errs, fmt.Errorf("%s.%s", path, message))
		}
	}
	return errs
}

func validateSourceHostConfiguration(field string, config SourceHostConfiguration) error {
	lowered := lowerHostConfiguration(config)
	var errs []error
	sets, _ := config.FileSets.Get()
	for name, set := range sets {
		if set.Directory == "" && set.Destination == "" {
			continue
		}
		if err := validateHostDirectory(set); err != nil {
			errs = append(errs, fmt.Errorf("%s.fileSets[%q]: %w", field, name, err))
		}
		// Directory contents are validated as ordinary files after source expansion.
		delete(lowered.Sets, name)
	}
	secretSets, _ := config.SecretFiles.Get()
	errs = append(errs, validateSourceSecretReferences(field, secretSets)...)
	for i, setting := range lowered.Sysfs {
		if err := manifest.ValidateHostConfiguration(manifest.HostConfiguration{Sysfs: []manifest.HostConfigurationSysfsSetting{setting}}, true); err != nil {
			message := strings.Replace(publicHostConfigurationMessage(err.Error()), "sysfs[0]", fmt.Sprintf("sysfs[%d]", i), 1)
			errs = append(errs, fmt.Errorf("%s.%s", field, message))
		}
	}
	setNames := make([]string, 0, len(lowered.Sets))
	for name := range lowered.Sets {
		setNames = append(setNames, name)
	}
	sort.Strings(setNames)
	for _, name := range setNames {
		if err := manifest.ValidateHostConfiguration(manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{name: lowered.Sets[name]}}, true); err != nil {
			errs = append(errs, fmt.Errorf("%s.%s", field, publicHostConfigurationMessage(err.Error())))
		}
	}
	if err := manifest.ValidateHostConfiguration(lowered, true); err != nil {
		errs = append(errs, fmt.Errorf("%s.%s", field, publicHostConfigurationMessage(err.Error())))
	}
	return newValidationErrors(validationIssuesFromErrors(errs, nil))
}

func publicHostConfigurationMessage(message string) string {
	if strings.HasPrefix(message, "sysfs[") {
		message = strings.Replace(message, "].name", "].path", 1)
	}
	if strings.HasPrefix(message, "sets[") {
		message = "fileSets[" + strings.TrimPrefix(message, "sets[")
	}
	message = strings.ReplaceAll(message, ".notify.", ".onChange.")
	message = strings.ReplaceAll(message, "host configuration set name", "fileSets key")
	return message
}

func validateSourceSystemExtensions(field string, extensions Optional[[]SourceSystemExtension]) error {
	lowered := lowerSystemExtensions(extensions)
	var errs []error
	for i, extension := range lowered {
		if err := manifest.ValidateSystemExtensions([]manifest.SystemExtension{extension}, true); err != nil {
			message := strings.Replace(publicSystemExtensionsMessage(err.Error()), "[0]", fmt.Sprintf("[%d]", i), 1)
			errs = append(errs, fmt.Errorf("%s%s", field, message))
		}
	}
	if err := manifest.ValidateSystemExtensions(lowered, true); err != nil {
		errs = append(errs, fmt.Errorf("%s%s", field, publicSystemExtensionsMessage(err.Error())))
	}
	return newValidationErrors(validationIssuesFromErrors(errs, nil))
}

func publicSystemExtensionsMessage(message string) string {
	if index := strings.Index(message, ".configuration: sets["); index >= 0 {
		detail := message[index+len(".configuration: sets["):]
		if end := strings.Index(detail, "].files"); end >= 0 {
			message = message[:index] + ".configuration.files" + detail[end+len("].files"):]
		}
	}
	message = strings.ReplaceAll(message, "host configuration set name", "system extension name")
	return message
}

func lowerSystemExtensions(extensions Optional[[]SourceSystemExtension]) []manifest.SystemExtension {
	values, ok := extensions.Get()
	if !ok {
		return nil
	}
	out := make([]manifest.SystemExtension, 0, len(values))
	for _, extension := range values {
		out = append(out, lowerSystemExtension(extension))
	}
	return out
}

func lowerSystemExtension(extension SourceSystemExtension) manifest.SystemExtension {
	extension = cloneSourceSystemExtension(extension)
	if extension.resolved != nil {
		return *extension.resolved
	}
	return manifest.SystemExtension{
		Release:       extension.Release,
		State:         extension.State,
		Bundle:        extension.Bundle,
		Configuration: extension.Configuration,
		Units:         slices.Clone(extension.Units),
	}
}

func (extension SourceSystemExtension) repository() string {
	return (manifest.SystemExtension{
		Release: extension.Release,
		Bundle:  extension.Bundle,
	}).Repository()
}

func cloneSourceKernelConfig(config *SourceKernelConfig) *SourceKernelConfig {
	if config == nil {
		return nil
	}
	clone := *config
	clone.CommandLine = cloneOptionalSlice(config.CommandLine)
	return &clone
}

func cloneSourceHostConfiguration(config SourceHostConfiguration) SourceHostConfiguration {
	out := config
	out.EnabledUnits = cloneOptionalSlice(config.EnabledUnits)
	out.MaskedUnits = cloneOptionalSlice(config.MaskedUnits)
	out.PreservedNetdevs = cloneOptionalSlice(config.PreservedNetdevs)
	out.Sysfs = cloneOptionalSlice(config.Sysfs)
	if fileSets, ok := config.FileSets.Get(); ok {
		sets := maps.Clone(fileSets)
		for name, set := range sets {
			sets[name] = cloneSourceHostConfigurationFileSet(set)
		}
		out.FileSets = supplied(sets)
	}
	if secretSets, ok := config.SecretFiles.Get(); ok {
		sets := maps.Clone(secretSets)
		for name, set := range sets {
			sets[name] = cloneSourceSecretSet(set)
		}
		out.SecretFiles = supplied(sets)
	}
	return out
}

func cloneSourceHostConfigurationFileSet(set SourceHostConfigurationFileSet) SourceHostConfigurationFileSet {
	out := set
	out.Files = slices.Clone(set.Files)
	out.OnChange.Systemd = slices.Clone(set.OnChange.Systemd)
	return out
}

func cloneOptionalStorageVolumes(optional Optional[[]SourceStorageVolume]) Optional[[]SourceStorageVolume] {
	disks, ok := optional.Get()
	if !ok {
		return Optional[[]SourceStorageVolume]{}
	}
	values := make([]SourceStorageVolume, 0, len(disks))
	for _, disk := range disks {
		values = append(values, cloneSourceStorageVolume(disk))
	}
	return supplied(values)
}

func cloneSourceStorageVolume(disk SourceStorageVolume) SourceStorageVolume {
	out := disk
	out.Selector = cloneSourceVolumeSelector(disk.Selector)
	return out
}

func cloneOptionalSourceSystemExtensions(optional Optional[[]SourceSystemExtension]) Optional[[]SourceSystemExtension] {
	extensions, ok := optional.Get()
	if !ok {
		return Optional[[]SourceSystemExtension]{}
	}
	return supplied(cloneSourceSystemExtensions(extensions))
}

func cloneSourceSystemExtensions(extensions []SourceSystemExtension) []SourceSystemExtension {
	values := make([]SourceSystemExtension, 0, len(extensions))
	for _, extension := range extensions {
		values = append(values, cloneSourceSystemExtension(extension))
	}
	return values
}

func cloneSourceSystemExtension(extension SourceSystemExtension) SourceSystemExtension {
	out := extension
	out.Configuration.Files = slices.Clone(extension.Configuration.Files)
	out.Units = slices.Clone(extension.Units)
	for i := range out.Units {
		out.Units[i].DropIns = slices.Clone(extension.Units[i].DropIns)
	}
	if extension.resolved != nil {
		resolved := *extension.resolved
		resolved.SupportedRuntimeInterfaces = slices.Clone(extension.resolved.SupportedRuntimeInterfaces)
		resolved.Configuration.Files = slices.Clone(extension.resolved.Configuration.Files)
		resolved.Units = slices.Clone(extension.resolved.Units)
		for i := range resolved.Units {
			resolved.Units[i].DropIns = slices.Clone(extension.resolved.Units[i].DropIns)
		}
		resolved.Payloads = slices.Clone(extension.resolved.Payloads)
		out.resolved = &resolved
	}
	return out
}

func cloneSourceDiskSelector(selector *SourceDiskSelector) *SourceDiskSelector {
	if selector == nil {
		return nil
	}
	out := *selector
	return &out
}

func cloneSourceSystemDiskSelector(selector *SourceSystemDiskSelector) *SourceSystemDiskSelector {
	if selector == nil {
		return nil
	}
	out := *selector
	return &out
}

func cloneSourceVolumeSelector(selector *SourceVolumeSelector) *SourceVolumeSelector {
	if selector == nil {
		return nil
	}
	out := *selector
	out.Disk = cloneSourceDiskSelector(selector.Disk)
	out.Partition = cloneSourcePartitionSelector(selector.Partition)
	return &out
}

func cloneSourcePartitionSelector(selector *SourcePartitionSelector) *SourcePartitionSelector {
	if selector == nil {
		return nil
	}
	out := *selector
	return &out
}

func cloneOptionalSlice[T any](optional Optional[[]T]) Optional[[]T] {
	values, ok := optional.Get()
	if !ok {
		return Optional[[]T]{}
	}
	return supplied(slices.Clone(values))
}

func cloneOptionalMap[K comparable, V any](optional Optional[map[K]V]) Optional[map[K]V] {
	values, ok := optional.Get()
	if !ok {
		return Optional[map[K]V]{}
	}
	return supplied(maps.Clone(values))
}

func (s *SourceSystemDiskSelector) minSizeMiB() (uint64, bool) {
	if s == nil {
		return 0, false
	}
	return s.MinSizeMiB.Get()
}

func (s *SourceSystemDiskSelector) hasCriterion() bool {
	if s == nil {
		return false
	}
	for _, value := range []Optional[string]{s.ByID, s.WWN, s.Serial, s.ByPath, s.GPTGUID, s.Name, s.Model, s.Size, s.Type} {
		if configured, ok := value.Get(); ok && configured != "" {
			return true
		}
	}
	return false
}
