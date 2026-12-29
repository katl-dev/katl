package configapply

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/confext"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/systemdisk"
)

func volumeMountNativeEtcFiles(volumes []manifest.Volume, bindings []generation.VolumeBinding) ([]confext.NativeEtcFile, error) {
	bound := make(map[string]generation.VolumeBinding, len(bindings))
	for _, binding := range bindings {
		if _, exists := bound[binding.Name]; exists {
			return nil, fmt.Errorf("duplicate volume binding %q", binding.Name)
		}
		bound[binding.Name] = binding
	}
	requests := make([]generation.ExtraMountRequest, 0, len(volumes))
	for _, volume := range volumes {
		binding, ok := bound[volume.Name]
		if !ok {
			return nil, fmt.Errorf("volume %q has no generation-owned device binding", volume.Name)
		}
		delete(bound, volume.Name)
		source, err := disk.VolumeBindingMountSource(disk.VolumeBinding{Name: binding.Name, PartitionUUID: binding.PartitionUUID, FilesystemUUID: binding.FilesystemUUID})
		if err != nil {
			return nil, err
		}
		request := generation.ExtraMountRequest{
			Source:     source,
			Path:       "/var/mnt/" + volume.Name,
			Filesystem: volume.Filesystem,
		}
		if volume.Encrypted() {
			request.Mapping = disk.VolumeMapping(volume.Name)
		}
		requests = append(requests, request)
	}
	return VolumeEtcFiles(requests)
}

// VolumeEtcFiles renders the generated /etc files of a generation's volumes:
// their mount units, the target that wants them, and how the encrypted ones
// are unlocked.
func VolumeEtcFiles(requests []generation.ExtraMountRequest) ([]confext.NativeEtcFile, error) {
	units, _, err := generation.RenderExtraMounts(requests)
	if err != nil {
		return nil, err
	}
	crypttab, err := generation.RenderVolumeCrypttab(requests)
	if err != nil {
		return nil, err
	}
	files := make([]confext.NativeEtcFile, 0, len(units)+2)
	unitNames := make([]string, 0, len(units))
	for _, unit := range units {
		files = append(files, confext.NativeEtcFile{
			Path: filepath.ToSlash(filepath.Join("/etc/systemd/system", unit.Name)), Content: unit.Content, Mode: 0o644,
		})
		unitNames = append(unitNames, unit.Name)
	}
	if len(unitNames) > 0 {
		files = append(files, confext.NativeEtcFile{
			Path: "/etc/systemd/system/katl-volumes.target.d/50-mounts.conf",
			Content: strings.Join([]string{
				"[Unit]",
				"Requires=" + strings.Join(unitNames, " "),
				"After=" + strings.Join(unitNames, " "),
				"",
			}, "\n"),
			Mode: 0o644,
		})
	}
	if crypttab != "" {
		files = append(files, confext.NativeEtcFile{Path: systemdisk.VolumeCrypttab, Content: crypttab, Mode: 0o644})
	}
	return files, nil
}
