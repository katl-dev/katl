// Package payloadbundle implements the OCI distribution mechanics shared by
// Kubernetes payload bundles and user-owned system extension bundles.
package payloadbundle

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/katl-dev/katl/internal/retry"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/oci"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/errcode"
)

const (
	// Published Kubernetes, NVIDIA and DRBD9 bundles have at most four
	// layers, metadata objects below 3 KiB and payloads up to 612 MiB.
	// MaxManifestBytes caps a manifest read from a registry. Check a
	// descriptor against it before fetching.
	MaxManifestBytes = 64 << 10
	maxConfigBytes   = 256 << 10
	maxLayers        = 16
	// MaxBundleBytes bounds the total declared size of one fetched bundle.
	MaxBundleBytes = 1 << 30

	// MetadataReadTimeout bounds retries for resolving and reading OCI metadata.
	MetadataReadTimeout = 10 * time.Minute
)

// ParseReference validates an explicitly qualified OCI bundle reference.
func ParseReference(value string) (reference.Named, error) {
	value = strings.TrimSpace(value)
	named, err := reference.ParseNamed(value)
	if err != nil {
		return nil, fmt.Errorf("invalid OCI reference: %w", err)
	}
	if reference.IsNameOnly(named) {
		return nil, fmt.Errorf("OCI reference requires a tag or manifest digest")
	}
	if pinned, ok := named.(reference.Digested); ok && pinned.Digest().Algorithm() != digest.SHA256 {
		return nil, fmt.Errorf("OCI reference requires a sha256 manifest digest")
	}
	return named, nil
}

func Tag(ref reference.Reference) string {
	if tagged, ok := ref.(reference.Tagged); ok {
		return tagged.Tag()
	}
	return ""
}

func ManifestDigest(ref reference.Reference) string {
	if pinned, ok := ref.(reference.Digested); ok {
		return pinned.Digest().String()
	}
	return ""
}

func Source(ref reference.Named) string {
	return "https://" + reference.Domain(ref) + "/v2/" + reference.Path(ref)
}

type FetchRequest struct {
	LayoutDir            string
	LayoutURL            string
	Supplied             *Supplied
	Reference            string
	ArtifactType         string
	ConfigMediaType      string
	Client               *http.Client
	UseDockerCredentials bool
}

type Target interface {
	Resolve(context.Context, string) (ocispec.Descriptor, error)
	Fetch(context.Context, ocispec.Descriptor) (io.ReadCloser, error)
}

type Fetched struct {
	Reference      reference.Reference
	ManifestDigest string
	Manifest       ocispec.Manifest
	// ManifestBytes are the bytes ManifestDigest names. Re-encoding Manifest
	// does not reproduce them.
	ManifestBytes []byte
	Config        []byte
	Layers        map[string][]byte
}

// Descriptor is the common Katl custom-manifest descriptor used by every
// payload bundle. Artifact-specific manifests add policy around roles, but do
// not redefine transport or integrity verification.
type Descriptor struct {
	Role        string            `json:"role"`
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	SizeBytes   int64             `json:"sizeBytes"`
	FileName    string            `json:"fileName"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type Blob struct {
	Descriptor Descriptor
	Data       []byte
}

type PublishRequest struct {
	Reference            string
	ArtifactType         string
	ConfigMediaType      string
	Config               []byte
	Blobs                []Blob
	Annotations          map[string]string
	Client               *http.Client
	UseDockerCredentials bool
}

type PackRequest struct {
	ArtifactType    string
	ConfigMediaType string
	Config          []byte
	Blobs           []Blob
	Annotations     map[string]string
}

type Packed struct {
	ManifestDigest string
	Manifest       []byte
}

type Published struct {
	Reference      reference.Reference
	ManifestDigest string
	Existing       bool
}

// ManifestDigestTag returns a stable registry tag for an OCI manifest digest.
// The "sha256-<hex>" shape is reserved by the OCI referrers fallback protocol,
// so Katl uses a distinct namespace for direct immutable manifest references.
func ManifestDigestTag(manifestDigest string) (string, error) {
	if !validDigest(manifestDigest) {
		return "", fmt.Errorf("OCI manifest digest is invalid")
	}
	return "manifest-sha256-" + strings.TrimPrefix(manifestDigest, "sha256:"), nil
}

// Pack builds and verifies the common OCI envelope without contacting a
// registry. Producers use this in presubmit checks so the bytes validated in
// CI are packed by the same implementation that publishes them.
func Pack(ctx context.Context, request PackRequest) (Packed, error) {
	store, manifestDescriptor, cleanup, err := pack(ctx, request, nil)
	if err != nil {
		return Packed{}, err
	}
	defer cleanup()
	manifest, err := ReadMetadata(ctx, store, manifestDescriptor)
	if err != nil {
		return Packed{}, fmt.Errorf("read packed OCI manifest: %w", err)
	}
	return Packed{
		ManifestDigest: manifestDescriptor.Digest.String(),
		Manifest:       manifest,
	}, nil
}

// Export writes a complete OCI image layout for qualification, local handoff,
// and later publication. The bundle's identity is independent of its transport.
func Export(ctx context.Context, directory string, request PackRequest) (Packed, error) {
	if strings.TrimSpace(directory) == "" {
		return Packed{}, fmt.Errorf("destination OCI layout is required")
	}
	store, descriptor, cleanup, err := pack(ctx, request, nil)
	if err != nil {
		return Packed{}, err
	}
	defer cleanup()
	destination, err := oci.NewWithContext(ctx, directory)
	if err != nil {
		return Packed{}, err
	}
	if _, err := oras.Copy(ctx, store, LayoutTag, destination, LayoutTag, oras.DefaultCopyOptions); err != nil {
		return Packed{}, fmt.Errorf("export OCI bundle: %w", err)
	}
	data, err := ReadMetadata(ctx, destination, descriptor)
	if err != nil {
		return Packed{}, err
	}
	return Packed{
		ManifestDigest: descriptor.Digest.String(),
		Manifest:       data,
	}, nil
}

// CopyLayout carries only the requested, verified artifact closure into another
// layout. Local artifacts always require a digest pin and never fall back to a
// registry if a blob is missing or corrupt.
func CopyLayout(ctx context.Context, directory string, request FetchRequest) error {
	if request.LayoutDir == "" || strings.TrimSpace(directory) == "" {
		return fmt.Errorf("source and destination OCI layouts are required")
	}
	if _, err := Fetch(ctx, request); err != nil {
		return err
	}
	root, err := os.OpenRoot(request.LayoutDir)
	if err != nil {
		return err
	}
	defer root.Close()
	source, err := oci.NewFromFS(ctx, root.FS())
	if err != nil {
		return err
	}
	destination, err := oci.NewWithContext(ctx, directory)
	if err != nil {
		return err
	}
	ref, err := ParseReference(request.Reference)
	if err != nil {
		return err
	}
	pin := ManifestDigest(ref)
	_, err = oras.Copy(ctx, source, pin, destination, pin, oras.DefaultCopyOptions)
	if err != nil {
		return err
	}
	// Copy skips existing blobs, so verify the resulting layout before accepting
	// it as a complete artifact closure.
	request.LayoutDir = directory
	request.LayoutURL = ""
	_, err = Fetch(ctx, request)
	return err
}

// DescribeFile calculates the descriptor used by every Katl payload bundle.
// Artifact-specific producers choose the role and media type; this common
// layer owns byte identity and safe OCI title annotations.
func DescribeFile(filePath, role, mediaType, fileName string) (Blob, error) {
	if strings.TrimSpace(filePath) == "" {
		return Blob{}, fmt.Errorf("payload path is required")
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return Blob{}, fmt.Errorf("stat payload %s: %w", filePath, err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return Blob{}, fmt.Errorf("payload %s must be a non-empty regular file", filePath)
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return Blob{}, fmt.Errorf("read payload %s: %w", filePath, err)
	}
	if strings.TrimSpace(fileName) == "" {
		fileName = filepath.Base(filePath)
	}
	return DescribeBytes(data, role, mediaType, fileName), nil
}

func DescribeBytes(data []byte, role, mediaType, fileName string) Blob {
	return Blob{
		Descriptor: Descriptor{
			Role:      role,
			MediaType: mediaType,
			Digest:    digest.FromBytes(data).String(),
			SizeBytes: int64(len(data)),
			FileName:  fileName,
			Annotations: map[string]string{
				ocispec.AnnotationTitle: "payload/" + fileName,
				"dev.katl.bundle.role":  role,
			},
		},
		Data: slices.Clone(data),
	}
}

// Publish packs and immutably publishes the common OCI payload-bundle
// envelope. Kubernetes and generic system extensions supply different config
// schemas, while sharing byte identity, manifest layout, authentication and
// immutable-tag behavior here.
func Publish(ctx context.Context, request PublishRequest) (Published, error) {
	ref, err := ParseReference(request.Reference)
	if err != nil {
		return Published{}, err
	}
	if ManifestDigest(ref) != "" {
		return Published{}, fmt.Errorf("publish reference must not include a manifest digest")
	}
	packRequest := PackRequest{
		ArtifactType:    request.ArtifactType,
		ConfigMediaType: request.ConfigMediaType,
		Config:          request.Config,
		Blobs:           request.Blobs,
		Annotations:     request.Annotations,
	}
	store, manifestDescriptor, cleanup, err := pack(ctx, packRequest, ref)
	if err != nil {
		return Published{}, err
	}
	defer cleanup()
	return publishTarget(ctx, store, manifestDescriptor, ref, request.Client, request.UseDockerCredentials)
}

// ErrImmutableTag reports a publication refused because the tag it names
// already resolves to another manifest.
var ErrImmutableTag = errors.New("immutable OCI tag")

// PublishLayout publishes the verified digest-pinned closure without repacking
// it. A digest-derived tag keeps the manifest reachable in registries that
// collect untagged artifacts. An optional tag on the pinned reference becomes
// an immutable alias for the same manifest. It is PushLayout followed by
// TagLayout, for a caller that publishes nothing in between.
func PublishLayout(ctx context.Context, request FetchRequest) (Published, error) {
	layout, err := openPublication(ctx, request)
	if err != nil {
		return Published{}, err
	}
	defer layout.close()

	published, err := layout.publish(ctx, layout.digestTag)
	if err != nil {
		return Published{}, err
	}
	if alias := Tag(layout.ref); alias != "" && alias != layout.digestTag {
		tagged, err := layout.publish(ctx, alias)
		if err != nil {
			return Published{}, err
		}
		tagged.Existing = tagged.Existing && published.Existing
		published = tagged
	}
	return published, nil
}

// PushLayout publishes the verified closure under its digest-derived tag only,
// so that a caller can attach referrers before TagLayout names the bundle.
func PushLayout(ctx context.Context, request FetchRequest) (Published, error) {
	layout, err := openPublication(ctx, request)
	if err != nil {
		return Published{}, err
	}
	defer layout.close()
	return layout.publish(ctx, layout.digestTag)
}

// TagLayout writes the immutable tag of the pinned reference.
func TagLayout(ctx context.Context, request FetchRequest) (Published, error) {
	layout, err := openPublication(ctx, request)
	if err != nil {
		return Published{}, err
	}
	defer layout.close()
	alias := Tag(layout.ref)
	if alias == "" {
		return Published{}, fmt.Errorf("reference %s names no tag", request.Reference)
	}
	return layout.publish(ctx, alias)
}

// publication is a verified local layout and the manifest of it to publish.
type publication struct {
	request    FetchRequest
	ref        reference.Named
	digestTag  string
	source     oras.ReadOnlyTarget
	descriptor ocispec.Descriptor
	close      func() error
}

func openPublication(ctx context.Context, request FetchRequest) (publication, error) {
	if request.LayoutDir == "" || request.LayoutURL != "" {
		return publication{}, fmt.Errorf("publication requires a local OCI layout")
	}
	if _, err := Fetch(ctx, request); err != nil {
		return publication{}, err
	}
	ref, err := ParseReference(request.Reference)
	if err != nil {
		return publication{}, err
	}
	pin := ManifestDigest(ref)
	digestTag, err := ManifestDigestTag(pin)
	if err != nil {
		return publication{}, err
	}
	root, err := os.OpenRoot(request.LayoutDir)
	if err != nil {
		return publication{}, err
	}
	source, err := oci.NewFromFS(ctx, root.FS())
	if err != nil {
		root.Close()
		return publication{}, err
	}
	descriptor, err := source.Resolve(ctx, pin)
	if err != nil {
		root.Close()
		return publication{}, err
	}
	return publication{request: request, ref: ref, digestTag: digestTag, source: source, descriptor: descriptor, close: root.Close}, nil
}

func (p publication) publish(ctx context.Context, tag string) (Published, error) {
	destination, err := reference.WithTag(reference.TrimNamed(p.ref), tag)
	if err != nil {
		return Published{}, err
	}
	return publishTarget(ctx, p.source, p.descriptor, destination, p.request.Client, p.request.UseDockerCredentials)
}

// ImageLayoutDigest returns the manifest digest of the one image in the OCI
// layout at directory, which `podman save --format oci-dir` writes.
func ImageLayoutDigest(directory string) (string, error) {
	data, err := os.ReadFile(filepath.Join(directory, ocispec.ImageIndexFile))
	if err != nil {
		return "", err
	}
	var index ocispec.Index
	if err := json.Unmarshal(data, &index); err != nil {
		return "", fmt.Errorf("read %s of %s: %w", ocispec.ImageIndexFile, directory, err)
	}
	if len(index.Manifests) != 1 || !validDigest(index.Manifests[0].Digest.String()) {
		return "", fmt.Errorf("OCI layout %s must hold exactly one image", directory)
	}
	return index.Manifests[0].Digest.String(), nil
}

// PublishImage publishes the one image of the OCI layout at directory under
// the tag of ref, without interpreting the image. The tag stays immutable: a
// tag that names another manifest is refused.
func PublishImage(ctx context.Context, directory, ref string, client *http.Client, useCredentials bool) (Published, error) {
	named, err := ParseReference(ref)
	if err != nil {
		return Published{}, err
	}
	if Tag(named) == "" || ManifestDigest(named) != "" {
		return Published{}, fmt.Errorf("image reference %s must name a tag and no digest", ref)
	}
	digest, err := ImageLayoutDigest(directory)
	if err != nil {
		return Published{}, err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return Published{}, err
	}
	defer root.Close()
	source, err := oci.NewFromFS(ctx, root.FS())
	if err != nil {
		return Published{}, err
	}
	descriptor, err := source.Resolve(ctx, digest)
	if err != nil {
		return Published{}, err
	}
	return publishTarget(ctx, source, descriptor, named, client, useCredentials)
}

// ResolveTag resolves the tag of ref to its manifest digest, retrying
// transient registry failures. The caller keeps the digest, not the tag.
func ResolveTag(ctx context.Context, ref string, client *http.Client) (string, error) {
	named, err := ParseReference(ref)
	if err != nil {
		return "", err
	}
	if Tag(named) == "" || ManifestDigest(named) != "" {
		return "", fmt.Errorf("image reference %s must name a tag and no digest", ref)
	}
	if client == nil {
		client = &http.Client{Timeout: MetadataReadTimeout}
	}
	repository, err := NewRepository(named.Name(), client, true)
	if err != nil {
		return "", err
	}
	var descriptor ocispec.Descriptor
	err = retryBundleRead(ctx, func(ctx context.Context) error {
		var err error
		descriptor, err = repository.Resolve(ctx, Tag(named))
		return err
	})
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", ref, err)
	}
	return descriptor.Digest.String(), nil
}

func publishTarget(ctx context.Context, source oras.ReadOnlyTarget, descriptor ocispec.Descriptor, ref reference.Named, client *http.Client, useCredentials bool) (Published, error) {
	if client == nil {
		client = &http.Client{Timeout: MetadataReadTimeout}
	}
	repository, err := NewRepository(ref.Name(), client, useCredentials)
	if err != nil {
		return Published{}, err
	}

	existing, err := repository.Resolve(ctx, Tag(ref))
	switch {
	case err == nil:
		if existing.Digest != descriptor.Digest {
			return Published{}, fmt.Errorf("%w %s already resolves to %s, refusing to replace it with %s", ErrImmutableTag, ref.String(), existing.Digest, descriptor.Digest)
		}
		return Published{
			Reference:      ref,
			ManifestDigest: descriptor.Digest.String(),
			Existing:       true,
		}, nil
	case !errors.Is(err, errdef.ErrNotFound):
		return Published{}, fmt.Errorf("resolve existing OCI tag %s: %w", ref.String(), err)
	}

	published, err := oras.Copy(ctx, source, descriptor.Digest.String(), repository, Tag(ref), oras.DefaultCopyOptions)
	if err != nil {
		return Published{}, fmt.Errorf("publish OCI payload bundle %s: %w", ref.String(), err)
	}
	if published.Digest != descriptor.Digest {
		return Published{}, fmt.Errorf("published OCI manifest digest %s does not match local digest %s", published.Digest, descriptor.Digest)
	}
	if err := waitForPublishedTag(ctx, repository, ref, descriptor.Digest); err != nil {
		return Published{}, err
	}
	return Published{
		Reference:      ref,
		ManifestDigest: descriptor.Digest.String(),
	}, nil
}

func waitForPublishedTag(ctx context.Context, repository *remote.Repository, ref reference.Named, expected digest.Digest) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	backoff := retry.NewBackoff(500*time.Millisecond, 8*time.Second)
	lastObservation, err := retry.Await(ctx, &backoff, func(ctx context.Context) (string, bool, error) {
		resolved, err := repository.Resolve(ctx, Tag(ref))
		switch {
		case err != nil && (errors.Is(err, errdef.ErrNotFound) || retryableBundleRead(err)):
			return err.Error(), false, nil
		case err != nil:
			return "", false, err
		case resolved.Digest != expected:
			return "", false, fmt.Errorf("observed digest %s", resolved.Digest)
		default:
			return "", true, nil
		}
	}, nil)

	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		if lastObservation == "" {
			lastObservation = "no registry response"
		}
		return fmt.Errorf("verify published OCI tag %s (expected %s, last observation: %s): %w", ref, expected, lastObservation, err)
	}
	return fmt.Errorf("verify published OCI tag %s (expected %s): %w", ref, expected, err)
}

// NewRepository configures registry authentication consistently for OCI callers.
func NewRepository(name string, client *http.Client, useDockerCredentials bool) (*remote.Repository, error) {
	repository, err := remote.NewRepository(name)
	if err != nil {
		return nil, fmt.Errorf("open OCI repository %s: %w", name, err)
	}
	if client == nil {
		client = http.DefaultClient
	}
	authClient := &auth.Client{Client: retry.Client(client), Cache: auth.NewCache()}
	if useDockerCredentials {
		if store, err := credentials.NewStoreFromDocker(credentials.StoreOptions{}); err == nil {
			authClient.Credential = store.Get
		}
	}
	repository.Client = authClient
	return repository, nil
}

// ErrReferrerLimit reports that a referrer listing stopped because it had more
// entries than the caller allows.
var ErrReferrerLimit = errors.New("referrer limit exceeded")

// ListReferrers returns a complete OCI listing, including the tag-schema
// fallback where the registry does not support the referrers API. It stops
// paging once more than limit referrers have been listed and then returns the
// first limit of them with ErrReferrerLimit.
func ListReferrers(ctx context.Context, repository *remote.Repository, subject digest.Digest, artifactType string, limit int) ([]ocispec.Descriptor, error) {
	ctx, cancel := context.WithTimeout(ctx, MetadataReadTimeout)
	defer cancel()

	var descriptors []ocispec.Descriptor
	err := retryBundleRead(ctx, func(ctx context.Context) error {
		// Restart from the first page after a transient failure.
		descriptors = nil
		return repository.Referrers(ctx, ocispec.Descriptor{Digest: subject}, artifactType, func(page []ocispec.Descriptor) error {
			descriptors = append(descriptors, page...)
			if len(descriptors) > limit {
				descriptors = descriptors[:limit]
				return ErrReferrerLimit
			}
			return nil
		})
	})
	if errors.Is(err, ErrReferrerLimit) {
		return descriptors, ErrReferrerLimit
	}
	if err != nil {
		return nil, err
	}
	return descriptors, nil
}

// UnknownRepository reports whether the registry answered that it has no such
// repository, from its token endpoint or its tag list.
func UnknownRepository(err error) bool {
	var response *errcode.ErrorResponse
	if !errors.As(err, &response) {
		return false
	}
	if response.StatusCode == http.StatusNotFound {
		return true
	}
	return slices.ContainsFunc(response.Errors, func(e errcode.Error) bool { return e.Code == errcode.ErrorCodeNameUnknown })
}

// RetryRead repeats a registry read through transient failures, for a read
// that this package does not make itself. read must start over on each call.
func RetryRead(ctx context.Context, read func(context.Context) error) error {
	return retryBundleRead(ctx, read)
}

func retryableBundleRead(err error) bool {
	if errors.Is(err, errContentDestination) {
		return false
	}
	var response *errcode.ErrorResponse
	if errors.As(err, &response) {
		return response.StatusCode == http.StatusTooManyRequests || retry.TransientStatus(response.StatusCode)
	}
	return retry.TransientAttempt(err)
}

func retryBundleRead(ctx context.Context, read func(context.Context) error) error {
	backoff := retry.NewBackoff(500*time.Millisecond, 2*time.Second)
	return backoff.DoAttempts(ctx, 3, read, retryableBundleRead)
}

func pack(ctx context.Context, request PackRequest, destination reference.Named) (store oras.Target, manifestDescriptor ocispec.Descriptor, cleanup func(), err error) {
	if strings.TrimSpace(request.ArtifactType) == "" || strings.TrimSpace(request.ConfigMediaType) == "" {
		return nil, ocispec.Descriptor{}, nil, fmt.Errorf("OCI artifact and config media types are required")
	}
	if len(request.Config) == 0 || len(request.Blobs) == 0 {
		return nil, ocispec.Descriptor{}, nil, fmt.Errorf("OCI config and at least one payload blob are required")
	}

	storeDir, err := os.MkdirTemp("", "katl-payload-bundle-*")
	if err != nil {
		return nil, ocispec.Descriptor{}, nil, fmt.Errorf("create temporary OCI payload store: %w", err)
	}
	cleanup = func() {
		_ = os.RemoveAll(storeDir)
	}
	defer func() {
		if err != nil {
			cleanup()
			cleanup = nil
		}
	}()
	store, err = oci.New(storeDir)
	if err != nil {
		return nil, ocispec.Descriptor{}, cleanup, fmt.Errorf("open temporary OCI payload store: %w", err)
	}
	configDescriptor, err := oras.PushBytes(ctx, store, request.ConfigMediaType, request.Config)
	if err != nil {
		return nil, ocispec.Descriptor{}, cleanup, fmt.Errorf("stage OCI config: %w", err)
	}
	layers := make([]ocispec.Descriptor, 0, len(request.Blobs))
	for _, blob := range request.Blobs {
		if digest.FromBytes(blob.Data).String() != blob.Descriptor.Digest || int64(len(blob.Data)) != blob.Descriptor.SizeBytes {
			return nil, ocispec.Descriptor{}, cleanup, fmt.Errorf("payload %q bytes do not match its descriptor", blob.Descriptor.FileName)
		}
		layer, err := oras.PushBytes(ctx, store, blob.Descriptor.MediaType, blob.Data)
		if err != nil {
			return nil, ocispec.Descriptor{}, cleanup, fmt.Errorf("stage OCI payload %q: %w", blob.Descriptor.FileName, err)
		}
		layer.Annotations = cloneAnnotations(blob.Descriptor.Annotations)
		layers = append(layers, layer)
	}
	manifestDescriptor, err = oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, request.ArtifactType, oras.PackManifestOptions{
		ConfigDescriptor:    &configDescriptor,
		Layers:              layers,
		ManifestAnnotations: cloneAnnotations(request.Annotations),
	})
	if err != nil {
		return nil, ocispec.Descriptor{}, cleanup, fmt.Errorf("pack OCI payload bundle: %w", err)
	}
	tag := LayoutTag
	var ref reference.Reference = destination
	if destination == nil {
		ref, err = reference.Parse(manifestDescriptor.Digest.String())
		if err != nil {
			return nil, ocispec.Descriptor{}, cleanup, err
		}
	} else {
		tag = Tag(destination)
	}
	if err := store.Tag(ctx, manifestDescriptor, tag); err != nil {
		return nil, ocispec.Descriptor{}, cleanup, fmt.Errorf("tag staged OCI payload bundle: %w", err)
	}
	local, err := FetchTarget(ctx, store, tag, ref, request.ArtifactType, request.ConfigMediaType)
	if err != nil {
		return nil, ocispec.Descriptor{}, cleanup, fmt.Errorf("verify staged OCI payload bundle: %w", err)
	}
	descriptors := make([]Descriptor, 0, len(request.Blobs))
	for _, blob := range request.Blobs {
		descriptors = append(descriptors, blob.Descriptor)
	}
	if err := VerifyDescriptors(local.Manifest, descriptors); err != nil {
		return nil, ocispec.Descriptor{}, cleanup, fmt.Errorf("verify staged OCI payload descriptors: %w", err)
	}
	return store, manifestDescriptor, cleanup, nil
}

func Fetch(ctx context.Context, request FetchRequest) (Fetched, error) {
	ref, err := ParseReference(request.Reference)
	if err != nil {
		return Fetched{}, err
	}
	if strings.TrimSpace(request.ArtifactType) == "" || strings.TrimSpace(request.ConfigMediaType) == "" {
		return Fetched{}, fmt.Errorf("OCI artifact and config media types are required")
	}
	sources := 0
	for _, selected := range []bool{request.LayoutDir != "", request.LayoutURL != "", request.Supplied != nil} {
		if selected {
			sources++
		}
	}
	if sources > 1 {
		return Fetched{}, fmt.Errorf("select one OCI layout source")
	}
	if request.Supplied != nil {
		return fetchSupplied(ctx, *request.Supplied, ref, request.ArtifactType, request.ConfigMediaType)
	}
	if request.LayoutURL != "" {
		pin := ManifestDigest(ref)
		if pin == "" {
			return Fetched{}, fmt.Errorf("HTTP OCI layouts require a manifest digest pin")
		}
		target, err := newHTTPLayout(request.LayoutURL, request.Client)
		if err != nil {
			return Fetched{}, err
		}
		return FetchTarget(ctx, target, pin, ref, request.ArtifactType, request.ConfigMediaType)
	}
	if request.LayoutDir != "" {
		pin := ManifestDigest(ref)
		if pin == "" {
			return Fetched{}, fmt.Errorf("local OCI artifacts require a manifest digest pin")
		}
		root, err := os.OpenRoot(request.LayoutDir)
		if err != nil {
			return Fetched{}, fmt.Errorf("open local OCI layout: %w", err)
		}
		defer root.Close()
		store, err := oci.NewFromFS(ctx, root.FS())
		if err != nil {
			return Fetched{}, fmt.Errorf("read local OCI layout: %w", err)
		}
		return FetchTarget(ctx, store, pin, ref, request.ArtifactType, request.ConfigMediaType)
	}
	repository, err := NewRepository(ref.Name(), request.Client, request.UseDockerCredentials)
	if err != nil {
		return Fetched{}, err
	}
	identifier := Tag(ref)
	if ManifestDigest(ref) != "" {
		identifier = ManifestDigest(ref)
	}
	return FetchTarget(ctx, repository, identifier, ref, request.ArtifactType, request.ConfigMediaType)
}

func cloneAnnotations(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func FetchTarget(ctx context.Context, target Target, identifier string, ref reference.Reference, artifactType, configMediaType string) (Fetched, error) {
	fetched, err := FetchTargetManifest(ctx, target, identifier, ref, artifactType, configMediaType)
	if err != nil {
		return Fetched{}, err
	}
	for _, layer := range fetched.Manifest.Layers {
		data, err := ReadContent(ctx, target, layer)
		if err != nil {
			return Fetched{}, fmt.Errorf("fetch OCI layer %s: %w", layer.Digest, err)
		}
		fetched.Layers[layer.Digest.String()] = data
	}
	return fetched, nil
}

// FetchTargetManifest resolves and verifies the OCI manifest and custom config
// without buffering payload layers. Consumers with large artifacts, including
// Kubernetes, can then stream exact descriptors with CopyContent.
func FetchTargetManifest(ctx context.Context, target Target, identifier string, ref reference.Reference, artifactType, configMediaType string) (Fetched, error) {
	var manifestDescriptor ocispec.Descriptor
	resolveCtx, cancel := context.WithTimeout(ctx, MetadataReadTimeout)
	err := retryBundleRead(resolveCtx, func(ctx context.Context) error {
		var err error
		manifestDescriptor, err = target.Resolve(ctx, identifier)
		return err
	})
	cancel()
	if err != nil {
		return Fetched{}, fmt.Errorf("resolve OCI reference %s: %w", ref.String(), err)
	}
	if ManifestDigest(ref) != "" && manifestDescriptor.Digest.String() != ManifestDigest(ref) {
		return Fetched{}, fmt.Errorf("resolved OCI manifest digest %s does not match reference %s", manifestDescriptor.Digest, ManifestDigest(ref))
	}
	if manifestDescriptor.Size <= 0 {
		return Fetched{}, fmt.Errorf("OCI manifest for %s has invalid size %d", ref, manifestDescriptor.Size)
	}
	if manifestDescriptor.Size > MaxManifestBytes {
		return Fetched{}, bundleLimitError(ref, "manifest size in bytes", manifestDescriptor.Size, MaxManifestBytes)
	}
	manifestBytes, err := ReadMetadata(ctx, target, manifestDescriptor)
	if err != nil {
		return Fetched{}, fmt.Errorf("fetch OCI manifest %s: %w", manifestDescriptor.Digest, err)
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return Fetched{}, fmt.Errorf("decode OCI manifest: %w", err)
	}
	if manifest.SchemaVersion != 2 || manifest.MediaType != ocispec.MediaTypeImageManifest || manifest.ArtifactType != artifactType {
		return Fetched{}, fmt.Errorf("OCI manifest identity does not match artifact type %s", artifactType)
	}
	if manifest.Config.MediaType != configMediaType {
		return Fetched{}, fmt.Errorf("OCI config media type %q does not match %q", manifest.Config.MediaType, configMediaType)
	}
	if manifest.Config.Size <= 0 {
		return Fetched{}, fmt.Errorf("OCI config for %s has invalid size %d", ref, manifest.Config.Size)
	}
	if manifest.Config.Size > maxConfigBytes {
		return Fetched{}, bundleLimitError(ref, "configuration size in bytes", manifest.Config.Size, maxConfigBytes)
	}
	if len(manifest.Layers) > maxLayers {
		return Fetched{}, bundleLimitError(ref, "layer count", len(manifest.Layers), maxLayers)
	}
	// Sum all declared sizes exactly, even when a descriptor would overflow int64.
	total := big.NewInt(manifestDescriptor.Size + manifest.Config.Size)
	var size big.Int
	for _, layer := range manifest.Layers {
		if layer.Size <= 0 {
			return Fetched{}, fmt.Errorf("OCI layer %s has invalid size %d", layer.Digest, layer.Size)
		}
		total.Add(total, size.SetInt64(layer.Size))
	}
	if !total.IsInt64() || total.Int64() > MaxBundleBytes {
		return Fetched{}, bundleLimitError(ref, "aggregate size in bytes", total, MaxBundleBytes)
	}
	configBytes, err := ReadMetadata(ctx, target, manifest.Config)
	if err != nil {
		return Fetched{}, fmt.Errorf("fetch OCI config %s: %w", manifest.Config.Digest, err)
	}
	return Fetched{
		Reference:      ref,
		ManifestDigest: manifestDescriptor.Digest.String(),
		Manifest:       manifest,
		ManifestBytes:  manifestBytes,
		Config:         configBytes,
		Layers:         make(map[string][]byte, len(manifest.Layers)),
	}, nil
}

func bundleLimitError(ref reference.Reference, name string, declared any, limit int) error {
	return fmt.Errorf("OCI bundle %s exceeds what Katl accepts (%s: declared %v, limit %d). Rebuild it smaller or split it into multiple bundles", ref, name, declared, limit)
}

// VerifyDescriptors proves that the OCI layer set and the custom-manifest
// descriptor set describe the exact same content. Role semantics remain with
// the Kubernetes or system-extension policy layer.
func VerifyDescriptors(manifest ocispec.Manifest, descriptors []Descriptor) error {
	if len(manifest.Layers) != len(descriptors) {
		return fmt.Errorf("OCI manifest has %d layers, custom manifest declares %d", len(manifest.Layers), len(descriptors))
	}
	seenDigests := make(map[string]struct{}, len(descriptors))
	for _, descriptor := range descriptors {
		if strings.TrimSpace(descriptor.Role) == "" || strings.TrimSpace(descriptor.MediaType) == "" || strings.TrimSpace(descriptor.FileName) == "" {
			return fmt.Errorf("custom-manifest descriptor role, mediaType, and fileName are required")
		}
		if !validDigest(descriptor.Digest) || descriptor.SizeBytes <= 0 {
			return fmt.Errorf("custom-manifest descriptor %q has invalid digest or size", descriptor.Role)
		}
		if _, ok := seenDigests[descriptor.Digest]; ok {
			return fmt.Errorf("custom-manifest descriptor digest %q is duplicated", descriptor.Digest)
		}
		seenDigests[descriptor.Digest] = struct{}{}
		matches := 0
		for _, layer := range manifest.Layers {
			if layer.Digest.String() != descriptor.Digest {
				continue
			}
			matches++
			if layer.MediaType != descriptor.MediaType || layer.Size != descriptor.SizeBytes {
				return fmt.Errorf("OCI layer does not match custom-manifest descriptor %q", descriptor.Role)
			}
		}
		if matches != 1 {
			return fmt.Errorf("OCI manifest has %d layers for custom-manifest descriptor %q", matches, descriptor.Role)
		}
	}
	return nil
}

func Content(fetched Fetched, descriptor Descriptor) ([]byte, error) {
	data, ok := fetched.Layers[descriptor.Digest]
	if !ok {
		return nil, fmt.Errorf("OCI layer %s for %s is missing", descriptor.Digest, descriptor.Role)
	}
	if int64(len(data)) != descriptor.SizeBytes {
		return nil, fmt.Errorf("OCI layer for %s has size %d, want %d", descriptor.Role, len(data), descriptor.SizeBytes)
	}
	got := digest.FromBytes(data).String()
	if got != descriptor.Digest {
		return nil, fmt.Errorf("OCI layer for %s has digest %s, want %s", descriptor.Role, got, descriptor.Digest)
	}
	return append([]byte(nil), data...), nil
}

type fetcher interface {
	Fetch(context.Context, ocispec.Descriptor) (io.ReadCloser, error)
}

func ReadContent(ctx context.Context, source fetcher, descriptor ocispec.Descriptor) ([]byte, error) {
	return readContent(ctx, source, descriptor, true)
}

// ReadMetadata reads and verifies a manifest or config. Retries and the
// transfer share one MetadataReadTimeout, so slow progress does not extend it.
func ReadMetadata(ctx context.Context, source fetcher, descriptor ocispec.Descriptor) ([]byte, error) {
	return readContent(ctx, source, descriptor, false)
}

func readContent(ctx context.Context, source fetcher, descriptor ocispec.Descriptor, layer bool) ([]byte, error) {
	var out bytes.Buffer
	// Descriptor sizes are untrusted, including in local media. Allocate only
	// for bytes received rather than reserving the advertised payload size.
	if err := copyContent(ctx, source, descriptor, func() (io.Writer, error) {
		out.Reset()
		return &out, nil
	}, layer); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// CopyContent streams and verifies a layer. destination starts writing at
// the beginning of the output on each attempt so a failed transfer can be replayed.
// Callers that persist output must discard it if CopyContent fails.
func CopyContent(ctx context.Context, source fetcher, descriptor ocispec.Descriptor, destination func() (io.Writer, error)) error {
	return copyContent(ctx, source, descriptor, destination, true)
}

func copyContent(ctx context.Context, source fetcher, descriptor ocispec.Descriptor, destination func() (io.Writer, error), layer bool) error {
	if descriptor.Size < 0 {
		return fmt.Errorf("invalid OCI content size %d", descriptor.Size)
	}
	if !layer {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, MetadataReadTimeout)
		defer cancel()
	}
	return retryBundleRead(ctx, func(ctx context.Context) error {
		if !layer {
			return copyContentAttempt(ctx, source, descriptor, destination, nil)
		}

		var received int64
		err := retry.AbortIdle(ctx, retry.IdleLimit, func(ctx context.Context, progress func()) error {
			return copyContentAttempt(ctx, source, descriptor, destination, func(total int64) {
				received = total
				progress()
			})
		}, func(err error) bool {
			return !errors.Is(err, errContentDestination) && (errors.Is(err, context.Canceled) || retryableBundleRead(err))
		})
		if errors.Is(err, retry.ErrIdle) {
			return fmt.Errorf("OCI layer %s (%d of %d bytes received): %w", descriptor.Digest, received, descriptor.Size, err)
		}
		return err
	})
}

func copyContentAttempt(ctx context.Context, source fetcher, descriptor ocispec.Descriptor, destination func() (io.Writer, error), progress func(int64)) error {
	reader, err := source.Fetch(ctx, descriptor)
	if err != nil {
		return err
	}
	defer reader.Close()
	output, err := destination()
	if err != nil {
		return fmt.Errorf("%w: %w", errContentDestination, err)
	}

	body := &contentBody{Reader: retry.Body(reader), size: descriptor.Size, progress: progress}
	verified := content.NewVerifyReader(body, descriptor)
	written, err := io.Copy(contentWriter{output}, verified)
	if errors.Is(err, errContentDestination) {
		return err
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		// ORAS also reports unexpected EOF for a successful response whose
		// body is too short. Only a transport-reported interruption is retryable.
		if errors.Is(body.err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("OCI content ended at %d bytes, want %d: %w", written, descriptor.Size, err)
		}
		return fmt.Errorf("OCI content ended at %d bytes, want %d", written, descriptor.Size)
	}
	if err != nil {
		return err
	}

	if err := verified.Verify(); err != nil {
		return err
	}
	if body.err != io.EOF {
		return body.err
	}
	return nil
}

type contentBody struct {
	io.Reader
	size     int64
	progress func(int64)
	received int64
	err      error
}

func (body *contentBody) Read(p []byte) (int, error) {
	if body.received == body.size && body.err != nil {
		return 0, io.EOF
	}
	n, err := body.Reader.Read(p)
	body.received += int64(n)
	body.err = err
	if n > 0 && body.progress != nil {
		body.progress(body.received)
	}
	// Let ORAS verify the digest even if the transport failed after the
	// last byte. Its EOF probe would otherwise report that as trailing data.
	if body.received == body.size && err != nil {
		if n == 0 {
			return 0, io.EOF
		}
		return n, nil
	}
	return n, err
}

var errContentDestination = errors.New("write OCI content")

type contentWriter struct{ io.Writer }

func (w contentWriter) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	if err != nil {
		return n, fmt.Errorf("%w: %w", errContentDestination, err)
	}
	return n, nil
}

func validDigest(value string) bool {
	parsed, err := digest.Parse(value)
	if err != nil || parsed.Algorithm() != digest.SHA256 {
		return false
	}
	encoded := parsed.Encoded()
	if len(encoded) != 64 || encoded != strings.ToLower(encoded) {
		return false
	}
	_, err = hex.DecodeString(encoded)
	return err == nil
}
