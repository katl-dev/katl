// Package extensionmount owns the mounted activation of ADR-022: it mounts each
// mounted extension of a generation read-only, links its private prefix into
// that mount, and provides and withdraws its named entries, including the masks
// of the base units it replaces. generation decides which extensions are
// mounted.
package extensionmount

import (
	"bytes"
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
	"github.com/katl-dev/katl/internal/persistedrecord"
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

// Reactivate is Activate for the generation this boot has activated, which the
// extension mount unit runs at boot and again when it restarts. A live operation
// can have replaced the Kubernetes payload since, so it leaves that one in place.
func Reactivate(ctx context.Context, root, id string, commands imagemount.CommandRunner) error {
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

	root     string
	commands map[string]string
	// files holds what the withdrawn image provides at each unit file.
	files          map[string][]byte
	dirs           []string
	masks          []string
	prefix, target string
}

// PlanWithdrawal returns what previous provides and next does not keep, so that
// activating next after Remove leaves only its own entries. A nil next removes
// the extension. Anything that the withdrawn image did not provide, such as an
// operator's drop-in, or a mask or other content at one of its unit paths, is
// not part of it.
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

	withdrawal := Withdrawal{root: root, commands: map[string]string{}, files: map[string][]byte{}}
	for _, name := range old.unitFiles {
		if slices.Contains(kept.unitFiles, name) {
			continue
		}
		content, err := os.ReadFile(filepath.Join(root, MountPoint(previous), imageUnitDir, name))
		if err != nil {
			return Withdrawal{}, err
		}
		if provided, err := holdsFile(filepath.Join(root, unitDir, name), content); err != nil {
			return Withdrawal{}, err
		} else if !provided {
			continue
		}
		withdrawal.files[name] = content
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
	for name, content := range w.files {
		unit := filepath.Join(w.root, unitDir, name)
		provided, err := holdsFile(unit, content)
		if err != nil {
			return err
		}
		if !provided {
			continue
		}
		if err := os.Remove(unit); err != nil && !errors.Is(err, os.ErrNotExist) {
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

// holdsFile reports whether path is a regular file, not a link to one, with
// content.
func holdsFile(path string, content []byte) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return false, err
	}
	existing, err := os.ReadFile(path)
	return bytes.Equal(existing, content), err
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
	return imageEntries(content, extension.ID)
}

// imageEntries lists the entries that the image mounted at content provides.
func imageEntries(content, id string) (entries, error) {
	provided, err := unitEntries(content)
	if err != nil {
		return entries{}, err
	}
	provided.commands, err = commandEntries(content, id)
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
	if err := recordImage(root, mount, extension.Ref.Path); err != nil {
		return err
	}
	if err := linkPrefix(root, extension.ID, mount); err != nil {
		return err
	}
	if err := maskUnits(root, extension.ReplacedUnits); err != nil {
		return err
	}
	if err := linkCommands(root, extension.ID, provided.commands); err != nil {
		return err
	}
	return copyUnits(root, filepath.Join(root, mount), provided)
}

func mountImage(ctx context.Context, root string, ref generation.ExtensionRef, mount string, commands imagemount.CommandRunner) error {
	_, mounted, err := readMount(root, mount)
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
	info, mounted, err := readMount(root, mount)
	if err != nil {
		return err
	}
	for _, option := range []string{"ro", "nodev", "nosuid"} {
		if !mounted || !slices.Contains(info.options, option) {
			return fmt.Errorf("mount %s is not %s", mount, option)
		}
	}
	return nil
}

// Detach drops the mount of extension, if it has one, leaving programs that
// still run from it running.
func Detach(root string, extension generation.MountedExtension, commands imagemount.CommandRunner) error {
	mount := MountPoint(extension)
	target := filepath.Join(root, mount)
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := imagemount.DissectDetach(commands, target); err != nil {
		return err
	}
	return forgetImage(root, mount)
}

// imageRecord is the link in generation.MountedImagesDir for the image mounted
// at mount.
func imageRecord(root, mount string) string {
	return filepath.Join(root, generation.MountedImagesDir, strings.TrimPrefix(mount, mountRoot))
}

// recordImage records the image file behind the mount that the node is about to
// run from, which keeps the generation holding it. It precedes the switch, so
// that no interruption leaves the node running from an unrecorded image. An
// existing record stays: a mount keeps the file it was made from, although
// another generation may name the same image.
func recordImage(root, mount, image string) error {
	record := imageRecord(root, mount)
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		return err
	}
	if err := os.Symlink(image, record); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

// forgetImage removes the record of an image that is no longer mounted.
func forgetImage(root, mount string) error {
	if err := os.Remove(imageRecord(root, mount)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

type mountInfo struct {
	options []string
	// source is the device and the path within it that are mounted.
	source string
}

// readMount returns the topmost mount at mount, which contains no characters
// that mountinfo escapes.
func readMount(root, mount string) (mountInfo, bool, error) {
	var info mountInfo
	var mounted bool
	err := scanMounts(root, func(fields []string) {
		if fields[4] == mount {
			info = mountInfo{options: strings.Split(fields[5], ","), source: fields[2] + " " + fields[3]}
			mounted = true
		}
	})
	return info, mounted, err
}

func mountPoints(root string) ([]string, error) {
	var mounts []string
	err := scanMounts(root, func(fields []string) { mounts = append(mounts, fields[4]) })
	return mounts, err
}

func scanMounts(root string, visit func(fields []string)) error {
	data, err := os.ReadFile(filepath.Join(root, "proc/self/mountinfo"))
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); len(fields) > 5 {
			visit(fields)
		}
	}
	return nil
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
	// Hidden, so that it is not the name of an entry.
	next := filepath.Join(filepath.Dir(link), "."+filepath.Base(link)+".next")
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

// linkCommands links each command. A link into the extension's own prefix is
// one that an interrupted switch left from another of its images, and is
// replaced.
func linkCommands(root, id string, commands map[string]string) error {
	own := "/" + extensionrecord.Prefix(id) + "/"
	for name, target := range commands {
		command := filepath.Join(root, commandDir, name)
		existing, err := os.Readlink(command)
		switch {
		case errors.Is(err, os.ErrNotExist):
			err = os.Symlink(target, command)
		case errors.Is(err, syscall.EINVAL) || err == nil && !strings.HasPrefix(existing, own):
			err = fmt.Errorf("%s exists and is not a link of this extension. Remove it and apply again", path.Join(commandDir, name))
		case err == nil && existing != target:
			err = replaceLink(command, target)
		}
		if err != nil {
			return fmt.Errorf("command %s: %w", name, err)
		}
	}
	return nil
}

// maskUnits masks the replaced base units. /etc/systemd/system takes precedence,
// so operator drop-ins keep applying and admission refuses a unit file there.
// A mask is the same whoever made it, and anything else at its path is refused.
func maskUnits(root string, units []string) error {
	for _, unit := range units {
		mask := filepath.Join(root, unitDir, unit)
		existing, err := os.Readlink(mask)
		switch {
		case errors.Is(err, os.ErrNotExist):
			err = os.Symlink(maskTarget, mask)
		case errors.Is(err, syscall.EINVAL) || err == nil && existing != maskTarget:
			err = fmt.Errorf("%s exists and is not a mask. Remove it and apply again", path.Join(unitDir, unit))
		}
		if err != nil {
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

// copyUnits provides the unit files. Each replaces whatever entry is at its
// path, a mask included, in one step: nothing is written through a link, and the
// service manager never reads a partly written unit.
func copyUnits(root, content string, provided entries) error {
	for _, name := range provided.unitDirs {
		dir := filepath.Join(root, unitDir, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if info, err := os.Lstat(dir); err != nil {
			return err
		} else if !info.IsDir() {
			return fmt.Errorf("unit directory %s is a link. Remove it and apply again", path.Join(unitDir, name))
		}
	}
	for _, name := range provided.unitFiles {
		data, err := os.ReadFile(filepath.Join(content, imageUnitDir, name))
		if err != nil {
			return err
		}
		if err := persistedrecord.WriteFileAtomic(filepath.Join(root, unitDir, name), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}
