package generation

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/kernelmodule"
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

// RecordLayers returns the facts of every selected Katl layer. The release
// record is specific to the activation name, so reuse requires a matching name
// as well as the image digest. A retained generated layer is measured from its
// image, like a prebuilt layer.
func RecordLayers(root string, refs []ExtensionRef, previous *ExtensionRecords, generated map[string]extensionfacts.Image, measureGenerated func(path, sha256, fileName string) (extensionfacts.Image, error)) ([]LayerEntry, error) {
	var layers []LayerEntry
	for _, ref := range refs {
		source, ok := KatlLayer(ref)
		if !ok {
			continue
		}
		fileName := filepath.Base(ref.ActivationPath)
		facts := generated[ref.SHA256]
		if facts.FileName != fileName || facts.Class != extensionrecord.Sysext {
			facts = previous.layerFacts(ref.SHA256, fileName)
		}
		if facts.FileName == "" {
			path, err := rootedPath(root, ref.Path)
			if err != nil {
				return nil, fmt.Errorf("inventory %s: %w", ref.Name, err)
			}
			measure := measureLayerImage
			if source == LayerGenerated {
				measure = measureGenerated
			}
			if facts, err = measure(path, ref.SHA256, fileName); err != nil {
				return nil, fmt.Errorf("inventory %s: %w", ref.Name, err)
			}
		}
		if err := validateImageFacts(facts); err != nil {
			return nil, fmt.Errorf("inventory %s: %w", ref.Name, err)
		}
		layers = append(layers, LayerEntry{SHA256: ref.SHA256, Image: facts})
	}
	return layers, nil
}

func (r *ExtensionRecords) layerFacts(digest, fileName string) extensionfacts.Image {
	if r == nil {
		return extensionfacts.Image{}
	}
	for _, layer := range r.Layers {
		if layer.SHA256 == digest && layer.Image.FileName == fileName && layer.Image.Class == extensionrecord.Sysext {
			return layer.Image
		}
	}
	return extensionfacts.Image{}
}

// measureLayerImage inventories the image at path after verifying that it has
// the recorded digest.
func measureLayerImage(path, digest, fileName string) (extensionfacts.Image, error) {
	file, err := os.Open(path)
	if err != nil {
		return extensionfacts.Image{}, err
	}
	defer file.Close()
	got, err := readerSHA256(file)
	if err != nil {
		return extensionfacts.Image{}, err
	}
	if got != digest {
		return extensionfacts.Image{}, fmt.Errorf("digest %s does not match the recorded %s", got, digest)
	}
	info, err := file.Stat()
	if err != nil {
		return extensionfacts.Image{}, err
	}
	facts, err := extensionimage.LegacyFacts(file, info.Size(), fileName, extensionrecord.Sysext)
	if err != nil {
		return extensionfacts.Image{}, fmt.Errorf("%w. Rebuild the image", err)
	}
	return facts, nil
}
