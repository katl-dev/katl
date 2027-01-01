package extensionsdk

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/distribution/reference"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"
)

// allowedRepository keeps the packages Katl publishes under its own namespace
// apart from everything else there: extensions for use, and the one package of
// the publication journey.
func allowedRepository(named reference.Named) error {
	host := strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(reference.Domain(named)), ":443"), ".")
	path := reference.Path(named)
	if host != "ghcr.io" || !strings.HasPrefix(path, "katl-dev/") {
		return nil
	}
	if strings.HasPrefix(path, "katl-dev/extensions/") || path == "katl-dev/extensions-test/katl-journey" {
		return nil
	}
	return fmt.Errorf("%s is not an extension repository: under ghcr.io/katl-dev/, publish to ghcr.io/katl-dev/extensions/NAME", named.Name())
}

// publishedTag is the bundle a tag of a repository names.
type publishedTag struct {
	digest   string
	manifest ocispec.Manifest
	bundle   systemextensionbundle.Bundle
}

// publishedBundle reads the bundle at tagged. The error wraps
// errdef.ErrNotFound when the repository has no such tag, and not when a tag
// names content that is missing.
func publishedBundle(ctx context.Context, repository *remote.Repository, tagged reference.NamedTagged) (publishedTag, error) {
	var descriptor ocispec.Descriptor
	err := payloadbundle.RetryRead(ctx, func(ctx context.Context) error {
		var err error
		descriptor, err = repository.Resolve(ctx, tagged.Tag())
		return err
	})
	if err != nil {
		return publishedTag{}, fmt.Errorf("resolve %s: %w", tagged, err)
	}
	fetched, err := payloadbundle.FetchTargetManifest(ctx, repository, descriptor.Digest.String(), tagged, systemextensionbundle.ArtifactType, systemextensionbundle.ConfigMediaType)
	if err != nil {
		// Not %w: a missing part of a published bundle is no absent tag.
		return publishedTag{}, fmt.Errorf("read published tag %s: %v", tagged, err)
	}
	published := publishedTag{digest: fetched.ManifestDigest, manifest: fetched.Manifest}
	if err := json.Unmarshal(fetched.Config, &published.bundle); err != nil {
		return publishedTag{}, fmt.Errorf("read published tag %s: %w", tagged, err)
	}
	return published, nil
}

// servesThisABI refuses a repository that holds bundles of another artifact
// kind or extension ABI, because a node and an update tool read every tag of a
// repository as the same sort of extension.
func servesThisABI(ctx context.Context, repository *remote.Repository, named reference.Named) error {
	var tags []string
	err := payloadbundle.RetryRead(ctx, func(ctx context.Context) error {
		tags = nil
		return repository.Tags(ctx, "", func(page []string) error {
			tags = append(tags, page...)
			return nil
		})
	})
	// A repository that does not exist yet holds nothing. Any other failure,
	// a refusal included, leaves its content unknown.
	if payloadbundle.UnknownRepository(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list the tags of %s: %w", named.Name(), err)
	}

	for _, tag := range tags {
		// Referrer indexes and the digest tags of manifests name no release.
		if strings.HasPrefix(tag, "sha256-") || strings.HasPrefix(tag, "manifest-sha256-") {
			continue
		}
		tagged, err := reference.WithTag(named, tag)
		if err != nil {
			return err
		}
		published, err := publishedBundle(ctx, repository, tagged)
		if err != nil {
			return err
		}
		if kind := published.bundle.ArtifactKind; kind != systemextensionbundle.ABIArtifactKind {
			return fmt.Errorf("%s holds %s bundles; publish v3 bundles to another repository", named.Name(), kind)
		}
		for _, requirement := range published.bundle.Requires {
			if requirement.Kind == "abi" && string(requirement.Operand) != strconv.Quote(systemextensionbundle.ABI) {
				return fmt.Errorf("%s serves extension ABI %s; publish %s bundles to another repository", named.Name(), requirement.Operand, systemextensionbundle.ABI)
			}
		}
	}
	return nil
}
