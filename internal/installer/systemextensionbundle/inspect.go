package systemextensionbundle

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/glibcabi"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// ABI is the extension ABI that v3 bundles are built for and inspected against.
const ABI = "katl-extension-1"

// TargetFactsError is the error of an inspection in which a rule needed facts
// that the target facts do not carry, so it could not judge the content. Its
// text lists every failure of that inspection.
type TargetFactsError struct {
	// Missing names the absent facts.
	Missing []string
	err     error
}

func (e *TargetFactsError) Error() string { return e.err.Error() }

func (e *TargetFactsError) Unwrap() error { return e.err }

// Inspect checks the exact, already verified payload readers of a decoded v3
// bundle. Readers are keyed by descriptor filename.
// The record depends only on the bundle. The target decides whether inspection
// fails, never what it records.
func Inspect(bundle Bundle, payloads map[string]io.ReaderAt, target targetfacts.Facts) (extensionfacts.Record, error) {
	result, _, err := inspect(bundle, payloads, target)
	return result, err
}

func inspect(bundle Bundle, payloads map[string]io.ReaderAt, target targetfacts.Facts) (extensionfacts.Record, *inspector, error) {
	if bundle.ArtifactKind != ABIArtifactKind {
		return extensionfacts.Record{}, nil, fmt.Errorf("image inspection requires a %s bundle", ABIArtifactKind)
	}
	baseline, err := glibcabi.Baseline()
	if err != nil {
		return extensionfacts.Record{}, nil, err
	}

	check := inspector{
		id: bundle.Name, target: target, baseline: baseline,
		libraryDir:   path.Join("/", extensionrecord.Prefix(bundle.Name), "lib"),
		classes:      make(map[string]string),
		claims:       make(map[extensionfacts.Claim]string),
		conflicts:    make(map[string]map[string]string),
		replacers:    make(map[string]string),
		objects:      make(map[string]*elfObject),
		unitAccounts: make(map[string]*unitAccount),
		elfBudget:    1 << 30,
	}
	idError := ValidateID(bundle.Name)
	reserved := slices.Contains(target.Policy.ReservedExtensionIDs, bundle.Name)
	check.privateID = idError == nil && !reserved
	if idError != nil {
		check.reject("extension id", "manifest.name", "%v. Choose a valid, unused id", idError)
	}
	for _, refusal := range idRefusals(target, bundle.Name) {
		check.reject("extension id", refusal.subject, "%s", refusal.reason)
	}

	architecture, err := extensionrecord.Architecture(bundle.Architecture)
	if err != nil || bundle.Architecture != "x86_64" {
		check.reject("architecture", "manifest.architecture", "the ABI supports x86-64. Build an x86-64 bundle")
	}
	var level string
	if len(bundle.SupportedRuntimeInterfaces) == 1 {
		level = bundle.SupportedRuntimeInterfaces[0]
	}
	for _, descriptor := range bundle.Payloads {
		name, err := extensionrecord.ImageName(descriptor.FileName)
		if err != nil {
			check.reject("image name", descriptor.FileName, "%v. Rebuild with the required image name", err)
			continue
		}
		class, known := extensionrecord.PayloadClass(descriptor.Role)
		if !known {
			continue
		}
		expected := extensionrecord.V3Sysext(level, architecture, ABI)
		if class == extensionrecord.Confext {
			expected = extensionrecord.V3Confext(architecture, ABI)
		}
		reader := payloads[descriptor.FileName]
		if reader == nil {
			check.reject("image inventory", descriptor.FileName, "payload is unavailable. Supply the declared image")
			continue
		}
		check.image(reader, descriptor.SizeBytes, class, descriptor.FileName, name, expected)
	}
	check.unvalidatedClasses()
	check.closure()
	check.accounts()
	check.runtimeHandlers()
	check.replacements(bundle.Claims)
	record := extensionfacts.Record{ArtifactKind: bundle.ArtifactKind, Images: check.images, Replacers: check.replacers}
	check.requirements(bundle, &record)
	check.elfSummary(&record)
	sortImages(record.Images)
	slices.SortFunc(check.hooked, func(a, b extensionfacts.HookedFile) int { return strings.Compare(a.Path, b.Path) })
	record.HookedFiles = check.hooked
	err = errors.Join(check.failures...)
	if len(check.missingFacts) > 0 {
		err = &TargetFactsError{Missing: check.missingFacts, err: err}
	}
	return record, &check, err
}

// sortImages orders the images of a record.
func sortImages(images []extensionfacts.Image) {
	slices.SortFunc(images, func(a, b extensionfacts.Image) int { return strings.Compare(a.FileName, b.FileName) })
}

type inspector struct {
	// conflicts maps each unit named by Conflicts= to the units that name it,
	// each with a file that does.
	conflicts map[string]map[string]string
	// replacers is the Replacers of the record.
	replacers      map[string]string
	id, libraryDir string
	privateID      bool
	target         targetfacts.Facts
	baseline       *glibcabi.Manifest
	failures       []error
	failureCounts  map[string]int
	missingFacts   []string
	budgetReported bool
	classes        map[string]string
	claims         map[extensionfacts.Claim]string
	configVersion  int
	configPath     string
	objects        map[string]*elfObject
	sysext         map[string]extensionimage.Entry
	elfBudget      int64
	unitAccounts   map[string]*unitAccount
	handlers       []runtimeHandler
	images         []extensionfacts.Image
	hooked         []extensionfacts.HookedFile
	// exportLookups counts the baseline export lookups that symbol binding makes.
	exportLookups int
	// bindingSteps counts the words and definers that symbol binding reads.
	bindingSteps int
}

// maxObjectFailures bounds the errors reported for one object, whatever rules
// it breaks.
const maxObjectFailures = 16

// reject is the only way the inspector reports a failure. Input that breaks a
// rule many times must not cost memory or output in proportion, so it keeps at
// most maxObjectFailures errors for each location and charges the text of
// every error it keeps to the inspection budget. Loops over untrusted input
// stop when exhausted reports that a location has no room left.
func (i *inspector) reject(rule, where, message string, args ...any) {
	if i.exhausted(where) {
		return
	}
	if i.failureCounts == nil {
		i.failureCounts = make(map[string]int)
	}
	i.failureCounts[where]++

	err := fmt.Errorf("%s at %q: %s", rule, where, fmt.Sprintf(message, args...))
	if budget := i.spendELF(len(err.Error())); budget != nil {
		// Failing to charge an error is itself the failure to report.
		if !i.budgetReported {
			i.budgetReported = true
			i.failures = append(i.failures, budget)
		}
		return
	}
	i.failures = append(i.failures, err)
	if i.failureCounts[where] == maxObjectFailures {
		i.failures = append(i.failures, fmt.Errorf("%s at %q: further errors are omitted. Fix the reported errors and inspect again", rule, where))
	}
}

// lacks records that a rule needs a fact the target facts do not carry. The
// rule still reports its own failure.
func (i *inspector) lacks(fact string) {
	if !slices.Contains(i.missingFacts, fact) {
		i.missingFacts = append(i.missingFacts, fact)
	}
}

// exhausted reports whether reject has reached its limit for a location.
func (i *inspector) exhausted(where string) bool {
	return i.failureCounts[where] >= maxObjectFailures
}

func (i *inspector) image(reader io.ReaderAt, size int64, class extensionrecord.Class, fileName, name string, expected extensionrecord.Record) {
	image, err := extensionimage.Open(reader, size, extensionimage.DefaultLimits())
	if err != nil {
		i.reject("image profile", name, "%v. Rebuild the image in the ADR-020 EROFS profile", err)
		return
	}
	entries, err := image.Entries()
	if err != nil {
		i.reject("image inventory", name, "%v. Rebuild the image in the ADR-020 EROFS profile", err)
		return
	}
	inventory, err := image.Inventory()
	if err != nil {
		i.reject("image inventory", name, "%v. Rebuild the image in the ADR-020 EROFS profile", err)
		return
	}
	facts := extensionfacts.Image{FileName: fileName, Class: class, Paths: inventory}
	records, err := extensionrecord.Path(class, name)
	if err != nil {
		i.reject("release record", name, "%v. Rebuild with the declared image name", err)
		return
	}
	record := "/" + records
	byPath := make(map[string]extensionimage.Entry, len(entries))
	for _, entry := range entries {
		byPath[entry.Path] = entry
	}
	if class == extensionrecord.Sysext {
		i.sysext = byPath
	}
	if _, present := byPath[record]; !present {
		i.reject("release record", record, "missing. Add the image's manifest-matching release record")
	}
	rules := i.layout(class)
	for _, entry := range entries {
		p := entry.Path
		i.entryType(entry, byPath, rules)
		if class == extensionrecord.Sysext && path.Dir(p) == i.libraryDir && i.baseline.HasSONAME(path.Base(p)) {
			i.reject("bundled SONAME", p, "this entry would shadow a baseline library. Link to the host copy")
		}
		pathClass := i.pathClass(entry, class, record, byPath, rules)
		if pathClass != "" {
			if _, present := i.classes[pathClass]; !present {
				i.classes[pathClass] = p
			}
		}
		if entry.Type != extensionimage.TypeRegular {
			continue
		}
		switch {
		case p == record:
			if data, ok := i.metadata(image, entry); ok {
				if err := extensionrecord.CheckV3(data, expected); err != nil {
					i.reject("release record", p, "%v. Render the record from the manifest", err)
				} else {
					facts.ReleaseRecord = expected
				}
			}
		case pathClass == "systemd.units":
			if data, ok := i.metadata(image, entry); ok {
				i.unit(p, data)
				i.hook(p, data, false)
			}
		case pathClass == "containerd.runtime":
			if data, ok := i.metadata(image, entry); ok {
				i.containerd(p, data)
				i.hook(p, data, true)
			}
		}
		if object := i.readELF(image, entry); object != nil {
			object.image, object.path = fileName, p
			i.objects[p] = object
		}
	}
	i.images = append(i.images, facts)
}

// ADR-020, Layout. Content that nothing judges is refused whatever it says, so
// that no published bundle holds what a later validator would refuse.
func (i *inspector) unvalidatedClasses() {
	for _, class := range slices.Sorted(maps.Keys(i.classes)) {
		if !slices.Contains(inspectedClasses, class) {
			i.reject("path class", i.classes[class], "%s content is not supported in an extension yet. Remove the files of this class", class)
		}
	}
}

func (i *inspector) metadata(image *extensionimage.Image, entry extensionimage.Entry) ([]byte, bool) {
	data, err := image.ReadMetadata(entry)
	if err == nil {
		return data, true
	}
	var limit *extensionimage.LimitError
	if errors.As(err, &limit) && limit.Limit == "metadata size" {
		i.reject("metadata size", entry.Path, "file exceeds %d bytes. Reduce the metadata size", extensionimage.MaxMetadataBytes)
		return nil, false
	}
	i.reject("metadata read", entry.Path, "%v. Rebuild the image", err)
	return nil, false
}

// ADR-020, Bundle contract, allows a stronger declaration than the image
// needs. Match the derived facts with the same operand evaluator used on targets.
func (i *inspector) requirements(bundle Bundle, result *extensionfacts.Record) {
	understated := false
	add := func(kind, name, comparison, operand, where string, values []string) {
		result.Requires = append(result.Requires, extensionfacts.Requirement{Kind: kind, Name: name, Comparison: comparison, Operand: json.RawMessage(operand)})
		for _, declared := range bundle.Requires {
			if declared.Kind == kind && declared.Name == name && declared.Comparison == comparison && satisfiedBy(declared, values) {
				return
			}
		}
		understated = true
		i.reject("manifest understates requirements", where, "requires %s %s %s %s. Declare the image requirement", kind, name, comparison, operand)
	}
	add("abi", "", "equals", strconv.Quote(ABI), "manifest.requires", []string{ABI})
	for _, class := range slices.Sorted(maps.Keys(i.classes)) {
		add("path-class", "", "provided", strconv.Quote(class), i.classes[class], []string{class})
	}
	if i.configVersion > 0 {
		version := strconv.Itoa(i.configVersion)
		// The exact declaration must imply this file's single version.
		result.Requires = append(result.Requires, extensionfacts.Requirement{Kind: "interface", Name: "containerd.config", Comparison: "exact", Operand: json.RawMessage("[" + strconv.Quote(version) + "]")})
		covered := false
		for _, req := range bundle.Requires {
			if req.Kind == "interface" && req.Name == "containerd.config" && req.Comparison == "exact" {
				var values []string
				covered = json.Unmarshal(req.Operand, &values) == nil && slices.Equal(values, []string{version})
			}
		}
		if !covered {
			understated = true
			i.reject("manifest understates requirements", i.configPath, "requires containerd.config exact %s. Declare only the drop-in's configuration version", version)
		}
	}
	// ADR-020, Persisted inputs, records the verified declaration, which can hold
	// requirements that no image implies. Sorting makes its order canonical.
	if !understated {
		result.Requires = slices.Clone(bundle.Requires)
		slices.SortFunc(result.Requires, func(a, b extensionfacts.Requirement) int {
			return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.Name, b.Name), bytes.Compare(a.Operand, b.Operand))
		})
	}
	for claim := range i.claims {
		result.Claims = append(result.Claims, claim)
	}
	slices.SortFunc(result.Claims, func(a, b extensionfacts.Claim) int {
		if order := strings.Compare(a.Kind, b.Kind); order != 0 {
			return order
		}
		return strings.Compare(a.Name, b.Name)
	})
	for _, claim := range result.Claims {
		if !slices.Contains(bundle.Claims, claim) {
			i.reject("manifest understates claims", i.claims[claim], "claim %s/%s is missing. Declare the claim", claim.Kind, claim.Name)
		}
	}
	for _, claim := range bundle.Claims {
		if _, exists := i.claims[claim]; !exists {
			i.reject("unverified manifest claim", "manifest.claims", "%s/%s was not derived from the images. Remove the unsupported claim", claim.Kind, claim.Name)
		}
	}
}

// hook records a file that an integration reads on the target. Keeping the
// content does not depend on whether the target admits the file: a record is
// used only when its whole inspection succeeds.
func (i *inspector) hook(p string, data []byte, keepContent bool) {
	sum := sha256.Sum256(data)
	file := extensionfacts.HookedFile{Path: strings.TrimPrefix(p, "/"), SHA256: hex.EncodeToString(sum[:])}
	if keepContent {
		file.Content = data
	}
	i.hooked = append(i.hooked, file)
}

// elfSummary records what the closure checks read of each ELF object. Needed
// libraries are deduplicated because a dynamic table may repeat an entry.
func (i *inspector) elfSummary(record *extensionfacts.Record) {
	for _, p := range slices.Sorted(maps.Keys(i.objects)) {
		object := i.objects[p]
		needed := slices.Compact(slices.Sorted(slices.Values(object.needed)))
		record.ELFObjects = append(record.ELFObjects, extensionfacts.ELFObject{Image: object.image, Path: strings.TrimPrefix(p, "/"), Shared: object.shared, Needed: needed})
	}
}
