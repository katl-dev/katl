package systemextensionbundle

import (
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

// SelectionBinding names the record a selection's generation stores for it.
func SelectionBinding(selection manifest.SystemExtension) generation.ExtensionBinding {
	payloads := make([]generation.ExtensionPayload, 0, len(selection.Payloads))
	for _, payload := range selection.Payloads {
		// Records hold payload digests as bare hex, while the manifest keeps the
		// algorithm prefix.
		payloads = append(payloads, generation.ExtensionPayload{
			FileName: payload.Name,
			Role:     payload.Role,
			SHA256:   strings.TrimPrefix(payload.Digest, "sha256:"),
		})
	}
	return generation.ExtensionBinding{
		OCIManifestDigest:    selection.OCIManifestDigest,
		BundleManifestDigest: selection.BundleManifestDigest,
		Payloads:             payloads,
	}
}
