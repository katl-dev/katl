package kernelmodule

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/imagemount"
)

const IndexExtensionName = "zzzz-katl-module-indexes"

type Image struct {
	Name   string
	Path   string
	SHA256 string
}

type BundleImages struct {
	Name     string
	Images   []Image
	Contract *Contract
}

type ImageRequest struct {
	Target           Target
	Runtime          Image
	RuntimeInterface string
	RuntimeVersion   string
	Architecture     string
	Bundles          []BundleImages
	WorkDir          string
}

// PreparedIndexes owns a temporary, immutable image. Close it only after the
// generation has copied and verified the image into its retained assets.
type PreparedIndexes struct {
	Path      string
	SHA256    string
	directory string
}

func (p PreparedIndexes) Close() error {
	if p.directory == "" {
		return nil
	}
	return os.RemoveAll(p.directory)
}

// PrepareImages inspects read-only source images, composes the full target
// module tree, and packages only its generated indexes. Image access uses mount
// privileges or systemd-mountfsd; no extensions are merged or modules loaded.
func PrepareImages(ctx context.Context, request ImageRequest) (prepared PreparedIndexes, resultErr error) {
	if err := request.Target.Validate(); err != nil {
		return PreparedIndexes{}, err
	}
	if value := request.RuntimeInterface; value == "" || strings.ContainsAny(value, "\n\r\x00\"'\\ \t") {
		return PreparedIndexes{}, fmt.Errorf("invalid runtime interface for module index layer")
	}
	architecture, err := extensionrecord.Architecture(request.Architecture)
	if err != nil {
		return PreparedIndexes{}, err
	}
	work, err := os.MkdirTemp(request.WorkDir, "kernel-images-")
	if err != nil {
		return PreparedIndexes{}, err
	}
	var mounts []string
	var descriptors []*os.File
	defer func() {
		// Detached mounts live only as long as their descriptors. They are never
		// attached to the planner's namespace or exposed as block devices.
		for _, descriptor := range descriptors {
			resultErr = errors.Join(resultErr, descriptor.Close())
		}
		// Unmount in reverse order, even after cancellation. A failed unmount
		// keeps its scratch directory intact rather than traversing a mount.
		unmounted := true
		for i := len(mounts) - 1; i >= 0; i-- {
			if err := imagemount.DissectUnmount(imageCommands{}, mounts[i]); err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("unmount module input %s: %w", mounts[i], err))
				unmounted = false
			}
		}
		if !unmounted {
			prepared = PreparedIndexes{}
			return
		}
		if resultErr != nil || prepared.Path == "" {
			resultErr = errors.Join(resultErr, os.RemoveAll(work))
		}
	}()
	privileged, err := canMountImages()
	if err != nil {
		return PreparedIndexes{}, err
	}

	openImage := func(image Image, runtime bool) (string, error) {
		if err := verifyImage(image, runtime); err != nil {
			return "", err
		}
		if !privileged {
			view, err := openServiceImage(ctx, "/run/systemd/io.systemd.MountFileSystem", image.Path)
			if err != nil {
				return "", fmt.Errorf("open module input %s through systemd-mountfsd: %w", image.Path, err)
			}
			descriptors = append(descriptors, view.descriptor)
			return view.root, nil
		}
		path := filepath.Join(work, fmt.Sprintf("mount-%d", len(mounts)))
		if err := os.Mkdir(path, 0o700); err != nil {
			return "", err
		}
		mounts = append(mounts, path)
		command := exec.CommandContext(ctx, "systemd-dissect", "--read-only", "--fsck=no", "--mount", "--mkdir", image.Path, path)
		if output, err := command.CombinedOutput(); err != nil {
			return "", fmt.Errorf("mount module input %s: %w: %s", image.Path, err, output)
		}
		return path, nil
	}
	var selections []mountedBundle
	hasModules := false
	for _, bundle := range request.Bundles {
		selection := mountedBundle{
			Name:     bundle.Name,
			Contract: bundle.Contract,
		}
		hasModules = hasModules || bundle.Contract != nil
		for _, image := range bundle.Images {
			root, err := openImage(image, false)
			if err != nil {
				return PreparedIndexes{}, err
			}
			if err := validateExtensionRelease(root, image.Name, request.RuntimeVersion, request.RuntimeInterface, architecture); err != nil {
				return PreparedIndexes{}, err
			}
			selection.Roots = append(selection.Roots, root)
		}
		selections = append(selections, selection)
	}
	base := ""
	if hasModules {
		if request.Runtime.SHA256 != request.Target.RuntimeSHA256 {
			return PreparedIndexes{}, fmt.Errorf("runtime image does not match the kernel target")
		}
		base, err = openImage(request.Runtime, true)
		if err != nil {
			return PreparedIndexes{}, err
		}
	}
	layer, err := compose(ctx, composeRequest{
		Target:     request.Target,
		BaseRoot:   base,
		Selections: selections,
		WorkDir:    work,
	})
	if err != nil || layer == "" {
		return PreparedIndexes{}, err
	}
	recordPath, err := extensionrecord.Path(extensionrecord.Sysext, IndexExtensionName)
	if err != nil {
		return PreparedIndexes{}, err
	}
	release, err := (extensionrecord.Record{
		extensionrecord.ID: extensionrecord.KatlOS, extensionrecord.SysextLevel: request.RuntimeInterface, extensionrecord.Arch: architecture,
	}).Render()
	if err != nil {
		return PreparedIndexes{}, err
	}
	releasePath := filepath.Join(layer, recordPath)
	if err := os.MkdirAll(filepath.Dir(releasePath), 0o755); err != nil {
		return PreparedIndexes{}, err
	}
	if err := os.WriteFile(releasePath, release, 0o644); err != nil {
		return PreparedIndexes{}, err
	}
	if err := os.Remove(filepath.Join(layer, "lib")); err != nil {
		return PreparedIndexes{}, err
	}
	path := filepath.Join(work, IndexExtensionName+".raw")
	command := exec.CommandContext(ctx, "mksquashfs", layer, path, "-noappend", "-all-root", "-no-xattrs", "-processors", "1", "-mkfs-time", "0", "-all-time", "0")
	if output, err := command.CombinedOutput(); err != nil {
		return PreparedIndexes{}, fmt.Errorf("package module indexes: %w: %s", err, output)
	}
	digest, err := fileDigest(path)
	if err != nil {
		return PreparedIndexes{}, err
	}
	return PreparedIndexes{
		Path:      path,
		SHA256:    digest,
		directory: work,
	}, nil
}

type imageCommands struct{}

func (imageCommands) Run(ctx context.Context, name string, args ...string) error {
	output, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, output)
	}
	return nil
}

type serviceImage struct {
	root       string
	descriptor *os.File
}

func verifyImage(image Image, runtime bool) error {
	if !filepath.IsAbs(image.Path) {
		return fmt.Errorf("module input image path must be absolute")
	}
	if err := validateDigest(image.SHA256); err != nil {
		return err
	}
	info, err := os.Stat(image.Path)
	if err != nil {
		return err
	}
	// A recorded root partition contains padding beyond the runtime artifact.
	// Its identity is established by the generation and immutable root slot;
	// callers must hold the node mutation lock while reading it.
	if runtime && info.Mode()&os.ModeDevice != 0 && info.Mode()&os.ModeCharDevice == 0 {
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("module input %s is not a regular image or root block device", image.Path)
	}
	digest, err := fileDigest(image.Path)
	if err != nil {
		return err
	}
	if digest != image.SHA256 {
		return fmt.Errorf("module input %s SHA-256 mismatch", image.Path)
	}
	return nil
}

func fileDigest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
