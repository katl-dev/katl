package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"

	"github.com/distribution/reference"
	"github.com/katl-dev/katl/internal/extensionbuild"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"oras.land/oras-go/v2/errdef"
)

// PublishRequest names a built extension of the workspace in the current
// directory and the repository to publish it to.
type PublishRequest struct {
	Name string
	// Version may be empty when the recipe lists one version.
	Version string
	// Repository is REGISTRY/REPOSITORY, without a tag or digest.
	Repository string
	Client     *http.Client
}

// Publication is where Publish left the bundle. Reference carries the tag.
type Publication struct {
	Reference      string
	ManifestDigest string
	// Existing means the tag already held a bundle of the same inputs, which
	// was left alone.
	Existing bool
	// PublishedSDK and BuiltSDK are set when the tag's bundle was built by
	// another SDK image than the one in the local layout.
	PublishedSDK string
	BuiltSDK     string
}

// Publish publishes the layout that build wrote under the tag of its recipe
// entry. A tag is compared by the fingerprint of the extension's directory: an
// equal one is left alone, and any other is refused. The tag is written last,
// after the bundle and its SBOM, so that a tag never names an incomplete
// publication. It runs on the author's host, not in the SDK image: it needs the
// host's registry credentials and runs nothing of the extension.
func Publish(ctx context.Context, request PublishRequest) (Publication, error) {
	// The name becomes a path, so it takes the author commands' validation.
	args := []string{"build", request.Name}
	if request.Version != "" {
		args = append(args, request.Version)
	}
	c, err := Parse(args)
	if err != nil {
		return Publication{}, err
	}
	named, err := reference.ParseNamed(request.Repository)
	if err != nil || !reference.IsNameOnly(named) {
		return Publication{}, fmt.Errorf("%q must name a repository as REGISTRY/REPOSITORY, without a tag or digest", request.Repository)
	}
	if err := allowedRepository(named); err != nil {
		return Publication{}, err
	}
	directory := ExtensionDirectory(c.Name)
	recipe, entry, err := extensionbuild.ReadEntry(directory, c.Version)
	if err != nil {
		return Publication{}, err
	}
	fingerprint, err := extensionbuild.Fingerprint(directory, recipe, entry)
	if err != nil {
		return Publication{}, err
	}
	tagged, err := reference.WithTag(named, entry.Tag())
	if err != nil {
		return Publication{}, err
	}
	reads := request.Client
	if reads == nil {
		reads = &http.Client{Timeout: payloadbundle.MetadataReadTimeout}
	}
	repository, err := payloadbundle.NewRepository(named.Name(), reads, true)
	if err != nil {
		return Publication{}, err
	}
	if err := servesThisABI(ctx, repository, named); err != nil {
		return Publication{}, err
	}

	raise := fmt.Sprintf("raise the revision of version %s in %s", entry.Version, filepath.Join(directory, extensionbuild.RecipeFile))
	existing, err := publishedBundle(ctx, repository, tagged)
	switch {
	case errors.Is(err, errdef.ErrNotFound):
	case err != nil:
		return Publication{}, err
	default:
		published := existing.manifest.Annotations[extensionbuild.FingerprintAnnotation]
		if !extensionbuild.ComparableFingerprints(published, fingerprint) {
			return Publication{}, fmt.Errorf("%s %s records no comparable fingerprint; %s", recipe.Name, entry.Tag(), raise)
		}
		if published != fingerprint {
			return Publication{}, fmt.Errorf("%s %s is published with other inputs; %s", recipe.Name, entry.Tag(), raise)
		}
		publication := Publication{Reference: tagged.String(), ManifestDigest: existing.digest, Existing: true}
		// A layout of other inputs, or none, says nothing of another SDK.
		built, err := readBuilt(ctx, directory, buildDirectory, c)
		publishedSDK := existing.manifest.Annotations[extensionbuild.SDKAnnotation]
		if err == nil && built.contents.Fingerprint == fingerprint && built.contents.SDK != publishedSDK {
			publication.PublishedSDK, publication.BuiltSDK = publishedSDK, built.contents.SDK
		}
		return publication, nil
	}

	built, err := readBuilt(ctx, directory, buildDirectory, c)
	if err != nil {
		return Publication{}, err
	}
	if built.contents.Fingerprint != fingerprint {
		return Publication{}, fmt.Errorf("the built layout for %s %s is not of the current %s; run %s again", recipe.Name, entry.Tag(), directory, authorCommand("build", c))
	}
	layout := payloadbundle.FetchRequest{
		LayoutDir:            built.layout,
		Reference:            tagged.String() + "@" + built.contents.ManifestDigest,
		ArtifactType:         systemextensionbundle.ArtifactType,
		ConfigMediaType:      systemextensionbundle.ConfigMediaType,
		Client:               request.Client,
		UseDockerCredentials: true,
	}
	if _, err := payloadbundle.PushLayout(ctx, layout); err != nil {
		return Publication{}, err
	}
	if err := payloadbundle.PushReferrer(ctx, built.layout, built.contents.SBOMManifestDigest, named.Name(), request.Client, true); err != nil {
		return Publication{}, err
	}
	written, err := payloadbundle.TagLayout(ctx, layout)
	if errors.Is(err, payloadbundle.ErrImmutableTag) {
		return Publication{}, fmt.Errorf("%w; %s and run %s", err, raise, authorCommand("build", c))
	}
	if err != nil {
		return Publication{}, err
	}
	return Publication{Reference: tagged.String(), ManifestDigest: written.ManifestDigest, Existing: written.Existing}, nil
}

type builtLayout struct {
	name     string
	entry    extensionbuild.Entry
	layout   string
	contents extensionbuild.Contents
}

// readBuilt reads the layout that build wrote for the recipe entry c selects.
func readBuilt(ctx context.Context, directory, buildDirectory string, c Command) (builtLayout, error) {
	recipe, entry, err := extensionbuild.ReadEntry(directory, c.Version)
	if err != nil {
		return builtLayout{}, err
	}
	layout := extensionbuild.LayoutDirectory(buildDirectory, recipe.Name, entry)
	contents, err := extensionbuild.ReadLayout(ctx, layout)
	if errors.Is(err, fs.ErrNotExist) {
		return builtLayout{}, fmt.Errorf("no built layout for %s %s; run %s first", recipe.Name, entry.Tag(), authorCommand("build", c))
	}
	if err != nil {
		return builtLayout{}, fmt.Errorf("read the built layout for %s %s: %w; run %s again", recipe.Name, entry.Tag(), err, authorCommand("build", c))
	}
	return builtLayout{name: recipe.Name, entry: entry, layout: layout, contents: contents}, nil
}
