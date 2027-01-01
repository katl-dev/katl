package payloadbundle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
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

// PushReferrer publishes the referrer that ExportReferrer added to the layout
// at directory, to the repository that already holds its subject. Repeating it
// leaves one referrer.
func PushReferrer(ctx context.Context, directory, referrer, repository string, client *http.Client, useDockerCredentials bool) error {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()
	source, err := oci.NewFromFS(ctx, root.FS())
	if err != nil {
		return err
	}
	descriptor, err := source.Resolve(ctx, referrer)
	if err != nil {
		return fmt.Errorf("resolve referrer %s: %w", referrer, err)
	}
	data, err := ReadMetadata(ctx, source, descriptor)
	if err != nil {
		return fmt.Errorf("read referrer %s: %w", referrer, err)
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("read referrer %s: %w", referrer, err)
	}

	if client == nil {
		client = &http.Client{Timeout: MetadataReadTimeout}
	}
	destination, err := NewRepository(repository, client, useDockerCredentials)
	if err != nil {
		return err
	}
	// A registry without the referrers API gets an index under a tag, and some
	// refuse to delete the one it replaces.
	destination.SkipReferrersGC = true

	for _, blob := range append([]ocispec.Descriptor{manifest.Config}, manifest.Layers...) {
		exists, err := destination.Exists(ctx, blob)
		if err != nil {
			return fmt.Errorf("publish referrer %s to %s: %w", referrer, repository, err)
		}
		if exists {
			continue
		}
		content, err := ReadContent(ctx, source, blob)
		if err != nil {
			return fmt.Errorf("read blob %s of referrer %s: %w", blob.Digest, referrer, err)
		}
		if err := destination.Push(ctx, blob, bytes.NewReader(content)); err != nil {
			return fmt.Errorf("publish referrer %s to %s: %w", referrer, repository, err)
		}
	}
	// Pushed even when present: the push is what lists it with its subject.
	if err := destination.Push(ctx, descriptor, bytes.NewReader(data)); err != nil {
		return fmt.Errorf("publish referrer %s to %s: %w", referrer, repository, err)
	}
	return nil
}
