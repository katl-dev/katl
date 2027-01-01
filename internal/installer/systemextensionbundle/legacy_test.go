package systemextensionbundle

import (
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/targetfacts"
)

func TestLegacyWarning(t *testing.T) {
	selection := manifest.SystemExtension{Bundle: "registry.example/extensions/bird:v1", OCIManifestDigest: "sha256:aa", BundleManifestDigest: "sha256:bb"}
	recorded := func(kind string) []generation.ExtensionEntry {
		binding := SelectionBinding(selection)
		return []generation.ExtensionEntry{{
			Repository: selection.Repository(), OCIManifestDigest: binding.OCIManifestDigest,
			BundleManifestDigest: binding.BundleManifestDigest, Payloads: binding.Payloads,
			Record: extensionfacts.Record{ArtifactKind: kind},
		}}
	}
	warn := targetfacts.Policy{LegacyAcceptanceRule: "accept-and-warn", LegacyRefusalSeries: "2030.2"}
	kernel := selection
	kernel.Kernel = &kernelmodule.Contract{}
	removed := selection
	removed.State = manifest.SystemExtensionAbsent

	for _, test := range []struct {
		name      string
		policy    targetfacts.Policy
		selection manifest.SystemExtension
		records   []generation.ExtensionEntry
		warns     bool
	}{
		{name: "recorded legacy bundle", policy: warn, selection: selection, records: recorded(ArtifactKind), warns: true},
		{name: "bundle from a generation without records", policy: warn, selection: selection, warns: true},
		{name: "selection that the records lack", policy: warn, selection: selection, records: []generation.ExtensionEntry{{Repository: "registry.example/extensions/other"}}},
		{name: "v3 bundle", policy: warn, selection: selection, records: recorded(ABIArtifactKind)},
		{name: "recorded kernel extension", policy: warn, selection: selection, records: recorded(KernelArtifactKind)},
		{name: "kernel extension without records", policy: warn, selection: kernel},
		{name: "removed selection", policy: warn, selection: removed},
		{name: "target without a rule", policy: targetfacts.Policy{LegacyAcceptanceRule: "none"}, selection: selection, records: recorded(ArtifactKind)},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := LegacyWarning(test.policy, test.selection, test.records)
			if !test.warns {
				if got != "" {
					t.Fatalf("LegacyWarning() = %q, want none", got)
				}
				return
			}
			for _, want := range []string{"registry.example/extensions/bird", "2030.2"} {
				if !strings.Contains(got, want) {
					t.Fatalf("LegacyWarning() = %q, want it to name %q", got, want)
				}
			}
		})
	}
}
