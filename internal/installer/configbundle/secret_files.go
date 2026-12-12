package configbundle

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/katl-dev/katl/internal/installer/manifest"
)

var secretEnvPattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// SecretFileSet is one node's secret file set with its content in memory.
// Content exists only here: no bundle member, digest or manifest holds it.
type SecretFileSet struct {
	Name  string
	Files []SecretFile
}

type SecretFile struct {
	Name    string
	Mode    uint32
	Content []byte
}

// DeclaresSecretFiles reports whether any node layer declares a secret file set.
func (source SourceConfig) DeclaresSecretFiles() bool {
	declares := func(config SourceHostConfiguration) bool {
		sets, _ := config.SecretFiles.Get()
		return len(sets) > 0
	}
	if declares(source.Spec.Defaults.HostConfiguration) {
		return true
	}
	for _, node := range source.Spec.Nodes {
		if declares(node.HostConfiguration) {
			return true
		}
	}
	return false
}

// ResolveSecretFiles reads the secret file sets that node's effective
// configuration declares, taking environment variables from lookup and files
// from below the ClusterConfig's directory. It fails before returning any
// content unless every source is valid, so nothing is sent on a partial read.
func ResolveSecretFiles(clusterConfigPath, node string, lookup func(string) (string, bool)) ([]SecretFileSet, error) {
	data, err := os.ReadFile(clusterConfigPath)
	if err != nil {
		return nil, fmt.Errorf("read source config: %w", err)
	}
	source, err := DecodeSource(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	root, err := filepath.EvalSymlinks(filepath.Dir(clusterConfigPath))
	if err != nil {
		return nil, fmt.Errorf("resolve ClusterConfig source root: %w", err)
	}

	if err := rejectSecretSourceOverlap(source); err != nil {
		return nil, err
	}

	index := -1
	for i := range source.Spec.Nodes {
		if source.Spec.Nodes[i].Name == node {
			index = i
		}
	}
	if index < 0 {
		return nil, fmt.Errorf("node %q is not in ClusterConfig", node)
	}
	layer, err := mergeSourceNodeLayer(source.Spec.Defaults, sourceNodeLayer(source.Spec.Nodes[index]))
	if err != nil {
		return nil, err
	}
	sets, _ := layer.HostConfiguration.SecretFiles.Get()
	field := sourceNodePath(source.Spec.Nodes[index], index) + ".hostConfiguration"
	if err := validateSourceHostConfiguration(field, SourceHostConfiguration{SecretFiles: supplied(sets)}); err != nil {
		return nil, err
	}

	// The set list is the compiled descriptor's, so the resolver and the
	// manifest a node receives cannot disagree about which sets exist.
	declared := manifest.NormalizeHostConfiguration(lowerHostConfiguration(layer.HostConfiguration)).SecretFiles
	names := make([]string, 0, len(declared))
	for name := range declared {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []SecretFileSet
	total := 0
	for _, name := range names {
		set := SecretFileSet{Name: name}
		lowered := lowerSecretSet(sets[name])
		for i, file := range sets[name].Files {
			where := fmt.Sprintf("%s.secretFiles[%q] file %q", field, name, file.Name)
			content, err := readSecretSource(root, file.Source, lookup)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", where, err)
			}
			if len(content) > manifest.MaxSecretFileBytes {
				return nil, fmt.Errorf("%s: content exceeds %d bytes", where, manifest.MaxSecretFileBytes)
			}
			total += len(content)
			if total > manifest.MaxSecretFilesNodeBytes {
				return nil, fmt.Errorf("%s: node %q secret files exceed %d bytes", where, node, manifest.MaxSecretFilesNodeBytes)
			}
			set.Files = append(set.Files, SecretFile{Name: file.Name, Mode: lowered.Files[i].Mode, Content: content})
		}
		out = append(out, set)
	}
	return out, nil
}

func readSecretSource(root string, source SourceHostConfigurationSecretSource, lookup func(string) (string, bool)) ([]byte, error) {
	var data []byte
	if source.Env != "" {
		value, _ := lookup(source.Env)
		data = []byte(value)
	} else {
		var err error
		if data, err = readHostConfigurationSource(root, source.File); err != nil {
			return nil, err
		}
	}
	// An empty secret is almost always a failed provider command, so it fails
	// closed for both source kinds.
	if len(data) == 0 {
		if source.Env != "" {
			return nil, fmt.Errorf("environment variable %s is unset or empty", source.Env)
		}
		return nil, fmt.Errorf("file %q is empty", source.File)
	}
	return data, nil
}

// validateSourceSecretReferences checks what the manifest descriptor cannot:
// the source of each file and its textual mode.
func validateSourceSecretReferences(field string, sets map[string]SourceHostConfigurationSecretSet) []error {
	var errs []error
	names := make([]string, 0, len(sets))
	for name := range sets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		set := sets[name]
		for i, file := range set.Files {
			path := fmt.Sprintf("%s.secretFiles[%q].files[%d]", field, name, i)
			switch {
			case file.Source.Env != "" && file.Source.File != "":
				errs = append(errs, fmt.Errorf("%s.source must set exactly one of env or file", path))
			case file.Source.Env == "" && file.Source.File == "":
				errs = append(errs, fmt.Errorf("%s.source must set exactly one of env or file", path))
			case file.Source.Env != "" && !secretEnvPattern.MatchString(file.Source.Env):
				errs = append(errs, fmt.Errorf("%s.source.env %q must match [A-Z_][A-Z0-9_]*", path, file.Source.Env))
			}
			if file.Source.File != "" {
				if _, err := cleanHostSourcePath(file.Source.File); err != nil {
					errs = append(errs, fmt.Errorf("%s.source.file: %w", path, err))
				}
			}
			if file.Mode != "" && file.Mode != "0400" && file.Mode != "0600" {
				errs = append(errs, fmt.Errorf("%s.mode %q is unsupported; use \"0400\" or \"0600\"", path, file.Mode))
			}
		}
	}
	return errs
}

// rejectSecretSourceOverlap fails when a secret file source is also a path the
// bundle packages as ordinary content: a file set directory or file, an
// extension file or drop-in, or a kubeadm or kubelet input. Overlap would copy
// the secret into the bundle.
func rejectSecretSourceOverlap(source SourceConfig) error {
	type entry struct{ where, path string }
	var secrets, packaged, packagedDirs []entry
	clean := func(p string) string { return filepath.Clean(strings.TrimSpace(p)) }

	collect := func(field string, config SourceHostConfiguration) {
		secretSets, _ := config.SecretFiles.Get()
		for _, name := range sortedMapKeys(secretSets) {
			for i, file := range secretSets[name].Files {
				if file.Source.File != "" {
					secrets = append(secrets, entry{fmt.Sprintf("%s.secretFiles[%q].files[%d].source.file", field, name, i), clean(file.Source.File)})
				}
			}
		}
		fileSets, _ := config.FileSets.Get()
		for _, name := range sortedMapKeys(fileSets) {
			set := fileSets[name]
			if set.Directory != "" {
				packagedDirs = append(packagedDirs, entry{fmt.Sprintf("%s.fileSets[%q].directory", field, name), clean(set.Directory)})
			}
			for i, file := range set.Files {
				if strings.TrimSpace(file.Source) != "" {
					packaged = append(packaged, entry{fmt.Sprintf("%s.fileSets[%q].files[%d].source", field, name, i), clean(file.Source)})
				}
			}
		}
	}
	collectExtensions := func(field string, extensions Optional[[]SourceSystemExtension]) {
		values, _ := extensions.Get()
		for i, extension := range values {
			for j, file := range extension.Configuration.Files {
				if strings.TrimSpace(file.Source) != "" {
					packaged = append(packaged, entry{fmt.Sprintf("%s[%d].configuration.files[%d].source", field, i, j), clean(file.Source)})
				}
			}
			for j, unit := range extension.Units {
				for k, dropIn := range unit.DropIns {
					if strings.TrimSpace(dropIn.Source) != "" {
						packaged = append(packaged, entry{fmt.Sprintf("%s[%d].units[%d].dropIns[%d].source", field, i, j, k), clean(dropIn.Source)})
					}
				}
			}
		}
	}
	collectKubernetes := func(field string, kubelet *SourceKubeletConfig) {
		if kubelet != nil && strings.TrimSpace(kubelet.ConfigFile) != "" {
			packaged = append(packaged, entry{field + ".kubernetes.kubelet.configFile", clean(kubelet.ConfigFile)})
		}
	}

	collect("spec.defaults.hostConfiguration", source.Spec.Defaults.HostConfiguration)
	collectExtensions("spec.defaults.systemExtensions", source.Spec.Defaults.SystemExtensions)
	collectKubernetes("spec.defaults", source.Spec.Defaults.Kubernetes.Kubelet)
	for i, node := range source.Spec.Nodes {
		path := sourceNodePath(node, i)
		collect(path+".hostConfiguration", node.HostConfiguration)
		collectExtensions(path+".systemExtensions", node.SystemExtensions)
		collectKubernetes(path, node.Kubernetes.Kubelet)
	}
	if kubeadm := source.Spec.Kubernetes.Kubeadm; kubeadm != nil {
		if strings.TrimSpace(kubeadm.ConfigFile) != "" {
			packaged = append(packaged, entry{"spec.kubernetes.kubeadm.configFile", clean(kubeadm.ConfigFile)})
		}
		if strings.TrimSpace(kubeadm.PatchesDir) != "" {
			packagedDirs = append(packagedDirs, entry{"spec.kubernetes.kubeadm.patchesDir", clean(kubeadm.PatchesDir)})
		}
	}

	for _, secret := range secrets {
		for _, other := range packaged {
			if secret.path == other.path {
				return fmt.Errorf("%s %q is also packaged into the bundle by %s; keep secret files out of file sets and other bundled inputs", secret.where, secret.path, other.where)
			}
		}
		for _, dir := range packagedDirs {
			if strings.HasPrefix(secret.path, dir.path+string(filepath.Separator)) {
				return fmt.Errorf("%s %q is below %s %q, which the bundle packages; move the secret file outside that directory", secret.where, secret.path, dir.where, dir.path)
			}
		}
	}
	return nil
}
