package katlosimage

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"strings"

	"github.com/katl-dev/katl/internal/installer/manifest"
)

// IndexPath is where a KatlOS image holds its component index.
const IndexPath = "katlos/image.json"

// ReadMember reads one file of a squashfs image without privilege or
// unpacking. A member the image does not hold is fs.ErrNotExist.
func ReadMember(image, member string) ([]byte, error) {
	var stderr bytes.Buffer
	command := exec.Command("unsquashfs", "-cat", image, member)
	command.Stderr = &stderr
	data, err := command.Output()
	if err == nil {
		return data, nil
	}
	detail := strings.TrimSpace(stderr.String())
	// unsquashfs exits alike for a missing member and for other refusals, so
	// only its message tells them apart.
	if strings.Contains(detail, "no matches for") {
		return nil, fmt.Errorf("read %s from %s: %w", member, image, fs.ErrNotExist)
	}
	if detail != "" {
		return nil, fmt.Errorf("read %s from %s: %w: %s", member, image, err, detail)
	}
	return nil, fmt.Errorf("read %s from %s: %w", member, image, err)
}

// ReadImageIndex reads the component index of a KatlOS image file without
// validating it.
func ReadImageIndex(image string) (Index, error) {
	data, err := ReadMember(image, IndexPath)
	if err != nil {
		return Index{}, err
	}
	return decodeIndex(bytes.NewReader(data))
}

// ReadImageTargetFacts reads the target an install or upgrade image describes,
// without unpacking it or verifying its component contents. The facts are nil
// for images produced before target facts were shipped.
func ReadImageTargetFacts(image string) (Index, *RuntimeTargetFacts, error) {
	index, err := ReadImageIndex(image)
	if err != nil {
		return Index{}, nil, err
	}
	release, err := ReadMember(image, ExtensionReleasePath)
	switch {
	case err == nil:
		if err := addExtensionRelease(&index, release); err != nil {
			return Index{}, nil, err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return Index{}, nil, fmt.Errorf("read KatlOS extension release: %w", err)
	}

	// Both lifecycle roles describe the same target. Any other role is refused
	// as not an install image.
	expected := manifest.KatlosImage{Role: RoleInstall}
	if index.ImageRole == RoleUpgrade {
		expected.Role = RoleUpgrade
	}
	if err := validateIndex(index, expected); err != nil {
		return Index{}, nil, err
	}
	byRole := make(map[string]Component, len(index.Components))
	for _, component := range index.Components {
		if err := addComponent(byRole, component); err != nil {
			return Index{}, nil, err
		}
	}
	runtime, err := required(byRole, ComponentRuntimeRoot)
	if err != nil {
		return Index{}, nil, err
	}
	if err := validateExtensionRelease(index, runtime); err != nil {
		return Index{}, nil, err
	}

	metadata, err := ReadMember(image, RuntimeMetadataPath)
	if errors.Is(err, fs.ErrNotExist) {
		return index, nil, nil
	}
	if err != nil {
		return Index{}, nil, err
	}
	facts, err := boundTargetFacts(metadata, index, runtime.SHA256)
	if err != nil {
		return Index{}, nil, err
	}
	return index, facts, nil
}
