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

// ActivateKubernetes mounts the Kubernetes payload ref, at its own directory and
// at the stable path that the base image links into. Any other payload is
// detached lazily, so that programs still running from it keep it until they
// exit. It does not reload the service manager or restart the kubelet.
// Repeating it changes nothing.
func ActivateKubernetes(ctx context.Context, root string, ref generation.ExtensionRef, commands imagemount.CommandRunner) error {
	extension := generation.MountedExtension{ID: generation.KubernetesExtensionName, Ref: ref}
	mount := MountPoint(extension)
	if err := mountImage(ctx, root, ref, mount, commands); err != nil {
		return err
	}
	units := kubernetesEntries()
	if err := os.MkdirAll(filepath.Join(root, unitDir), 0o755); err != nil {
		return err
	}
	if err := copyUnits(root, filepath.Join(root, mount), units); err != nil {
		return err
	}
	if err := recordImage(root, mount, ref.Path); err != nil {
		return err
	}
	if err := mountPayload(ctx, root, mount, commands); err != nil {
		return err
	}
	return detachSuperseded(root, extension, commands)
}

// kubernetesEntries returns the units the payload provides. It also holds
// packaging files and units that the node must not run, so only the named units
// are provided.
func kubernetesEntries() entries {
	var units entries
	for _, unit := range kubernetesrelease.Units {
		name := strings.TrimPrefix(unit, imageUnitDir+"/")
		if dir := path.Dir(name); dir != "." {
			units.unitDirs = append(units.unitDirs, dir)
		}
		units.unitFiles = append(units.unitFiles, name)
	}
	return units
}

// MountKubernetes mounts the Kubernetes payload ref without switching the node
// to it, so that its programs can run first, and returns the root-relative
// mount point. A later ActivateKubernetes of ref uses the same mount, and
// ReleaseKubernetes removes it if the node does not switch.
func MountKubernetes(ctx context.Context, root string, ref generation.ExtensionRef, commands imagemount.CommandRunner) (string, error) {
	mount := kubernetesMountPoint(ref)
	return mount, mountImage(ctx, root, ref, mount, commands)
}

// ReleaseKubernetes unmounts the Kubernetes payload ref unless the node runs
// from it. It is safe after a MountKubernetes that failed.
func ReleaseKubernetes(root string, ref generation.ExtensionRef, commands imagemount.CommandRunner) error {
	mount := kubernetesMountPoint(ref)
	if holds, err := holdsPayload(root, mount); err != nil || holds {
		return err
	}
	target := filepath.Join(root, mount)
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := imagemount.DissectUnmount(commands, target); err != nil {
		return err
	}
	if err := forgetImage(root, mount); err != nil {
		return err
	}
	return os.Remove(target)
}

func kubernetesMountPoint(ref generation.ExtensionRef) string {
	return MountPoint(generation.MountedExtension{ID: generation.KubernetesExtensionName, Ref: ref})
}

// mountPayload binds the payload at mount onto the stable path. The stable path
// is a mount and not a link, and its directory is never removed: a process with a
// private copy of the host's mounts, such as a pod holding the host root, cannot
// see a mount made after its copy, so a link would lead it to an empty
// directory. It keeps the payload it copied instead.
func mountPayload(ctx context.Context, root, mount string, commands imagemount.CommandRunner) error {
	holds, err := holdsPayload(root, mount)
	if err != nil || holds {
		return err
	}
	stable := filepath.Join(root, kubernetesrelease.MountedPayload)
	if err := os.MkdirAll(stable, 0o755); err != nil {
		return err
	}
	// Detach first: a mount stacked on the shared payload would also appear on
	// the mount it was bound from.
	if err := imagemount.DissectDetach(commands, stable); err != nil {
		return err
	}
	// A bind keeps the read-only, nodev and nosuid options of its source.
	return commands.Run(ctx, "mount", "--bind", filepath.Join(root, mount), stable)
}

// holdsPayload reports whether the stable path holds the payload mounted at
// mount.
func holdsPayload(root, mount string) (bool, error) {
	stable, mounted, err := readMount(root, kubernetesrelease.MountedPayload)
	if err != nil || !mounted {
		return false, err
	}
	payload, mounted, err := readMount(root, mount)
	return mounted && payload.source == stable.source, err
}

// keepsOtherPayload reports whether the node already runs from another payload
// than ref. Only a live operation puts one there after boot.
func keepsOtherPayload(root string, ref generation.ExtensionRef) (bool, error) {
	_, mounted, err := readMount(root, kubernetesrelease.MountedPayload)
	if err != nil || !mounted {
		return false, err
	}
	holds, err := holdsPayload(root, kubernetesMountPoint(ref))
	return !holds, err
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
		superseded := current
		superseded.Ref.SHA256 = mount.Name()
		if err := Detach(root, superseded, commands); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(dir, mount.Name())); err != nil {
			return err
		}
	}
	return nil
}
