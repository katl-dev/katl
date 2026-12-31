package payloadbundle

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/errdef"
)

// Supplied is one bundle's OCI content carried by the caller instead of a
// registry or layout. Blobs holds the config and every layer, keyed by digest.
// Fetch verifies all of it against the reference's digest pin.
type Supplied struct {
	Manifest []byte
	Blobs    map[string][]byte
}

type suppliedLayout Supplied

func fetchSupplied(ctx context.Context, supplied Supplied, ref reference.Named, artifactType, configMediaType string) (Fetched, error) {
	pin := ManifestDigest(ref)
	if pin == "" {
		return Fetched{}, fmt.Errorf("supplied OCI artifacts require a manifest digest pin")
	}
	for key := range supplied.Blobs {
		if !validDigest(key) {
			return Fetched{}, fmt.Errorf("supplied OCI blob %q is not keyed by a SHA-256 digest", key)
		}
	}
	fetched, err := FetchTarget(ctx, suppliedLayout(supplied), pin, ref, artifactType, configMediaType)
	if err != nil {
		return Fetched{}, err
	}
	for key := range supplied.Blobs {
		if _, ok := fetched.Layers[key]; !ok && key != fetched.Manifest.Config.Digest.String() {
			return Fetched{}, fmt.Errorf("supplied OCI blob %s is not named by manifest %s", key, pin)
		}
	}
	return fetched, nil
}

// Resolve describes the supplied bytes, not the pin, so that FetchTarget refuses
// an altered or oversized manifest before decoding it.
func (layout suppliedLayout) Resolve(context.Context, string) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(layout.Manifest),
		Size:      int64(len(layout.Manifest)),
	}, nil
}

func (layout suppliedLayout) Fetch(_ context.Context, descriptor ocispec.Descriptor) (io.ReadCloser, error) {
	data, ok := layout.Blobs[descriptor.Digest.String()]
	if descriptor.Digest == digest.FromBytes(layout.Manifest) {
		data, ok = layout.Manifest, true
	}
	if !ok {
		return nil, fmt.Errorf("supplied OCI content %s: %w", descriptor.Digest, errdef.ErrNotFound)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}
