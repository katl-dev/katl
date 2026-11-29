package payloadbundle

import (
	"bytes"
	"context"
	"fmt"
	"time"

	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/oci"
)

// LayoutTag is the tag under which Export records a bundle in an OCI layout. A
// referrer of that bundle in the same layout carries no tag.
const LayoutTag = "bundle"

// ExportReferrer adds to the OCI layout at directory a manifest of
// artifactType that holds blob and names subject, the digest of a manifest
// already in the layout, as its subject. It returns the new manifest's digest.
// The manifest records created instead of the current time, so equal arguments
// give an equal digest.
func ExportReferrer(ctx context.Context, directory, subject, artifactType string, blob Blob, created time.Time) (string, error) {
	store, err := oci.NewWithContext(ctx, directory)
	if err != nil {
		return "", err
	}
	target, err := store.Resolve(ctx, subject)
	if err != nil {
		return "", fmt.Errorf("resolve referrer subject %s: %w", subject, err)
	}

	layer := ocispec.Descriptor{
		MediaType:   blob.Descriptor.MediaType,
		Digest:      digest.Digest(blob.Descriptor.Digest),
		Size:        blob.Descriptor.SizeBytes,
		Annotations: cloneAnnotations(blob.Descriptor.Annotations),
	}
	if err := store.Push(ctx, layer, bytes.NewReader(blob.Data)); err != nil {
		return "", fmt.Errorf("write referrer payload %q: %w", blob.Descriptor.FileName, err)
	}
	manifest, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, artifactType, oras.PackManifestOptions{
		Subject:             &ocispec.Descriptor{MediaType: target.MediaType, Digest: target.Digest, Size: target.Size},
		Layers:              []ocispec.Descriptor{layer},
		ManifestAnnotations: map[string]string{ocispec.AnnotationCreated: created.UTC().Format(time.RFC3339)},
	})
	if err != nil {
		return "", fmt.Errorf("pack referrer of %s: %w", subject, err)
	}
	return manifest.Digest.String(), nil
}
