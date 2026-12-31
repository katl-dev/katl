package configapply

import (
	"os"
	"path/filepath"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/targetfacts"
)

func (request TrustedBundleRequest) sourceGeneration() (systemextensionbundle.SourceGeneration, error) {
	return systemextensionbundle.ReadSourceGeneration(request.Root, request.NodeName, request.CurrentRecord.GenerationID, request.CurrentManifest.Node.SystemExtensions)
}

// candidateExtensionRecords returns the records of the generation that applying
// node creates, from materials that ValidateSystemExtensionMaterials accepted.
// Plan and apply both compute them, and the generation writer stores them as they
// are.
func (request TrustedBundleRequest) candidateExtensionRecords(node manifest.NodeConfig, materials []SystemExtensionPayload) (*generation.ExtensionRecords, error) {
	source, err := request.sourceGeneration()
	if err != nil {
		return nil, err
	}
	entries, err := systemextensionbundle.CandidateRecords(node.SystemExtensions, source, RecordContent(materials), request.candidateRuntime())
	if err != nil {
		return nil, err
	}
	admissions, err := systemextensionbundle.CandidateAdmissions(node, source, request.SystemExtensionAdmissions)
	if err != nil {
		return nil, err
	}
	return &generation.ExtensionRecords{Extensions: entries, Admissions: admissions}, nil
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
func (request TrustedBundleRequest) admitExtensions(node manifest.NodeConfig, materials []SystemExtensionPayload) (*generation.ExtensionRecords, error) {
	if err := ValidateSystemExtensionMaterials(request.CurrentRecord.Root, request.CurrentRecord.ExtensionRelease, node.SystemExtensions, materials); err != nil {
		return nil, err
	}
	records, err := request.candidateExtensionRecords(node, materials)
	if err != nil {
		return nil, err
	}
	if err := systemextensionbundle.Decide(request.candidateRuntime(), node.SystemExtensions, records.Extensions); err != nil {
		return nil, err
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
