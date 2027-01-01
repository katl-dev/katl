package systemextensionbundle

import (
	"fmt"
	"slices"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

// InheritedAdmissions returns the node-written records that ADR-020, Inherited
// selections, gives the selections of node that a candidate keeps from source
// and that admissions, the candidate's, do not cover. entries are the
// candidate's records. ReadSourceGeneration has refused a source whose records
// do not match what its writer produces, and none of today's writers was
// expected to hold admissions.
func InheritedAdmissions(node manifest.NodeConfig, source SourceGeneration, entries []generation.ExtensionEntry, admissions []extensionprovenance.Record, runtime Runtime) ([]extensionprovenance.Record, error) {
	if node.SystemExtensionPolicy.Provenance == extensionprovenance.Required {
		return nil, nil
	}
	stored := generation.ExtensionRecords{Extensions: entries}
	var candidates []manifest.SystemExtension
	for _, selection := range node.SystemExtensions {
		if absent(selection) || selection.Release != "" || !source.keeps(selection) {
			continue
		}
		if slices.ContainsFunc(admissions, func(record extensionprovenance.Record) bool { return record.Repository == selection.Repository() }) {
			continue
		}
		if entry, found := stored.Lookup(SelectionBinding(selection)); found && entry.Record.ArtifactKind != ABIArtifactKind {
			candidates = append(candidates, selection)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	// A runtime without readable facts states no rule.
	facts, err := runtime.TargetFacts()
	if err != nil || !facts.Policy.InheritsLegacySelections() {
		return nil, nil
	}
	policyDigest, err := node.SystemExtensionPolicy.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		return nil, fmt.Errorf("systemExtensionPolicy: %w", err)
	}
	var inherited []extensionprovenance.Record
	for _, selection := range candidates {
		inherited = append(inherited, extensionprovenance.Record{
			Repository:        selection.Repository(),
			OCIManifestDigest: selection.OCIManifestDigest,
			PolicyDigest:      policyDigest,
			Verdict:           extensionprovenance.Inherited,
			Writer:            extensionprovenance.Writer{Role: extensionprovenance.Node, KatlVersion: generation.WriterVersion()},
			Identities:        []extensionprovenance.Identity{},
			Evidence:          []extensionprovenance.Evidence{},
		})
	}
	return inherited, nil
}
