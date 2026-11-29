package extensionbuild

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/sourcefetch"
)

// BuildRequest names what to build. Directory holds recipe.yaml and the
// optional rootfs directory. Sources and layouts go under BuildDirectory.
type BuildRequest struct {
	Directory      string
	Version        string
	BuildDirectory string
	Client         *http.Client
}

// Built describes a layout the builder wrote. No check has run against it.
type Built struct {
	Name           string
	Version        string
	Revision       int
	Tag            string
	Architecture   string
	Layout         string
	ManifestDigest string
}

// LayoutDirectory is where Build writes the layout for a recipe entry.
func LayoutDirectory(buildDirectory, name string, entry Entry) string {
	return filepath.Join(buildDirectory, "extensions", name, entry.Tag())
}

// Build fetches the entry's pinned sources, assembles the sysext, and the
// confext when the extension has files under /etc, and writes the bundle as
// an OCI layout. It needs mkfs.erofs and no privilege, and nothing it fetches
// or unpacks is executed.
func Build(ctx context.Context, request BuildRequest) (Built, error) {
	data, err := os.ReadFile(filepath.Join(request.Directory, RecipeFile))
	if err != nil {
		return Built{}, err
	}
	recipe, err := ParseRecipe(data)
	if err != nil {
		return Built{}, err
	}
	entry, err := recipe.Entry(request.Version)
	if err != nil {
		return Built{}, err
	}
	if err := entry.Pinned(); err != nil {
		return Built{}, fmt.Errorf("version %s: %w; run `katlctl system-extension pin %s %s`", entry.Version, err, recipe.Name, entry.Version)
	}
	mkfs, err := exec.LookPath("mkfs.erofs")
	if err != nil {
		return Built{}, errors.New("mkfs.erofs not found on PATH; install erofs-utils, for example with `nix shell nixpkgs#erofs-utils`")
	}

	files, err := fetchSources(ctx, request, entry)
	if err != nil {
		return Built{}, err
	}
	trees, err := assemble(recipe, entry, request.Directory, files)
	if err != nil {
		return Built{}, err
	}

	layout := LayoutDirectory(request.BuildDirectory, recipe.Name, entry)
	built := Built{
		Name: recipe.Name, Version: entry.Version, Revision: entry.Revision, Tag: entry.Tag(),
		Architecture: Architecture, Layout: layout,
	}
	if built.ManifestDigest, err = writeLayout(ctx, mkfs, recipe.Name, entry, trees, layout); err != nil {
		return Built{}, err
	}
	return built, nil
}

// fetchSources makes every source of the entry available by digest under the
// build directory, through the one owner of pinned downloads.
func fetchSources(ctx context.Context, request BuildRequest, entry Entry) (map[string]string, error) {
	directory := filepath.Join(request.BuildDirectory, "sources")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return nil, err
	}
	files := make(map[string]string, len(entry.Sources))
	for _, name := range entry.SourceNames() {
		source := entry.Sources[name]
		destination := filepath.Join(directory, source.SHA256)
		if err := sourcefetch.Fetch(ctx, request.Client, entry.Expand(source.URL, Architecture), destination, source.SHA256, maxSourceBytes); err != nil {
			return nil, fmt.Errorf("source %s: %w", name, err)
		}
		files[name] = destination
	}
	return files, nil
}

// assemble returns the file trees of the sysext and the confext, with the
// confext absent when the extension has no files under /etc.
func assemble(recipe Recipe, entry Entry, directory string, sources map[string]string) (map[string]tree, error) {
	all := tree{}
	if err := all.addRootfs(filepath.Join(directory, RootfsDirectory)); err != nil {
		return nil, err
	}
	for _, install := range recipe.Install {
		member := entry.Expand(install.Path, Architecture)
		if err := all.addInstall(install.From, member, install.To, sources[install.From]); err != nil {
			return nil, err
		}
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("%s installs nothing: add install entries or files under %s/", RecipeFile, RootfsDirectory)
	}

	trees := map[string]tree{sysextClass: {}, confextClass: {}}
	for name, e := range all {
		class, err := classOf(name)
		if err != nil {
			return nil, err
		}
		trees[class][name] = e
	}
	architecture, err := extensionrecord.Architecture(Architecture)
	if err != nil {
		return nil, err
	}
	records := map[string]extensionrecord.Record{
		sysextClass:  extensionrecord.V3Sysext(RuntimeInterface, architecture, ABI),
		confextClass: extensionrecord.V3Confext(architecture, ABI),
	}
	images := map[string]extensionrecord.Class{sysextClass: extensionrecord.Sysext, confextClass: extensionrecord.Confext}
	for class, files := range trees {
		if class == confextClass && len(files) == 0 {
			delete(trees, class)
			continue
		}
		imageName := recipe.Name
		if class == confextClass {
			imageName += "-conf"
		}
		recordPath, err := extensionrecord.Path(images[class], imageName)
		if err != nil {
			return nil, err
		}
		content, err := records[class].Render()
		if err != nil {
			return nil, err
		}
		if err := files.add(recordPath, memoryFile(content, "the builder's release record")); err != nil {
			return nil, err
		}
		if err := files.complete(); err != nil {
			return nil, err
		}
	}
	return trees, nil
}

// memoryFile is a file whose contents are already in memory.
func memoryFile(content []byte, origin string) item {
	return item{mode: 0o644, size: int64(len(content)), origin: origin, open: func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(content)), nil
	}}
}

// writeLayout builds the images, packs the bundle and replaces layout with
// the result, returning the OCI manifest digest.
func writeLayout(ctx context.Context, mkfs, name string, entry Entry, trees map[string]tree, layout string) (string, error) {
	parent := filepath.Dir(layout)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	work, err := os.MkdirTemp(parent, ".build-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)

	request := systemextensionbundle.BuildRequest{
		Name:                       name,
		ArtifactVersion:            entry.Tag(),
		PayloadVersion:             entry.Version,
		Architecture:               Architecture,
		SupportedRuntimeInterfaces: []string{RuntimeInterface},
		CreatedAt:                  time.Unix(0, 0),
		Requires: []extensionfacts.Requirement{
			{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"` + ABI + `"`)},
		},
	}
	for _, image := range []struct {
		class, file, role string
	}{
		{sysextClass, name + ".raw", systemextensionbundle.SysextRole},
		{confextClass, name + "-conf.raw", systemextensionbundle.ConfextRole},
	} {
		files, ok := trees[image.class]
		if !ok {
			continue
		}
		var entries bytes.Buffer
		if err := files.writeTar(&entries); err != nil {
			return "", err
		}
		imagePath := filepath.Join(work, image.file)
		if err := extensionimage.MakeImage(ctx, mkfs, imagePath, &entries); err != nil {
			return "", err
		}
		request.Payloads = append(request.Payloads, systemextensionbundle.Input{
			Path: imagePath, Role: image.role, FileName: image.file,
		})
	}

	staged := filepath.Join(work, "layout")
	packed, _, err := systemextensionbundle.Export(ctx, staged, request, nil)
	if err != nil {
		return "", fmt.Errorf("pack %s: %w", path.Base(layout), err)
	}
	if err := os.RemoveAll(layout); err != nil {
		return "", err
	}
	if err := os.Rename(staged, layout); err != nil {
		return "", err
	}
	return packed.ManifestDigest, nil
}
