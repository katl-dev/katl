package targetfacts

import (
	"debug/elf"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/pelletier/go-toml/v2"
)

const (
	systemdPath          = "usr/lib/systemd/systemd"
	containerdConfigPath = "etc/containerd/config.toml"
	containerdPath       = "usr/bin/containerd"
)

var (
	systemdSharedName = regexp.MustCompile(`^libsystemd-shared-([0-9]+)[.-].*\.so$`)
	shimTaskName      = regexp.MustCompile(`containerd\.task\.v([0-9]+)\.Task`)
)

func measureSystemd(root *os.Root, paths pathinventory.Inventory) (string, int, error) {
	file, err := root.Open(systemdPath)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	program, err := elf.NewFile(file)
	if err != nil {
		return "", 0, fmt.Errorf("target facts: read systemd ELF: %w", err)
	}
	var arch string
	switch program.Machine {
	case elf.EM_X86_64:
		arch = "x86_64"
	case elf.EM_AARCH64:
		arch = "aarch64"
	default:
		return "", 0, fmt.Errorf("target facts: unsupported systemd ELF architecture %s", program.Machine)
	}

	needed, err := program.ImportedLibraries()
	if err != nil {
		return "", 0, fmt.Errorf("target facts: read systemd dependencies: %w", err)
	}
	var shared []string
	for _, name := range needed {
		if strings.HasPrefix(name, "libsystemd-shared-") {
			shared = append(shared, name)
		}
	}
	if len(shared) != 1 {
		return "", 0, fmt.Errorf("target facts: systemd must need one shared systemd library, found %v", shared)
	}
	match := systemdSharedName.FindStringSubmatch(shared[0])
	if match == nil {
		return "", 0, fmt.Errorf("target facts: invalid systemd shared library name %q", shared[0])
	}
	major, err := strconv.Atoi(match[1])
	if err != nil {
		return "", 0, err
	}

	var installed []string
	for pathname := range paths {
		name := path.Base(pathname)
		if strings.HasPrefix(name, "libsystemd-shared-") && strings.HasSuffix(name, ".so") {
			installed = append(installed, pathname)
		}
	}
	slices.Sort(installed)
	if len(installed) != 1 || path.Base(installed[0]) != shared[0] || paths[installed[0]].Type != pathinventory.File {
		return "", 0, fmt.Errorf("target facts: systemd needs %s, root contains %v", shared[0], installed)
	}
	return arch, major, nil
}

// ContainerdConfigVersion reads the base TOML. The RPM build and the image
// measurement use the same parser for the required top-level integer.
func ContainerdConfigVersion(root fs.FS) (int, error) {
	_, version, err := readContainerdConfig(root)
	return version, err
}

func readContainerdConfig(root fs.FS) (map[string]any, int, error) {
	data, err := fs.ReadFile(root, containerdConfigPath)
	if err != nil {
		return nil, 0, err
	}
	config, version, err := DecodeContainerdConfig(data)
	if err != nil {
		return nil, 0, fmt.Errorf("target facts: parse %s: %w", containerdConfigPath, err)
	}
	return config, version, nil
}

// containerdImportDirectory is the directory whose *.toml files the base
// configuration imports, in file-name order.
const containerdImportDirectory = "/etc/containerd/conf.d"

// ContainerdImports reports whether containerd reads the file at name, an
// absolute path on the node, as a drop-in.
func ContainerdImports(name string) bool {
	return path.Dir(name) == containerdImportDirectory && path.Ext(name) == ".toml"
}

// ErrNoContainerdVersion means that a document parses and states no
// configuration version, which containerd reads as an old version that it
// migrates.
var ErrNoContainerdVersion = errors.New("requires a top-level integer version")

// DecodeContainerdConfig reads a TOML document with an explicit configuration
// version. It returns the document with ErrNoContainerdVersion, and no document
// with any other error.
func DecodeContainerdConfig(data []byte) (map[string]any, int, error) {
	var config map[string]any
	if err := toml.Unmarshal(data, &config); err != nil {
		return nil, 0, err
	}
	value, set := config["version"]
	version, ok := value.(int64)
	if !set || ok && version == 0 {
		return config, 0, ErrNoContainerdVersion
	}
	if !ok || int64(int(version)) != version {
		return nil, 0, fmt.Errorf("requires a top-level integer version")
	}
	if version < 0 {
		return nil, 0, fmt.Errorf("top-level integer version must be positive")
	}
	return config, int(version), nil
}

func measureShims(root *os.Root) ([]int, error) {
	data, err := root.ReadFile(containerdPath)
	if err != nil {
		return nil, err
	}
	var versions []int
	for _, match := range shimTaskName.FindAllSubmatch(data, -1) {
		version, err := strconv.Atoi(string(match[1]))
		if err != nil {
			return nil, err
		}
		versions = append(versions, version)
	}
	if len(versions) == 0 {
		return nil, fmt.Errorf("target facts: containerd binary has no shim task service names")
	}
	slices.Sort(versions)
	return slices.Compact(versions), nil
}

// ContainerdBaseRuntimes returns the CRI plugin that the base configuration
// defines runtime handlers under, and the sorted names of those handlers. The
// plugin name depends on the configuration version, so extensions are validated
// against the name the base itself uses. It returns no plugin and no handlers
// when the base defines none.
func ContainerdBaseRuntimes(root fs.FS) (plugin string, handlers []string, err error) {
	config, _, err := readContainerdConfig(root)
	if err != nil {
		return "", nil, err
	}
	plugins, _ := config["plugins"].(map[string]any)
	var found []string
	for name, value := range plugins {
		if _, ok := runtimeHandlers(value); ok {
			found = append(found, name)
		}
	}
	if len(found) > 1 {
		slices.Sort(found)
		return "", nil, fmt.Errorf("target facts: %s defines runtime handlers under several plugins %q", containerdConfigPath, found)
	}
	if len(found) == 0 {
		return "", nil, nil
	}
	table, _ := runtimeHandlers(plugins[found[0]])
	return found[0], slices.Sorted(maps.Keys(table)), nil
}

// runtimeHandlers navigates a plugin table to its containerd.runtimes tables.
func runtimeHandlers(plugin any) (map[string]any, bool) {
	table, _ := plugin.(map[string]any)
	containerd, _ := table["containerd"].(map[string]any)
	handlers, ok := containerd["runtimes"].(map[string]any)
	return handlers, ok
}

// ContainerdRuntimeHandlers returns the handler tables of an extension's
// containerd drop-in. The drop-in may hold only the base configuration's
// runtime handler tables, plugins.<plugin>.containerd.runtimes.<name>, so
// that containerd registers every handler the extension claims.
func ContainerdRuntimeHandlers(config map[string]any, plugin string) (map[string]map[string]any, error) {
	if plugin == "" {
		return nil, fmt.Errorf("the target facts name no CRI runtime plugin")
	}
	where := fmt.Sprintf("plugins.'%s'.containerd.runtimes.<name>", plugin)
	for key := range config {
		if key != "version" && key != "plugins" {
			return nil, fmt.Errorf("unexpected top-level field %q: containerd reads runtime handlers only from %s", key, where)
		}
	}
	plugins, _ := config["plugins"].(map[string]any)
	if len(plugins) != 1 || plugins[plugin] == nil {
		return nil, fmt.Errorf("expected only the %s tables", where)
	}
	table, _ := plugins[plugin].(map[string]any)
	containerd, _ := table["containerd"].(map[string]any)
	if len(table) != 1 || len(containerd) != 1 {
		return nil, fmt.Errorf("expected only the %s tables", where)
	}
	handlers, ok := runtimeHandlers(table)
	if !ok || len(handlers) == 0 {
		return nil, fmt.Errorf("expected %s tables", where)
	}
	tables := make(map[string]map[string]any, len(handlers))
	for name, handler := range handlers {
		table, ok := handler.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("handler %q must be a table: use %s", name, where)
		}
		tables[name] = table
	}
	return tables, nil
}
