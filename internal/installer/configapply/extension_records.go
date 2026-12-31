package configapply

import (
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
)

func (request TrustedBundleRequest) sourceGeneration() (systemextensionbundle.SourceGeneration, error) {
	return systemextensionbundle.ReadSourceGeneration(request.Root, request.NodeName, request.CurrentRecord.GenerationID, request.CurrentManifest.Node.SystemExtensions)
}

// candidateExtensionRecords returns the records of the generation that applying
// node creates. Plan and apply both compute them before validation, and the
// generation writer stores them as they are.
func (request TrustedBundleRequest) candidateExtensionRecords(node manifest.NodeConfig, materials []SystemExtensionPayload) (*generation.ExtensionRecords, error) {
	source, err := request.sourceGeneration()
	if err != nil {
		return nil, err
	}
	// Keyed by the digest of the bytes, so that records come only from bytes
	// that are what the selection names.
	payloads := make(map[string][]byte, len(materials))
	for _, material := range materials {
		payloads[digestPayload(material.Data)] = material.Data
	}
	entries, err := systemextensionbundle.CandidateRecords(node.SystemExtensions, source, payloads)
	if err != nil {
		return nil, err
	}
	admissions, err := systemextensionbundle.CandidateAdmissions(node, source, request.SystemExtensionAdmissions)
	if err != nil {
		return nil, err
	}
	return &generation.ExtensionRecords{Extensions: entries, Admissions: admissions}, nil
}
