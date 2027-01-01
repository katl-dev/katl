package generation

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/persistedrecord"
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

// MountedExtension is a selected sysext that the running release mounts at its
// private prefix instead of merging it.
type MountedExtension struct {
	ID  string
	Ref ExtensionRef
	// ReplacedUnits are the base units that the extension's claims replace.
	ReplacedUnits []string
}

// ReplacedUnits returns the base units that any of mounted replaces.
func ReplacedUnits(mounted []MountedExtension) []string {
	var units []string
	for _, extension := range mounted {
		units = append(units, extension.ReplacedUnits...)
	}
	return units
}

// MountedExtensions returns the refs of generation id that are mounted. The
// Kubernetes payload is mounted, under the ID "kubernetes", by the name the
// generation records. The class of a bundle payload comes from the artifact
// kind the generation records for the bundle, never from a path or a file name.
// Katl's other sysexts, and selections without a record, are merged. So is
// every bundle extension of a generation whose records are damaged or written
// by a newer release: boot, and with it rollback, must not depend on the
// records attachment.
func MountedExtensions(root, id string, refs []ExtensionRef) ([]MountedExtension, error) {
	var mounted []MountedExtension
	var bundled bool
	for _, ref := range refs {
		if ref.Name == KubernetesExtensionName {
			mounted = append(mounted, MountedExtension{ID: KubernetesExtensionName, Ref: ref})
		}
		_, katl := KatlLayer(ref)
		bundled = bundled || !katl
	}
	if !bundled {
		return mounted, nil
	}
	records, err := ReadExtensionRecords(root, id)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrExtensionRecordsDamaged) || errors.Is(err, persistedrecord.ErrUnsupportedRecord) {
		return mounted, nil
	}
	if err != nil {
		return nil, fmt.Errorf("classify extensions of generation %s: %w", id, err)
	}
	if records == nil {
		return mounted, nil
	}
	for _, ref := range refs {
		if _, katl := KatlLayer(ref); katl {
			continue
		}
		if extension, ok := records.mounted(ref); ok {
			mounted = append(mounted, extension)
		}
	}
	return mounted, nil
}

func (r *ExtensionRecords) mounted(ref ExtensionRef) (MountedExtension, bool) {
	fileName := path.Base(ref.ActivationPath)
	for _, entry := range r.Extensions {
		if entry.Record.ArtifactKind != extensionfacts.ABIArtifactKind {
			continue
		}
		for _, payload := range entry.Payloads {
			class, _ := extensionrecord.PayloadClass(payload.Role)
			if class == extensionrecord.Sysext && payload.FileName == fileName && payload.SHA256 == ref.SHA256 {
				// A v3 sysext is named after its extension.
				extension := MountedExtension{ID: strings.TrimSuffix(fileName, ".raw"), Ref: ref}
				extension.ReplacedUnits = entry.Record.ReplacedUnits()
				return extension, true
			}
		}
	}
	return MountedExtension{}, false
}

// AttachLayers returns the records that a writer stores for spec: records plus
// the inventory of every Katl sysext that spec selects. Every writer of a
// generation calls it, after the images are at their paths under root.
// generated holds the facts that the module-index generator produced while
// preparing the generation, by digest.
func AttachLayers(ctx context.Context, root string, spec GenerationSpec, records ExtensionRecords, generated map[string]extensionfacts.Image) (ExtensionRecords, error) {
	var previous *ExtensionRecords
	if spec.PreviousGenerationID != "" {
		// Reuse only saves a measurement, so records that cannot be read,
		// whatever the reason, leave the layers to be measured again.
		if read, err := ReadExtensionRecords(root, spec.PreviousGenerationID); err == nil {
			previous = read
		}
	}
	layers, err := RecordLayers(root, spec.Sysexts, previous, generated, measureIndexLayer(ctx))
	if err != nil {
		return ExtensionRecords{}, err
	}
	records.Layers = layers
	return records, nil
}

// RecordStagedLayers returns the facts of the Katl layers of a generation whose
// images are not yet at their generation paths. sources maps the path of a ref
// to the image that will be staged there. generated holds the facts of layers
// that the module-index generator produced, by digest, which need no image. A
// ref with neither is left out.
func RecordStagedLayers(ctx context.Context, refs []ExtensionRef, sources map[string]string, previous *ExtensionRecords, generated map[string]extensionfacts.Image) ([]LayerEntry, error) {
	var layers []LayerEntry
	recorded := map[string]bool{}
	for _, ref := range refs {
		source, ok := sources[ref.Path]
		if !ok {
			continue
		}
		ref.Path = "/" + filepath.Base(source)
		entries, err := RecordLayers(filepath.Dir(source), []ExtensionRef{ref}, previous, generated, measureIndexLayer(ctx))
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			recorded[entry.SHA256] = true
		}
		layers = append(layers, entries...)
	}
	for _, digest := range slices.Sorted(maps.Keys(generated)) {
		if !recorded[digest] {
			layers = append(layers, LayerEntry{SHA256: digest, Image: generated[digest]})
		}
	}
	return layers, nil
}

func measureIndexLayer(ctx context.Context) func(path, sha256, fileName string) (extensionfacts.Image, error) {
	return func(path, sha256, fileName string) (extensionfacts.Image, error) {
		return kernelmodule.ReadIndexFacts(ctx, path, sha256, fileName)
	}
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
