// Package targetfacts describes an immutable KatlOS root and its release policy.
package targetfacts

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/flavour"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/pathinventory"
)

const (
	RecordPath       = "usr/lib/katl/target-facts.json"
	KernelConfigPath = "usr/lib/katl/kernel.config"
	// schemaVersion is bumped by every change to the fields of Facts,
	// including its nested types. A name added to Capabilities is not one.
	schemaVersion = 3
)

// NewerSchemaError reports facts that a later release wrote under a schema
// version this program does not read. They are not malformed: a program that
// reads another release's facts tells its caller to use that release's tools.
type NewerSchemaError struct {
	Version int
}

func (e *NewerSchemaError) Error() string {
	return fmt.Sprintf("target facts: schema version %d is newer than this program, which reads up to %d", e.Version, schemaVersion)
}

// Facts is the record. A field added later reads as absent from an older
// version of it.
type Facts struct {
	SchemaVersion int                     `json:"schemaVersion"`
	Architecture  string                  `json:"architecture"`
	Interfaces    Interfaces              `json:"interfaces"`
	BaseGroups    []string                `json:"baseGroups"`
	Kernel        Kernel                  `json:"kernel"`
	BasePaths     pathinventory.Inventory `json:"basePaths"`
	Policy        Policy                  `json:"policy"`
	Capabilities  Capabilities            `json:"capabilities,omitempty"`
}

type Policy struct {
	ReservedExtensionIDs        []string `json:"reservedExtensionIDs"`
	ReservedHandlerNames        []string `json:"reservedHandlerNames"`
	ReservedStateDirectoryNames []string `json:"reservedStateDirectoryNames"`
	// ReplaceableUnits are the base units an extension may replace. None of
	// them is protected.
	ReplaceableUnits     []string `json:"replaceableUnits"`
	LegacyAcceptanceRule string   `json:"legacyAcceptanceRule"`
	// LegacyRefusalSeries is the release series that will refuse legacy
	// bundles, stated with the accept-and-warn rule.
	LegacyRefusalSeries string `json:"legacyRefusalSeries,omitempty"`
}

// legacyRuleNone is the rule of a release that states no transition rule, and
// legacyRuleAcceptAndWarn that of one that admits legacy bundles for a limited
// time.
const (
	legacyRuleNone          = "none"
	legacyRuleAcceptAndWarn = "accept-and-warn"
)

// LegacyRefusal returns the release series that will refuse legacy userspace
// bundles. warns is false when the target's rule has nothing to warn about.
func (p Policy) LegacyRefusal() (series string, warns bool) {
	return p.LegacyRefusalSeries, p.LegacyAcceptanceRule == legacyRuleAcceptAndWarn
}

// RefusesLegacyConflicts reports whether a path conflict that involves a legacy
// bundle rejects the selection. A target that states no legacy rule only warns.
func (p Policy) RefusesLegacyConflicts() bool {
	return p.LegacyAcceptanceRule != "" && p.LegacyAcceptanceRule != legacyRuleNone
}

// InheritsLegacySelections reports whether the target's legacy rule lets a node
// keep a selection that was never admitted.
func (p Policy) InheritsLegacySelections() bool {
	return p.LegacyAcceptanceRule == legacyRuleAcceptAndWarn
}

// ExtensionPolicy returns the ABI reserved names and the current release policy.
func ExtensionPolicy() Policy {
	return Policy{
		// ADR-020 reserves the first component of provided and deferred integration paths.
		ReservedExtensionIDs: []string{"cdi", "cni", "containerd", "dbus-1", "extension-release.d", "firmware", "modules-load.d", "sysctl.d", "systemd", "udev"},
		// The shipped containerd compiles these handlers in, and a drop-in that
		// names one merges into it field by field. Measure adds the handlers of
		// the base configuration.
		ReservedHandlerNames:        []string{"runc"},
		ReservedStateDirectoryNames: []string{"containerd", "etcd", "katl", "kubelet"},
		ReplaceableUnits:            []string{"systemd-timesyncd.service"},
		// ADR-020 assigns no transition rule before the first ABI-advertising release.
		LegacyAcceptanceRule: legacyRuleNone,
	}
}

// ExtensionIDConflicts finds the base paths reserved by ADR-020, Extension ids.
func (f Facts) ExtensionIDConflicts(id string) []string {
	var conflicts []string
	for _, name := range []string{path.Join("etc", id), extensionrecord.Prefix(id)} {
		if _, exists := f.BasePaths[name]; exists {
			conflicts = append(conflicts, "/"+name)
		}
	}
	return conflicts
}

// HasBaseGroup reports whether the base provides group. known is false when the
// facts carry no group list, which is nil and not empty, and so cannot answer.
func (f Facts) HasBaseGroup(group string) (provided, known bool) {
	return slices.Contains(f.BaseGroups, group), f.BaseGroups != nil
}

// HasProgram reports whether the base provides name on the service manager's
// executable search path, where a service such as containerd finds it.
func (f Facts) HasProgram(name string) bool {
	for _, dir := range []string{"usr/local/sbin", "usr/local/bin", "usr/sbin", "usr/bin"} {
		entry, exists := f.BasePaths[path.Join(dir, name)]
		if exists && entry.Type != pathinventory.Directory {
			return true
		}
	}
	return false
}

type Interfaces struct {
	Systemd          int   `json:"systemd"`
	ContainerdConfig int   `json:"containerd.config"`
	ContainerdShim   []int `json:"containerd.shim"`
	// ContainerdRuntimePlugin is the CRI plugin that holds the base
	// configuration's runtime handlers.
	ContainerdRuntimePlugin string `json:"containerd.runtimePlugin"`
}

type Kernel struct {
	Flavour      string                 `json:"flavour"`
	Release      string                 `json:"release"`
	Modules      kernelmodule.Inventory `json:"modules"`
	Config       map[string]string      `json:"config"`
	ConfigSHA256 string                 `json:"configSHA256"`
}

// Read reads the record of an installed runtime or an extracted root.
func Read(root string) (Facts, error) {
	tree, err := os.OpenRoot(root)
	if err != nil {
		return Facts{}, err
	}
	defer tree.Close()
	data, err := tree.ReadFile(RecordPath)
	if err != nil {
		return Facts{}, err
	}
	return Decode(data)
}

// Decode strictly reads one facts document. A newer schema version is a
// NewerSchemaError.
func Decode(data []byte) (Facts, error) {
	// A later version may hold fields that strict decoding refuses, so the
	// version alone is read and judged first.
	var header struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return Facts{}, fmt.Errorf("decode target facts: %w", err)
	}
	if err := checkSchemaVersion(header.SchemaVersion); err != nil {
		return Facts{}, err
	}

	var facts Facts
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&facts); err != nil {
		return Facts{}, fmt.Errorf("decode target facts: %w", err)
	}
	if err := facts.Validate(); err != nil {
		return Facts{}, err
	}
	return facts, nil
}

func (f Facts) Validate() error {
	if err := checkSchemaVersion(f.SchemaVersion); err != nil {
		return err
	}
	if f.Architecture == "" || f.Kernel.Release == "" || f.Kernel.Flavour == "" {
		return fmt.Errorf("target facts: architecture, kernel release and flavour are required")
	}
	if _, err := flavour.Normalize(f.Kernel.Flavour); err != nil {
		return err
	}
	return nil
}

// checkSchemaVersion accepts every version up to this program's own.
func checkSchemaVersion(version int) error {
	switch {
	case version > schemaVersion:
		return &NewerSchemaError{Version: version}
	case version < 1:
		return fmt.Errorf("target facts: unsupported schema version %d", version)
	}
	return nil
}

// Measure reads the root without executing any of its contents. Exclusions
// are the packer's exclusions and are used only before packing.
func Measure(root string, excluded ...string) (Facts, error) {
	tree, err := os.OpenRoot(root)
	if err != nil {
		return Facts{}, err
	}
	defer tree.Close()
	paths, err := pathinventory.Measure(tree.FS(), excluded...)
	if err != nil {
		return Facts{}, err
	}
	arch, systemd, err := measureSystemd(tree, paths)
	if err != nil {
		return Facts{}, err
	}
	config, err := ContainerdConfigVersion(tree.FS())
	if err != nil {
		return Facts{}, err
	}
	runtimePlugin, handlerNames, err := ContainerdBaseRuntimes(tree.FS())
	if err != nil {
		return Facts{}, err
	}
	shims, err := measureShims(tree)
	if err != nil {
		return Facts{}, err
	}
	groups, err := measureGroups(tree)
	if err != nil {
		return Facts{}, err
	}
	kernel, err := measureKernel(root, tree)
	if err != nil {
		return Facts{}, err
	}

	policy := ExtensionPolicy()
	policy.ReservedHandlerNames = append(policy.ReservedHandlerNames, handlerNames...)
	slices.Sort(policy.ReservedHandlerNames)
	policy.ReservedHandlerNames = slices.Compact(policy.ReservedHandlerNames)

	return Facts{
		SchemaVersion: schemaVersion,
		Architecture:  arch,
		Interfaces:    Interfaces{Systemd: systemd, ContainerdConfig: config, ContainerdShim: shims, ContainerdRuntimePlugin: runtimePlugin},
		BaseGroups:    groups,
		Kernel:        kernel,
		BasePaths:     paths,
		Policy:        policy,
		Capabilities:  DeclaredCapabilities(),
	}, nil
}

// Compare checks shipped facts against another record of the same target.
func Compare(shipped, root Facts) error {
	for _, iface := range []struct {
		name    string
		shipped any
		root    any
		matches bool
	}{
		{"systemd", shipped.Interfaces.Systemd, root.Interfaces.Systemd, shipped.Interfaces.Systemd == root.Interfaces.Systemd},
		{"containerd.config", shipped.Interfaces.ContainerdConfig, root.Interfaces.ContainerdConfig, shipped.Interfaces.ContainerdConfig == root.Interfaces.ContainerdConfig},
		{"containerd.shim", shipped.Interfaces.ContainerdShim, root.Interfaces.ContainerdShim, slices.Equal(shipped.Interfaces.ContainerdShim, root.Interfaces.ContainerdShim)},
		{"containerd.runtimePlugin", shipped.Interfaces.ContainerdRuntimePlugin, root.Interfaces.ContainerdRuntimePlugin, shipped.Interfaces.ContainerdRuntimePlugin == root.Interfaces.ContainerdRuntimePlugin},
	} {
		if !iface.matches {
			return fmt.Errorf("target facts: interface %s: shipped %v, root %v", iface.name, iface.shipped, iface.root)
		}
	}
	if shipped.SchemaVersion != root.SchemaVersion || shipped.Architecture != root.Architecture {
		return fmt.Errorf("target facts: schema version or architecture disagrees with root")
	}
	if !slices.Equal(shipped.BaseGroups, root.BaseGroups) {
		return fmt.Errorf("target facts: base groups disagree with root")
	}
	if shipped.Kernel.Flavour != root.Kernel.Flavour || shipped.Kernel.Release != root.Kernel.Release ||
		shipped.Kernel.ConfigSHA256 != root.Kernel.ConfigSHA256 || !maps.Equal(shipped.Kernel.Config, root.Kernel.Config) ||
		!slices.Equal(shipped.Kernel.Modules.BuiltIn, root.Kernel.Modules.BuiltIn) ||
		!slices.Equal(shipped.Kernel.Modules.Loadable, root.Kernel.Modules.Loadable) {
		return fmt.Errorf("target facts: kernel facts disagree with root")
	}
	if !maps.Equal(shipped.BasePaths, root.BasePaths) {
		return fmt.Errorf("target facts: base path inventory disagrees with root")
	}
	if !slices.Equal(shipped.Policy.ReservedExtensionIDs, root.Policy.ReservedExtensionIDs) ||
		!slices.Equal(shipped.Policy.ReservedHandlerNames, root.Policy.ReservedHandlerNames) ||
		!slices.Equal(shipped.Policy.ReservedStateDirectoryNames, root.Policy.ReservedStateDirectoryNames) ||
		!slices.Equal(shipped.Policy.ReplaceableUnits, root.Policy.ReplaceableUnits) ||
		shipped.Policy.LegacyAcceptanceRule != root.Policy.LegacyAcceptanceRule ||
		shipped.Policy.LegacyRefusalSeries != root.Policy.LegacyRefusalSeries {
		return fmt.Errorf("target facts: extension policy disagrees")
	}
	if !maps.EqualFunc(shipped.Capabilities, root.Capabilities, slices.Equal) {
		return fmt.Errorf("target facts: capabilities: shipped %v, root %v", shipped.Capabilities, root.Capabilities)
	}
	return nil
}

func measureGroups(tree *os.Root) ([]string, error) {
	data, err := tree.ReadFile("etc/group")
	if err != nil {
		return nil, fmt.Errorf("target facts: read base groups: %w", err)
	}
	groups := make(map[string]struct{})
	for line := range strings.Lines(string(data)) {
		name, _, ok := strings.Cut(line, ":")
		if ok && name != "" {
			groups[name] = struct{}{}
		}
	}
	// Not slices.Sorted, which returns nil for no group: nil means unmeasured.
	names := slices.AppendSeq(make([]string, 0, len(groups)), maps.Keys(groups))
	slices.Sort(names)
	return names, nil
}

func measureKernel(root string, tree *os.Root) (Kernel, error) {
	release, err := kernelmodule.BaseRelease(tree.FS())
	if err != nil {
		return Kernel{}, fmt.Errorf("target facts: kernel release: %w", err)
	}
	modules, err := kernelmodule.BaseInventory(root, release)
	if err != nil {
		return Kernel{}, fmt.Errorf("target facts: base modules: %w", err)
	}
	osRelease, err := tree.ReadFile("usr/lib/os-release")
	if err != nil {
		return Kernel{}, err
	}
	var kernelFlavour string
	for line := range strings.SplitSeq(string(osRelease), "\n") {
		if value, ok := strings.CutPrefix(line, "KATL_FLAVOUR="); ok {
			kernelFlavour = value
		}
	}
	if kernelFlavour == "" {
		return Kernel{}, fmt.Errorf("target facts: os-release is missing KATL_FLAVOUR")
	}
	if _, err := flavour.Normalize(kernelFlavour); err != nil {
		return Kernel{}, err
	}

	data, err := tree.ReadFile(KernelConfigPath)
	if err != nil {
		return Kernel{}, fmt.Errorf("target facts: read kernel configuration: %w", err)
	}
	config := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		if name, value, ok := strings.Cut(line, "="); ok && strings.HasPrefix(name, "CONFIG_") {
			config[name] = value
		} else if name, ok := strings.CutPrefix(line, "# CONFIG_"); ok {
			if name, ok := strings.CutSuffix(name, " is not set"); ok {
				config["CONFIG_"+name] = "n"
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return Kernel{}, err
	}
	if len(config) == 0 {
		return Kernel{}, fmt.Errorf("target facts: empty kernel configuration")
	}
	return Kernel{
		Flavour: kernelFlavour, Release: release, Modules: modules, Config: config,
		ConfigSHA256: fmt.Sprintf("%x", sha256.Sum256(data)),
	}, nil
}
