package extensionmount

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/imagemount"
	"github.com/katl-dev/katl/internal/kubernetesrelease"
)

// ActivateKubernetes mounts the Kubernetes payload ref and points the base
// image's payload link at it. Any other payload is detached lazily, so that
// programs still running from it keep it until they exit. It does not reload
// the service manager or restart the kubelet. Repeating it changes nothing.
func ActivateKubernetes(ctx context.Context, root string, ref generation.ExtensionRef, commands imagemount.CommandRunner) error {
	extension := generation.MountedExtension{ID: generation.KubernetesExtensionName, Ref: ref}
	mount := MountPoint(extension)
	if err := mountImage(ctx, root, ref, mount, commands); err != nil {
		return err
	}
	// The payload also holds packaging files and units that the node must not
	// run, so only the named units are provided.
	var units entries
	for _, unit := range kubernetesrelease.Units {
		name := strings.TrimPrefix(unit, imageUnitDir+"/")
		if dir := path.Dir(name); dir != "." {
			units.unitDirs = append(units.unitDirs, dir)
		}
		units.unitFiles = append(units.unitFiles, name)
	}
	if err := os.MkdirAll(filepath.Join(root, unitDir), 0o755); err != nil {
		return err
	}
	if err := copyUnits(root, filepath.Join(root, mount), units); err != nil {
		return err
	}
	if err := replaceLink(filepath.Join(root, kubernetesrelease.MountedPayload), mount); err != nil {
		return err
	}
	return detachSuperseded(root, extension, commands)
}

// keepsOtherPayload reports whether the node already runs from another payload
// than ref. Only a live operation puts one there after boot.
func keepsOtherPayload(root string, ref generation.ExtensionRef) (bool, error) {
	target, err := os.Readlink(filepath.Join(root, kubernetesrelease.MountedPayload))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return target != MountPoint(generation.MountedExtension{ID: generation.KubernetesExtensionName, Ref: ref}), nil
}

func detachSuperseded(root string, current generation.MountedExtension, commands imagemount.CommandRunner) error {
	dir := filepath.Join(root, mountRoot, current.ID)
	mounts, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, mount := range mounts {
		if mount.Name() == current.Ref.SHA256 {
			continue
		}
		target := filepath.Join(dir, mount.Name())
		if err := imagemount.DissectDetach(commands, target); err != nil {
			return err
		}
		if err := os.Remove(target); err != nil {
			return err
		}
	}
	return nil
}
