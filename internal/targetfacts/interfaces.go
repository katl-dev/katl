package targetfacts

import (
	"debug/elf"
	"fmt"
	"io/fs"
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
	data, err := fs.ReadFile(root, containerdConfigPath)
	if err != nil {
		return 0, err
	}
	_, version, err := DecodeContainerdConfig(data)
	if err != nil {
		return 0, fmt.Errorf("target facts: parse %s: %w", containerdConfigPath, err)
	}
	return version, nil
}

// DecodeContainerdConfig reads a TOML document with an explicit configuration version.
func DecodeContainerdConfig(data []byte) (map[string]any, int, error) {
	var config map[string]any
	if err := toml.Unmarshal(data, &config); err != nil {
		return nil, 0, err
	}
	version, ok := config["version"].(int64)
	if !ok || int64(int(version)) != version {
		return nil, 0, fmt.Errorf("requires a top-level integer version")
	}
	if version <= 0 {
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
