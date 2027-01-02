package configapply

import (
	"fmt"
	"path"
	"strings"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/confext"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// SystemExtensionPaths is a candidate selection as its path conflicts are
// evaluated.
type SystemExtensionPaths struct {
	// TargetFacts reads the facts of the runtime that the candidate boots.
	TargetFacts func() (targetfacts.Facts, error)
	Node        manifest.NodeConfig
	// Records holds the record of each selection of Node that is not absent.
	Records []generation.ExtensionEntry
	// Layers holds the Katl sysexts of the candidate, including the composed
	// module indexes once they exist.
	Layers []generation.LayerEntry
	// UnsafeEtc holds the arbitrary-etc files. The operator's other files are
	// read from Node.
	UnsafeEtc []confext.NativeEtcFile
}

// SystemExtensionReport is what an operator is told about a selection that the
// path check admits.
type SystemExtensionReport struct {
	Warnings []string
	// ContainerdRuntimes holds the effective configuration of the runtime
	// handlers that the selected extensions define.
	ContainerdRuntimes []RuntimeField
}

// CheckSystemExtensionPaths refuses a selection whose images collide with each
// other, the base, a Katl layer or the operator's files, and reports on a
// selection that it admits.
func CheckSystemExtensionPaths(candidate SystemExtensionPaths) (SystemExtensionReport, error) {
	records := generation.ExtensionRecords{Extensions: candidate.Records}
	var owners []systemextensionbundle.PathOwner
	contracts := map[string]*kernelmodule.Contract{}
	for _, selection := range candidate.Node.SystemExtensions {
		if selection.State == manifest.SystemExtensionAbsent {
			continue
		}
		entry, found := records.Lookup(systemextensionbundle.SelectionBinding(selection))
		if !found {
			return SystemExtensionReport{}, fmt.Errorf("check extension paths: system extension %q has no record", selection.Repository())
		}
		kind := systemextensionbundle.LegacyBundleOwner
		if entry.Record.ArtifactKind == extensionfacts.ABIArtifactKind {
			kind = systemextensionbundle.BundleOwner
		}
		for _, image := range entry.Record.Images {
			owners = append(owners, systemextensionbundle.PathOwner{
				Label: fmt.Sprintf("system extension %q", selection.Repository()),
				Kind:  kind, Class: image.Class, Image: image.FileName,
				Paths: image.Paths, Uninventoried: image.Uninventoried,
				Replaces: entry.Record.ReplacedUnits(),
			})
			if image.Class == extensionrecord.Sysext {
				contracts[image.FileName] = selection.Kernel
			}
		}
	}
	if len(owners) == 0 {
		return SystemExtensionReport{}, nil
	}

	var indexes pathinventory.Inventory
	for _, layer := range candidate.Layers {
		if layer.Image.FileName == kernelmodule.IndexExtensionName+".raw" {
			indexes = layer.Image.Paths
		}
		owners = append(owners, systemextensionbundle.PathOwner{
			Label: fmt.Sprintf("Katl layer %q", strings.TrimSuffix(layer.Image.FileName, ".raw")),
			Kind:  systemextensionbundle.KatlLayerOwner, Class: layer.Image.Class, Image: layer.Image.FileName,
			Paths: layer.Image.Paths, Uninventoried: layer.Image.Uninventoried,
		})
	}

	files := pathinventory.Inventory{}
	add := func(name string) {
		files[strings.TrimPrefix(path.Clean(name), "/")] = pathinventory.Entry{Type: pathinventory.File}
	}
	for _, file := range candidate.Node.OperatorFiles() {
		add(file.Path)
	}
	for _, file := range candidate.UnsafeEtc {
		add(file.Path)
	}
	owners = append(owners, systemextensionbundle.PathOwner{
		Label: "node configuration", Kind: systemextensionbundle.NodeConfigurationOwner,
		Class: extensionrecord.Confext, Paths: files,
	})

	// A runtime without readable facts has no base inventory and states no
	// legacy rule. Decide refuses every selection that needs them.
	var facts targetfacts.Facts
	if measured, err := candidate.TargetFacts(); err == nil {
		facts = measured
	}
	result, err := systemextensionbundle.CheckPaths(facts.BasePaths, owners,
		kernelmodule.AuthorizedPaths(contracts, indexes, facts.BasePaths), facts.Policy.RefusesLegacyConflicts())
	if err != nil {
		return SystemExtensionReport{}, err
	}
	var warnings []string
	for _, conflict := range result.Warnings {
		warnings = append(warnings, conflict.Error())
	}
	for _, unchecked := range result.Unchecked {
		warnings = append(warnings, unchecked.Error())
	}
	for _, replaced := range result.Replaced {
		warnings = append(warnings, fmt.Sprintf("node configuration replaces %q of %s image %q", "/"+replaced.Path, replaced.Owner, replaced.Image))
	}
	runtimes, runtimeWarnings, err := containerdRuntimeReport(candidate, facts, result.Replaced)
	if err != nil {
		return SystemExtensionReport{}, err
	}
	return SystemExtensionReport{Warnings: append(warnings, runtimeWarnings...), ContainerdRuntimes: runtimes}, nil
}

// checkExtensionPaths evaluates the applied generation of desired: the Katl
// sysexts that it keeps from the current one and the module indexes prepared for
// it, if any.
func (request TrustedBundleRequest) checkExtensionPaths(desired manifest.Manifest, records []generation.ExtensionEntry, unsafeEtc []confext.NativeEtcFile, indexes PreparedModuleIndexes) (SystemExtensionReport, error) {
	if len(records) == 0 {
		return SystemExtensionReport{}, nil
	}
	// An upgrade, which names the target's facts, replaces Katl's layers. Its
	// preparation checks the selection against the target's.
	var refs []generation.ExtensionRef
	if request.TargetFacts == nil {
		var err error
		if refs, err = endpointAdvertiserSysexts(request, desired); err != nil {
			return SystemExtensionReport{}, err
		}
	}
	// Reuse only saves a measurement, so records that cannot be read leave the
	// layers to be measured again.
	previous, err := generation.ReadExtensionRecords(request.Root, request.CurrentRecord.GenerationID)
	if err != nil {
		previous = nil
	}
	layers, err := generation.RecordLayers(request.Root, refs, previous, nil, nil)
	if err != nil {
		return SystemExtensionReport{}, fmt.Errorf("check extension paths: %w", err)
	}
	for digest, image := range indexes.Generated() {
		layers = append(layers, generation.LayerEntry{SHA256: digest, Image: image})
	}
	return CheckSystemExtensionPaths(SystemExtensionPaths{
		TargetFacts: request.candidateRuntime().TargetFacts,
		Node:        desired.Node,
		Records:     records,
		Layers:      layers,
		UnsafeEtc:   unsafeEtc,
	})
}
