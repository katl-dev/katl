package generation

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

const (
	// ExtensionRecordsRecordType types the attachment that holds the verified
	// records of a generation's extensions.
	ExtensionRecordsRecordType = "katl.generation.extensions"

	extensionRecordsFile = "extensions.json"

	// extensionRecordsFormat is the format every writer writes, and
	// lowestExtensionRecordsFormat the lowest that an attachment may state.
	extensionRecordsFormat       = 1
	lowestExtensionRecordsFormat = 1

	// extensionRecordsVersion2 is the envelope recordVersion of an attachment
	// that holds an image without an inventory, the content of a hooked file or
	// the unit that replaces a base unit.
	// A writer uses it only for such an attachment, so that releases that read
	// only persistedRecordVersion still read every other one.
	extensionRecordsVersion2 = 2
)

var (
	// ErrExtensionRecordsDamaged reports an attachment that is missing, states a
	// lower format than its writer produces, or does not belong to the
	// generation. It does not cover an attachment this release cannot read, which
	// is persistedrecord.ErrUnsupportedRecord.
	ErrExtensionRecordsDamaged = errors.New("generation extension records are damaged")

	// ErrWriterVersionUnset reports records supplied by a process that never
	// stated its release with SetWriterVersion.
	ErrWriterVersionUnset = errors.New("generation writer version is not set")
)

var writerVersion atomic.Pointer[string]

// SetWriterVersion states the release that this process writes generations as.
// A spec that carries records names it in writtenBy.katlVersion, which is how a
// reader knows the spec must have an attachment. Only the mains of the two
// binaries that write generations call it.
func SetWriterVersion(version string) {
	version = strings.TrimSpace(version)
	writerVersion.Store(&version)
}

// WriterVersion returns the release that this process writes generations as,
// empty if it never stated one.
func WriterVersion() string {
	if version := writerVersion.Load(); version != nil {
		return *version
	}
	return ""
}

// ExtensionPayload identifies one verified payload of a bundle.
type ExtensionPayload struct {
	FileName string `json:"fileName"`
	Role     string `json:"role"`
	SHA256   string `json:"sha256"`
}

// ExtensionEntry is the record of one selected bundle together with the
// digests it is bound to.
type ExtensionEntry struct {
	Repository           string                `json:"repository"`
	OCIManifestDigest    string                `json:"ociManifestDigest"`
	BundleManifestDigest string                `json:"bundleManifestDigest"`
	Payloads             []ExtensionPayload    `json:"payloads"`
	Record               extensionfacts.Record `json:"record"`
}

// ExtensionRecords holds the record of every extension a generation selects.
// A writer that supplies it, even with no entries, states that the generation
// has an attachment. Admissions are the provenance records of the selections
// the operator admitted; one OCI manifest admitted at two repositories has two,
// so they are a list of their own rather than a field of each entry. Layers
// inventory the Katl sysexts it selects, which no entry covers.
type ExtensionRecords struct {
	Extensions []ExtensionEntry
	Admissions []extensionprovenance.Record
	Layers     []LayerEntry
}

// RuntimeExtensionRecords returns what a writer stores for a generation whose
// runtime may not read recordVersion 2. Records that such a runtime cannot read
// are reduced to their admissions, never to a subset of the entries.
func RuntimeExtensionRecords(records ExtensionRecords, readsVersion2 bool) ExtensionRecords {
	if readsVersion2 || attachmentRecordVersion(extensionAttachment{Extensions: records.Extensions}) == persistedRecordVersion {
		return records
	}
	return ExtensionRecords{Admissions: records.Admissions}
}

// ExtensionBinding names a bundle by every digest its record depends on. The
// manifest declares requirements, so payload bytes alone never identify a
// record.
type ExtensionBinding struct {
	OCIManifestDigest    string
	BundleManifestDigest string
	Payloads             []ExtensionPayload
}

// HoldsRecords reports whether r holds the record of any extension. A writer
// records every selection of a generation or none, so an attachment with only
// admissions holds no records, like a generation without an attachment.
func (r *ExtensionRecords) HoldsRecords() bool {
	return r != nil && len(r.Extensions) > 0
}

// Lookup returns the entry bound to every digest of binding.
func (r *ExtensionRecords) Lookup(binding ExtensionBinding) (ExtensionEntry, bool) {
	if r == nil {
		return ExtensionEntry{}, false
	}
	for _, entry := range r.Extensions {
		if entry.binding().equal(binding) {
			return entry, true
		}
	}
	return ExtensionEntry{}, false
}

func (e ExtensionEntry) binding() ExtensionBinding {
	return ExtensionBinding{OCIManifestDigest: e.OCIManifestDigest, BundleManifestDigest: e.BundleManifestDigest, Payloads: e.Payloads}
}

func (b ExtensionBinding) equal(other ExtensionBinding) bool {
	return b.OCIManifestDigest == other.OCIManifestDigest && b.BundleManifestDigest == other.BundleManifestDigest &&
		slices.Equal(sortedPayloads(b.Payloads), sortedPayloads(other.Payloads))
}

func sortedPayloads(payloads []ExtensionPayload) []ExtensionPayload {
	return slices.SortedFunc(slices.Values(payloads), func(a, b ExtensionPayload) int {
		return strings.Compare(a.FileName, b.FileName)
	})
}

// extensionAttachment is the payload of extensions.json. The writer binds it to
// one spec with GenerationID and SpecDigest.
type extensionAttachment struct {
	Format       int                          `json:"format"`
	GenerationID string                       `json:"generationID"`
	SpecDigest   string                       `json:"specDigest"`
	Extensions   []ExtensionEntry             `json:"extensions"`
	Admissions   []extensionprovenance.Record `json:"admissions,omitempty"`
	Layers       []LayerEntry                 `json:"layers,omitempty"`
}

// marshalExtensionRecords encodes the attachment for the spec with specDigest.
// Its lists are sorted so equal records encode to equal bytes.
func marshalExtensionRecords(generationID, specDigest string, records ExtensionRecords) ([]byte, error) {
	entries := slices.Clone(records.Extensions)
	for i := range entries {
		entries[i].Payloads = sortedPayloads(entries[i].Payloads)
	}
	slices.SortFunc(entries, func(a, b ExtensionEntry) int {
		return strings.Compare(a.Repository+"\x00"+a.OCIManifestDigest, b.Repository+"\x00"+b.OCIManifestDigest)
	})
	layers := slices.SortedFunc(slices.Values(records.Layers), func(a, b LayerEntry) int {
		return strings.Compare(a.Image.FileName, b.Image.FileName)
	})
	attachment := extensionAttachment{Format: extensionRecordsFormat, GenerationID: generationID, SpecDigest: specDigest, Extensions: entries, Admissions: extensionprovenance.NewRecords(records.Admissions).Records, Layers: layers}
	if err := validateExtensionAttachment(attachment); err != nil {
		return nil, err
	}
	return marshalVersionedRecordEnvelope(ExtensionRecordsRecordType, attachmentRecordVersion(attachment), attachment, nil)
}

// attachmentRecordVersion is the lowest recordVersion whose schema holds
// attachment.
func attachmentRecordVersion(attachment extensionAttachment) int {
	for _, entry := range attachment.Extensions {
		if len(entry.Record.Replacers) > 0 {
			return extensionRecordsVersion2
		}
		for _, image := range entry.Record.Images {
			if image.Uninventoried != "" {
				return extensionRecordsVersion2
			}
		}
		for _, file := range entry.Record.HookedFiles {
			if len(file.Content) > 0 {
				return extensionRecordsVersion2
			}
		}
	}
	return persistedRecordVersion
}

func validateExtensionAttachment(attachment extensionAttachment) error {
	if len(attachment.Admissions) > 0 {
		if err := (extensionprovenance.Records{Records: attachment.Admissions}).Validate(extensionrelease.ValidateRepository); err != nil {
			return fmt.Errorf("admissions: %w", err)
		}
	}
	layers := make(map[string]bool, len(attachment.Layers))
	for _, layer := range attachment.Layers {
		name := layer.Image.FileName
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("layer file name is required")
		}
		if layers[name] {
			return fmt.Errorf("duplicate layer %q", name)
		}
		if layer.Image.Class != extensionrecord.Sysext {
			return fmt.Errorf("layer %q must be a sysext", name)
		}
		if layer.Image.Uninventoried != "" {
			return fmt.Errorf("layer %q has no inventory", name)
		}
		if err := validateImageFacts(layer.Image); err != nil {
			return fmt.Errorf("layer: %w", err)
		}
		layers[name] = true
		if err := validateSHA256("layer "+name, layer.SHA256); err != nil {
			return err
		}
	}
	seen := make(map[string]bool, len(attachment.Extensions))
	for _, entry := range attachment.Extensions {
		if err := extensionrelease.ValidateRepository(entry.Repository); err != nil {
			return err
		}
		if err := validateManifestDigest("OCI manifest digest", entry.OCIManifestDigest); err != nil {
			return fmt.Errorf("extension %s: %w", entry.Repository, err)
		}
		if err := validateManifestDigest("bundle manifest digest", entry.BundleManifestDigest); err != nil {
			return fmt.Errorf("extension %s: %w", entry.Repository, err)
		}
		if len(entry.Payloads) == 0 {
			return fmt.Errorf("extension %s: payloads are required", entry.Repository)
		}
		for base, unit := range entry.Record.Replacers {
			if !slices.Contains(entry.Record.ReplacedUnits(), base) || unit == "" {
				return fmt.Errorf("extension %s: replacer %q of %q needs a replaces-unit claim and a unit", entry.Repository, unit, base)
			}
		}
		names := make(map[string]extensionrecord.Class, len(entry.Payloads))
		for _, payload := range entry.Payloads {
			if strings.TrimSpace(payload.FileName) == "" || strings.TrimSpace(payload.Role) == "" {
				return fmt.Errorf("extension %s: payload file name and role are required", entry.Repository)
			}
			if _, exists := names[payload.FileName]; exists {
				return fmt.Errorf("extension %s: duplicate payload %q", entry.Repository, payload.FileName)
			}
			class, ok := extensionrecord.PayloadClass(payload.Role)
			if !ok {
				return fmt.Errorf("extension %s: payload %q has unknown role %q", entry.Repository, payload.FileName, payload.Role)
			}
			names[payload.FileName] = class
			if err := validateSHA256("payload "+payload.FileName, payload.SHA256); err != nil {
				return fmt.Errorf("extension %s: %w", entry.Repository, err)
			}
		}
		if strings.TrimSpace(entry.Record.ArtifactKind) == "" {
			return fmt.Errorf("extension %s: record artifact kind is required", entry.Repository)
		}
		for _, image := range entry.Record.Images {
			class, exists := names[image.FileName]
			if !exists {
				return fmt.Errorf("extension %s: image %q has no matching payload", entry.Repository, image.FileName)
			}
			if image.Class != class {
				return fmt.Errorf("extension %s: image %q has class %q, expected %q", entry.Repository, image.FileName, image.Class, class)
			}
			delete(names, image.FileName)
			if err := validateImageFacts(image); err != nil {
				return fmt.Errorf("extension %s: %w", entry.Repository, err)
			}
		}
		if len(names) != 0 {
			return fmt.Errorf("extension %s: a payload has no image record", entry.Repository)
		}
		for _, file := range entry.Record.HookedFiles {
			if len(file.Content) == 0 {
				continue
			}
			if sum := sha256.Sum256(file.Content); hex.EncodeToString(sum[:]) != file.SHA256 {
				return fmt.Errorf("extension %s: content of hooked file %q does not match its digest", entry.Repository, file.Path)
			}
		}
		key := entry.OCIManifestDigest + " " + entry.BundleManifestDigest
		if seen[key] {
			return fmt.Errorf("extension %s: duplicate binding %s", entry.Repository, key)
		}
		seen[key] = true
	}
	return nil
}

func validateImageFacts(image extensionfacts.Image) error {
	if image.Uninventoried != "" {
		if image.Paths != nil || len(image.ReleaseRecord) != 0 {
			return fmt.Errorf("image %q is uninventoried and has contents", image.FileName)
		}
		return nil
	}
	if image.Paths == nil {
		return fmt.Errorf("image %q has no path inventory", image.FileName)
	}
	if len(image.ReleaseRecord) == 0 {
		return fmt.Errorf("image %q has no release record", image.FileName)
	}
	return nil
}

func validateManifestDigest(name, value string) error {
	hex, ok := strings.CutPrefix(value, "sha256:")
	if !ok {
		return fmt.Errorf("%s %q must start with sha256:", name, value)
	}
	return validateSHA256(name, hex)
}

// ReadExtensionRecords returns the records of a generation, or nil for a
// generation whose writer predates attachments. The spec's writtenBy decides
// whether an attachment must exist, so a generation that lost its attachment is
// reported as damaged instead of being taken for a legacy one. Reading the
// generation itself never consults the attachment: rollback to a generation
// with damaged records stays possible.
func ReadExtensionRecords(root string, generationID string) (*ExtensionRecords, error) {
	dir, err := GenerationDir(root, generationID)
	if err != nil {
		return nil, err
	}
	spec, _, writer, err := readGenerationMetadata(dir)
	if err != nil {
		return nil, err
	}
	damaged := func(format string, args ...any) error {
		return fmt.Errorf("%w: generation %s: %s", ErrExtensionRecordsDamaged, spec.GenerationID, fmt.Sprintf(format, args...))
	}
	data, err := os.ReadFile(filepath.Join(dir, extensionRecordsFile))
	missing := errors.Is(err, os.ErrNotExist)
	switch {
	case err != nil && !missing:
		return nil, err
	case writer == nil && missing:
		return nil, nil
	case writer == nil:
		return nil, damaged("%s exists but the spec was written before attachments", extensionRecordsFile)
	case missing:
		return nil, damaged("%s is missing although the spec was written by %q", extensionRecordsFile, writer.KatlVersion)
	}

	attachment, _, ok, err := decodeWrittenRecordEnvelope[extensionAttachment](data, ExtensionRecordsRecordType, extensionRecordsVersion2)
	switch {
	case errors.Is(err, persistedrecord.ErrUnsupportedRecord):
		return nil, fmt.Errorf("generation %s: extension records written by Katl %s: %w", spec.GenerationID, writer.KatlVersion, err)
	case err != nil:
		return nil, damaged("decode %s: %v", extensionRecordsFile, err)
	case !ok:
		return nil, damaged("%s is not a record envelope", extensionRecordsFile)
	}
	if attachment.Format < lowestExtensionRecordsFormat {
		return nil, damaged("attachment format %d is lower than the %d its writer produces", attachment.Format, lowestExtensionRecordsFormat)
	}
	envelope, err := persistedrecord.DecodeEnvelope(data)
	if err != nil {
		return nil, damaged("decode %s: %v", extensionRecordsFile, err)
	}
	if need := attachmentRecordVersion(attachment); envelope.RecordVersion < need {
		return nil, damaged("%s states recordVersion %d but holds recordVersion %d fields", extensionRecordsFile, envelope.RecordVersion, need)
	}
	if attachment.GenerationID != spec.GenerationID {
		return nil, damaged("attachment belongs to generation %q", attachment.GenerationID)
	}
	digest, err := CanonicalSpecDigest(spec)
	if err != nil {
		return nil, err
	}
	if attachment.SpecDigest != digest {
		return nil, damaged("attachment specDigest %q does not match the spec's %q", attachment.SpecDigest, digest)
	}
	if err := validateExtensionAttachment(attachment); err != nil {
		return nil, damaged("%v", err)
	}
	return &ExtensionRecords{Extensions: attachment.Extensions, Admissions: attachment.Admissions, Layers: attachment.Layers}, nil
}

// extensionRecordsMatch reports whether a published generation holds exactly
// the attachment that a writer supplies, with nil for a writer that supplies
// none. Spec and attachment are immutable once published.
func extensionRecordsMatch(dir string, writer *persistedrecord.Writer, want []byte) error {
	have, err := os.ReadFile(filepath.Join(dir, extensionRecordsFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if (writer != nil) != (want != nil) || !bytes.Equal(have, want) {
		return fmt.Errorf("generation extension records are immutable")
	}
	return nil
}

// writeExtensionAttachment makes the attachment of an unpublished generation
// durable. An attachment that exists without a spec is not evidence for this
// spec: it is replaced, or refused when this writer supplies none.
func writeExtensionAttachment(dir string, attachment []byte) error {
	path := filepath.Join(dir, extensionRecordsFile)
	if attachment != nil {
		return persistedrecord.WriteFileAtomic(path, attachment, 0o644)
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("generation extension records exist without their specification")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
