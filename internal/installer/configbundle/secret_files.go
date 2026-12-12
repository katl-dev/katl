package configbundle

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"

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

	names := make([]string, 0, len(sets))
	for name := range sets {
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
			if file.Mode != "" && file.Mode != "0400" && file.Mode != "0600" {
				errs = append(errs, fmt.Errorf("%s.mode %q is unsupported; use \"0400\" or \"0600\"", path, file.Mode))
			}
		}
	}
	return errs
}
