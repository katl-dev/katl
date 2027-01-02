package systemextensionbundle

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// kept is a selection a generation already holds, with its record.
type kept struct {
	selection manifest.SystemExtension
	record    extensionfacts.Record
}

func keptExtension(name, kind string, claims ...extensionfacts.Claim) kept {
	selection := manifest.SystemExtension{
		Bundle:                     "registry.example/" + name + "@sha256:" + strings.Repeat("1", 64),
		OCIManifestDigest:          "sha256:" + strings.Repeat("1", 64),
		BundleManifestDigest:       "sha256:" + strings.Repeat("2", 64),
		Architecture:               "x86_64",
		SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		Payloads:                   []manifest.SystemExtensionPayloadRef{{Name: name + ".raw", Role: SysextRole, Digest: "sha256:" + strings.Repeat("3", 64)}},
	}
	record := extensionfacts.Record{ArtifactKind: kind, Claims: claims, Images: []extensionfacts.Image{{FileName: name + ".raw", Class: extensionrecord.Sysext}}}
	if kind == ABIArtifactKind {
		record.Requires = abiRequirements("core")
	}
	return kept{selection, record}
}

func decide(runtime Runtime, extensions ...kept) error {
	var selections []manifest.SystemExtension
	var records []generation.ExtensionEntry
	for _, extension := range extensions {
		binding := SelectionBinding(extension.selection)
		selections = append(selections, extension.selection)
		records = append(records, generation.ExtensionEntry{
			Repository:        extension.selection.Repository(),
			OCIManifestDigest: binding.OCIManifestDigest, BundleManifestDigest: binding.BundleManifestDigest,
			Payloads: binding.Payloads, Record: extension.record,
		})
	}
	return Decide(runtime, manifest.NodeConfig{SystemExtensions: selections}, records)
}

func TestDecideJudgesKeptSelectionsAgainstTheRuntime(t *testing.T) {
	handler := extensionfacts.Claim{Kind: "containerd.runtime", Name: "kata"}
	state := extensionfacts.Claim{Kind: "state-directory", Name: "kata"}
	facts := func(change func(*targetfacts.Facts)) func() (targetfacts.Facts, error) {
		return func() (targetfacts.Facts, error) {
			measured := targetfacts.Facts{Policy: targetfacts.ExtensionPolicy(), Interfaces: targetfacts.Interfaces{Systemd: 259}}
			if change != nil {
				change(&measured)
			}
			return measured, nil
		}
	}
	noFacts := func() (targetfacts.Facts, error) {
		return targetfacts.Facts{}, errors.New("no facts file")
	}
	module := keptExtension("demo", ABIArtifactKind)
	module.record.Requires = append(module.record.Requires, extensionfacts.Requirement{Kind: "kernel-module", Comparison: "present", Operand: json.RawMessage(`"x"`)})

	for _, test := range []struct {
		name       string
		facts      func() (targetfacts.Facts, error)
		extensions []kept
		want       []string
	}{
		{
			name:  "unchanged target",
			facts: facts(nil),
			extensions: []kept{
				keptExtension("demo", ABIArtifactKind, handler, state),
				keptExtension("other", ArtifactKind),
			},
		},
		{
			name:       "handler the target now reserves",
			facts:      facts(func(f *targetfacts.Facts) { f.Policy.ReservedHandlerNames = []string{"kata"} }),
			extensions: []kept{keptExtension("demo", ABIArtifactKind, handler)},
			want:       []string{`"registry.example/demo": claim containerd.runtime "kata" is reserved`},
		},
		{
			name:       "directory the target now reserves",
			facts:      facts(func(f *targetfacts.Facts) { f.Policy.ReservedStateDirectoryNames = []string{"kata"} }),
			extensions: []kept{keptExtension("demo", ABIArtifactKind, extensionfacts.Claim{Kind: "cache-directory", Name: "kata"})},
			want:       []string{`claim cache-directory "kata" is reserved`},
		},
		{
			name: "id the target base now owns",
			facts: facts(func(f *targetfacts.Facts) {
				f.BasePaths = pathinventory.Inventory{"etc/demo": {Type: pathinventory.Directory}}
			}),
			extensions: []kept{keptExtension("demo", ABIArtifactKind)},
			want:       []string{`extension id "demo": the target base already owns this prefix`},
		},
		{
			name:       "two claimants",
			facts:      facts(nil),
			extensions: []kept{keptExtension("demo", ABIArtifactKind, handler), keptExtension("other", ABIArtifactKind, handler)},
			want:       []string{`containerd.runtime/kata is defined by extensions "registry.example/demo" and "registry.example/other". Select only one of them`},
		},
		{
			name:       "requirement without an evaluator",
			facts:      facts(nil),
			extensions: []kept{module},
			want:       []string{`requirement kernel-module present "x" is unsatisfied`, "This release cannot evaluate it"},
		},
		{
			name:       "v3 on a runtime without facts",
			facts:      noFacts,
			extensions: []kept{keptExtension("demo", ABIArtifactKind)},
			want:       []string{`"registry.example/demo": runtime 2026.12.0-dev.3 advertises no extension facts`, "no facts file"},
		},
		{
			name:       "legacy on a runtime without facts",
			facts:      noFacts,
			extensions: []kept{keptExtension("demo", ArtifactKind)},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := runtimeOf("2026.12.0-dev.3")
			runtime.TargetFacts = test.facts
			err := decide(runtime, test.extensions...)
			if len(test.want) == 0 {
				if err != nil {
					t.Fatalf("Decide() = %v, want admission", err)
				}
				return
			}
			for _, want := range test.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("Decide() = %v, want %q", err, want)
				}
			}
		})
	}
}

func TestDecideBindsLegacySelectionsToTheRuntime(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*generation.RootSelection)
		want   string
	}{
		{
			name:   "architecture",
			change: func(root *generation.RootSelection) { root.Architecture = "aarch64" },
			want:   `"registry.example/demo" architecture "x86_64" is incompatible with runtime architecture "aarch64"`,
		},
		{
			name:   "runtime interface",
			change: func(root *generation.RootSelection) { root.RuntimeInterface = "katl-runtime-2" },
			want:   `does not support runtime interface "katl-runtime-2" (it supports ["katl-runtime-1"])`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := runtimeOf("2026.12.0")
			test.change(&runtime.Root)

			err := decide(runtime, keptExtension("demo", ArtifactKind))

			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Decide() = %v, want %q", err, test.want)
			}
		})
	}
}

func TestDecideRefusesASelectionWithoutARecord(t *testing.T) {
	selection := keptExtension("demo", ArtifactKind).selection

	err := Decide(runtimeOf("2026.12.0"), manifest.NodeConfig{SystemExtensions: []manifest.SystemExtension{selection}}, nil)

	if err == nil || !strings.Contains(err.Error(), "holds no record") {
		t.Fatalf("Decide() = %v, want the unrecorded selection refused", err)
	}
}

func TestDecideReplacements(t *testing.T) {
	timesync := extensionfacts.Claim{Kind: extensionfacts.ReplacesUnitClaim, Name: "systemd-timesyncd.service"}
	resolved := extensionfacts.Claim{Kind: extensionfacts.ReplacesUnitClaim, Name: "systemd-resolved.service"}
	chrony := keptExtension("chrony", ABIArtifactKind, timesync)
	chrony.record.Replacers = map[string]string{"systemd-timesyncd.service": "chronyd.service"}

	provider := manifest.TimeSync{Provider: "chronyd.service"}
	host := func(config manifest.HostConfiguration) manifest.NodeConfig {
		return manifest.NodeConfig{HostConfiguration: config, TimeSync: provider}
	}
	unnamed := `system extension "registry.example/chrony": can replace systemd-timesyncd.service, but timeSync.provider does not name its unit. Add "timeSync: {provider: chronyd.service}" to the node or to spec.defaults, or deselect the extension`
	unprovided := `timeSync.provider "chronyd.service": no selected extension provides it as a replacement for systemd-timesyncd.service. Select the extension that does, or remove timeSync`
	unitFile := manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
		"clock": {Files: []manifest.HostConfigurationFile{{Path: "/etc/systemd/system/systemd-timesyncd.service", Content: new("[Service]\n")}}},
	}}
	dropIn := manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
		"clock": {Files: []manifest.HostConfigurationFile{{Path: "/etc/systemd/system/systemd-timesyncd.service.d/a.conf", Content: new("[Unit]\n")}}},
	}}

	for _, test := range []struct {
		name       string
		node       manifest.NodeConfig
		extensions []kept
		selected   []manifest.SystemExtensionUnit
		// files are the configuration files of the last selection.
		files []manifest.HostConfigurationFile
		want  string
	}{
		// timesyncd is enabled by default, which is not a contradiction.
		{name: "provider named", node: host(manifest.HostConfiguration{}), extensions: []kept{chrony}},
		{name: "drop-in and configuration of the replaced service", node: host(dropIn), extensions: []kept{chrony}},
		{name: "claim without a provider", extensions: []kept{chrony}, want: unnamed},
		{
			// Masking the base unit does not select its replacement.
			name:       "claim with the base unit masked instead",
			node:       manifest.NodeConfig{HostConfiguration: manifest.HostConfiguration{MaskedUnits: []string{"systemd-timesyncd.service"}}},
			extensions: []kept{chrony},
			want:       unnamed,
		},
		{
			name:       "claim with timesyncd named as the provider",
			node:       manifest.NodeConfig{TimeSync: manifest.TimeSync{Provider: "systemd-timesyncd.service"}},
			extensions: []kept{chrony},
			want:       unnamed,
		},
		{
			name:       "provider names another unit of the extension",
			node:       manifest.NodeConfig{TimeSync: manifest.TimeSync{Provider: "chrony-wait.service"}},
			extensions: []kept{chrony},
			want:       unnamed,
		},
		{name: "provider with no extension", node: host(manifest.HostConfiguration{}), want: unprovided},
		{
			name:       "provider that no extension claims for",
			node:       host(manifest.HostConfiguration{}),
			extensions: []kept{keptExtension("demo", ABIArtifactKind)},
			want:       unprovided,
		},
		{
			name:       "unit the target does not list",
			extensions: []kept{keptExtension("chrony", ABIArtifactKind, resolved)},
			want:       "does not let an extension replace systemd-resolved.service",
		},
		{
			name:       "two replacements of one unit",
			extensions: []kept{chrony, keptExtension("ntpsec", ABIArtifactKind, timesync)},
			want:       `"registry.example/chrony" and "registry.example/ntpsec" both replace systemd-timesyncd.service. Deselect one`,
		},
		{
			name:       "enabled by the configuration",
			node:       host(manifest.HostConfiguration{EnabledUnits: []string{"systemd-timesyncd.service"}}),
			extensions: []kept{chrony},
			want:       `remove "systemd-timesyncd.service" from hostConfiguration.enabledUnits`,
		},
		{
			name:       "enabled by a selection",
			node:       host(manifest.HostConfiguration{}),
			extensions: []kept{chrony},
			selected:   []manifest.SystemExtensionUnit{{Name: "systemd-timesyncd.service", Enable: true}},
			want:       `remove "systemd-timesyncd.service" from the units of system extension "registry.example/chrony"`,
		},
		{
			name:       "unit file that would override the mask",
			node:       host(unitFile),
			extensions: []kept{chrony},
			want:       `remove the file /etc/systemd/system/systemd-timesyncd.service from hostConfiguration set "clock"`,
		},
		{
			name:       "unit file from a selection's configuration",
			node:       host(manifest.HostConfiguration{}),
			extensions: []kept{chrony, keptExtension("demo", ABIArtifactKind)},
			files:      []manifest.HostConfigurationFile{{Path: "/etc/systemd/system/systemd-timesyncd.service", Content: new("[Service]\n")}},
			want:       `remove the file /etc/systemd/system/systemd-timesyncd.service from system extension "registry.example/demo"`,
		},
		{name: "unit file without the replacement", node: manifest.NodeConfig{HostConfiguration: unitFile}, extensions: []kept{keptExtension("demo", ABIArtifactKind)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := runtimeOf("2026.12.0-dev.3")
			runtime.TargetFacts = func() (targetfacts.Facts, error) {
				return targetfacts.Facts{Policy: targetfacts.ExtensionPolicy(), Interfaces: targetfacts.Interfaces{Systemd: 259}}, nil
			}
			node := test.node
			var records []generation.ExtensionEntry
			for i, extension := range test.extensions {
				selection := extension.selection
				if i == 0 {
					selection.Units = test.selected
				}
				if i == len(test.extensions)-1 {
					selection.Configuration.Files = test.files
				}
				binding := SelectionBinding(selection)
				node.SystemExtensions = append(node.SystemExtensions, selection)
				records = append(records, generation.ExtensionEntry{
					Repository:        selection.Repository(),
					OCIManifestDigest: binding.OCIManifestDigest, BundleManifestDigest: binding.BundleManifestDigest,
					Payloads: binding.Payloads, Record: extension.record,
				})
			}

			err := Decide(runtime, node, records)

			if test.want == "" {
				if err != nil {
					t.Fatalf("Decide() = %v, want admission", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Decide() = %v, want %q", err, test.want)
			}
		})
	}
}

func TestReplaceableUnitsAreNotProtected(t *testing.T) {
	for _, unit := range targetfacts.ExtensionPolicy().ReplaceableUnits {
		if manifest.ProtectedSystemdUnit(unit) {
			t.Errorf("%s is both replaceable and protected", unit)
		}
	}
}
