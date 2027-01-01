package systemextensionbundle

import (
	"testing"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// ADR-020, Inherited selections: one condition negated per case.
func TestInheritedAdmissions(t *testing.T) {
	type inputs struct {
		node       manifest.NodeConfig
		source     SourceGeneration
		entry      generation.ExtensionEntry
		admissions []extensionprovenance.Record
		rule       string
	}
	for name, test := range map[string]struct {
		change func(*inputs)
		want   bool
	}{
		"kept legacy selection": {change: func(*inputs) {}, want: true},
		"ABI selection":         {change: func(in *inputs) { in.entry.Record.ArtifactKind = ABIArtifactKind }},
		"changed digest":        {change: func(in *inputs) { in.source.Selections[0].OCIManifestDigest = otherEntry("e").OCIManifestDigest }},
		"newly selected":        {change: func(in *inputs) { in.source.Selections = nil }},
		"target states no rule": {change: func(in *inputs) { in.rule = "none" }},
		"release-owned selection": {change: func(in *inputs) {
			in.node.SystemExtensions[0].Release, in.node.SystemExtensions[0].Bundle = retainedRepository, ""
		}},
		"provenance is required": {change: func(in *inputs) { in.node.SystemExtensionPolicy.Provenance = extensionprovenance.Required }},
		"already admitted": {change: func(in *inputs) {
			in.admissions = []extensionprovenance.Record{{Repository: in.node.SystemExtensions[0].Repository()}}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			selection := retainedSelection()
			selection.Release, selection.Bundle = "", retainedRepository+":v1"
			entry := storedEntry()
			entry.Record.ArtifactKind = ArtifactKind
			in := inputs{
				node:   manifest.NodeConfig{SystemExtensions: []manifest.SystemExtension{selection}},
				source: SourceGeneration{Selections: []manifest.SystemExtension{selection}},
				entry:  entry,
				rule:   "accept-and-warn",
			}
			test.change(&in)
			runtime := Runtime{TargetFacts: func() (targetfacts.Facts, error) {
				policy := targetfacts.ExtensionPolicy()
				policy.LegacyAcceptanceRule = in.rule
				return targetfacts.Facts{Policy: policy}, nil
			}}

			got, err := InheritedAdmissions(in.node, in.source, []generation.ExtensionEntry{in.entry}, in.admissions, runtime)
			if err != nil {
				t.Fatalf("InheritedAdmissions() error = %v", err)
			}

			if !test.want {
				if len(got) != 0 {
					t.Fatalf("InheritedAdmissions() = %+v, want none", got)
				}
				return
			}
			if len(got) != 1 || got[0].Verdict != extensionprovenance.Inherited || got[0].Writer.Role != extensionprovenance.Node ||
				got[0].Repository != selection.Repository() || got[0].OCIManifestDigest != selection.OCIManifestDigest {
				t.Fatalf("InheritedAdmissions() = %+v, want the node's record of %s", got, selection.Repository())
			}
			got[0].Writer.KatlVersion = "2027.1.2"
			policy, err := in.node.SystemExtensionPolicy.Digest(extensionrelease.ValidateRepository)
			if err != nil || got[0].PolicyDigest != policy {
				t.Fatalf("policy digest = %q, want %q (%v)", got[0].PolicyDigest, policy, err)
			}
			if err := got[0].Validate(extensionrelease.ValidateRepository); err != nil {
				t.Fatalf("Validate() = %v", err)
			}
			if err := got[0].ValidateForAdmission(extensionrelease.ValidateRepository); err == nil {
				t.Fatal("ValidateForAdmission() accepted an inherited record")
			}
		})
	}
}
