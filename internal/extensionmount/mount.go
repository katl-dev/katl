// Package extensionmount owns the mounted activation of ADR-022: it mounts each
// mounted extension of a generation read-only, links its private prefix into
// that mount and provides its named entries. generation decides which
// extensions are mounted.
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

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/imagemount"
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
)

// Activate mounts the mounted extensions of generation id and provides their
// prefixes and entries. It does not reload the service manager. Repeating it
// for the same generation changes nothing.
func Activate(ctx context.Context, root, id string, commands imagemount.CommandRunner) error {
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
		if err := activate(ctx, root, extension, commands); err != nil {
			return fmt.Errorf("mount extension %s: %w", extension.ID, err)
		}
	}
	return nil
}

// Active reports whether extension is mounted at its recorded digest and its
// prefix leads into that mount.
func Active(root string, extension generation.MountedExtension) (bool, error) {
	mount := MountPoint(extension)
	if _, mounted, err := mountOptions(root, mount); err != nil || !mounted {
		return false, err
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

func activate(ctx context.Context, root string, extension generation.MountedExtension, commands imagemount.CommandRunner) error {
	mount := MountPoint(extension)
	if err := mountImage(ctx, root, extension.Ref, mount, commands); err != nil {
		return err
	}
	content := filepath.Join(root, mount)
	// Refuse before providing anything: an entry that nothing provides would
	// otherwise be silently absent from the node.
	if err := checkProvided(content, extension.ID); err != nil {
		return err
	}
	if err := linkPrefix(root, extension.ID, mount); err != nil {
		return err
	}
	if err := linkCommands(root, content, extension.ID); err != nil {
		return err
	}
	return copyUnits(root, content)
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
	// Renaming over the link leaves no moment at which the prefix is absent.
	link := filepath.Join(root, prefixDir, id)
	next := link + ".next"
	if err := os.Remove(next); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Symlink(private, next); err != nil {
		return err
	}
	return os.Rename(next, link)
}

// linkCommands links each command entry at its path under the prefix, so it
// follows the prefix when the payload is replaced.
func linkCommands(root, content, id string) error {
	entries, err := os.ReadDir(filepath.Join(content, imageCommandDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	prefix := "/" + extensionrecord.Prefix(id) + "/"
	for _, entry := range entries {
		link, err := os.Readlink(filepath.Join(content, imageCommandDir, entry.Name()))
		if err != nil {
			return fmt.Errorf("command %s: %w", entry.Name(), err)
		}
		target := path.Join("/", imageCommandDir, link)
		if path.IsAbs(link) || !strings.HasPrefix(target, prefix) {
			return fmt.Errorf("command %s: target %q is not a relative link into %s", entry.Name(), link, prefix)
		}
		command := filepath.Join(root, commandDir, entry.Name())
		if existing, err := os.Readlink(command); err == nil && existing == target {
			continue
		}
		if err := os.Symlink(target, command); err != nil {
			return fmt.Errorf("command %s: %w", entry.Name(), err)
		}
	}
	return nil
}

// copyUnits copies the unit files and their drop-ins.
func copyUnits(root, content string) error {
	source := filepath.Join(content, imageUnitDir)
	if _, err := os.Stat(source); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return fs.WalkDir(os.DirFS(source), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		target := filepath.Join(root, unitDir, name)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unit %s is not a regular file", name)
		}
		data, err := os.ReadFile(filepath.Join(source, name))
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}
