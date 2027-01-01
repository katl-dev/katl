package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/katl-dev/katl/internal/flavour"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
)

// writeFlavourTargetFacts writes the target facts asset of one flavour's
// release directory, which holds the published image metadata. The facts must
// describe the runtime of both the install and the upgrade image.
func writeFlavourTargetFacts(runtimeMetadata, dir, version, architecture, value string) error {
	value, err := flavour.Normalize(value)
	if err != nil {
		return err
	}
	facts, err := katlosimage.ReadRuntimeMetadataFacts(runtimeMetadata)
	if err != nil {
		return err
	}
	if facts == nil {
		return fmt.Errorf("%s has no target facts", runtimeMetadata)
	}
	for _, role := range []string{katlosimage.RoleInstall, katlosimage.RoleUpgrade} {
		name := publicationName(fmt.Sprintf("katlos-%s-%s-%s.squashfs.json", role, version, architecture), value)
		metadata, err := katlosimage.ReadArtifactMetadata(filepath.Join(dir, name), role)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if err := metadata.ValidateTargetFacts(*facts); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	document, err := katlosimage.NewReleaseTargetFacts(version, map[string]katlosimage.RuntimeTargetFacts{value: *facts})
	if err != nil {
		return err
	}
	data, err := document.Encode()
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, katlosimage.ReleaseTargetFactsName(version)), data, 0o644)
}

// releaseTargetFactsMerge joins the flavours' target facts assets, which share
// a name, into the release's one asset.
type releaseTargetFactsMerge map[string]katlosimage.ReleaseTargetFacts

func (m releaseTargetFactsMerge) add(file, version, name, source string) error {
	if source == "" {
		return fmt.Errorf("%s is listed in the checksums but not present", file)
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	document, err := katlosimage.DecodeReleaseTargetFacts(data, version)
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if _, ok := document.Flavours[name]; !ok || len(document.Flavours) != 1 {
		return fmt.Errorf("%s must hold the facts of %s alone", file, name)
	}
	if joined, ok := m[file]; ok {
		maps.Copy(document.Flavours, joined.Flavours)
	}
	m[file] = document
	return nil
}

// write puts each joined asset into output and records its digest in files.
func (m releaseTargetFactsMerge) write(output string, names []string, files map[string]releaseFile) error {
	for file, document := range m {
		for _, name := range names {
			if _, ok := document.Flavours[name]; !ok {
				return fmt.Errorf("%s is missing from flavour %s", file, name)
			}
		}
		data, err := document.Encode()
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(output, file), data, 0o644); err != nil {
			return err
		}
		digest := sha256.Sum256(data)
		files[file] = releaseFile{digest: hex.EncodeToString(digest[:])}
	}
	return nil
}
