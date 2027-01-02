package clusterplan

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

func mergedLayer(layers ...NodeLayer) (NodeLayer, error) {
	var out NodeLayer
	for _, layer := range layers {
		var err error
		out, err = mergeLayer(out, layer)
		if err != nil {
			return NodeLayer{}, err
		}
	}
	sortVolumes(out.Install.Volumes)
	return out, nil
}

func mergeLayer(base, next NodeLayer) (NodeLayer, error) {
	out := base
	if next.GenerationRetention != nil {
		policy := *next.GenerationRetention
		out.GenerationRetention = &policy
	}
	if next.TimeSync != nil {
		timeSync := *next.TimeSync
		out.TimeSync = &timeSync
	}
	if strings.TrimSpace(next.Hostname) != "" {
		out.Hostname = strings.TrimSpace(next.Hostname)
	}
	out.SSH.AuthorizedKeys = appendUnique(out.SSH.AuthorizedKeys, next.SSH.AuthorizedKeys)
	if next.Kernel != nil {
		kernel := *next.Kernel
		kernel.CommandLine = slices.Clone(next.Kernel.CommandLine)
		out.Kernel = &kernel
	}
	var err error
	out.HostConfiguration, err = mergeHostConfiguration(out.HostConfiguration, next.HostConfiguration)
	if err != nil {
		return NodeLayer{}, err
	}
	out.SystemExtensions, err = mergeSystemExtensions(out.SystemExtensions, next.SystemExtensions)
	if err != nil {
		return NodeLayer{}, err
	}
	if next.Install.TargetDisk != nil {
		disk := *next.Install.TargetDisk
		out.Install.TargetDisk = &disk
	}
	defaults, err := mergeTargetDiskDefaults(out.Install.TargetDiskDefaults, next.Install.TargetDiskDefaults)
	if err != nil {
		return NodeLayer{}, err
	}
	out.Install.TargetDiskDefaults = defaults
	if next.Install.State.Encryption != nil {
		out.Install.State = next.Install.State
	}
	volumes, err := mergeVolumes(out.Install.Volumes, next.Install.Volumes)
	if err != nil {
		return NodeLayer{}, err
	}
	out.Install.Volumes = volumes
	if strings.TrimSpace(next.Kubernetes.Address) != "" {
		out.Kubernetes.Address = strings.TrimSpace(next.Kubernetes.Address)
	}
	if strings.TrimSpace(next.Kubernetes.KubeadmConfigRef) != "" {
		out.Kubernetes.KubeadmConfigRef = strings.TrimSpace(next.Kubernetes.KubeadmConfigRef)
	}
	labels, err := mergeLabels(out.Kubernetes.NodeLabels, next.Kubernetes.NodeLabels)
	if err != nil {
		return NodeLayer{}, err
	}
	out.Kubernetes.NodeLabels = labels
	taints, err := mergeTaints(out.Kubernetes.NodeTaints, next.Kubernetes.NodeTaints)
	if err != nil {
		return NodeLayer{}, err
	}
	out.Kubernetes.NodeTaints = taints
	if strings.TrimSpace(next.Bootstrap.Address) != "" {
		out.Bootstrap.Address = strings.TrimSpace(next.Bootstrap.Address)
	}
	out.Bootstrap.Access = mergeAccess(out.Bootstrap.Access, next.Bootstrap.Access)
	return out, nil
}

func mergeSystemExtensions(base, next []manifest.SystemExtension) ([]manifest.SystemExtension, error) {
	entries := make(map[string]manifest.SystemExtension, len(base)+len(next))
	for _, extension := range base {
		if strings.TrimSpace(extension.State) == manifest.SystemExtensionAbsent {
			continue
		}
		extension.State = manifest.SystemExtensionPresent
		entries[extension.Repository()] = extension
	}
	seenNext := make(map[string]struct{}, len(next))
	for _, extension := range next {
		if _, ok := seenNext[extension.Repository()]; ok {
			return nil, fmt.Errorf("systemExtensions contains duplicate repository %q", extension.Repository())
		}
		seenNext[extension.Repository()] = struct{}{}
		if strings.TrimSpace(extension.State) == manifest.SystemExtensionAbsent {
			delete(entries, extension.Repository())
			continue
		}
		extension.State = manifest.SystemExtensionPresent
		entries[extension.Repository()] = extension
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]manifest.SystemExtension, 0, len(names))
	for _, name := range names {
		out = append(out, entries[name])
	}
	if err := manifest.ValidateSystemExtensions(out, false); err != nil {
		return nil, fmt.Errorf("systemExtensions: %w", err)
	}
	return out, nil
}

func mergeHostConfiguration(base, next manifest.HostConfiguration) (manifest.HostConfiguration, error) {
	if len(base.Sets) == 0 && len(next.Sets) == 0 && base.Sysfs == nil && next.Sysfs == nil && base.MaskedUnits == nil && next.MaskedUnits == nil && base.EnabledUnits == nil && next.EnabledUnits == nil && base.PreservedNetdevs == nil && next.PreservedNetdevs == nil && len(base.SecretFiles) == 0 && len(next.SecretFiles) == 0 {
		return manifest.HostConfiguration{}, nil
	}
	sets := make(map[string]manifest.HostConfigurationSet, len(base.Sets)+len(next.Sets))
	for name, set := range base.Sets {
		if strings.TrimSpace(set.State) == manifest.HostConfigurationAbsent {
			continue
		}
		sets[name] = set
	}
	for name, set := range next.Sets {
		if strings.TrimSpace(set.State) == manifest.HostConfigurationAbsent {
			delete(sets, name)
			continue
		}
		sets[name] = set
	}
	secretFiles := make(map[string]manifest.HostConfigurationSecretSet, len(base.SecretFiles)+len(next.SecretFiles))
	for name, set := range base.SecretFiles {
		if strings.TrimSpace(set.State) != manifest.HostConfigurationAbsent {
			secretFiles[name] = set
		}
	}
	for name, set := range next.SecretFiles {
		if strings.TrimSpace(set.State) == manifest.HostConfigurationAbsent {
			delete(secretFiles, name)
			continue
		}
		secretFiles[name] = set
	}
	sysfs := slices.Clone(base.Sysfs)
	if next.Sysfs != nil {
		sysfs = slices.Clone(next.Sysfs)
	}
	maskedUnits := slices.Clone(base.MaskedUnits)
	if next.MaskedUnits != nil {
		maskedUnits = slices.Clone(next.MaskedUnits)
	}
	enabledUnits := slices.Clone(base.EnabledUnits)
	if next.EnabledUnits != nil {
		enabledUnits = slices.Clone(next.EnabledUnits)
	}
	preservedNetdevs := slices.Clone(base.PreservedNetdevs)
	if next.PreservedNetdevs != nil {
		preservedNetdevs = slices.Clone(next.PreservedNetdevs)
	}
	out := manifest.NormalizeHostConfiguration(manifest.HostConfiguration{EnabledUnits: enabledUnits, MaskedUnits: maskedUnits, PreservedNetdevs: preservedNetdevs, Sysfs: sysfs, Sets: sets, SecretFiles: secretFiles})
	if err := manifest.ValidateHostConfiguration(out, false); err != nil {
		return manifest.HostConfiguration{}, fmt.Errorf("hostConfiguration: %w", err)
	}
	return out, nil
}

func mergeTargetDiskDefaults(base, next *manifest.DiskSelector) (*manifest.DiskSelector, error) {
	if base == nil && next == nil {
		return nil, nil
	}
	out := manifest.DiskSelector{}
	if base != nil {
		if err := validateTargetDiskDefaults(*base); err != nil {
			return nil, err
		}
		out = *base
	}
	if next != nil {
		if err := validateTargetDiskDefaults(*next); err != nil {
			return nil, err
		}
		if next.MinSizeMiB != 0 {
			out.MinSizeMiB = next.MinSizeMiB
		}
	}
	if out == (manifest.DiskSelector{}) {
		return nil, nil
	}
	return &out, nil
}

func applyTargetDiskDefaults(layer NodeLayer) NodeLayer {
	if layer.Install.TargetDisk == nil || layer.Install.TargetDiskDefaults == nil {
		return layer
	}
	target := *layer.Install.TargetDisk
	if target.MinSizeMiB == 0 {
		target.MinSizeMiB = layer.Install.TargetDiskDefaults.MinSizeMiB
	}
	layer.Install.TargetDisk = &target
	return layer
}

func mergeLabels(base, next map[string]string) (map[string]string, error) {
	if len(base) == 0 && len(next) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(base)+len(next))
	for key, value := range base {
		out[key] = value
	}
	for key, value := range next {
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" {
			continue
		}
		if previous, ok := out[key]; ok && previous != value {
			return nil, fmt.Errorf("node label %q has conflicting values", key)
		}
		out[key] = value
	}
	return out, nil
}

func mergeTaints(base, next []manifest.NodeTaint) ([]manifest.NodeTaint, error) {
	taints := append([]manifest.NodeTaint(nil), base...)
	index := make(map[string]int, len(taints))
	for i, taint := range taints {
		index[taintKey(taint)] = i
	}
	for _, taint := range next {
		taint.Key = strings.TrimSpace(taint.Key)
		taint.Value = strings.TrimSpace(taint.Value)
		taint.Effect = strings.TrimSpace(taint.Effect)
		if taint.Key == "" && taint.Effect == "" {
			continue
		}
		key := taintKey(taint)
		if i, ok := index[key]; ok {
			if taints[i].Value != taint.Value {
				return nil, fmt.Errorf("node taint %q has conflicting values", key)
			}
			continue
		}
		index[key] = len(taints)
		taints = append(taints, taint)
	}
	sortTaints(taints)
	return taints, nil
}

func taintKey(taint manifest.NodeTaint) string {
	return taint.Key + "\x00" + taint.Effect
}

func mergeVolumes(base, next []manifest.Volume) ([]manifest.Volume, error) {
	volumes := append([]manifest.Volume(nil), base...)
	index := make(map[string]int, len(volumes))
	for i, volume := range volumes {
		index[volume.Name] = i
	}
	for _, volume := range next {
		if i, ok := index[volume.Name]; ok {
			if !same(volumes[i], volume) {
				return nil, fmt.Errorf("volume %q has conflicting settings", volume.Name)
			}
			continue
		}
		index[volume.Name] = len(volumes)
		volumes = append(volumes, volume)
	}
	sortVolumes(volumes)
	return volumes, nil
}

func mergeAccess(base, next inventory.Access) inventory.Access {
	out := base
	if strings.TrimSpace(next.Method) != "" {
		out.Method = strings.TrimSpace(next.Method)
	}
	if strings.TrimSpace(next.User) != "" {
		out.User = strings.TrimSpace(next.User)
	}
	if strings.TrimSpace(next.CredentialRef) != "" {
		out.CredentialRef = strings.TrimSpace(next.CredentialRef)
	}
	return out
}

func appendUnique(base, next []string) []string {
	out := append([]string(nil), base...)
	seen := make(map[string]struct{}, len(out))
	for _, value := range out {
		seen[value] = struct{}{}
	}
	for _, value := range next {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func sortVolumes(volumes []manifest.Volume) {
	sort.Slice(volumes, func(i, j int) bool { return volumes[i].Name < volumes[j].Name })
}

func sortTaints(taints []manifest.NodeTaint) {
	sort.Slice(taints, func(i, j int) bool {
		if taints[i].Key != taints[j].Key {
			return taints[i].Key < taints[j].Key
		}
		if taints[i].Effect != taints[j].Effect {
			return taints[i].Effect < taints[j].Effect
		}
		return taints[i].Value < taints[j].Value
	})
}
