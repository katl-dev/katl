// Package extensionmount owns the mounted activation of ADR-022: it mounts each
// mounted extension of a generation read-only, links its private prefix into
// that mount, and provides and withdraws its named entries, including the masks
// of the base units it replaces. generation decides which extensions are
// mounted.
package extensionmount

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/imagemount"
	"github.com/katl-dev/katl/internal/kubernetesrelease"
)

const (
	mountRoot = "/run/katl/extensions"
	// The base image links /opt/katl and /usr/local/bin to these two.
	prefixDir  = "/run/katl/prefixes"
	commandDir = "/run/katl/bin"
	// Units are copied here because the service manager cannot load a linked
	// unit file that is on a later mount.
	unitDir = "/run/systemd/system"

	imageCommandDir = "usr/bin"
	imageUnitDir    = "usr/lib/systemd/system"
	imageReleaseDir = "usr/lib/extension-release.d"
	// maskTarget is what systemd reads a unit linked to as masked.
	maskTarget = "/dev/null"
)

// Activate mounts the mounted extensions of generation id and provides their
// prefixes and entries. It does not reload the service manager. Repeating it
// for the same generation changes nothing.
func Activate(ctx context.Context, root, id string, commands imagemount.CommandRunner) error {
	return activateGeneration(ctx, root, id, func(generation.MountedExtension) (bool, error) { return true, nil }, commands)
}

// ActivateExtensions is Activate for the extensions named by ids alone. A live
// change uses it, so that it does not move an extension it does not change.
func ActivateExtensions(ctx context.Context, root, id string, ids []string, commands imagemount.CommandRunner) error {
	return activateGeneration(ctx, root, id, func(extension generation.MountedExtension) (bool, error) {
		return slices.Contains(ids, extension.ID), nil
	}, commands)
}

// ActivateBooted is Activate for the generation the kernel booted. It can run
// again after a live operation, so it leaves a Kubernetes payload that
// replaced the booted one in place.
func ActivateBooted(ctx context.Context, root, id string, commands imagemount.CommandRunner) error {
	return activateGeneration(ctx, root, id, func(extension generation.MountedExtension) (bool, error) {
		if extension.ID != generation.KubernetesExtensionName {
			return true, nil
		}
		kept, err := keepsOtherPayload(root, extension.Ref)
		return !kept, err
	}, commands)
}

func activateGeneration(ctx context.Context, root, id string, include func(generation.MountedExtension) (bool, error), commands imagemount.CommandRunner) error {
	spec, _, err := generation.ReadGeneration(root, id)
	if err != nil {
		return err
	}
	mounted, err := generation.MountedExtensions(root, id, spec.Sysexts)
	if err != nil {
		return err
	}

	// The base links must resolve even when nothing is mounted.
	for _, dir := range []string{prefixDir, commandDir, unitDir} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			return err
		}
	}
	for _, extension := range mounted {
		included, err := include(extension)
		if err != nil {
			return err
		}
		if !included {
			continue
		}
		if err := activate(ctx, root, extension, commands); err != nil {
			return fmt.Errorf("mount extension %s: %w", extension.ID, err)
		}
	}
	return nil
}

// Active reports whether extension is mounted at its recorded digest, the base
// units it replaces are masked and the link to its
// prefix or payload leads into that mount.
func Active(root string, extension generation.MountedExtension) (bool, error) {
	mount := MountPoint(extension)
	if _, mounted, err := mountOptions(root, mount); err != nil || !mounted {
		return false, err
	}
	for _, unit := range extension.ReplacedUnits {
		// Anything but the mask, a unit file included, leaves the unit loadable.
		target, err := os.Readlink(filepath.Join(root, unitDir, unit))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EINVAL) {
			return false, nil
		}
		if err != nil || target != maskTarget {
			return false, err
		}
	}
	if extension.ID == generation.KubernetesExtensionName {
		target, err := os.Readlink(filepath.Join(root, kubernetesrelease.MountedPayload))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return target == mount, err
	}
	private := path.Join(mount, extensionrecord.Prefix(extension.ID))
	if _, err := os.Stat(filepath.Join(root, private)); errors.Is(err, os.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	target, err := os.Readlink(filepath.Join(root, prefixDir, extension.ID))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return target == private, err
}

// MountPoint returns the root-relative directory that extension is mounted at.
func MountPoint(extension generation.MountedExtension) string {
	return path.Join(mountRoot, extension.ID, extension.Ref.SHA256)
}

// Withdrawal is what replacing one image of an extension with another, or
// removing the extension, takes away. It stops nothing: the caller stops Units
// and then calls Remove, while the service manager can still load them.
type Withdrawal struct {
	// Units are the provided units that will be removed. A template is listed
	// by its own name, and any instances of it are the units to stop.
	Units []string

	root           string
	commands       map[string]string
	files, dirs    []string
	masks          []string
	prefix, target string
}

// PlanWithdrawal returns what previous provides and next does not keep, so that
// activating next after Remove leaves only its own entries. A nil next removes
// the extension. Files that the extension did not provide, such as an
// operator's drop-ins, are not part of it.
//
// It mounts both images and fails if next cannot be provided, changing no entry.
func PlanWithdrawal(ctx context.Context, root string, previous generation.MountedExtension, next *generation.MountedExtension, commands imagemount.CommandRunner) (Withdrawal, error) {
	old, err := mountEntries(ctx, root, previous, commands)
	if err != nil {
		return Withdrawal{}, err
	}
	var kept entries
	var keepsPrefix bool
	if next != nil {
		if kept, err = mountEntries(ctx, root, *next, commands); err != nil {
			return Withdrawal{}, err
		}
		_, err = os.Stat(filepath.Join(root, MountPoint(*next), extensionrecord.Prefix(next.ID)))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return Withdrawal{}, err
		}
		keepsPrefix = err == nil
	}

	withdrawal := Withdrawal{root: root, commands: map[string]string{}}
	for _, name := range old.unitFiles {
		if slices.Contains(kept.unitFiles, name) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(root, unitDir, name)); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return Withdrawal{}, err
		}
		withdrawal.files = append(withdrawal.files, name)
		// A file in a subdirectory is a drop-in, not a unit.
		if !strings.Contains(name, "/") {
			withdrawal.Units = append(withdrawal.Units, name)
		}
	}
	for name, target := range old.commands {
		if kept.commands[name] != target {
			withdrawal.commands[name] = target
		}
	}
	// The base unit starts again only when the caller starts it.
	for _, unit := range previous.ReplacedUnits {
		if next == nil || !slices.Contains(next.ReplacedUnits, unit) {
			withdrawal.masks = append(withdrawal.masks, unit)
		}
	}
	for _, name := range old.unitDirs {
		if !slices.Contains(kept.unitDirs, name) {
			withdrawal.dirs = append(withdrawal.dirs, name)
		}
	}
	if !keepsPrefix {
		withdrawal.prefix = filepath.Join(root, prefixDir, previous.ID)
		withdrawal.target = path.Join(MountPoint(previous), extensionrecord.Prefix(previous.ID))
	}
	return withdrawal, nil
}

// Remove removes the withdrawn entries. It does not reload the service manager,
// and can be repeated after an interruption.
func (w Withdrawal) Remove() error {
	for name, target := range w.commands {
		if err := removeLink(filepath.Join(w.root, commandDir, name), target); err != nil {
			return err
		}
	}
	for _, name := range w.files {
		if err := os.Remove(filepath.Join(w.root, unitDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// Deepest first. A directory that holds anything else stays.
	for _, name := range slices.Backward(w.dirs) {
		err := os.Remove(filepath.Join(w.root, unitDir, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) {
			return err
		}
	}
	for _, unit := range w.masks {
		if err := removeLink(filepath.Join(w.root, unitDir, unit), maskTarget); err != nil {
			return err
		}
	}
	if w.prefix == "" {
		return nil
	}
	return removeLink(w.prefix, w.target)
}

// removeLink removes link if it still leads to target.
func removeLink(link, target string) error {
	existing, err := os.Readlink(link)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if existing != target {
		return nil
	}
	return os.Remove(link)
}

// entries are the named entries of one mounted image.
type entries struct {
	// commands maps each command name to the prefix path its link points at.
	commands map[string]string
	// unitFiles and unitDirs are relative to the unit directory, each directory
	// after its parent.
	unitFiles, unitDirs []string
}

func mountEntries(ctx context.Context, root string, extension generation.MountedExtension, commands imagemount.CommandRunner) (entries, error) {
	mount := MountPoint(extension)
	if err := mountImage(ctx, root, extension.Ref, mount, commands); err != nil {
		return entries{}, err
	}
	content := filepath.Join(root, mount)
	// Refuse before providing anything: an entry that nothing provides would
	// otherwise be silently absent from the node.
	if err := checkProvided(content, extension.ID); err != nil {
		return entries{}, err
	}
	provided, err := unitEntries(content)
	if err != nil {
		return entries{}, err
	}
	provided.commands, err = commandEntries(content, extension.ID)
	return provided, err
}

func activate(ctx context.Context, root string, extension generation.MountedExtension, commands imagemount.CommandRunner) error {
	if extension.ID == generation.KubernetesExtensionName {
		return ActivateKubernetes(ctx, root, extension.Ref, commands)
	}
	provided, err := mountEntries(ctx, root, extension, commands)
	if err != nil {
		return err
	}
	mount := MountPoint(extension)
	if err := linkPrefix(root, extension.ID, mount); err != nil {
		return err
	}
	if err := maskUnits(root, extension.ReplacedUnits); err != nil {
		return err
	}
	if err := linkCommands(root, provided.commands); err != nil {
		return err
	}
	return copyUnits(root, filepath.Join(root, mount), provided)
}

func mountImage(ctx context.Context, root string, ref generation.ExtensionRef, mount string, commands imagemount.CommandRunner) error {
	_, mounted, err := mountOptions(root, mount)
	if err != nil {
		return err
	}
	target := filepath.Join(root, mount)
	if !mounted {
		image := filepath.Join(root, ref.Path)
		// The process that mounts an image verifies it, so nothing is mounted on
		// another process's check.
		if err := generation.VerifyFileSHA256(image, ref.SHA256); err != nil {
			return fmt.Errorf("verify image: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := imagemount.DissectMount(ctx, commands, image, target); err != nil {
			return err
		}
	}
	// systemd-dissect does not restrict devices or set-user-ID programs.
	if err := commands.Run(ctx, "mount", "-o", "remount,bind,ro,nodev,nosuid", target); err != nil {
		return err
	}
	options, mounted, err := mountOptions(root, mount)
	if err != nil {
		return err
	}
	for _, option := range []string{"ro", "nodev", "nosuid"} {
		if !mounted || !slices.Contains(options, option) {
			return fmt.Errorf("mount %s is not %s", mount, option)
		}
	}
	return nil
}

// mountOptions returns the per-mount options of the topmost mount at mount,
// which contains no characters that mountinfo escapes.
func mountOptions(root, mount string) ([]string, bool, error) {
	data, err := os.ReadFile(filepath.Join(root, "proc/self/mountinfo"))
	if err != nil {
		return nil, false, err
	}
	var options []string
	var mounted bool
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); len(fields) > 5 && fields[4] == mount {
			options, mounted = strings.Split(fields[5], ","), true
		}
	}
	return options, mounted, nil
}

func checkProvided(content, id string) error {
	provided := []string{imageCommandDir, imageUnitDir, imageReleaseDir, extensionrecord.Prefix(id)}
	return fs.WalkDir(os.DirFS(content), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		for _, dir := range provided {
			if name == dir || strings.HasPrefix(name, dir+"/") {
				return fs.SkipDir
			}
			if strings.HasPrefix(dir, name+"/") && entry.IsDir() {
				return nil
			}
		}
		return fmt.Errorf("image path /%s: this release does not yet provide this entry for a mounted extension", name)
	})
}

func linkPrefix(root, id, mount string) error {
	private := path.Join(mount, extensionrecord.Prefix(id))
	if _, err := os.Stat(filepath.Join(root, private)); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return replaceLink(filepath.Join(root, prefixDir, id), private)
}

// replaceLink points link at target. Renaming over the link leaves no moment at
// which it is absent.
func replaceLink(link, target string) error {
	next := link + ".next"
	if err := os.Remove(next); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Symlink(target, next); err != nil {
		return err
	}
	return os.Rename(next, link)
}

// commandEntries returns each command's path under the prefix, which follows
// the prefix link when the payload is replaced.
func commandEntries(content, id string) (map[string]string, error) {
	links, err := os.ReadDir(filepath.Join(content, imageCommandDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	commands := make(map[string]string, len(links))
	prefix := "/" + extensionrecord.Prefix(id) + "/"
	for _, entry := range links {
		link, err := os.Readlink(filepath.Join(content, imageCommandDir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("command %s: %w", entry.Name(), err)
		}
		target := path.Join("/", imageCommandDir, link)
		if path.IsAbs(link) || !strings.HasPrefix(target, prefix) {
			return nil, fmt.Errorf("command %s: target %q is not a relative link into %s", entry.Name(), link, prefix)
		}
		commands[entry.Name()] = target
	}
	return commands, nil
}

func linkCommands(root string, commands map[string]string) error {
	for name, target := range commands {
		command := filepath.Join(root, commandDir, name)
		if existing, err := os.Readlink(command); err == nil && existing == target {
			continue
		}
		if err := os.Symlink(target, command); err != nil {
			return fmt.Errorf("command %s: %w", name, err)
		}
	}
	return nil
}

// maskUnits masks the replaced base units. /etc/systemd/system takes precedence,
// so operator drop-ins keep applying and admission refuses a unit file there.
func maskUnits(root string, units []string) error {
	for _, unit := range units {
		mask := filepath.Join(root, unitDir, unit)
		if existing, err := os.Readlink(mask); err == nil && existing == maskTarget {
			continue
		}
		if err := os.Symlink(maskTarget, mask); err != nil {
			return fmt.Errorf("mask replaced unit %s: %w", unit, err)
		}
	}
	return nil
}

// unitEntries lists the unit files and their drop-ins.
func unitEntries(content string) (entries, error) {
	var units entries
	source := filepath.Join(content, imageUnitDir)
	if _, err := os.Stat(source); errors.Is(err, os.ErrNotExist) {
		return units, nil
	} else if err != nil {
		return units, err
	}
	err := fs.WalkDir(os.DirFS(source), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if entry.IsDir() {
			units.unitDirs = append(units.unitDirs, name)
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unit %s is not a regular file", name)
		}
		units.unitFiles = append(units.unitFiles, name)
		return nil
	})
	return units, err
}

func copyUnits(root, content string, provided entries) error {
	for _, name := range provided.unitDirs {
		if err := os.MkdirAll(filepath.Join(root, unitDir, name), 0o755); err != nil {
			return err
		}
	}
	for _, name := range provided.unitFiles {
		data, err := os.ReadFile(filepath.Join(content, imageUnitDir, name))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(root, unitDir, name), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}
