package kernelmodule

import (
	"fmt"
	"os"

	"github.com/katl-dev/katl/internal/extensionrecord"
)

func validateExtensionRelease(root, imageName, version, runtimeInterface, architecture string) error {
	name, err := extensionrecord.ImageName(imageName)
	if err != nil {
		return err
	}
	path, err := extensionrecord.Path(extensionrecord.Sysext, name)
	if err != nil {
		return err
	}
	directory, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer directory.Close()
	data, err := directory.ReadFile(path)
	if err != nil {
		return fmt.Errorf("extension %q release metadata: %w", imageName, err)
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
