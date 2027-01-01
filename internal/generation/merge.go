package generation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

// MergeCheckUnit is the boot step that observes the merge, so that a
// generation whose merged extensions differ from its selection starts no
// consumer.
const MergeCheckUnit = "katl-extension-merge-check.service"

// MergeRunner runs a command on the running system and returns its standard
// output.
type MergeRunner func(ctx context.Context, argv []string) ([]byte, error)

// MergeImage is the verdict on one extension image that a generation selects or
// the system has merged.
type MergeImage struct {
	Class extensionrecord.Class
	Name  string
	// Failures is empty when the image passed.
	Failures []string
}

// MergeObservation compares the merged extensions with the images that a
// generation selects for the merge. Extensions that the generation mounts are
// outside it.
type MergeObservation struct {
	GenerationID string
	// Images holds every selected and every merged image, sysexts first and by
	// name within a class.
	Images []MergeImage
	// RecordsHeld reports whether the generation holds extension records.
	RecordsHeld bool
	// Uncompared names the images whose membership and source were checked but
	// whose release record the generation does not hold.
	Uncompared []string
	// RecordsUnreadable says why the records of a known-good generation could
	// not be read.
	RecordsUnreadable string
}

// Passed reports whether the image is selected, merged and as selected.
func (o MergeObservation) Passed(class extensionrecord.Class, name string) bool {
	return slices.ContainsFunc(o.Images, func(image MergeImage) bool {
		return image.Class == class && image.Name == name && len(image.Failures) == 0
	})
}

// Failures returns one line per failed check, naming the class, image and
// reason.
func (o MergeObservation) Failures() []string {
	var lines []string
	for _, image := range o.Images {
		for _, reason := range image.Failures {
			lines = append(lines, fmt.Sprintf("%s image %s: %s", image.Class, image.Name, reason))
		}
	}
	return lines
}

// Summary describes what a passing observation established.
func (o MergeObservation) Summary() string {
	counts := map[extensionrecord.Class]int{}
	for _, image := range o.Images {
		counts[image.Class]++
	}
	records := "none"
	if o.RecordsHeld {
		records = "compared"
	}
	if o.RecordsUnreadable != "" {
		records = "unreadable"
	}
	summary := fmt.Sprintf("generation=%s sysexts=%d confexts=%d records=%s", o.GenerationID, counts[extensionrecord.Sysext], counts[extensionrecord.Confext], records)
	if len(o.Uncompared) > 0 {
		summary += " uncompared=" + strings.Join(o.Uncompared, ",")
	}
	return summary
}

type imageKey struct {
	class extensionrecord.Class
	name  string
}

type selectedImage struct {
	link ActivationLink
	// record is nil when the generation holds no record to compare.
	record extensionrecord.Record
	// unrecorded says that the generation must hold a record and does not.
	unrecorded bool
}

type listedImage struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// ObserveMerge compares what systemd has merged under root with what
// generation id selects. Membership and the source of each image come from
// systemd's own reports, never from Katl's activation links. It fails when the
// comparison cannot be made.
func ObserveMerge(ctx context.Context, root, id string, run MergeRunner) (MergeObservation, error) {
	spec, status, err := ReadGeneration(root, id)
	if err != nil {
		return MergeObservation{}, err
	}
	record := RecordFromSplit(spec, status)
	plan, err := PlanActivation(record)
	if err != nil {
		return MergeObservation{}, err
	}
	observation := MergeObservation{GenerationID: id}
	records, err := ReadExtensionRecords(root, id)
	switch {
	case err == nil:
	case IsKnownGood(status) && (errors.Is(err, ErrExtensionRecordsDamaged) || errors.Is(err, persistedrecord.ErrUnsupportedRecord)):
		// Rollback to an accepted generation must stay possible when only its
		// records are lost.
		observation.RecordsUnreadable = err.Error()
	default:
		return MergeObservation{}, fmt.Errorf("read extension records: %w", err)
	}
	observation.RecordsHeld = records.HoldsRecords()

	mounted, err := MountedExtensions(root, id, record.Sysexts)
	if err != nil {
		return MergeObservation{}, err
	}
	selected := selectedImages(record, plan, records, mounted)
	// A mounted sysext is named after its extension.
	mountedNames := map[imageKey]bool{}
	for _, extension := range mounted {
		mountedNames[imageKey{class: extensionrecord.Sysext, name: extension.ID}] = true
	}
	images := map[imageKey]*MergeImage{}
	image := func(key imageKey) *MergeImage {
		if images[key] == nil {
			images[key] = &MergeImage{Class: key.class, Name: key.name}
		}
		return images[key]
	}
	fail := func(key imageKey, format string, args ...any) {
		image(key).Failures = append(image(key).Failures, fmt.Sprintf(format, args...))
	}
	for _, class := range []extensionrecord.Class{extensionrecord.Sysext, extensionrecord.Confext} {
		command := "systemd-" + string(class)
		merged, err := mergedNames(ctx, run, command)
		if err != nil {
			return MergeObservation{}, err
		}
		sources, err := listedSources(ctx, run, command)
		if err != nil {
			return MergeObservation{}, err
		}
		for key := range selected {
			if key.class == class {
				image(key)
				if !merged[key.name] {
					fail(key, "selected but not merged")
				}
			}
		}
		for name := range merged {
			key := imageKey{class: class, name: name}
			want, ok := selected[key]
			if !ok {
				source := ""
				if paths := sources[name]; len(paths) > 0 {
					source = " (from " + strings.Join(paths, ", ") + ")"
				}
				reason := "merged but not selected"
				if mountedNames[key] {
					reason = "merged although the generation mounts it"
				}
				fail(key, "%s%s", reason, source)
				continue
			}
			// systemd reports the file or directory an entry resolves to, so
			// the merged content is what activation verified only at this path.
			if found := sources[name]; !slices.Equal(found, []string{want.link.SourcePath}) {
				fail(key, "activation source is %s, want %s", cmp.Or(strings.Join(found, ", "), "unknown"), want.link.SourcePath)
			}
			switch {
			case want.unrecorded:
				fail(key, "the generation holds no record for it")
			case want.record == nil:
				observation.Uncompared = append(observation.Uncompared, string(class)+":"+name)
			default:
				reasons, err := recordFailures(root, class, name, want.record)
				if err != nil {
					return MergeObservation{}, err
				}
				for _, reason := range reasons {
					fail(key, "%s", reason)
				}
			}
		}
	}
	for _, key := range slices.SortedFunc(maps.Keys(images), func(a, b imageKey) int {
		if a.class != b.class {
			// Sysexts first.
			return strings.Compare(string(b.class), string(a.class))
		}
		return strings.Compare(a.name, b.name)
	}) {
		observation.Images = append(observation.Images, *images[key])
	}
	slices.Sort(observation.Uncompared)
	return observation, nil
}

// selectedImages returns every image that activation links, with the release
// record that records holds for it.
func selectedImages(record Record, plan ActivationPlan, records *ExtensionRecords, mounted []MountedExtension) map[imageKey]selectedImage {
	// A writer that records extensions or layers records every Katl layer. One
	// that recorded neither, such as a host upgrade from an earlier release,
	// leaves nothing to compare them with.
	layersRecorded := records.HoldsRecords() || records != nil && len(records.Layers) > 0
	selected := map[imageKey]selectedImage{}
	payload := func(class extensionrecord.Class, ref ExtensionRef, link ActivationLink) {
		fileName := path.Base(link.ActivationPath)
		want := selectedImage{link: link}
		if _, ok := KatlLayer(ref); ok && class == extensionrecord.Sysext {
			facts := records.layerFacts(ref.SHA256, fileName)
			want.record = facts.ReleaseRecord
			want.unrecorded = facts.FileName == "" && layersRecorded
		} else if records.HoldsRecords() {
			want.record, want.unrecorded = records.payloadRecord(class, fileName, ref.SHA256)
		}
		selected[imageKey{class: class, name: strings.TrimSuffix(fileName, ".raw")}] = want
	}
	for i, ref := range record.Sysexts {
		if !isMounted(mounted, ref) {
			payload(extensionrecord.Sysext, ref, plan.Sysexts[i])
		}
	}
	for i, ref := range record.BundledConfexts {
		payload(extensionrecord.Confext, ref, plan.BundledConfexts[i])
	}
	for i, ref := range record.Confexts {
		link := plan.Confexts[i]
		// Katl renders this layer's release record from these values.
		want := extensionrecord.Record{
			extensionrecord.ID:           ref.Compatibility.ID,
			extensionrecord.VersionID:    ref.Compatibility.VersionID,
			extensionrecord.ConfextLevel: strconv.Itoa(ref.Compatibility.ConfextLevel),
		}
		selected[imageKey{class: extensionrecord.Confext, name: path.Base(link.ActivationPath)}] = selectedImage{link: link, record: want}
	}
	return selected
}

// payloadRecord returns the release record of the bundle image with this file
// name and digest, and whether the records lack it. An image recorded as
// uninventoried has neither a record to compare nor one missing.
func (r *ExtensionRecords) payloadRecord(class extensionrecord.Class, fileName, digest string) (extensionrecord.Record, bool) {
	for _, entry := range r.Extensions {
		for _, payload := range entry.Payloads {
			if payload.FileName != fileName || payload.SHA256 != digest {
				continue
			}
			for _, image := range entry.Record.Images {
				if image.FileName == fileName && image.Class == class {
					if image.Uninventoried != "" {
						return nil, false
					}
					return image.ReleaseRecord, false
				}
			}
		}
	}
	return nil, true
}

// mergedNames returns the images that command reports merged into any
// hierarchy.
func mergedNames(ctx context.Context, run MergeRunner, command string) (map[string]bool, error) {
	var hierarchies []struct {
		Extensions []string `json:"extensions"`
	}
	if err := mergeReport(ctx, run, []string{command, "status", "--json=short"}, &hierarchies); err != nil {
		return nil, err
	}
	if len(hierarchies) == 0 {
		return nil, fmt.Errorf("%s status reports no hierarchy", command)
	}
	merged := map[string]bool{}
	for _, hierarchy := range hierarchies {
		for _, name := range hierarchy.Extensions {
			merged[name] = true
		}
	}
	return merged, nil
}

// listedSources returns the resolved path of each image command would merge.
func listedSources(ctx context.Context, run MergeRunner, command string) (map[string][]string, error) {
	var listed []listedImage
	if err := mergeReport(ctx, run, []string{command, "list", "--json=short"}, &listed); err != nil {
		return nil, err
	}
	sources := map[string][]string{}
	for _, image := range listed {
		sources[image.Name] = append(sources[image.Name], image.Path)
	}
	return sources, nil
}

func mergeReport(ctx context.Context, run MergeRunner, argv []string, report any) error {
	output, err := run(ctx, argv)
	if err != nil {
		return fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	if err := json.Unmarshal(output, report); err != nil {
		return fmt.Errorf("decode %s: %w", strings.Join(argv, " "), err)
	}
	return nil
}

func recordFailures(root string, class extensionrecord.Class, name string, want extensionrecord.Record) ([]string, error) {
	relative, err := extensionrecord.Path(class, name)
	if err != nil {
		return nil, err
	}
	file, err := rootedPath(root, "/"+relative)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return []string{"merged release record is missing"}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read merged release record of %s: %w", name, err)
	}
	got, err := extensionrecord.ParseAll(data)
	if err != nil {
		return []string{"merged release record is invalid: " + err.Error()}, nil
	}
	fields := slices.Collect(maps.Keys(want))
	for field := range got {
		if _, ok := want[field]; !ok {
			fields = append(fields, field)
		}
	}
	slices.Sort(fields)
	var reasons []string
	for _, field := range fields {
		if got[field] != want[field] {
			reasons = append(reasons, fmt.Sprintf("release record differs in %s: %q, want %q", field, got[field], want[field]))
		}
	}
	return reasons, nil
}
