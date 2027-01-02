package systemextensionbundle

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

// SelectionBinding names the record a selection's generation stores for it.
func SelectionBinding(selection manifest.SystemExtension) generation.ExtensionBinding {
	payloads := make([]generation.ExtensionPayload, 0, len(selection.Payloads))
	for _, payload := range selection.Payloads {
		// Records hold payload digests as bare hex, while the manifest keeps the
		// algorithm prefix.
		payloads = append(payloads, generation.ExtensionPayload{
			FileName: payload.Name,
			Role:     payload.Role,
			SHA256:   strings.TrimPrefix(payload.Digest, "sha256:"),
		})
	}
	return generation.ExtensionBinding{
		OCIManifestDigest:    selection.OCIManifestDigest,
		BundleManifestDigest: selection.BundleManifestDigest,
		Payloads:             payloads,
	}
}

// SourceGeneration is the generation that a candidate set of extensions derives
// from. The zero value is the source of a first generation.
type SourceGeneration struct {
	// Node is the name an operator gives katlctl, used in refusals.
	Node string
	// Rerun is the command that a refusal tells the operator to run again once
	// the node has recovered. Empty means cluster apply.
	Rerun      string
	ID         string
	Selections []manifest.SystemExtension
	// Records is nil for a generation whose writer predates attachments.
	Records *generation.ExtensionRecords
}

// ReadSourceGeneration reads the records of the generation that a candidate
// derives from. Damaged records and records that this release cannot read are
// refused with what to run next.
func ReadSourceGeneration(root, node, rerun, generationID string, selections []manifest.SystemExtension) (SourceGeneration, error) {
	source := SourceGeneration{Node: node, Rerun: rerun, ID: generationID, Selections: selections}
	records, err := generation.ReadExtensionRecords(root, generationID)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case errors.Is(err, generation.ErrExtensionRecordsDamaged):
		return SourceGeneration{}, source.refuseDamaged(err)
	case errors.Is(err, persistedrecord.ErrUnsupportedRecord):
		return SourceGeneration{}, fmt.Errorf("%w. Run katlctl node upgrade %s --config ./cluster.yaml --version VERSION with that release or later", err, source.node())
	case err != nil:
		return SourceGeneration{}, fmt.Errorf("read current extension records: %w", err)
	default:
		source.Records = records
	}
	return source, nil
}

func (s SourceGeneration) node() string {
	if s.Node == "" {
		return "NODE"
	}
	return s.Node
}

func (s SourceGeneration) refuseDamaged(err error) error {
	node := s.node()
	rerun := s.Rerun
	if rerun == "" {
		rerun = "katlctl cluster apply --config cluster.yaml --node " + node
	}
	return fmt.Errorf("%w. Run katlctl node generations list %s --config cluster.yaml, then katlctl node generations select GENERATION %s --config cluster.yaml with an earlier generation, then katlctl node reboot %s --config cluster.yaml, then run %s again", err, node, node, node, rerun)
}

// keeps reports whether the candidate keeps selection from the source.
func (s SourceGeneration) keeps(selection manifest.SystemExtension) bool {
	return slices.ContainsFunc(s.Selections, func(old manifest.SystemExtension) bool {
		return !absent(old) && old.Repository() == selection.Repository() &&
			old.OCIManifestDigest == selection.OCIManifestDigest && old.BundleManifestDigest == selection.BundleManifestDigest
	})
}

func absent(selection manifest.SystemExtension) bool {
	return strings.TrimSpace(selection.State) == manifest.SystemExtensionAbsent
}

// CandidateRecords returns the record of every selection of a candidate
// generation. It is the one producer of the records a generation stores: a kept
// selection takes RetainedRecord and a new one LegacyRecord, except that a
// selection whose v3 bundle manifest content holds is inspected under runtime's
// facts unless the source already holds records. Decide judges whether runtime
// admits the result. content holds
// verified bytes by digest: the payloads, and the bundle manifest of each
// selection that CarriedManifest names.
func CandidateRecords(candidate []manifest.SystemExtension, source SourceGeneration, content map[string][]byte, runtime Runtime) ([]generation.ExtensionEntry, error) {
	var entries []generation.ExtensionEntry
	for _, selection := range candidate {
		if absent(selection) {
			continue
		}
		named := make(map[string][]byte, len(selection.Payloads))
		for _, payload := range selection.Payloads {
			if data, ok := content[payload.Digest]; ok {
				named[payload.Name] = data
			}
		}
		var entry generation.ExtensionEntry
		var err error
		bundle, declaredABI := abiBundle(content[selection.BundleManifestDigest])
		switch {
		case source.keeps(selection) && (source.Records.HoldsRecords() || !declaredABI):
			entry, err = RetainedRecord(selection, source.Records, named)
		case declaredABI:
			entry, err = inspectedRecord(selection, bundle, named, runtime)
		default:
			entry, err = LegacyRecord(selection, named)
		}
		if errors.Is(err, generation.ErrExtensionRecordsDamaged) {
			return nil, source.refuseDamaged(fmt.Errorf("generation %s: %w", source.ID, err))
		}
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// RetainedRecord returns the record of a selection that an apply keeps from the
// current generation. stored is that generation's records, nil when it predates
// the attachment, and payloads holds the selection's verified payload bytes by
// file name. A stored record bound to the selection is returned as it is.
// A record is completed from payloads only when stored holds no records, as
// without an attachment or with one that holds only admissions, which the caller
// keeps. Stored records that lack this one are damaged, and rebuilding it would
// replace facts that it alone holds.
func RetainedRecord(selection manifest.SystemExtension, stored *generation.ExtensionRecords, payloads map[string][]byte) (generation.ExtensionEntry, error) {
	repository := selection.Repository()
	if absent(selection) {
		return generation.ExtensionEntry{}, fmt.Errorf("retained system extension %q is absent and has no record", repository)
	}
	if entry, found := stored.Lookup(SelectionBinding(selection)); found {
		return entry, nil
	}
	if stored.HoldsRecords() {
		return generation.ExtensionEntry{}, fmt.Errorf("retained system extension %q has no record bound to its manifests and payloads: %w", repository, generation.ErrExtensionRecordsDamaged)
	}
	entry, err := LegacyRecord(selection, payloads)
	if err != nil {
		return generation.ExtensionEntry{}, fmt.Errorf("retained %w. Remove %q from systemExtensions or select a newer bundle of it, then run katlctl cluster apply again", err, repository)
	}
	return entry, nil
}

// unrecordedKind is the kind of a selection that has no record. A generation
// without records was written before any release admitted v3, so what is not a
// kernel extension is v1.
func unrecordedKind(selection manifest.SystemExtension) string {
	if selection.Kernel != nil {
		return KernelArtifactKind
	}
	return ArtifactKind
}

// LegacyRecord builds the record of a v1 or v2 selection from its verified
// payload bytes, keyed by file name. It holds each image's path inventory and
// release record, or why the image has neither. What an image contains never
// refuses a selection: a node may already run an image that Katl cannot
// describe, and systemd decides what it merges.
//
// The bundle's declaration, not the form of its image, tells v3 apart, so
// CandidateRecords does not call this for a selection whose v3 manifest it
// holds. A kept selection that arrives without its manifest, from a generation
// without records, is recorded here even if a development build admitted it as
// v3; no published release admits v3.
func LegacyRecord(selection manifest.SystemExtension, payloads map[string][]byte) (generation.ExtensionEntry, error) {
	repository := selection.Repository()
	kind := unrecordedKind(selection)

	images := make([]extensionfacts.Image, 0, len(selection.Payloads))
	for _, payload := range selection.Payloads {
		refuse := func(err error) (generation.ExtensionEntry, error) {
			return generation.ExtensionEntry{}, fmt.Errorf("system extension %q payload %q cannot be inspected: %w", repository, payload.Name, err)
		}
		data, supplied := payloads[payload.Name]
		if !supplied {
			return refuse(errors.New("no verified bytes were supplied"))
		}
		class, known := extensionrecord.PayloadClass(payload.Role)
		if !known {
			return refuse(fmt.Errorf("unsupported role %q", payload.Role))
		}
		reader := bytes.NewReader(data)
		image, err := extensionimage.LegacyFacts(reader, reader.Size(), payload.Name, class)
		if err != nil {
			var rejected *extensionimage.RejectedError
			if !errors.As(err, &rejected) {
				return refuse(err)
			}
			image = extensionfacts.Image{FileName: payload.Name, Class: class, Uninventoried: err.Error()}
		}
		images = append(images, image)
	}
	sortImages(images)

	binding := SelectionBinding(selection)
	return generation.ExtensionEntry{
		Repository:           repository,
		OCIManifestDigest:    binding.OCIManifestDigest,
		BundleManifestDigest: binding.BundleManifestDigest,
		Payloads:             binding.Payloads,
		Record:               extensionfacts.Record{ArtifactKind: kind, Images: images},
	}, nil
}
