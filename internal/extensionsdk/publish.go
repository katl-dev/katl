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
	Existing       bool
}

// Publish pushes the layout that build wrote under the tag of its recipe entry.
// It runs on the author's host, not in the SDK image: it needs the host's
// registry credentials and runs nothing of the extension.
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
	repository, err := reference.ParseNamed(request.Repository)
	if err != nil || !reference.IsNameOnly(repository) {
		return Publication{}, fmt.Errorf("%q must name a repository as REGISTRY/REPOSITORY, without a tag or digest", request.Repository)
	}
	built, err := readBuilt(ctx, filepath.Join("extensions", c.Name), buildDirectory, c)
	if err != nil {
		return Publication{}, err
	}
	tagged, err := reference.WithTag(repository, built.entry.Tag())
	if err != nil {
		return Publication{}, err
	}

	published, err := payloadbundle.PublishLayout(ctx, payloadbundle.FetchRequest{
		LayoutDir:            built.layout,
		Reference:            tagged.String() + "@" + built.contents.ManifestDigest,
		ArtifactType:         systemextensionbundle.ArtifactType,
		ConfigMediaType:      systemextensionbundle.ConfigMediaType,
		Client:               request.Client,
		UseDockerCredentials: true,
	})
	if errors.Is(err, payloadbundle.ErrImmutableTag) {
		return Publication{}, fmt.Errorf("%w; raise the revision of version %s in %s and run %s",
			err, built.entry.Version, filepath.Join("extensions", c.Name, extensionbuild.RecipeFile), authorCommand("build", c))
	}
	if err != nil {
		return Publication{}, err
	}
	return Publication{Reference: tagged.String(), ManifestDigest: published.ManifestDigest, Existing: published.Existing}, nil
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
