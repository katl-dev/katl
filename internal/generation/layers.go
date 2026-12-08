package generation

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/pathinventory"
)

// Names of the sysexts that Katl ships as images.
const (
	KubernetesExtensionName         = "kubernetes"
	EndpointAdvertiserExtensionName = "endpoint-advertiser"
)

// LayerEntry is the path inventory of one of Katl's own sysexts, bound to the
// digest of the image it describes.
type LayerEntry struct {
	SHA256 string               `json:"sha256"`
	Image  extensionfacts.Image `json:"image"`
}

// LayerSource says how the inventory of a Katl layer is measured.
type LayerSource int

const (
	// LayerImage is read from the file system of a Katl image.
	LayerImage LayerSource = iota + 1
	// LayerGenerated is the module-index layer, whose inventory comes from its
	// generator.
	LayerGenerated
)

// KatlLayer reports whether ref selects one of Katl's own sysexts, whose
// inventory a generation records. Every other ref is a bundle payload, which
// only its bundle record inventories.
func KatlLayer(ref ExtensionRef) (LayerSource, bool) {
	switch ref.Name {
	case KubernetesExtensionName, EndpointAdvertiserExtensionName:
		return LayerImage, true
	case kernelmodule.IndexExtensionName:
		return LayerGenerated, true
	}
	return 0, false
}

// RecordLayers returns the inventory of every Katl layer that refs selects.
// Each comes from generated, keyed by image digest, then from the entry of
// previous for the same digest, then from measuring the image at the ref's path
// under root. measureGenerated measures a LayerGenerated image and must verify
// it against sha256. previous is nil when no records can be reused.
func RecordLayers(root string, refs []ExtensionRef, previous *ExtensionRecords, generated map[string]pathinventory.Inventory, measureGenerated func(path, sha256 string) (pathinventory.Inventory, error)) ([]LayerEntry, error) {
	var layers []LayerEntry
	for _, ref := range refs {
		source, ok := KatlLayer(ref)
		if !ok {
			continue
		}
		paths, known := generated[ref.SHA256]
		if !known {
			paths, known = previous.layerPaths(ref.SHA256)
		}
		if !known {
			path, err := rootedPath(root, ref.Path)
			if err != nil {
				return nil, fmt.Errorf("inventory %s: %w", ref.Name, err)
			}
			measure := measureLayerImage
			if source == LayerGenerated {
				measure = measureGenerated
			}
			if paths, err = measure(path, ref.SHA256); err != nil {
				return nil, fmt.Errorf("inventory %s: %w", ref.Name, err)
			}
		}
		layers = append(layers, LayerEntry{
			SHA256: ref.SHA256,
			Image:  extensionfacts.Image{FileName: filepath.Base(ref.ActivationPath), Class: extensionrecord.Sysext, Paths: paths},
		})
	}
	return layers, nil
}

// layerPaths returns the recorded inventory of the layer image with digest.
func (r *ExtensionRecords) layerPaths(digest string) (pathinventory.Inventory, bool) {
	if r == nil {
		return nil, false
	}
	for _, layer := range r.Layers {
		if layer.SHA256 == digest {
			return layer.Image.Paths, true
		}
	}
	return nil, false
}

// measureLayerImage inventories the image at path after verifying that it has
// the recorded digest.
func measureLayerImage(path, digest string) (pathinventory.Inventory, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	got, err := readerSHA256(file)
	if err != nil {
		return nil, err
	}
	if got != digest {
		return nil, fmt.Errorf("digest %s does not match the recorded %s", got, digest)
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	paths, err := extensionimage.LegacyInventory(file, info.Size())
	if err != nil {
		return nil, fmt.Errorf("%w. Rebuild the image", err)
	}
	return paths, nil
}
