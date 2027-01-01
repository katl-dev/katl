package configapply

import (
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
	change := planHostConfigurationChange(runningHostConfiguration(masked, replaced), runningHostConfiguration(manifest.NodeConfig{}, replaced), t.TempDir())
	for _, command := range change.Commands {
		if slices.Contains(command.Argv, "systemd-timesyncd.service") && slices.Contains(command.Argv, "enable") {
			t.Errorf("live change enables the replaced unit: %q", command.Argv)
		}
	}
	if slices.Contains(runningHostConfiguration(manifest.NodeConfig{}, replaced).EnabledUnits, "systemd-timesyncd.service") {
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
