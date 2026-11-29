package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"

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

// A subject manifest whose attestations exceed either cap yields an incomplete
// listing. The byte cap bounds the bundle bytes held before classification.
const (
	maxReferrers     = 64
	maxEvidenceBytes = 64 << 20
)

type collectLimits struct {
	referrers     int
	evidenceBytes int64
}

var defaultLimits = collectLimits{referrers: maxReferrers, evidenceBytes: maxEvidenceBytes}

// admissionServices locates the services collection consults besides the
// registry.
type admissionServices struct {
	tagsURL   string
	tufMirror string
	tufRoot   []byte
	client    *http.Client
}

func workstationServices() admissionServices {
	return admissionServices{tagsURL: githubTagsURL, tufMirror: tuf.DefaultMirror, tufRoot: tuf.DefaultRoot(), client: http.DefaultClient}
}

// lookups reads the trust root and released workflow tags from the services
// through this workstation's cache.
func (s admissionServices) lookups(ctx context.Context) Lookups {
	cacheDir, _ := workstation.CacheDir(os.Getenv, os.UserCacheDir) // Lookups still work without a cache.
	return Lookups{
		TrustRoot: func() TrustRoot {
			return loadTrustRoot(ctx, cacheDir, s.tufMirror, s.tufRoot, s.client)
		},
		ReleasedTags: func() (map[string]string, error) {
			return releasedTags(ctx, s.client, s.tagsURL, cacheDir)
		},
	}
}

// CollectAndAdmit evaluates an already resolved manifest in the repository
// named by ref, using the workstation's registry credentials when requested.
func CollectAndAdmit(ctx context.Context, ref reference.Named, manifestDigest string, policy extensionprovenance.Policy, writer extensionprovenance.Writer, registryClient *http.Client, useDockerCredentials bool) (extensionprovenance.Record, []extensionprovenance.Source, error) {
	return collectAndAdmitFrom(ctx, workstationServices(), ref, manifestDigest, policy, writer, registryClient, useDockerCredentials)
}

func collectAndAdmitFrom(ctx context.Context, services admissionServices, ref reference.Named, manifestDigest string, policy extensionprovenance.Policy, writer extensionprovenance.Writer, registryClient *http.Client, useDockerCredentials bool) (extensionprovenance.Record, []extensionprovenance.Source, error) {
	subject := digest.Digest(manifestDigest)
	if subject.Validate() != nil || subject.Algorithm() != digest.SHA256 {
		return extensionprovenance.Record{}, nil, fmt.Errorf("expected a SHA-256 manifest digest")
	}
	repository, err := payloadbundle.NewRepository(ref.Name(), registryClient, useDockerCredentials)
	if err != nil {
		return extensionprovenance.Record{}, nil, err
	}
	lookups := services.lookups(ctx)
	request := Request{Repository: ref.Name(), ManifestDigest: manifestDigest, Policy: policy, ReleasedTags: lookups.ReleasedTags}
	return collectAndAdmit(ctx, repository, request, writer, defaultLimits, lookups.TrustRoot)
}

func collectAndAdmit(ctx context.Context, repository *remote.Repository, request Request, writer extensionprovenance.Writer, limits collectLimits, loadRoot func() TrustRoot) (extensionprovenance.Record, []extensionprovenance.Source, error) {
	attestations, listed, exceeded := collectAttestations(ctx, repository, digest.Digest(request.ManifestDigest), limits)
	var trust TrustRoot
	if len(attestations) > 0 {
		trust = loadRoot()
	}
	record, hints, err := admit(trust, request, attestations, listed, writer)
	if err == nil && exceeded != "" {
		record.Reason += "\n" + exceeded
	}
	return record, hints, err
}

// collectAttestations reports a non-empty exceeded reason, naming the cap,
// when it stopped fetching at a limit.
func collectAttestations(ctx context.Context, repository *remote.Repository, subject digest.Digest, limits collectLimits) (attestations []Attestation, listed bool, exceeded string) {
	referrers, err := payloadbundle.ListReferrers(ctx, repository, subject, bundleArtifactType, limits.referrers)
	if errors.Is(err, payloadbundle.ErrReferrerLimit) {
		exceeded = fmt.Sprintf("referrer cap of %d bundle referrers exceeded", limits.referrers)
	} else if err != nil {
		return nil, false, ""
	}

	var held int64
	for _, referrer := range referrers {
		if referrer.ArtifactType != bundleArtifactType {
			continue
		}
		if referrer.Digest.Validate() != nil || referrer.Digest.Algorithm() != digest.SHA256 {
			// There is no usable evidence digest to retain for this listing entry.
			return attestations, false, exceeded
		}
		attestation, overBudget := collectBundle(ctx, repository, subject, referrer, limits.evidenceBytes-held)
		attestations = append(attestations, attestation)
		held += int64(len(attestation.Data))
		if overBudget {
			return attestations, false, fmt.Sprintf("evidence byte cap of %d bytes exceeded", limits.evidenceBytes)
		}
	}
	return attestations, exceeded == "", exceeded
}

// collectBundle reports overBudget, without fetching the bundle, when it would
// not fit in the remaining byte budget.
func collectBundle(ctx context.Context, repository *remote.Repository, subject digest.Digest, referrer ocispec.Descriptor, budget int64) (attestation Attestation, overBudget bool) {
	// Until the manifest supplies a blob digest, retain the referrer digest
	// so an unavailable manifest is represented as indeterminate evidence.
	attestation = Attestation{Digest: referrer.Digest.String(), MediaType: bundleArtifactType}
	if referrer.MediaType != ocispec.MediaTypeImageManifest {
		return attestation, false
	}
	if referrer.Size > payloadbundle.MaxManifestBytes {
		attestation.Unfetched = fmt.Sprintf("referrer manifest cap of %d bytes exceeded (declared %d bytes)", payloadbundle.MaxManifestBytes, referrer.Size)
		return attestation, false
	}
	data, err := payloadbundle.ReadMetadata(ctx, repository, referrer)
	if err != nil {
		return attestation, false
	}
	var manifest ocispec.Manifest
	if json.Unmarshal(data, &manifest) != nil || manifest.ArtifactType != bundleArtifactType ||
		manifest.Subject == nil || manifest.Subject.Digest != subject || len(manifest.Layers) != 1 {
		return attestation, false
	}
	layer := manifest.Layers[0]
	if layer.MediaType != bundleArtifactType || layer.Digest.Validate() != nil || layer.Digest.Algorithm() != digest.SHA256 {
		return attestation, false
	}
	attestation.Digest = layer.Digest.String()
	if layer.Size > 0 && layer.Size <= maxAttestationBytes {
		if layer.Size > budget {
			return attestation, true
		}
		attestation.Data, _ = payloadbundle.ReadContent(ctx, repository, layer)
	}
	return attestation, false
}
