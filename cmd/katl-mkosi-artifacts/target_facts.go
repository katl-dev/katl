package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/targetfacts"
)

func runPrepareRuntimeTargetFacts(args []string, cfg config) error {
	if len(args) == 0 {
		return fmt.Errorf("prepare-runtime-target-facts requires ROOT [EXCLUDED_PATH...]")
	}
	root := args[0]
	archive := filepath.Join(filepath.Dir(cfg.RuntimeRoot), kernelInputsFile)
	inputs, err := readKernelInputs(archive)
	if err != nil {
		return err
	}
	configSource := filepath.Join(kernelInputSource(inputs.Target.Release), ".config")
	command := exec.Command("tar", "--extract", "--to-stdout", "--file", archive, configSource)
	command.Stderr = os.Stderr
	data, err := command.Output()
	if err != nil {
		return fmt.Errorf("read retained kernel config: %w", err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != inputs.ConfigSHA256 {
		return fmt.Errorf("retained kernel config does not match the exported digest")
	}
	record := filepath.Join(root, targetfacts.RecordPath)
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, targetfacts.KernelConfigPath), data, 0o644); err != nil {
		return err
	}
	// The inventory includes the record itself. Its type is known before its
	// contents are measured, so create the entry before walking the tree.
	if err := os.WriteFile(record, nil, 0o644); err != nil {
		return err
	}
	facts, err := targetfacts.Measure(root, args[1:]...)
	if err != nil {
		return err
	}
	if facts.Kernel.Release != inputs.Target.Release {
		return fmt.Errorf("target facts: runtime kernel release disagrees with the retained kernel inputs")
	}
	return writeJSON(record, facts, cfg.RepoRoot)
}

func readPackedTargetFacts(artifact string) (targetfacts.Facts, error) {
	cmd := exec.Command("unsquashfs", "-cat", artifact, targetfacts.RecordPath)
	cmd.Stderr = os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return targetfacts.Facts{}, fmt.Errorf("read target facts from %s: %w", artifact, err)
	}
	return targetfacts.Decode(data)
}

func runCheckRuntimeTargetFacts(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("check-runtime-target-facts requires ROOT RUNTIME_METADATA")
	}
	root, metadataPath := args[0], args[1]
	shipped, err := targetfacts.Read(root)
	if err != nil {
		return err
	}
	measured, err := targetfacts.Measure(root)
	if err != nil {
		return err
	}
	if err := targetfacts.Compare(shipped, measured); err != nil {
		return err
	}
	metadata, err := katlosimage.ReadRuntimeMetadataFacts(metadataPath)
	if err != nil {
		return err
	}
	if metadata == nil {
		return fmt.Errorf("runtime metadata is missing target facts")
	}
	return targetfacts.Compare(metadata.Facts, shipped)
}

func runCheckImageTargetFacts(args []string) error {
	if len(args) != 4 {
		return fmt.Errorf("check-image-target-facts requires ROLE IMAGE_METADATA RUNTIME RUNTIME_METADATA")
	}
	role, imageMetadata, runtimeArtifact, runtimeMetadata := args[0], args[1], args[2], args[3]
	image, err := katlosimage.ReadArtifactMetadata(imageMetadata, role)
	if err != nil {
		return err
	}
	embedded, err := katlosimage.ReadRuntimeMetadataFacts(runtimeMetadata)
	if err != nil {
		return err
	}
	if embedded == nil {
		return fmt.Errorf("KatlOS %s image is missing target facts", role)
	}
	_, digest, err := fileInfo(runtimeArtifact)
	if err != nil {
		return err
	}
	shipped, err := readPackedTargetFacts(runtimeArtifact)
	if err != nil {
		return err
	}
	if err := embedded.Validate(digest, image.Architecture, image.Flavour); err != nil {
		return err
	}
	if image.ExtensionRelease == nil || embedded.Facts.Kernel.Release != image.ExtensionRelease.Target.Kernel.Release ||
		digest != image.ExtensionRelease.Target.Kernel.RuntimeSHA256 {
		return fmt.Errorf("target facts: runtime digest or kernel release does not match the image target")
	}
	return targetfacts.Compare(embedded.Facts, shipped)
}
