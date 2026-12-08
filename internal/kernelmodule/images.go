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

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/imagemount"
	"github.com/katl-dev/katl/internal/pathinventory"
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
// Inventory lists the paths the image contains.
type PreparedIndexes struct {
	Path          string
	SHA256        string
	Inventory     pathinventory.Inventory
	ReleaseRecord extensionrecord.Record
	directory     string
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
	mounter, err := newImageMounter(ctx, work)
	if err != nil {
		return PreparedIndexes{}, errors.Join(err, os.RemoveAll(work))
	}
	defer func() {
		err := mounter.Close()
		resultErr = errors.Join(resultErr, err)
		// A retained mount keeps the scratch directory intact.
		if imagemount.Retained(err) {
			prepared = PreparedIndexes{}
			return
		}
		if resultErr != nil || prepared.Path == "" {
			resultErr = errors.Join(resultErr, os.RemoveAll(work))
		}
	}()
	var selections []mountedBundle
	hasModules := false
	for _, bundle := range request.Bundles {
		selection := mountedBundle{
			Name:     bundle.Name,
			Contract: bundle.Contract,
		}
		hasModules = hasModules || bundle.Contract != nil
		for _, image := range bundle.Images {
			root, err := mounter.open(image, false)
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
		base, err = mounter.open(request.Runtime, true)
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
	record := extensionrecord.Record{
		extensionrecord.ID: extensionrecord.KatlOS, extensionrecord.SysextLevel: request.RuntimeInterface, extensionrecord.Arch: architecture,
	}
	release, err := record.Render()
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
	inventory, err := pathinventory.Measure(os.DirFS(layer))
	if err != nil {
		return PreparedIndexes{}, fmt.Errorf("inventory module index layer: %w", err)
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
		Path:          path,
		SHA256:        digest,
		Inventory:     inventory,
		ReleaseRecord: record,
		directory:     work,
	}, nil
}

// ReadIndexFacts measures a retained module-index image after verifying its digest.
func ReadIndexFacts(ctx context.Context, path, digest, fileName string) (facts extensionfacts.Image, resultErr error) {
	work, err := os.MkdirTemp("", "kernel-index-")
	if err != nil {
		return extensionfacts.Image{}, err
	}
	mounter, err := newImageMounter(ctx, work)
	if err != nil {
		return extensionfacts.Image{}, errors.Join(err, os.RemoveAll(work))
	}
	defer func() {
		err := mounter.Close()
		if !imagemount.Retained(err) {
			err = errors.Join(err, os.RemoveAll(work))
		}
		if resultErr = errors.Join(resultErr, err); resultErr != nil {
			facts = extensionfacts.Image{}
		}
	}()
	root, err := mounter.open(Image{Path: path, SHA256: digest}, false)
	if err != nil {
		return extensionfacts.Image{}, err
	}
	paths, err := pathinventory.Measure(os.DirFS(root))
	if err != nil {
		return extensionfacts.Image{}, err
	}
	data, err := readExtensionRelease(root, fileName)
	if err != nil {
		return extensionfacts.Image{}, err
	}
	record, err := extensionrecord.ParseAll(data)
	if err != nil {
		return extensionfacts.Image{}, err
	}
	return extensionfacts.Image{FileName: fileName, Class: extensionrecord.Sysext, Paths: paths, ReleaseRecord: record}, nil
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
