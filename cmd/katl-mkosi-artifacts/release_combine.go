package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/flavour"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/releasebundle"
	"github.com/katl-dev/katl/internal/releaseextensions"
)

type releaseFile struct {
	digest string
	source string
	mode   os.FileMode
}

func combineRelease(cwd, output string, specs []string, metadataOnly bool) error {
	output = absPath(cwd, output)
	entries, err := os.ReadDir(output)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("combine output is not empty: %s", output)
	}

	var names []string
	files := make(map[string]releaseFile)
	targetFacts := make(releaseTargetFactsMerge)
	for _, spec := range specs {
		name, dir, ok := strings.Cut(spec, "=")
		if !ok || name == "" || dir == "" {
			return fmt.Errorf("expected FLAVOUR=DIR, got %q", spec)
		}
		name, err := flavour.Normalize(name)
		if err != nil {
			return err
		}
		names = append(names, name)
		input, err := readReleaseFiles(absPath(cwd, dir), metadataOnly)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for _, file := range slices.Sorted(maps.Keys(input)) {
			asset := input[file]
			if version, ok := katlosimage.ReleaseTargetFactsVersion(file); ok {
				if err := targetFacts.add(file, version, name, asset.source); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				files[file] = releaseFile{}
				continue
			}
			if previous, exists := files[file]; exists {
				// The combined notes are rendered from the first flavour's copy.
				if file != releasebundle.NotesName && previous.digest != asset.digest {
					return fmt.Errorf("%s differs between flavours (at %s)", file, name)
				}
				continue
			}
			files[file] = asset
		}
	}

	if err := os.MkdirAll(output, 0o755); err != nil {
		return err
	}
	if err := targetFacts.write(output, names, files); err != nil {
		return err
	}
	filenames := slices.Sorted(maps.Keys(files))
	for _, name := range filenames {
		asset := files[name]
		if asset.source == "" {
			continue
		}
		if err := releaseextensions.CopyRegular(asset.source, filepath.Join(output, name), asset.mode); err != nil {
			return err
		}
	}
	if err := writeReleaseComponents(output, names); err != nil {
		return err
	}

	// The flavour checksums cover every output except the regenerated notes.
	notesDigest, err := releaseextensions.SHA256(filepath.Join(output, releasebundle.NotesName))
	if err != nil {
		return err
	}
	var checksums strings.Builder
	for _, name := range filenames {
		digest := files[name].digest
		if name == releasebundle.NotesName {
			digest = notesDigest
		}
		fmt.Fprintf(&checksums, "%s  %s\n", digest, name)
	}
	if err := os.WriteFile(filepath.Join(output, releasebundle.ChecksumsName), []byte(checksums.String()), 0o644); err != nil {
		return err
	}
	if metadataOnly {
		return nil
	}
	_, err = releasebundle.VerifyChecksums(output)
	return err
}

func readReleaseFiles(dir string, metadataOnly bool) (map[string]releaseFile, error) {
	files := make(map[string]releaseFile)
	if metadataOnly {
		path := filepath.Join(dir, releasebundle.ChecksumsName)
		sums, err := releasebundle.ReadChecksums(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		for name, digest := range sums {
			files[name] = releaseFile{digest: digest}
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == releasebundle.ChecksumsName || strings.HasPrefix(name, ".") || !entry.Type().IsRegular() {
			continue
		}
		source := filepath.Join(dir, name)
		digest, err := releaseextensions.SHA256(source)
		if err != nil {
			return nil, err
		}
		if metadataOnly && files[name].digest != digest {
			return nil, fmt.Errorf("%s does not match %s", source, releasebundle.ChecksumsName)
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		files[name] = releaseFile{digest: digest, source: source, mode: info.Mode().Perm()}
	}
	return files, nil
}
