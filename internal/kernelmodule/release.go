package kernelmodule

import (
	"fmt"
	"io"
	"os"

	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
)

func validateExtensionRelease(root, imageName, version, runtimeInterface, architecture string) error {
	data, err := readExtensionRelease(root, imageName)
	if err != nil {
		return err
	}
	record, err := extensionrecord.Parse(data)
	if err != nil {
		return fmt.Errorf("extension %q %w", imageName, err)
	}
	host := extensionrecord.Host{Version: version, RuntimeInterface: runtimeInterface, Architecture: architecture}
	if err := record.MatchSysext(host); err != nil {
		return fmt.Errorf("extension %q %w", imageName, err)
	}
	return nil
}

func readExtensionRelease(root, imageName string) ([]byte, error) {
	name, err := extensionrecord.ImageName(imageName)
	if err != nil {
		return nil, err
	}
	path, err := extensionrecord.Path(extensionrecord.Sysext, name)
	if err != nil {
		return nil, err
	}
	directory, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	file, err := directory.Open(path)
	if err != nil {
		return nil, fmt.Errorf("extension %q release metadata: %w", imageName, err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, extensionimage.MaxMetadataBytes+1))
	if err != nil {
		return nil, fmt.Errorf("extension %q release metadata: %w", imageName, err)
	}
	if len(data) > extensionimage.MaxMetadataBytes {
		return nil, fmt.Errorf("extension %q release metadata exceeds %d bytes", imageName, extensionimage.MaxMetadataBytes)
	}
	return data, nil
}
