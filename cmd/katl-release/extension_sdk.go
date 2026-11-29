package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/releasestate"
)

// pushExtensionSDK publishes the SDK image of a candidate or final
// release from the OCI layout the release build uploaded. The layout's
// manifest digest is the attested subject, so the manifest blob must verify
// against the release workflow's attestation before any byte is pushed, and
// the pushed digest must verify as the registry reference that consumers
// resolve. The version tag is immutable: publish refuses to move it.
func pushExtensionSDK(ctx context.Context, args []string, stderr io.Writer, r *reader,
	publish func(ctx context.Context, directory, reference string) (payloadbundle.Published, error)) error {
	if len(args) != 3 {
		return fmt.Errorf("usage: scripts/katl-release push-extension-sdk VERSION COMMIT DIRECTORY")
	}
	version, err := publicationVersion(args[0])
	if err != nil {
		return err
	}
	commit, directory := args[1], args[2]
	if !fullSHA.MatchString(commit) {
		return fmt.Errorf("COMMIT must be a full commit SHA")
	}
	digest, err := payloadbundle.ImageLayoutDigest(directory)
	if err != nil {
		return err
	}
	manifest := filepath.Join(directory, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))
	data, err := os.ReadFile(manifest)
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(data); "sha256:"+hex.EncodeToString(sum[:]) != digest {
		return fmt.Errorf("the manifest blob of %s does not hash to its index digest %s", directory, digest)
	}

	// A manifest's digest is the SHA-256 of its bytes, so the blob is the
	// subject of the image's attestation.
	sourceRef := releasestate.Ref(version.Base())
	verify := func(subject string) error {
		return r.retry(ctx, func(context.Context) error {
			_, err := r.provenance.verify(subject, sourceRef, commit)
			return err
		})
	}
	fmt.Fprintln(stderr, "Verifying provenance:", manifest)
	if err := verify(manifest); err != nil {
		return err
	}

	repository := releasestate.ExtensionSDK(commit).Repository
	target := repository + ":" + version.String()
	var published payloadbundle.Published
	if err := r.retry(ctx, func(ctx context.Context) error {
		var err error
		published, err = publish(ctx, directory, target)
		return err
	}); err != nil {
		return err
	}
	if published.ManifestDigest != digest {
		return fmt.Errorf("published %s as %s, not the attested %s", target, published.ManifestDigest, digest)
	}

	// The registry reference is what consumers verify. Verifying it proves the
	// attestation is retrievable by that digest.
	reference := "oci://" + repository + "@" + digest
	fmt.Fprintln(stderr, "Verifying provenance:", reference)
	if err := verify(reference); err != nil {
		return err
	}
	state := "published"
	if published.Existing {
		state = "already published"
	}
	fmt.Fprintf(stderr, "%s %s as %s\n", state, target, digest)
	return nil
}
