package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/katl-dev/katl/internal/artifactpin"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/resourcetest"
)

type mkosiOutput struct {
	name string
	kind string
	file string
	// runtime marks the outputs a runtime-only run boots.
	runtime bool
}

// Fixed-name outputs share one list for pinning and provenance.
var mkosiOutputs = []mkosiOutput{
	{"installer-uki", "uki", "katl-installer.efi", false},
	{"installer-kernel", "linux-kernel", "katl-installer.vmlinuz", false},
	{"installer-initrd", "initrd", "katl-installer.initrd", false},
	{"installer-iso", "iso", "katl-installer.iso", false},
	{"runtime-uki", "uki", "katl-runtime.efi", true},
	{"runtime-root", "squashfs", "katl-runtime-root.squashfs", true},
	// The direct runtime boot reads the kernel and initrd beside the root.
	{"runtime-kernel", "linux-kernel", "katl-runtime-root.vmlinuz", true},
	{"runtime-initrd", "initrd", "katl-runtime-root.initrd", true},
	{"kubernetes-sysext", "sysext", "katl-kubernetes.raw", false},
	{"kubernetes-upgrade-sysext", "sysext", "katl-kubernetes-upgrade.raw", false},
	{"kubernetes-upgrade-source-sysext", "sysext", "katl-kubernetes-upgrade-source.raw", false},
	{"drbd-tools", "disk", "katl-vmtest-drbd-tools.raw", false},
}

var pinnedMkosiFiles = []string{
	"katl-installer.packages.tsv",
	"katl-runtime.packages.tsv",
}

// artifactSet selects what a run pins. A runtime-only run boots the runtime
// outputs alone, so the install image and the other outputs, which may be
// stale, stay out of its pin.
type artifactSet string

const (
	installArtifacts artifactSet = "install"
	runtimeArtifacts artifactSet = "runtime"
)

func (set artifactSet) outputs() []mkosiOutput {
	if set != runtimeArtifacts {
		return mkosiOutputs
	}
	return slices.DeleteFunc(slices.Clone(mkosiOutputs), func(output mkosiOutput) bool { return !output.runtime })
}

// pinMkosiOutputs binds the fixed outputs and the indexed install image to
// pinDir. The builder replaces directory entries, so a hard link keeps the bytes
// bound here after a later build replaces the directory entry. Where a hard
// link is not possible, a clone or a copy gives the run its own bytes.
//
// The pinned artifact index names the pinned files by absolute path.
func pinMkosiOutputs(mkosiDir, pinDir string, set artifactSet) error {
	if err := os.MkdirAll(pinDir, 0o755); err != nil {
		return fmt.Errorf("create pin directory: %w", err)
	}
	names := slices.Clone(pinnedMkosiFiles)
	for _, output := range set.outputs() {
		names = append(names, output.file, output.file+".json", output.file+".sha256")
	}
	if set == installArtifacts {
		katlos, err := findKatlOSImage(mkosiDir)
		if err != nil {
			return err
		}
		if katlos != "" {
			base := filepath.Base(katlos)
			names = append(names, base, base+".json", base+".sha256")
		}
	}
	for _, name := range names {
		if err := pinFile(filepath.Join(mkosiDir, name), filepath.Join(pinDir, name)); err != nil {
			return err
		}
	}
	return pinArtifactIndex(filepath.Join(mkosiDir, "artifacts.json"), pinDir)
}

func pinUpgradeImage(mkosiDir, pinDir, receipt string) (resourcetest.Artifact, error) {
	required := receipt != ""
	if !required {
		receipt = filepath.Join(mkosiDir, "katlos-upgrade.json")
	}
	data, err := os.ReadFile(receipt)
	if !required && errors.Is(err, fs.ErrNotExist) {
		return resourcetest.Artifact{}, nil
	}
	if err != nil {
		return resourcetest.Artifact{}, fmt.Errorf("read upgrade build metadata: %w", err)
	}
	// Decode the snapshot the pin keeps, with the reader the run's consumers
	// use, so the metadata that selects the image is the metadata they read.
	snapshot, err := os.CreateTemp(pinDir, ".katlos-upgrade-*.json")
	if err != nil {
		return resourcetest.Artifact{}, fmt.Errorf("create pinned upgrade metadata: %w", err)
	}
	defer os.Remove(snapshot.Name())
	if _, err := snapshot.Write(data); err != nil {
		snapshot.Close()
		return resourcetest.Artifact{}, fmt.Errorf("write pinned upgrade metadata: %w", err)
	}
	if err := snapshot.Close(); err != nil {
		return resourcetest.Artifact{}, fmt.Errorf("write pinned upgrade metadata: %w", err)
	}
	metadata, err := katlosimage.ReadArtifactMetadata(snapshot.Name(), katlosimage.RoleUpgrade)
	if err != nil {
		return resourcetest.Artifact{}, fmt.Errorf("read upgrade build metadata %s: %w", receipt, err)
	}

	source := filepath.Join(mkosiDir, metadata.Path)
	path := filepath.Join(pinDir, metadata.Path)
	if err := pinFile(source, path); err != nil {
		return resourcetest.Artifact{}, err
	}
	artifact, ok, err := artifactFromPath("katlos-upgrade-image", "squashfs", path)
	if err != nil {
		return resourcetest.Artifact{}, err
	}
	if !ok || artifact.Digest != metadata.SHA256 || artifact.SizeBytes != metadata.SizeBytes {
		return resourcetest.Artifact{}, fmt.Errorf("upgrade image %s is missing or differs from its build metadata; rebuild or rerun with the matching artifacts", source)
	}
	// Keep the metadata snapshot that selected the image even if the builder
	// has since replaced the build directory's sidecars.
	if err := os.Chmod(snapshot.Name(), 0o444); err != nil {
		return resourcetest.Artifact{}, fmt.Errorf("write pinned upgrade metadata: %w", err)
	}
	if err := os.Rename(snapshot.Name(), path+".json"); err != nil {
		return resourcetest.Artifact{}, fmt.Errorf("write pinned upgrade metadata: %w", err)
	}
	return artifact, nil
}

// pinFile binds src at dst. A missing src is not an error.
func pinFile(src, dst string) error {
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return artifactpin.Pin(src, dst)
}

// pinArtifactIndex writes the index with every file path rewritten to the
// pinned file. Index paths are relative to the checkout, so copying the index
// unchanged would send consumers back to the live build directory.
func pinArtifactIndex(src, pinDir string) error {
	data, err := os.ReadFile(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read mkosi artifact index: %w", err)
	}
	var index map[string]any
	if err := json.Unmarshal(data, &index); err != nil {
		return fmt.Errorf("decode mkosi artifact index: %w", err)
	}
	artifacts, _ := index["artifacts"].([]any)
	for _, entry := range artifacts {
		artifact, _ := entry.(map[string]any)
		for _, field := range []string{"path", "metadataPath", "checksumPath"} {
			if path, ok := artifact[field].(string); ok && path != "" {
				artifact[field] = filepath.Join(pinDir, filepath.Base(path))
			}
		}
	}
	data, err = json.MarshalIndent(index, "", "  ")
	if err != nil {
		return fmt.Errorf("encode pinned artifact index: %w", err)
	}
	return os.WriteFile(filepath.Join(pinDir, "artifacts.json"), append(data, '\n'), 0o444)
}

// verifyPinnedSidecars rejects a pin whose files do not match the digests their
// build recorded beside them. The expected digests come from the sidecars, which
// are pinned with the artifact, so a digest computed from the pinned bytes alone
// could not detect a mixed pin.
func verifyPinnedSidecars(artifacts []resourcetest.Artifact) error {
	for _, artifact := range artifacts {
		if err := artifactpin.VerifySidecars(artifact.Path, artifact.Digest); err != nil {
			return err
		}
	}
	return nil
}

// verifyPinnedIndex rejects a pin assembled across two builds. Files are bound
// one at a time, so a build that publishes between two of them would leave
// outputs the index does not describe.
func verifyPinnedIndex(pinDir string, artifacts []resourcetest.Artifact) error {
	data, err := os.ReadFile(filepath.Join(pinDir, "artifacts.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var index struct {
		Artifacts []struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
		} `json:"artifacts"`
	}
	if err := json.Unmarshal(data, &index); err != nil {
		return fmt.Errorf("decode pinned artifact index: %w", err)
	}
	for _, indexed := range index.Artifacts {
		for _, artifact := range artifacts {
			if indexed.SHA256 != "" && filepath.Base(artifact.Path) == filepath.Base(indexed.Path) && artifact.Digest != indexed.SHA256 {
				return fmt.Errorf("pinned %s has sha256 %s but the artifact index records %s: a build changed it while the run was pinning; rerun", filepath.Base(artifact.Path), artifact.Digest, indexed.SHA256)
			}
		}
	}
	return nil
}
