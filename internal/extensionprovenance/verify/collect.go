package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/distribution/reference"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
	"github.com/katl-dev/katl/internal/retry"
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

// A subject manifest whose attestations exceed either cap, or cannot be
// collected before the deadline, yields an incomplete listing. The byte cap
// bounds the bundle bytes held before classification. The deadline spans the
// referrer listing and every manifest and bundle read, because the per-read
// bounds add up to hours and a bundle read that keeps progressing has none.
const (
	maxReferrers       = 64
	maxEvidenceBytes   = 64 << 20
	collectionDeadline = 5 * time.Minute
)

type collectLimits struct {
	referrers     int
	evidenceBytes int64
	deadline      time.Duration
}

var defaultLimits = collectLimits{referrers: maxReferrers, evidenceBytes: maxEvidenceBytes, deadline: collectionDeadline}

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

// collectAttestations reports a non-empty exceeded reason, naming the limit,
// when it stopped fetching at one.
func collectAttestations(ctx context.Context, repository *remote.Repository, subject digest.Digest, limits collectLimits) (attestations []Attestation, listed bool, exceeded string) {
	collection, cancel := context.WithTimeout(ctx, limits.deadline)
	defer cancel()
	// The caller's context ending is not the collection deadline expiring.
	expired := func() bool { return retry.ContextError(ctx) == nil && retry.ContextError(collection) != nil }
	deadlineExceeded := fmt.Sprintf("collection deadline of %s exceeded; a retry may help", limits.deadline)

	referrers, err := payloadbundle.ListReferrers(collection, repository, subject, bundleArtifactType, limits.referrers)
	if errors.Is(err, payloadbundle.ErrReferrerLimit) {
		exceeded = fmt.Sprintf("referrer cap of %d bundle referrers exceeded", limits.referrers)
	} else if err != nil {
		if expired() {
			exceeded = deadlineExceeded
		}
		return nil, false, exceeded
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
		attestation, overBudget := collectBundle(collection, repository, subject, referrer, limits.evidenceBytes-held)
		attestations = append(attestations, attestation)
		if attestation.Unfetched != "" && expired() {
			return attestations, false, deadlineExceeded
		}
		held += int64(len(attestation.Data))
		if overBudget {
			return attestations, false, fmt.Sprintf("evidence byte cap of %d bytes exceeded", limits.evidenceBytes)
		}
	}
	return attestations, exceeded == "", exceeded
}

// collectBundle reports overBudget, without fetching the bundle, when it would
// not fit in the remaining byte budget. A referrer that cannot hold a Katl
// bundle attestation is returned rejected and its bundle is not fetched.
func collectBundle(ctx context.Context, repository *remote.Repository, subject digest.Digest, referrer ocispec.Descriptor, budget int64) (attestation Attestation, overBudget bool) {
	// Until the manifest supplies a blob digest, retain the referrer digest
	// so an unavailable manifest is represented as indeterminate evidence.
	attestation = Attestation{Digest: referrer.Digest.String(), MediaType: bundleArtifactType}
	if referrer.MediaType != ocispec.MediaTypeImageManifest {
		attestation.Rejected = fmt.Sprintf("referrer has media type %s, not an OCI image manifest", quoted(referrer.MediaType))
		return attestation, false
	}
	if referrer.Size > payloadbundle.MaxManifestBytes {
		attestation.Rejected = fmt.Sprintf("referrer manifest cap of %d bytes exceeded (declared %d bytes)", payloadbundle.MaxManifestBytes, referrer.Size)
		return attestation, false
	}
	data, err := payloadbundle.ReadMetadata(ctx, repository, referrer)
	if err != nil {
		attestation.Unfetched = "referrer manifest could not be fetched: " + printableLine(err.Error())
		return attestation, false
	}
	// The bytes match the referrer digest from here, so a defect in them is permanent.
	var manifest ocispec.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		attestation.Rejected = "referrer manifest does not parse: " + printableLine(err.Error())
		return attestation, false
	}
	switch {
	case manifest.ArtifactType != bundleArtifactType:
		attestation.Rejected = fmt.Sprintf("referrer manifest has artifact type %s, not %q", quoted(manifest.ArtifactType), bundleArtifactType)
	case manifest.Subject == nil:
		attestation.Rejected = "referrer manifest names no subject"
	case manifest.Subject.Digest != subject:
		attestation.Rejected = fmt.Sprintf("referrer manifest names subject %s, not this selection", quoted(manifest.Subject.Digest.String()))
	case len(manifest.Layers) != 1:
		attestation.Rejected = fmt.Sprintf("referrer manifest has %d layers, not one bundle layer", len(manifest.Layers))
	case manifest.Layers[0].MediaType != bundleArtifactType:
		attestation.Rejected = fmt.Sprintf("bundle layer has media type %s, not %q", quoted(manifest.Layers[0].MediaType), bundleArtifactType)
	case manifest.Layers[0].Digest.Validate() != nil || manifest.Layers[0].Digest.Algorithm() != digest.SHA256:
		attestation.Rejected = fmt.Sprintf("bundle layer digest %s is not a SHA-256 digest", quoted(manifest.Layers[0].Digest.String()))
	}
	if attestation.Rejected != "" {
		return attestation, false
	}
	layer := manifest.Layers[0]
	attestation.Digest = layer.Digest.String()
	switch {
	case layer.Size < 0:
		attestation.Rejected = fmt.Sprintf("bundle layer declares a negative size (%d bytes)", layer.Size)
	case layer.Size == 0:
		attestation.Rejected = "bundle layer is empty"
	case layer.Size > maxAttestationBytes:
		attestation.Rejected = fmt.Sprintf("bundle layer cap of %d bytes exceeded (declared %d bytes)", maxAttestationBytes, layer.Size)
	case layer.Size > budget:
		return attestation, true
	default:
		attestation.Data, err = payloadbundle.ReadContent(ctx, repository, layer)
		if err != nil {
			attestation.Unfetched = "attestation blob could not be fetched: " + printableLine(err.Error())
		}
	}
	return attestation, false
}

// A record's reason holds one line per attestation. Text taken from the
// registry's answers is bounded and kept from adding lines or control
// characters to it.
const maxReasonValue = 512

func quoted(value string) string {
	return fmt.Sprintf("%.*q", maxReasonValue, value)
}

func printableLine(value string) string {
	return fmt.Sprintf("%.*s", maxReasonValue, strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, value))
}
