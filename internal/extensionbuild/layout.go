package extensionbuild

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content/oci"
)

// Contents is what a layout that Build writes holds: one bundle and the SBOM
// attached to it as a referrer.
type Contents struct {
	// ManifestDigest is the OCI manifest digest of the bundle.
	ManifestDigest string
	// Fingerprint and SDK are the record of the bundle manifest: what the
	// extension was built from and the SDK image that built it. A layout of an
	// older builder carries neither.
	Fingerprint string
	SDK         string
	// SBOMManifestDigest is the manifest of the referrer that holds the SPDX
	// document, SBOMDigest the digest of the document and SBOM the path of that
	// blob in the layout.
	SBOMManifestDigest string
	SBOMDigest         string
	SBOM               string
}

// ReadLayout reads the layout at directory. It refuses a layout that holds
// anything but one bundle and one SBOM naming that bundle as its subject. The
// error wraps fs.ErrNotExist when directory holds no layout.
func ReadLayout(ctx context.Context, directory string) (Contents, error) {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return Contents{}, err
	}
	defer root.Close()
	data, err := root.ReadFile(ocispec.ImageIndexFile)
	if err != nil {
		return Contents{}, err
	}
	var index ocispec.Index
	if err := json.Unmarshal(data, &index); err != nil {
		return Contents{}, fmt.Errorf("read %s: %w", ocispec.ImageIndexFile, err)
	}
	source, err := oci.NewFromFS(ctx, root.FS())
	if err != nil {
		return Contents{}, err
	}

	var bundles []ocispec.Descriptor
	var sboms []ocispec.Manifest
	var record map[string]string
	var sbomManifest string
	for _, descriptor := range index.Manifests {
		if descriptor.MediaType != ocispec.MediaTypeImageManifest || descriptor.Size > payloadbundle.MaxManifestBytes {
			return Contents{}, fmt.Errorf("the layout lists %s, which is not a manifest the builder writes", descriptor.Digest)
		}
		data, err := payloadbundle.ReadMetadata(ctx, source, descriptor)
		if err != nil {
			return Contents{}, fmt.Errorf("read manifest %s: %w", descriptor.Digest, err)
		}
		var manifest ocispec.Manifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			return Contents{}, fmt.Errorf("read manifest %s: %w", descriptor.Digest, err)
		}
		switch {
		case manifest.ArtifactType == systemextensionbundle.ArtifactType && descriptor.Annotations[ocispec.AnnotationRefName] == payloadbundle.LayoutTag:
			bundles = append(bundles, descriptor)
			record = manifest.Annotations
		case manifest.ArtifactType == systemextensionbundle.SBOMMediaType:
			sboms = append(sboms, manifest)
			sbomManifest = descriptor.Digest.String()
		default:
			return Contents{}, fmt.Errorf("the layout lists %s, which is not a manifest the builder writes", descriptor.Digest)
		}
	}
	if len(bundles) != 1 || len(sboms) != 1 {
		return Contents{}, fmt.Errorf("the layout must hold one bundle and one SBOM, and holds %d and %d", len(bundles), len(sboms))
	}

	bundle, sbom := bundles[0].Digest, sboms[0]
	if sbom.Subject == nil || sbom.Subject.Digest != bundle {
		return Contents{}, fmt.Errorf("the SBOM in the layout does not name the bundle %s as its subject", bundle)
	}
	if len(sbom.Layers) != 1 || sbom.Layers[0].MediaType != systemextensionbundle.SBOMMediaType || sbom.Layers[0].Digest.Validate() != nil {
		return Contents{}, fmt.Errorf("the SBOM manifest in the layout must hold one %s document", systemextensionbundle.SBOMMediaType)
	}
	document := sbom.Layers[0].Digest
	return Contents{
		ManifestDigest:     bundle.String(),
		Fingerprint:        record[FingerprintAnnotation],
		SDK:                record[SDKAnnotation],
		SBOMManifestDigest: sbomManifest,
		SBOMDigest:         document.String(),
		SBOM:               filepath.Join(directory, ocispec.ImageBlobsDir, document.Algorithm().String(), document.Encoded()),
	}, nil
}
