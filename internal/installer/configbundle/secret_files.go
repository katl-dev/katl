package configbundle

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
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
	clusterConfigPath, data, err := readSourceConfig(clusterConfigPath)
	if err != nil {
		return nil, err
	}
	source, err := DecodeSource(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	root, err := sourceRoot(clusterConfigPath)
	if err != nil {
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
	// Compile validates each layer as written, so a declaration the merge
	// discards, such as an absent set that lists files, is still rejected.
	for layerField, config := range map[string]SourceHostConfiguration{
		"spec.defaults.hostConfiguration": source.Spec.Defaults.HostConfiguration,
		field:                             source.Spec.Nodes[index].HostConfiguration,
	} {
		if err := validateSourceHostConfiguration(layerField, SourceHostConfiguration{SecretFiles: config.SecretFiles}); err != nil {
			return nil, err
		}
	}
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
			content, err := readSecretSource(root, file.Source, lookup, node, &total)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", where, err)
			}
			set.Files = append(set.Files, SecretFile{Name: file.Name, Mode: lowered.Files[i].Mode, Content: content})
		}
		out = append(out, set)
	}
	return out, nil
}

// readSecretSource is the one reader of a secret source, shared by submission
// and validate. It owns the size caps: total accumulates the bytes read for
// node so the per-node cap applies across its files.
func readSecretSource(root string, source SourceHostConfigurationSecretSource, lookup func(string) (string, bool), node string, total *int) ([]byte, error) {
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
	if len(data) > manifest.MaxSecretFileBytes {
		return nil, fmt.Errorf("content exceeds %d bytes", manifest.MaxSecretFileBytes)
	}
	*total += len(data)
	if *total > manifest.MaxSecretFilesNodeBytes {
		return nil, fmt.Errorf("node %q secret files exceed %d bytes", node, manifest.MaxSecretFilesNodeBytes)
	}
	return data, nil
}

// CheckSecretSources reports every secret file source of the ClusterConfig at
// path that submission could not read. It is separate from ValidateSourceFile
// because only a command that submits, or validate, needs the sources present.
func CheckSecretSources(path string, lookup func(string) (string, bool)) error {
	path, data, err := readSourceConfig(path)
	if err != nil {
		return err
	}
	source, err := DecodeSource(bytes.NewReader(data))
	if err != nil {
		return err
	}
	if source, err = normalizeSource(source); err != nil {
		return err
	}
	root, err := sourceRoot(path)
	if err != nil {
		return err
	}
	return checkSecretSources(root, source, lookup)
}

// checkSecretSources reports every secret file source that submission could not
// read, using the reader that submission uses. It keeps no content: each read
// proves availability and is dropped.
func checkSecretSources(root string, source SourceConfig, lookup func(string) (string, bool)) error {
	var errs []error
	for i, node := range source.Spec.Nodes {
		layer, err := mergeSourceNodeLayer(source.Spec.Defaults, sourceNodeLayer(node))
		if err != nil {
			return err
		}
		sets, _ := layer.HostConfiguration.SecretFiles.Get()
		field := sourceNodePath(node, i) + ".hostConfiguration"
		total := 0
		for _, name := range sortedMapKeys(sets) {
			for j, file := range sets[name].Files {
				if _, err := readSecretSource(root, file.Source, lookup, node.Name, &total); err != nil {
					errs = append(errs, fmt.Errorf("%s.secretFiles[%q].files[%d].source: %w; provide the secret or change the source before submitting", field, name, j, err))
				}
			}
		}
	}
	return errors.Join(errs...)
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

// sourceFiles reads the files a bundle packages from the ClusterConfig source
// root. Every packaged member is read through it, and it refuses a member that
// is the same file as a secret file source, so a path alias, a symbolic link
// or a hard link cannot copy a secret into the bundle.
type sourceFiles struct {
	root    string
	secrets []secretSourceFile
}

type secretSourceFile struct {
	where string
	info  os.FileInfo
}

// readSourceConfig reads the ClusterConfig at path. The returned path is
// absolute and lexically cleaned, and is the one newSourceFiles takes its root
// from, so the file read and the root cannot come from different paths.
func readSourceConfig(path string) (string, []byte, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", nil, fmt.Errorf("resolve source path: %w", err)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", nil, fmt.Errorf("read source config: %w", err)
	}
	return abs, data, nil
}

// sourceRoot is the resolved directory of the ClusterConfig at configPath, from
// readSourceConfig. Every consumer of the root, including kubeadm resolution,
// needs an absolute path, so validate, compile and secret resolution share it.
func sourceRoot(configPath string) (string, error) {
	root, err := filepath.EvalSymlinks(filepath.Dir(configPath))
	if err != nil {
		return "", fmt.Errorf("resolve ClusterConfig source root: %w", err)
	}
	return root, nil
}

// newSourceFiles resolves every secret file source in source below the
// directory of the ClusterConfig at configPath, from readSourceConfig.
// A secret source that does not exist yet has no identity to protect, so it is
// skipped; its other defects are reported by validation and by the resolver.
func newSourceFiles(configPath string, source SourceConfig) (sourceFiles, error) {
	root, err := sourceRoot(configPath)
	if err != nil {
		return sourceFiles{}, err
	}
	files := sourceFiles{root: root}

	add := func(field string, config SourceHostConfiguration) error {
		sets, _ := config.SecretFiles.Get()
		for _, name := range sortedMapKeys(sets) {
			for i, file := range sets[name].Files {
				if file.Source.File == "" {
					continue
				}
				where := fmt.Sprintf("%s.secretFiles[%q].files[%d].source.file", field, name, i)
				path, err := hostSourcePath(root, file.Source.File)
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				if err != nil {
					return fmt.Errorf("%s: %w", where, err)
				}
				info, err := os.Stat(path)
				if err != nil {
					continue
				}
				files.secrets = append(files.secrets, secretSourceFile{where, info})
			}
		}
		return nil
	}
	if err := add("spec.defaults.hostConfiguration", source.Spec.Defaults.HostConfiguration); err != nil {
		return sourceFiles{}, err
	}
	for i, node := range source.Spec.Nodes {
		if err := add(sourceNodePath(node, i)+".hostConfiguration", node.HostConfiguration); err != nil {
			return sourceFiles{}, err
		}
	}
	return files, nil
}

// read returns the content of a source-relative bundle member.
func (f sourceFiles) read(source string) ([]byte, error) {
	candidate, err := hostSourcePath(f.root, source)
	if err != nil {
		return nil, err
	}
	if err := f.refuseSecret(source, candidate); err != nil {
		return nil, err
	}
	return readHostConfigurationSource(f.root, source)
}

// refuseSecret fails when the file at path is a secret file source.
func (f sourceFiles) refuseSecret(name, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return nil // the reader reports unreadable members
	}
	for _, secret := range f.secrets {
		if os.SameFile(info, secret.info) {
			return fmt.Errorf("%q is the secret file source %s, which the bundle must not package; keep secret files out of file sets and other bundled inputs", name, secret.where)
		}
	}
	return nil
}
