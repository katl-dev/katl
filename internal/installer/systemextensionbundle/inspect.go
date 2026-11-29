package systemextensionbundle

import (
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

const extensionABI = "katl-extension-1"

// Inspection contains the requirements and claims established by static inspection.
type Inspection struct {
	Requires []extensionfacts.Requirement
	Claims   []extensionfacts.Claim
}

// Inspect checks the exact, already verified payload readers of a decoded v3
// bundle. Readers are keyed by descriptor filename. Plugins are absolute image
// paths from the author recipe. All ELF files are inspected even without a recipe.
func Inspect(bundle Bundle, payloads map[string]io.ReaderAt, target targetfacts.Facts, plugins []string) (Inspection, error) {
	result, _, err := inspect(bundle, payloads, target, plugins)
	return result, err
}

func inspect(bundle Bundle, payloads map[string]io.ReaderAt, target targetfacts.Facts, plugins []string) (Inspection, *inspector, error) {
	if bundle.ArtifactKind != ABIArtifactKind {
		return Inspection{}, nil, fmt.Errorf("image inspection requires a %s bundle", ABIArtifactKind)
	}
	baseline, err := glibcabi.Baseline()
	if err != nil {
		return Inspection{}, nil, err
	}

	check := inspector{
		id: bundle.Name, target: target, baseline: baseline,
		libraryDir:   path.Join("/usr/lib", bundle.Name, "lib"),
		classes:      make(map[string]string),
		claims:       make(map[extensionfacts.Claim]string),
		objects:      make(map[string]*elfObject),
		unitAccounts: make(map[string]*unitAccount),
		elfBudget:    1 << 30,
	}
	idError := ValidateID(bundle.Name)
	reserved := slices.Contains(target.Policy.ReservedExtensionIDs, bundle.Name)
	check.privateID = idError == nil && !reserved
	if idError != nil {
		check.reject("extension id", "manifest.name", "%v. Choose a valid, unused id", idError)
	} else if reserved {
		check.reject("extension id", "manifest.name", "%q is a reserved integration name on the target. Choose an unused id", bundle.Name)
	}
	for _, conflict := range target.ExtensionIDConflicts(bundle.Name) {
		check.reject("extension id", conflict, "the target base already owns this prefix. Choose an unused id")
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
		var class extensionrecord.Class
		var expected extensionrecord.Record
		switch descriptor.Role {
		case SysextRole:
			class = extensionrecord.Sysext
			expected = extensionrecord.V3Sysext(level, architecture, extensionABI)
		case ConfextRole:
			class = extensionrecord.Confext
			expected = extensionrecord.V3Confext(architecture, extensionABI)
		default:
			continue
		}
		reader := payloads[descriptor.FileName]
		if reader == nil {
			check.reject("image inventory", descriptor.FileName, "payload is unavailable. Supply the declared image")
			continue
		}
		check.image(reader, descriptor.SizeBytes, class, name, expected)
	}
	check.closure(plugins)
	check.accounts()
	result := check.requirements(bundle)
	return result, &check, errors.Join(check.failures...)
}

type inspector struct {
	id, libraryDir string
	privateID      bool
	target         targetfacts.Facts
	baseline       *glibcabi.Manifest
	failures       []error
	failureCounts  map[string]int
	budgetReported bool
	classes        map[string]string
	claims         map[extensionfacts.Claim]string
	configVersion  int
	configPath     string
	objects        map[string]*elfObject
	sysext         map[string]extensionimage.Entry
	elfBudget      int64
	unitAccounts   map[string]*unitAccount
	// exportLookups counts the baseline export lookups that symbol binding makes.
	exportLookups int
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

// exhausted reports whether reject has reached its limit for a location.
func (i *inspector) exhausted(where string) bool {
	return i.failureCounts[where] >= maxObjectFailures
}

func (i *inspector) image(reader io.ReaderAt, size int64, class extensionrecord.Class, name string, expected extensionrecord.Record) {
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
				}
			}
		case pathClass == "systemd.units":
			if data, ok := i.metadata(image, entry); ok {
				i.unit(p, data)
			}
		case pathClass == "containerd.runtime":
			if data, ok := i.metadata(image, entry); ok {
				i.containerd(p, data)
			}
		}
		if object := i.readELF(image, entry); object != nil {
			i.objects[p] = object
		}
	}
}

func (i *inspector) metadata(image *extensionimage.Image, entry extensionimage.Entry) ([]byte, bool) {
	const maxMetadata = 1 << 20
	if entry.Size > maxMetadata {
		i.reject("metadata size", entry.Path, "file exceeds %d bytes. Reduce the metadata size", maxMetadata)
		return nil, false
	}
	reader, err := image.Open(entry)
	if err == nil {
		var data []byte
		data, err = io.ReadAll(reader)
		if err == nil {
			return data, true
		}
	}
	i.reject("metadata read", entry.Path, "%v. Rebuild the image", err)
	return nil, false
}

// ADR-020, Bundle contract, allows a stronger declaration than the image
// needs. Match the derived facts with the same operand evaluator used on targets.
func (i *inspector) requirements(bundle Bundle) Inspection {
	result := Inspection{}
	add := func(kind, name, comparison, operand, where string, values []string) {
		result.Requires = append(result.Requires, extensionfacts.Requirement{Kind: kind, Name: name, Comparison: comparison, Operand: json.RawMessage(operand)})
		for _, declared := range bundle.Requires {
			if declared.Kind == kind && declared.Name == name && declared.Comparison == comparison && satisfiedBy(declared, values) {
				return
			}
		}
		i.reject("manifest understates requirements", where, "requires %s %s %s %s. Declare the image requirement", kind, name, comparison, operand)
	}
	add("abi", "", "equals", strconv.Quote(extensionABI), "manifest.requires", []string{extensionABI})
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
			i.reject("manifest understates requirements", i.configPath, "requires containerd.config exact %s. Declare only the drop-in's configuration version", version)
		}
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
	return result
}
