package configapply

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
)

// Enabling a masked unit fails, so neither boot nor a live change may try.
func TestReplacedUnitsAreNotEnabled(t *testing.T) {
	node := manifest.NodeConfig{HostConfiguration: manifest.HostConfiguration{EnabledUnits: []string{"demo.service"}}}
	replaced := []string{"systemd-timesyncd.service"}

	plan, err := PrepareSystemdActivation(t.Context(), mergedGenerationRoot(t), node, replaced, &fakeCommandRunner{})
	if err != nil {
		t.Fatal(err)
	}
	var enabled []string
	for _, command := range plan.Commands {
		enabled = append(enabled, command.Argv...)
	}
	if !slices.Contains(enabled, "demo.service") || slices.Contains(enabled, "systemd-timesyncd.service") {
		t.Errorf("activation commands = %q, want demo.service without the replaced unit", enabled)
	}

	// Unmasking in the configuration adds the default to the enabled units,
	// which a live change must not start over the replacement.
	masked := manifest.NodeConfig{HostConfiguration: manifest.HostConfiguration{MaskedUnits: replaced}}
	running := []systemextensionbundle.Replacement{{Unit: "systemd-timesyncd.service", Repository: "registry.example/chrony"}}
	change := planHostConfigurationChange(runningHostConfiguration(masked, running), runningHostConfiguration(manifest.NodeConfig{}, running), t.TempDir())
	for _, command := range change.Commands {
		if slices.Contains(command.Argv, "systemd-timesyncd.service") && slices.Contains(command.Argv, "enable") {
			t.Errorf("live change enables the replaced unit: %q", command.Argv)
		}
	}
	if slices.Contains(runningHostConfiguration(manifest.NodeConfig{}, running).EnabledUnits, "systemd-timesyncd.service") {
		t.Error("running configuration enables the replaced unit")
	}
}

func TestReplacementWarnings(t *testing.T) {
	selection := manifest.SystemExtension{
		Bundle:               "registry.example/chrony@sha256:" + strings.Repeat("1", 64),
		OCIManifestDigest:    "sha256:" + strings.Repeat("1", 64),
		BundleManifestDigest: "sha256:" + strings.Repeat("2", 64),
		Payloads:             []manifest.SystemExtensionPayloadRef{{Name: "chrony.raw", Role: systemextensionbundle.SysextRole, Digest: "sha256:" + strings.Repeat("3", 64)}},
	}
	binding := systemextensionbundle.SelectionBinding(selection)
	records := []generation.ExtensionEntry{{
		Repository:        selection.Repository(),
		OCIManifestDigest: binding.OCIManifestDigest, BundleManifestDigest: binding.BundleManifestDigest,
		Payloads: binding.Payloads,
		Record:   extensionfacts.Record{Claims: []extensionfacts.Claim{{Kind: extensionfacts.ReplacesUnitClaim, Name: "systemd-timesyncd.service"}}},
	}}
	node := manifest.NodeConfig{
		SystemExtensions: []manifest.SystemExtension{selection},
		HostConfiguration: manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
			"clock": {Files: []manifest.HostConfigurationFile{
				{Path: "/etc/systemd/timesyncd.conf.d/site.conf"},
				{Path: "/etc/systemd/timesyncd.conf"},
				{Path: "/etc/systemd/system/systemd-timesyncd.service.d/site.conf"},
				{Path: "/etc/systemd/resolved.conf.d/site.conf"},
			}},
		}},
	}

	warnings := strings.Join(replacementWarnings(node, records), "\n")

	for _, want := range []string{
		`"registry.example/chrony" replaces systemd-timesyncd.service`,
		"/etc/systemd/timesyncd.conf.d/site.conf",
		"/etc/systemd/timesyncd.conf,",
		"/etc/systemd/system/systemd-timesyncd.service.d/site.conf",
	} {
		if !strings.Contains(warnings, want) {
			t.Errorf("warnings do not state %q:\n%s", want, warnings)
		}
	}
	if strings.Contains(warnings, "resolved") {
		t.Errorf("warnings name an unrelated file:\n%s", warnings)
	}
	node.SystemExtensions = nil
	if got := replacementWarnings(node, records); len(got) != 0 {
		t.Errorf("warnings without the selection = %q", got)
	}
}

// The provider's unit file comes with its extension, so enabling it while that
// is not mounted would fail the activation, and timesyncd has to keep time.
func TestTimeProviderActivation(t *testing.T) {
	const timeSync, provider = "systemd-timesyncd.service", "chronyd.service"
	node := manifest.NodeConfig{TimeSync: manifest.TimeSync{Provider: provider}}
	for _, test := range []struct {
		name            string
		replaced        []string
		enabled, absent string
	}{
		{name: "mounted", replaced: []string{timeSync}, enabled: provider, absent: timeSync},
		{name: "not mounted", enabled: timeSync, absent: provider},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, err := PrepareSystemdActivation(t.Context(), mergedGenerationRoot(t), node, test.replaced, &fakeCommandRunner{})
			if err != nil {
				t.Fatal(err)
			}

			var enabled []string
			for _, command := range plan.Commands {
				if command.Name == "systemd-units-enable" {
					enabled = command.Argv
				}
			}
			if !slices.Contains(enabled, test.enabled) || slices.Contains(enabled, test.absent) {
				t.Errorf("enable command = %q, want %s without %s", enabled, test.enabled, test.absent)
			}
		})
	}
}

// A provider reads its extension's configuration, so a change to it reaches the
// provider although the selection lists no unit.
func TestTimeProviderReloadsWithItsConfiguration(t *testing.T) {
	const provider = "chronyd.service"
	node := func(content string) manifest.NodeConfig {
		return manifest.NodeConfig{
			TimeSync: manifest.TimeSync{Provider: provider},
			SystemExtensions: []manifest.SystemExtension{{
				Bundle: "registry.example/chrony:4",
				Configuration: manifest.SystemExtensionConfiguration{Files: []manifest.HostConfigurationFile{{
					Path: "/etc/chrony/chrony.conf", Content: new(content),
				}}},
			}},
		}
	}
	replaced := []systemextensionbundle.Replacement{{Unit: "systemd-timesyncd.service", Repository: "registry.example/chrony"}}

	change := planHostConfigurationChange(runningHostConfiguration(node("pool a\n"), replaced), runningHostConfiguration(node("pool b\n"), replaced), t.TempDir())

	if got := change.unitNotifications[provider]; got != "try-reload-or-restart" {
		t.Errorf("notification of %s = %q, want try-reload-or-restart", provider, got)
	}
}

func TestTimeProviderChange(t *testing.T) {
	const provider = "chronyd.service"
	installed := manifest.Manifest{Node: manifest.NodeConfig{TimeSync: manifest.TimeSync{Provider: provider}}}
	unchanged := []manifest.SystemExtension{}
	for _, test := range []struct {
		name    string
		overlay NodeOverlay
		want    string
		changed bool
	}{
		{name: "request without extensions keeps it", want: provider},
		{name: "request with extensions and no setting drops it", overlay: NodeOverlay{SystemExtensions: &unchanged}, changed: true},
		{name: "same provider", overlay: NodeOverlay{TimeSync: &manifest.TimeSync{Provider: provider}}, want: provider},
		{name: "dropped", overlay: NodeOverlay{TimeSync: &manifest.TimeSync{}}, changed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			merged, changes, _, _, err := mergeRuntimeConfig(TrustedBundleRequest{
				Root:            t.TempDir(),
				CurrentManifest: installed,
				ClusterDefaults: test.overlay,
			})

			if test.changed {
				if err != nil || !containsChangeDomain(changes, DomainSystemExtensions) {
					t.Fatalf("mergeRuntimeConfig() = %+v, %v; want a system extension change", changes, err)
				}
			} else if !errors.Is(err, ErrNoChanges) {
				t.Fatalf("mergeRuntimeConfig() error = %v, want no change", err)
			}
			if merged.Node.TimeSync.Provider != test.want {
				t.Fatalf("provider = %q, want %q", merged.Node.TimeSync.Provider, test.want)
			}
		})
	}
}
