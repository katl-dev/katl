package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/distribution/reference"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"oras.land/oras-go/v2/registry/remote"
)

// actions/attest@v4 copies its v0.3 bundle media type to the OCI artifact type
// and to the bundle layer's media type.
const bundleArtifactType = "application/vnd.dev.sigstore.bundle.v0.3+json"

// Allow for the action's 16 MiB predicate and the bundle's base64 envelope.
const maxAttestationBytes = 32 << 20

// CollectAndAdmit evaluates an already resolved manifest in the repository
// named by ref, using the workstation's registry credentials when requested.
func CollectAndAdmit(ctx context.Context, ref reference.Named, manifestDigest string, policy extensionprovenance.Policy, writer extensionprovenance.Writer, registryClient *http.Client, useDockerCredentials bool) (extensionprovenance.Record, []extensionprovenance.Source, error) {
	subject := digest.Digest(manifestDigest)
	if subject.Validate() != nil || subject.Algorithm() != digest.SHA256 {
		return extensionprovenance.Record{}, nil, fmt.Errorf("expected a SHA-256 manifest digest")
	}
	cacheDir, _ := workstation.CacheDir() // Online collection still works without a user cache.
	repository, err := payloadbundle.NewRepository(ref.Name(), registryClient, useDockerCredentials)
	if err != nil {
		return extensionprovenance.Record{}, nil, err
	}
	request := Request{
		Repository: ref.Name(), ManifestDigest: manifestDigest, Policy: policy,
		ReleasedTags: func() (map[string]string, error) {
			return releasedTags(ctx, http.DefaultClient, githubTagsURL, cacheDir)
		},
	}
	return collectAndAdmit(ctx, repository, request, writer, func() TrustRoot {
		return loadTrustRoot(ctx, cacheDir, tuf.DefaultMirror, tuf.DefaultRoot(), http.DefaultClient)
	})
}

func collectAndAdmit(ctx context.Context, repository *remote.Repository, request Request, writer extensionprovenance.Writer, loadRoot func() TrustRoot) (extensionprovenance.Record, []extensionprovenance.Source, error) {
	attestations, listed := collectAttestations(ctx, repository, digest.Digest(request.ManifestDigest))
	var trust TrustRoot
	if len(attestations) > 0 {
		trust = loadRoot()
	}
	return Admit(trust, request, attestations, listed, writer)
}

func collectAttestations(ctx context.Context, repository *remote.Repository, subject digest.Digest) ([]Attestation, bool) {
	referrers, err := payloadbundle.ListReferrers(ctx, repository, subject, bundleArtifactType)
	if err != nil {
		return nil, false
	}

	var attestations []Attestation
	for _, referrer := range referrers {
		if referrer.ArtifactType != bundleArtifactType {
			continue
		}
		if referrer.Digest.Validate() != nil || referrer.Digest.Algorithm() != digest.SHA256 {
			// There is no usable evidence digest to retain for this listing entry.
			return attestations, false
		}
		attestations = append(attestations, collectBundle(ctx, repository, subject, referrer))
	}
	return attestations, true
}

func collectBundle(ctx context.Context, repository *remote.Repository, subject digest.Digest, referrer ocispec.Descriptor) Attestation {
	// Until the manifest supplies a blob digest, retain the referrer digest
	// so an unavailable manifest is represented as indeterminate evidence.
	attestation := Attestation{Digest: referrer.Digest.String(), MediaType: bundleArtifactType}
	if referrer.MediaType != ocispec.MediaTypeImageManifest || referrer.Size > maxAttestationBytes {
		return attestation
	}
	data, err := payloadbundle.ReadContent(ctx, repository, referrer)
	if err != nil {
		return attestation
	}
	var manifest ocispec.Manifest
	if json.Unmarshal(data, &manifest) != nil || manifest.ArtifactType != bundleArtifactType ||
		manifest.Subject == nil || manifest.Subject.Digest != subject || len(manifest.Layers) != 1 {
		return attestation
	}
	layer := manifest.Layers[0]
	if layer.MediaType != bundleArtifactType || layer.Digest.Validate() != nil || layer.Digest.Algorithm() != digest.SHA256 {
		return attestation
	}
	attestation.Digest = layer.Digest.String()
	if layer.Size > 0 && layer.Size <= maxAttestationBytes {
		attestation.Data, _ = payloadbundle.ReadContent(ctx, repository, layer)
	}
	return attestation
}
