package extensionbuild

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/sourcefetch"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// BuildRequest names what to build. Directory holds recipe.yaml, the optional
// rootfs directory and the build script. Sources, compiled files and layouts go
// under BuildDirectory.
type BuildRequest struct {
	Directory      string
	Version        string
	BuildDirectory string
	// SDK is the reference by digest of the SDK image that runs the build.
	// Build records it with the bundle.
	SDK string
	// Targets holds the targets that Build inspects the bundle against. Without
	// one it has only the base extension policy and refuses content that a
	// target's facts have to judge. The bundle's bytes do not depend on them.
	Targets []Target
}

// Target is the facts of one target, under the name that a refusal gives it.
type Target struct {
	Name  string
	Facts targetfacts.Facts
}

// Built describes a layout the builder wrote. Inspection accepted its bundle
// against BuildRequest.Targets, or without one against the base extension
// policy.
type Built struct {
	Name         string
	Version      string
	Revision     int
	Tag          string
	Architecture string
	Layout       string
	Contents
}

// buildTime is the creation time that the bundle, its SBOM and the SBOM's
// referrer record. It is fixed so that equal inputs build equal bytes.
var buildTime = time.Unix(0, 0).UTC()

// LayoutDirectory is where Build writes the layout for a recipe entry.
func LayoutDirectory(buildDirectory, name string, entry Entry) string {
	return filepath.Join(buildDirectory, "extensions", name, entry.Tag())
}

// ReadEntry reads the recipe in directory and selects the entry for version, as
// Recipe.Entry does.
func ReadEntry(directory, version string) (Recipe, Entry, error) {
	data, err := os.ReadFile(filepath.Join(directory, RecipeFile))
	if err != nil {
		return Recipe{}, Entry{}, err
	}
	recipe, err := ParseRecipe(data)
	if err != nil {
		return Recipe{}, Entry{}, err
	}
	entry, err := recipe.Entry(version)
	if err != nil {
		return Recipe{}, Entry{}, err
	}
	return recipe, entry, nil
}

// Build assembles the sysext, and the confext when the extension has files
// under /etc, from the fetched sources, the recipe's directory and what Compile
// installed, and writes the bundle as an OCI layout. The bundle declares the
// requirements and claims that inspection derives from the images, and content
// that inspection refuses on any of request.Targets writes no layout. The bundle also records the
// fingerprint of the extension's directory and request.SDK. Build needs
// mkfs.erofs, no privilege and no network, and it runs no recipe code.
func Build(ctx context.Context, request BuildRequest) (Built, error) {
	if request.SDK == "" {
		return Built{}, errors.New("build records the extension SDK image it runs in; pass --sdk with its reference by digest")
	}
	recipe, entry, files, err := fetched(request)
	if err != nil {
		return Built{}, err
	}
	mkfs, err := exec.LookPath("mkfs.erofs")
	if err != nil {
		return Built{}, errors.New("mkfs.erofs not found on PATH; install erofs-utils, for example with `nix shell nixpkgs#erofs-utils`")
	}

	trees, err := assemble(recipe, entry, request, files)
	if err != nil {
		return Built{}, err
	}
	fingerprint, err := Fingerprint(request.Directory, recipe, entry)
	if err != nil {
		return Built{}, err
	}
	if recipe.Build != nil {
		if err := compiledFrom(request, entry, fingerprint); err != nil {
			return Built{}, err
		}
	}

	layout := LayoutDirectory(request.BuildDirectory, recipe.Name, entry)
	built := Built{
		Name: recipe.Name, Version: entry.Version, Revision: entry.Revision, Tag: entry.Tag(),
		Architecture: Architecture, Layout: layout,
	}
	record := map[string]string{FingerprintAnnotation: fingerprint, SDKAnnotation: request.SDK}
	if err := writeLayout(ctx, mkfs, recipe, entry, trees, request.Targets, record, layout); err != nil {
		return Built{}, err
	}
	if built.Contents, err = ReadLayout(ctx, layout); err != nil {
		return Built{}, fmt.Errorf("read the built layout %s: %w", layout, err)
	}
	return built, nil
}

// readPinned reads the entry to build and refuses one with an unpinned source.
func readPinned(request BuildRequest) (Recipe, Entry, error) {
	recipe, entry, err := ReadEntry(request.Directory, request.Version)
	if err != nil {
		return Recipe{}, Entry{}, err
	}
	if err := entry.Pinned(); err != nil {
		return Recipe{}, Entry{}, fmt.Errorf("version %s: %w; run `katl-extension pin %s %s`", entry.Version, err, recipe.Name, entry.Version)
	}
	return recipe, entry, nil
}

// SourcesDirectory is where Fetch and PinFile keep every source, by its
// digest.
func SourcesDirectory(buildDirectory string) string {
	return filepath.Join(buildDirectory, "sources")
}

// InputsDirectory is where Stage leaves the sources of one entry and no other,
// for a sandbox to show Compile as its SourcesDirectory.
func InputsDirectory(buildDirectory, name string) string {
	return filepath.Join(buildDirectory, "inputs", name)
}

func sourceFile(buildDirectory string, source Source) string {
	return filepath.Join(SourcesDirectory(buildDirectory), source.SHA256)
}

// Fetch makes every source of every entry of the recipe in request.Directory
// available by digest under the build directory, through the one owner of
// pinned downloads, and reports each. It refuses a recipe with an unpinned
// source before downloading any, and runs no recipe code.
func Fetch(ctx context.Context, client *http.Client, request BuildRequest, progress io.Writer) error {
	data, err := os.ReadFile(filepath.Join(request.Directory, RecipeFile))
	if err != nil {
		return err
	}
	recipe, err := ParseRecipe(data)
	if err != nil {
		return err
	}
	var entries []Entry
	for _, version := range recipe.versionNames() {
		request.Version = version
		_, entry, err := readPinned(request)
		if err != nil {
			return err
		}
		entries = append(entries, entry)
	}

	if err := os.MkdirAll(SourcesDirectory(request.BuildDirectory), 0o755); err != nil {
		return err
	}
	for _, entry := range entries {
		for _, name := range entry.SourceNames() {
			source := entry.Sources[name]
			fmt.Fprintf(progress, "fetching %s %s source %s sha256:%s\n", recipe.Name, entry.Version, name, source.SHA256)
			destination := sourceFile(request.BuildDirectory, source)
			if err := sourcefetch.Fetch(ctx, client, entry.Expand(source.URL, Architecture), destination, source.SHA256, maxSourceBytes); err != nil {
				return fmt.Errorf("%s %s source %s: %w", recipe.Name, entry.Version, name, err)
			}
		}
	}
	return nil
}

// Stage puts the sources of one entry, which Fetch or PinFile left in the
// cache, into InputsDirectory. It makes no request.
func Stage(request BuildRequest) error {
	_, entry, files, err := fetched(request)
	if err != nil {
		return err
	}
	inputs := InputsDirectory(request.BuildDirectory, filepath.Base(request.Directory))
	if err := os.RemoveAll(inputs); err != nil {
		return err
	}
	if err := os.MkdirAll(inputs, 0o755); err != nil {
		return err
	}
	for _, name := range entry.SourceNames() {
		// Two names can pin the same content.
		if err := os.Link(files[name], filepath.Join(inputs, entry.Sources[name].SHA256)); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("source %s: %w", name, err)
		}
	}
	return nil
}

// fetched reads the entry and returns the cached file of each of its sources.
func fetched(request BuildRequest) (Recipe, Entry, map[string]string, error) {
	recipe, entry, err := readPinned(request)
	if err != nil {
		return Recipe{}, Entry{}, nil, err
	}
	files := make(map[string]string, len(entry.Sources))
	for _, name := range entry.SourceNames() {
		digest := entry.Sources[name].SHA256
		file := sourceFile(request.BuildDirectory, entry.Sources[name])
		if !sourcefetch.Verified(file, digest, maxSourceBytes) {
			return Recipe{}, Entry{}, nil, fmt.Errorf("source %s of %s %s (sha256:%s) is not fetched; run `katl-extension fetch %s`",
				name, recipe.Name, entry.Version, digest, filepath.Base(request.Directory))
		}
		files[name] = file
	}
	return recipe, entry, files, nil
}

// assemble returns the file trees of the sysext and the confext, with the
// confext absent when the extension has no files under /etc.
func assemble(recipe Recipe, entry Entry, request BuildRequest, sources map[string]string) (map[string]tree, error) {
	all := tree{}
	if err := all.addRootfs(filepath.Join(request.Directory, RootfsDirectory)); err != nil {
		return nil, err
	}
	if recipe.Build != nil {
		if err := all.addCompiled(recipe.Build, compiledEntry(request, entry)); err != nil {
			return nil, err
		}
	}
	for _, install := range recipe.Install {
		member := entry.Expand(install.Path, Architecture)
		if err := all.addInstall(install.From, member, install.To, sources[install.From]); err != nil {
			return nil, err
		}
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("%s installs nothing: add a build script, install entries or files under %s/", RecipeFile, RootfsDirectory)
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
		sysextClass:  extensionrecord.V3Sysext(RuntimeInterface, architecture, systemextensionbundle.ABI),
		confextClass: extensionrecord.V3Confext(architecture, systemextensionbundle.ABI),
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
// the result. record is the annotations of the bundle manifest, which the
// manifest digest covers.
func writeLayout(ctx context.Context, mkfs string, recipe Recipe, entry Entry, trees map[string]tree, targets []Target, record map[string]string, layout string) error {
	name := recipe.Name
	parent := filepath.Dir(layout)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	work, err := os.MkdirTemp(parent, ".build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	request := systemextensionbundle.BuildRequest{
		Name:                       name,
		ArtifactVersion:            entry.Tag(),
		PayloadVersion:             entry.Version,
		Architecture:               Architecture,
		SupportedRuntimeInterfaces: []string{RuntimeInterface},
		CreatedAt:                  buildTime,
		Requires: []extensionfacts.Requirement{
			{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"` + systemextensionbundle.ABI + `"`)},
		},
	}
	for _, unit := range recipe.ReplacesUnits {
		request.Claims = append(request.Claims, extensionfacts.Claim{Kind: extensionfacts.ReplacesUnitClaim, Name: unit})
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
			return err
		}
		imagePath := filepath.Join(work, image.file)
		if err := extensionimage.MakeImage(ctx, mkfs, imagePath, &entries); err != nil {
			return err
		}
		request.Payloads = append(request.Payloads, systemextensionbundle.Input{
			Path: imagePath, Role: image.role, FileName: image.file,
		})
	}

	if err := declare(&request, targets); err != nil {
		var missing *systemextensionbundle.TargetFactsError
		if errors.As(err, &missing) {
			return fmt.Errorf("%s %s cannot be built: it needs the target's %s: %w",
				name, entry.Tag(), strings.Join(missing.Missing, " and "), err)
		}
		return fmt.Errorf("%s %s cannot be an extension: %w", name, entry.Tag(), err)
	}

	staged := filepath.Join(work, "layout")
	packed, _, err := systemextensionbundle.Export(ctx, staged, request, record)
	if err != nil {
		return fmt.Errorf("pack %s: %w", path.Base(layout), err)
	}
	document, err := describe(name, entry, trees, packed.ManifestDigest)
	if err != nil {
		return fmt.Errorf("describe %s %s: %w", name, entry.Tag(), err)
	}
	sbom := payloadbundle.DescribeBytes(document, "sbom", systemextensionbundle.SBOMMediaType, name+".spdx.json")
	if _, err := payloadbundle.ExportReferrer(ctx, staged, packed.ManifestDigest, systemextensionbundle.SBOMMediaType, sbom, buildTime); err != nil {
		return fmt.Errorf("attach the SBOM of %s %s: %w", name, entry.Tag(), err)
	}
	if err := os.RemoveAll(layout); err != nil {
		return err
	}
	if err := os.Rename(staged, layout); err != nil {
		return err
	}
	return nil
}

// declare replaces the requirements and claims of request with those that
// inspection derives from its images, and returns inspection's error for the
// result on the first of targets that refuses it. What inspection derives does
// not depend on the target. Claims that the request already holds are the author's own, which
// inspection verifies and never derives, and they stay. The request must already require the ABI: inspection derives nothing
// from a bundle without requirements.
func declare(request *systemextensionbundle.BuildRequest, targets []Target) error {
	images := make(map[string]io.ReaderAt, len(request.Payloads))
	for _, payload := range request.Payloads {
		image, err := os.Open(payload.Path)
		if err != nil {
			return err
		}
		defer image.Close()
		images[payload.FileName] = image
	}
	if len(targets) == 0 {
		targets = []Target{{Facts: targetfacts.Facts{Policy: targetfacts.ExtensionPolicy()}}}
	}
	inspect := func(target Target) (extensionfacts.Record, error) {
		built, err := systemextensionbundle.Build(*request)
		if err != nil {
			return extensionfacts.Record{}, err
		}
		record, err := systemextensionbundle.Inspect(built.Bundle, images, target.Facts)
		if err != nil && target.Name != "" {
			err = fmt.Errorf("on %s: %w", target.Name, err)
		}
		return record, err
	}

	declared := request.Claims
	// The first pass refuses the request as understated. Only its record
	// matters, unless inspection stopped before deriving one.
	record, err := inspect(targets[0])
	if len(record.Requires) == 0 {
		return err
	}
	request.Requires, request.Claims = record.Requires, record.Claims
	// A claim that inspection refused stays, so that the second pass refuses it.
	for _, claim := range declared {
		if !slices.Contains(request.Claims, claim) {
			request.Claims = append(request.Claims, claim)
		}
	}

	for _, target := range targets {
		if _, err := inspect(target); err != nil {
			return err
		}
	}
	return nil
}
