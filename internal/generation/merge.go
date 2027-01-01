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
// the system has merged or mounted.
type MergeImage struct {
	Class extensionrecord.Class
	Name  string
	// SHA256 is the digest of the selected payload. It is empty for a merged
	// image that is not selected and for the generated confext.
	SHA256 string
	// Mounted marks the verdict of the mount owner: the image is mounted at a
	// private prefix, or something is mounted or linked under its name.
	Mounted bool
	// Unmerged reports a selected image that systemd has not merged.
	Unmerged bool
	// Failures is empty when the image passed.
	Failures []string
}

// MergeObservation compares the merged and mounted extensions with the images
// that a generation selects. ObserveMerge fills in the merged ones, and the
// mount owner, whose Observe is the whole comparison, adds the mounted ones.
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

// Failures returns one line per failed check, naming the class, image and
// reason.
func (o MergeObservation) Failures() []string {
	var lines []string
	for _, image := range o.Images {
		kind := string(image.Class) + " image"
		if image.Mounted {
			kind = "extension"
		}
		for _, reason := range image.Failures {
			lines = append(lines, fmt.Sprintf("%s %s: %s", kind, image.Name, reason))
		}
	}
	return lines
}

// AddMounted adds failures to the verdict on the mounted sysext name, creating
// the verdict if the observation holds none.
func (o *MergeObservation) AddMounted(name, digest string, failures ...string) {
	i := slices.IndexFunc(o.Images, func(image MergeImage) bool {
		return image.Class == extensionrecord.Sysext && image.Name == name
	})
	if i < 0 {
		i = slices.IndexFunc(o.Images, func(image MergeImage) bool {
			return image.Class != extensionrecord.Sysext || image.Name > name
		})
		if i < 0 {
			i = len(o.Images)
		}
		o.Images = slices.Insert(o.Images, i, MergeImage{Class: extensionrecord.Sysext, Name: name})
	}
	image := &o.Images[i]
	image.Mounted = true
	image.SHA256 = cmp.Or(digest, image.SHA256)
	image.Failures = append(image.Failures, failures...)
}

// Passed reports whether the generation selects the image and every check of it
// passed.
func (o MergeObservation) Passed(class extensionrecord.Class, name string) bool {
	return slices.ContainsFunc(o.Images, func(image MergeImage) bool {
		return image.Class == class && image.Name == name && len(image.Failures) == 0
	})
}

// Check fails when an image of one of the classes did not pass, naming each. A
// caller passes the classes it has just merged again.
func (o MergeObservation) Check(classes ...extensionrecord.Class) error {
	o.Images = slices.DeleteFunc(slices.Clone(o.Images), func(image MergeImage) bool {
		return !slices.Contains(classes, image.Class)
	})
	if lines := o.Failures(); len(lines) > 0 {
		return fmt.Errorf("the merged extensions differ from the selection of generation %s: %s", o.GenerationID, strings.Join(lines, "; "))
	}
	return nil
}

// SelectsBundleImage reports whether record selects a bundle image that the
// observed generation selects too.
func (o MergeObservation) SelectsBundleImage(record Record, image MergeImage) bool {
	refs := record.BundledConfexts
	if image.Class == extensionrecord.Sysext {
		refs = record.Sysexts
	}
	return slices.ContainsFunc(refs, func(ref ExtensionRef) bool {
		_, layer := KatlLayer(ref)
		return !(layer && image.Class == extensionrecord.Sysext) && ref.SHA256 == image.SHA256 &&
			path.Base(ref.ActivationPath) == image.Name+".raw"
	})
}

// Summary describes what a passing observation established.
func (o MergeObservation) Summary() string {
	counts := map[extensionrecord.Class]int{}
	mounted := 0
	for _, image := range o.Images {
		if image.Mounted {
			mounted++
			continue
		}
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
	if mounted > 0 {
		summary += fmt.Sprintf(" mounted=%d", mounted)
	}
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
	// digest is the payload file's SHA-256, empty for the generated confext.
	digest string
	// record is nil when the generation holds no record to compare.
	record extensionrecord.Record
	// unrecorded says that the generation must hold a record and does not.
	unrecorded bool
}

type listedImage struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// ObserveRunningMerge is ObserveMerge for a system that has run on since boot.
// A live Kubernetes upgrade records its own copy of each unchanged image and
// leaves the link that systemd merged in the previous generation, so such a copy
// with the selected digest counts as the selected source.
func ObserveRunningMerge(ctx context.Context, root, id string, run MergeRunner) (MergeObservation, error) {
	return observeMerge(ctx, root, id, run, true)
}

// ObserveMerge compares what systemd has merged under root with what
// generation id selects. Membership and the source of each image come from
// systemd's own reports, never from Katl's activation links. It fails when the
// comparison cannot be made.
func ObserveMerge(ctx context.Context, root, id string, run MergeRunner) (MergeObservation, error) {
	return observeMerge(ctx, root, id, run, false)
}

func observeMerge(ctx context.Context, root, id string, run MergeRunner, copies bool) (MergeObservation, error) {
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
	selected, err := selectedImages(record, plan, records, mounted)
	if err != nil {
		return MergeObservation{}, err
	}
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
				image(key).SHA256 = selected[key].digest
				if !merged[key.name] {
					image(key).Unmerged = true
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
			if found := sources[name]; !slices.Equal(found, []string{want.link.SourcePath}) && !(copies && isSelectedCopy(root, found, want.digest)) {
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
func selectedImages(record Record, plan ActivationPlan, records *ExtensionRecords, mounted []MountedExtension) (map[imageKey]selectedImage, error) {
	// A writer that records extensions or layers records every Katl layer. One
	// that recorded neither, such as a host upgrade from an earlier release,
	// leaves nothing to compare them with.
	layersRecorded := records.HoldsRecords() || records != nil && len(records.Layers) > 0
	selected := map[imageKey]selectedImage{}
	payload := func(class extensionrecord.Class, ref ExtensionRef, link ActivationLink) error {
		fileName := path.Base(link.ActivationPath)
		name, err := extensionrecord.ImageName(fileName)
		if err != nil {
			return fmt.Errorf("%s %q: %w", class, ref.Name, err)
		}
		want := selectedImage{link: link, digest: ref.SHA256}
		if _, ok := KatlLayer(ref); ok && class == extensionrecord.Sysext {
			facts := records.layerFacts(ref.SHA256, fileName)
			want.record = facts.ReleaseRecord
			want.unrecorded = facts.FileName == "" && layersRecorded
		} else if records.HoldsRecords() {
			want.record, want.unrecorded = records.payloadRecord(class, fileName, ref.SHA256)
		}
		selected[imageKey{class: class, name: name}] = want
		return nil
	}
	sysexts, links := mergedSysexts(record, plan, mounted)
	for i, ref := range sysexts {
		if err := payload(extensionrecord.Sysext, ref, links[i]); err != nil {
			return nil, err
		}
	}
	for i, ref := range record.BundledConfexts {
		if err := payload(extensionrecord.Confext, ref, plan.BundledConfexts[i]); err != nil {
			return nil, err
		}
	}
	for i, ref := range record.Confexts {
		link := plan.Confexts[i]
		want := extensionrecord.GeneratedConfext(ref.Compatibility.ID, ref.Compatibility.VersionID, ref.Compatibility.ConfextLevel)
		selected[imageKey{class: extensionrecord.Confext, name: path.Base(link.ActivationPath)}] = selectedImage{link: link, record: want}
	}
	return selected, nil
}

// isSelectedCopy reports whether found is one file that Katl keeps for a
// generation and that holds the payload with this digest.
func isSelectedCopy(root string, found []string, digest string) bool {
	if digest == "" || len(found) != 1 || !strings.HasPrefix(path.Clean(found[0]), GenerationRecordsDir+"/") {
		return false
	}
	file, err := rootedPath(root, path.Clean(found[0]))
	return err == nil && VerifyFileSHA256(file, digest) == nil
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
