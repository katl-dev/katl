package systemextensionbundle

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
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
	if strings.TrimSpace(selection.State) == manifest.SystemExtensionAbsent {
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

// LegacyRecord builds the record of a v1 or v2 selection from its verified
// payload bytes, keyed by file name. It holds each image's path inventory and
// release record. Every payload must be a legacy partitioned image,
// so a v3 image is refused here.
func LegacyRecord(selection manifest.SystemExtension, payloads map[string][]byte) (generation.ExtensionEntry, error) {
	repository := selection.Repository()
	kind := ArtifactKind
	if selection.Kernel != nil {
		kind = KernelArtifactKind
	}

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
		image, err := extensionimage.LegacyFacts(bytes.NewReader(data), int64(len(data)), payload.Name, class)
		if err != nil {
			return refuse(err)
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
