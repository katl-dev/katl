package extensionsdk

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionbuild"
	"github.com/katl-dev/katl/internal/flavour"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/sourcefetch"
)

const (
	maxTargetFactsBytes   = 32 << 20
	maxImageMetadataBytes = 1 << 20
)

// TargetsDirectory is where the facts of fetched targets are kept, relative to
// the workspace.
var TargetsDirectory = filepath.Join(buildDirectory, "targets")

// FetchTarget downloads the target facts of one release, checks them against
// the digest the workspace records and against the metadata of each flavour's
// image in that release, and only then keeps them in TargetsDirectory of the
// workspace. It returns the asset's digest and the flavours it holds. It reads
// input from outside the trust boundary on the author's host, and downloads no
// image.
func FetchTarget(ctx context.Context, client *http.Client, workspace string, target TargetPin) (string, []string, error) {
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	if client == nil {
		client = &http.Client{Timeout: sourceAttemptTimeout}
	}
	scratch, err := os.MkdirTemp("", "katl-extension-target-*")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(scratch)

	release := "KatlOS " + target.Version
	facts := filepath.Join(scratch, katlosimage.ReleaseTargetFactsName(target.Version))
	err = sourcefetch.FetchUnpinned(ctx, client, katlosimage.ReleaseAssetURL(target.Version, filepath.Base(facts)), facts, maxTargetFactsBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, fmt.Errorf("%s publishes no target facts; name a newer release in targets.%s of %s, or check one image with `katl-extension test NAME --target IMAGE`: %w",
			release, target.Name, WorkspaceFile, err)
	}
	if err != nil {
		return "", nil, fmt.Errorf("%s target facts: %w", release, err)
	}
	data, err := os.ReadFile(facts)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if target.Digest != "" && target.Digest != digest {
		return "", nil, fmt.Errorf("%s: targets.%s records %s, but the target facts that %s publishes are %s; check why the release asset changed before you remove the digest and run `katl-extension fetch` again",
			WorkspaceFile, target.Name, target.Digest, release, digest)
	}
	document, err := katlosimage.DecodeReleaseTargetFacts(data, target.Version)
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", release, err)
	}

	flavours := slices.Sorted(maps.Keys(document.Flavours))
	for _, name := range flavours {
		url := katlosimage.ReleaseURL(target.Version, extensionbuild.Architecture, name) + ".json"
		path := filepath.Join(scratch, name+".json")
		if err := sourcefetch.FetchUnpinned(ctx, client, url, path, maxImageMetadataBytes); err != nil {
			return "", nil, fmt.Errorf("%s %s image metadata: %w", release, name, err)
		}
		if err := bindTargetFacts(path, target.Version, name, document.Flavours[name].RuntimeTargetFacts); err != nil {
			return "", nil, fmt.Errorf("%s %s: %w", release, name, err)
		}
	}

	file := filepath.Join(workspace, TargetsDirectory, strings.TrimPrefix(digest, "sha256:")+".json")
	if err := extensionbuild.ReplaceFile(file, data); err != nil {
		return "", nil, err
	}
	return digest, flavours, nil
}

// bindTargetFacts refuses facts that the metadata of the release's image of one
// flavour does not vouch for.
func bindTargetFacts(path, version, name string, facts katlosimage.RuntimeTargetFacts) error {
	metadata, err := katlosimage.ReadArtifactMetadata(path, katlosimage.RoleUpgrade)
	if err != nil {
		return fmt.Errorf("%w; a newer release may need its own katl-extension", err)
	}
	got, err := flavour.Normalize(metadata.Flavour)
	if err != nil {
		return err
	}
	if metadata.Version != version || got != name || metadata.Architecture != extensionbuild.Architecture {
		return fmt.Errorf("image metadata describes KatlOS %s %s %s", metadata.Version, got, metadata.Architecture)
	}
	return metadata.ValidateTargetFacts(facts)
}
