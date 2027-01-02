package configapply

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/targetfacts"
)

func (request TrustedBundleRequest) sourceGeneration() (systemextensionbundle.SourceGeneration, error) {
	return systemextensionbundle.ReadSourceGeneration(request.Root, request.NodeName, request.Rerun, request.CurrentRecord.GenerationID, request.CurrentManifest.Node.SystemExtensions)
}

// candidateExtensionRecords returns the records of the generation that applying
// node creates, from materials that hold the bytes of their digests. Every
// writer computes them here, and the generation writer stores them as they are.
func (request TrustedBundleRequest) candidateExtensionRecords(node manifest.NodeConfig, materials []SystemExtensionPayload) (generation.ExtensionRecords, error) {
	source, err := request.sourceGeneration()
	if err != nil {
		return generation.ExtensionRecords{}, err
	}
	runtime := request.candidateRuntime()
	entries, err := systemextensionbundle.CandidateRecords(node.SystemExtensions, source, RecordContent(materials), runtime)
	if err != nil {
		return generation.ExtensionRecords{}, err
	}
	admissions, err := systemextensionbundle.CandidateAdmissions(node, source, request.SystemExtensionAdmissions)
	if err != nil {
		return generation.ExtensionRecords{}, err
	}
	// Inherited records are added after the request's admissions are validated
	// and never come from a request.
	inherited, err := systemextensionbundle.InheritedAdmissions(node, source, entries, admissions, runtime)
	if err != nil {
		return generation.ExtensionRecords{}, err
	}
	return generation.ExtensionRecords{Extensions: entries, Admissions: append(admissions, inherited...)}, nil
}

// CarriedExtensions describes a generation that a writer other than
// configuration apply derives from Source.
type CarriedExtensions struct {
	Root   string
	Source generation.GenerationSpec
	// Target is the derived generation. Its root selection is the runtime that
	// has to admit the extensions.
	Target generation.GenerationSpec
	// TargetFacts reads the facts of that runtime. It is nil for the running
	// runtime.
	TargetFacts func() (targetfacts.Facts, error)
	// SourceManifest is the configuration that Source was created from.
	SourceManifest manifest.Manifest
	// Node is the configuration of the derived generation.
	Node manifest.NodeConfig
	// Materials holds the payloads that Source does not retain.
	Materials []SystemExtensionPayload
	// Admissions are the ones the operation was asked to record.
	Admissions []extensionprovenance.Record
	// Rerun is the command that a refusal tells the operator to run again.
	Rerun string
}

// CarriedExtensionRecords returns the records of a derived generation by the
// rules that apply uses: a kept selection keeps its stored record and
// admission, and retained payload bytes complete a source without records. It
// refuses a selection that the derived generation's runtime does not admit.
func CarriedExtensionRecords(carried CarriedExtensions) (generation.ExtensionRecords, error) {
	request := TrustedBundleRequest{
		Root:                      carried.Root,
		NodeName:                  carried.SourceManifest.Node.Identity.Hostname,
		CurrentRecord:             generation.RecordFromSplit(carried.Source, generation.GenerationStatus{}),
		CurrentManifest:           carried.SourceManifest,
		SystemExtensionAdmissions: carried.Admissions,
		Rerun:                     carried.Rerun,
	}
	materials, err := completeExtensionMaterials(request, carried.Node.SystemExtensions, carried.Materials)
	if err != nil {
		return generation.ExtensionRecords{}, err
	}
	// Retained payloads are read from the source's refs, then judged against the
	// target.
	request.CurrentRecord.Root = carried.Target.Root
	request.TargetFacts = carried.TargetFacts
	return request.decidedExtensionRecords(carried.Node, materials)
}

// ResolvedMaterials returns the payloads of a resolved bundle as writers take
// them. A payload carries its bundle manifest when recording it needs one.
func ResolvedMaterials(resolved systemextensionbundle.Resolved) []SystemExtensionPayload {
	materials := make([]SystemExtensionPayload, 0, len(resolved.Payloads))
	for _, content := range resolved.Payloads {
		materials = append(materials, SystemExtensionPayload{
			Ref: manifest.SystemExtensionPayloadRef{
				Name:      content.Descriptor.FileName,
				Role:      content.Descriptor.Role,
				MediaType: content.Descriptor.MediaType,
				Digest:    content.Descriptor.Digest,
				SizeBytes: content.Descriptor.SizeBytes,
			},
			Data:           content.Data,
			BundleManifest: systemextensionbundle.CarriedManifest(resolved.BundleManifest),
		})
	}
	return materials
}

// legacyExtensionWarnings returns the legacy bundle warnings of the generation
// that applying node creates, under the policy of the runtime that boots it.
func (request TrustedBundleRequest) legacyExtensionWarnings(node manifest.NodeConfig, records []generation.ExtensionEntry) []string {
	if len(node.SystemExtensions) == 0 {
		return nil
	}
	// A runtime without readable facts states no rule.
	facts, err := request.candidateRuntime().TargetFacts()
	if err != nil {
		return nil
	}
	return systemextensionbundle.LegacyWarnings(facts.Policy, node.SystemExtensions, records)
}

// unchangedLegacyWarnings is legacyExtensionWarnings for a plan that changes
// nothing, which has no candidate records and reads the source's. The warning
// never fails such a plan: records that cannot be read leave every kind unknown.
func (request TrustedBundleRequest) unchangedLegacyWarnings(node manifest.NodeConfig) []string {
	source, err := request.sourceGeneration()
	if err != nil {
		return nil
	}
	var records []generation.ExtensionEntry
	if source.Records != nil {
		records = source.Records.Extensions
	}
	return request.legacyExtensionWarnings(node, records)
}

// RecordContent is what CandidateRecords reads of materials. It is keyed by the
// digest of the bytes, so that records come only from bytes that are what the
// selection names.
func RecordContent(materials []SystemExtensionPayload) map[string][]byte {
	content := make(map[string][]byte, len(materials))
	for _, material := range materials {
		content[digestPayload(material.Data)] = material.Data
		if material.BundleManifest != "" {
			content[digestPayload([]byte(material.BundleManifest))] = []byte(material.BundleManifest)
		}
	}
	return content
}

// admitExtensions returns the records of the generation that applying node
// creates, and refuses a selection that its runtime does not admit. Plan, apply
// and preparation call it before anything is staged.
func (request TrustedBundleRequest) admitExtensions(node manifest.NodeConfig, materials []SystemExtensionPayload) (generation.ExtensionRecords, error) {
	if err := ValidateSystemExtensionMaterials(request.CurrentRecord.Root, request.CurrentRecord.ExtensionRelease, node.SystemExtensions, materials); err != nil {
		return generation.ExtensionRecords{}, err
	}
	records, err := request.decidedExtensionRecords(node, materials)
	if err != nil {
		return generation.ExtensionRecords{}, err
	}
	// Enforced on the records the candidate holds, so that a selection the node
	// already admitted needs no record in the request.
	if err := systemextensionbundle.RequireAdmissions(node, records.Admissions, request.CurrentRecord.ExtensionRelease); err != nil {
		name := node.Identity.Hostname
		return generation.ExtensionRecords{}, fmt.Errorf("node %s: %w; no node was changed. Select a bundle whose attestation verifies, remove it from spec.nodes[].systemExtensions, or set systemExtensionPolicy.provenance to report, then run katlctl cluster apply --config CLUSTER.yaml --node %s", name, err, name)
	}
	return records, nil
}

func (request TrustedBundleRequest) decidedExtensionRecords(node manifest.NodeConfig, materials []SystemExtensionPayload) (generation.ExtensionRecords, error) {
	records, err := request.candidateExtensionRecords(node, materials)
	if err != nil {
		return generation.ExtensionRecords{}, err
	}
	if err := systemextensionbundle.Decide(request.candidateRuntime(), node, records.Extensions); err != nil {
		return generation.ExtensionRecords{}, err
	}
	return records, nil
}

// candidateRuntime is the runtime that the applied generation boots: the running
// one, unless an upgrade carries the configuration to another.
func (request TrustedBundleRequest) candidateRuntime() systemextensionbundle.Runtime {
	runtime := systemextensionbundle.Runtime{Root: request.CurrentRecord.Root, TargetFacts: request.TargetFacts}
	if runtime.TargetFacts == nil {
		runtime.TargetFacts = func() (targetfacts.Facts, error) {
			data, err := os.ReadFile(filepath.Join(request.Root, targetfacts.RecordPath))
			if err != nil {
				return targetfacts.Facts{}, err
			}
			return targetfacts.Decode(data)
		}
	}
	return runtime
}
