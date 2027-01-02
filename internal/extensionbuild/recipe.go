// Package extensionbuild builds an external system extension, an OCI layout
// of a katl.system-extension.v3 bundle, from a recipe and its rootfs
// directory. It runs unprivileged in three steps: Fetch downloads the pinned
// sources, Compile runs the recipe's build script, and Build packs the result.
// Only Compile runs recipe code, and none of the three executes a file that it
// packs.
package extensionbuild

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/github/go-spdx/v2/spdxexp"
	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"gopkg.in/yaml.v3"
)

const (
	// RecipeFile names the recipe in an extension's directory.
	RecipeFile = "recipe.yaml"
	// RootfsDirectory holds an extension's own files: usr and opt to the
	// sysext, etc to the confext.
	RootfsDirectory = "rootfs"

	// APIVersion and Kind identify a recipe.
	APIVersion = "extensions.katl.dev/v1alpha1"
	Kind       = "Extension"
	// RuntimeInterface is the runtime interface an extension's sysext
	// declares as its SYSEXT_LEVEL.
	RuntimeInterface = "katl-runtime-1"
)

// Recipe is the content and the versions of one extension. Each entry of
// Versions is a supported line, published under its own tag.
//
// The json names of Recipe and of the types it holds are part of the v1
// fingerprint: a new field must carry omitempty, so that a recipe without it
// keeps its fingerprint.
type Recipe struct {
	APIVersion string    `yaml:"apiVersion" json:"apiVersion"`
	Kind       string    `yaml:"kind" json:"kind"`
	Name       string    `yaml:"name" json:"name"`
	ABI        string    `yaml:"abi" json:"abi"`
	Build      *Script   `yaml:"build,omitempty" json:"build,omitempty"`
	Install    []Install `yaml:"install,omitempty" json:"install,omitempty"`
	// ReplacesUnits names the base units the extension replaces. Each needs a
	// unit of the extension with Conflicts= on it.
	ReplacesUnits []string `yaml:"replacesUnits,omitempty" json:"replacesUnits,omitempty"`
	// Requires lists what the extension needs of a target that inspection
	// cannot derive from its images.
	Requires []Requirement `yaml:"requires,omitempty" json:"requires,omitempty"`
	Versions []Entry       `yaml:"versions" json:"versions,omitempty"`
}

// Requirement is one entry of a recipe's requires list, written as the bundle
// manifest writes it.
type Requirement struct {
	Kind       string `yaml:"kind" json:"kind"`
	Name       string `yaml:"name,omitempty" json:"name,omitempty"`
	Comparison string `yaml:"comparison" json:"comparison"`
	Operand    any    `yaml:"operand" json:"operand"`
}

// Script compiles content from source. Script is a shell script in the
// extension's directory, and Sources names the one source that it finds
// unpacked in SOURCE_DIR.
type Script struct {
	Script  string   `yaml:"script" json:"script"`
	Sources []string `yaml:"sources" json:"sources"`
}

// Install places a file from a source into the extension. A From with a Path
// names a member of an archive source; without one, the source is the file.
type Install struct {
	From string `yaml:"from" json:"from"`
	Path string `yaml:"path,omitempty" json:"path,omitempty"`
	To   string `yaml:"to" json:"to"`
}

// Entry is one version of an extension. Its source digests are the authority
// the build verifies against.
type Entry struct {
	Version  string            `yaml:"version" json:"version"`
	Revision int               `yaml:"revision" json:"revision"`
	Sources  map[string]Source `yaml:"sources" json:"sources,omitempty"`
}

type Source struct {
	URL    string `yaml:"url" json:"url"`
	SHA256 string `yaml:"sha256" json:"sha256"`
	// License is the SPDX license expression the author declares for what the
	// source holds. The SBOM records it as written, and an empty one as
	// NOASSERTION.
	License string `yaml:"license,omitempty" json:"license,omitempty"`
}

var (
	// versionPattern is what the extension versioning of renovate/cluster.json
	// can order, before the -katl.REVISION that a tag appends.
	versionPattern    = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,2}(-[0-9A-Za-z.-]+)?$`)
	sourceNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	digestPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	substitution      = regexp.MustCompile(`\$\{[^}]*\}`)
)

// ParseRecipe decodes and validates a recipe. Digests are not required to be
// well formed here, because pin writes them, and Entry.Pinned reports a
// digest that is missing.
func ParseRecipe(data []byte) (Recipe, error) {
	var recipe Recipe
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&recipe); err != nil {
		return Recipe{}, fmt.Errorf("decode %s: %w", RecipeFile, err)
	}
	if err := decoder.Decode(&yaml.Node{}); !errors.Is(err, io.EOF) {
		return Recipe{}, fmt.Errorf("decode %s: want exactly one YAML document", RecipeFile)
	}
	if err := recipe.validate(); err != nil {
		return Recipe{}, fmt.Errorf("%s: %w", RecipeFile, err)
	}
	return recipe, nil
}

func (r Recipe) validate() error {
	if r.APIVersion != APIVersion || r.Kind != Kind {
		return fmt.Errorf("apiVersion and kind must be %s and %s", APIVersion, Kind)
	}
	if err := systemextensionbundle.ValidateID(r.Name); err != nil {
		return err
	}
	if r.ABI != systemextensionbundle.ABI {
		return fmt.Errorf("abi must be %s, got %q", systemextensionbundle.ABI, r.ABI)
	}
	if err := r.validateRequires(); err != nil {
		return fmt.Errorf("requires: %w", err)
	}
	if len(r.Versions) == 0 {
		return errors.New("versions must list at least one entry")
	}

	seen := make(map[string]bool, len(r.Versions))
	for _, entry := range r.Versions {
		// A prerelease holding -katl. would read as part of the revision.
		if !versionPattern.MatchString(entry.Version) || strings.Contains(entry.Version, "-katl.") {
			return fmt.Errorf("version %q is not accepted: use up to three numeric parts and an optional prerelease, such as 1.2.3 or 1.2.3-rc.1", entry.Version)
		}
		if seen[entry.Version] {
			return fmt.Errorf("version %q is listed twice", entry.Version)
		}
		seen[entry.Version] = true
		if entry.Revision < 1 {
			return fmt.Errorf("version %s: revision must be at least 1", entry.Version)
		}
		if err := entry.validateSources(); err != nil {
			return fmt.Errorf("version %s: %w", entry.Version, err)
		}
	}

	if err := r.validateBuild(); err != nil {
		return fmt.Errorf("build: %w", err)
	}

	for _, install := range r.Install {
		if install.From == "" || install.To == "" {
			return errors.New("every install entry needs from and to")
		}
		for _, entry := range r.Versions {
			if _, ok := entry.Sources[install.From]; !ok {
				return fmt.Errorf("install from %q: version %s has no such source", install.From, entry.Version)
			}
		}
		if err := checkSubstitutions(install.Path); err != nil {
			return fmt.Errorf("install from %q: path: %w", install.From, err)
		}
	}
	return nil
}

func (r Recipe) validateRequires() error {
	for _, requirement := range r.Requires {
		if requirement.Kind == "abi" || requirement.Kind == "path-class" {
			return fmt.Errorf("the build derives every %s requirement; remove the entry", requirement.Kind)
		}
	}
	requirements, err := r.requirements()
	if err != nil {
		return err
	}
	return systemextensionbundle.ValidateRequirements(requirements)
}

// requirements is what the recipe's bundle requires before inspection: its ABI
// and the entries of requires.
func (r Recipe) requirements() ([]extensionfacts.Requirement, error) {
	requirements := []extensionfacts.Requirement{
		{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(strconv.Quote(systemextensionbundle.ABI))},
	}
	for _, declared := range r.Requires {
		operand, err := json.Marshal(declared.Operand)
		if err != nil {
			return nil, fmt.Errorf("%s operand: %w", declared.Kind, err)
		}
		requirements = append(requirements, extensionfacts.Requirement{
			Kind: declared.Kind, Name: declared.Name, Comparison: declared.Comparison, Operand: operand,
		})
	}
	return requirements, nil
}

func (r Recipe) validateBuild() error {
	if r.Build == nil {
		return nil
	}
	if !filepath.IsLocal(r.Build.Script) {
		return fmt.Errorf("script %q must be a path inside the extension's directory", r.Build.Script)
	}
	if len(r.Build.Sources) != 1 {
		return fmt.Errorf("sources must name exactly one source, not %d", len(r.Build.Sources))
	}
	for _, entry := range r.Versions {
		if _, ok := entry.Sources[r.Build.Sources[0]]; !ok {
			return fmt.Errorf("version %s has no source %q", entry.Version, r.Build.Sources[0])
		}
	}
	return nil
}

func (e Entry) validateSources() error {
	for name, source := range e.Sources {
		if !sourceNamePattern.MatchString(name) {
			return fmt.Errorf("source name %q must match %s", name, sourceNamePattern)
		}
		if !strings.HasPrefix(source.URL, "https://") && !strings.HasPrefix(source.URL, "http://") {
			return fmt.Errorf("source %s: url must be an http or https URL", name)
		}
		if err := checkSubstitutions(source.URL); err != nil {
			return fmt.Errorf("source %s: url: %w", name, err)
		}
		if source.License != "" && !listedLicenses(source.License) {
			return fmt.Errorf("source %q: license %q is not an SPDX expression of listed identifiers; use an identifier from https://spdx.org/licenses/ or omit license", name, source.License)
		}
	}
	return nil
}

// listedLicenses reports whether expression is an SPDX license expression that
// names only identifiers on the SPDX lists.
func listedLicenses(expression string) bool {
	// spdxexp refuses a LicenseRef or DocumentRef only when it is the whole
	// expression. No listed identifier contains either prefix.
	if strings.Contains(expression, "LicenseRef-") || strings.Contains(expression, "DocumentRef-") {
		return false
	}
	valid, _ := spdxexp.ValidateLicenses([]string{expression})
	return valid
}

// checkSubstitutions rejects any ${...} other than the two a recipe may use.
func checkSubstitutions(value string) error {
	for _, match := range substitution.FindAllString(value, -1) {
		if match != "${version}" && match != "${arch}" {
			return fmt.Errorf("%s is not a substitution; only ${version} and ${arch} are", match)
		}
	}
	return nil
}

// Entry returns the entry for version. An empty version selects the only
// entry; with several, it is an error that lists them.
func (r Recipe) Entry(version string) (Entry, error) {
	if version == "" {
		if len(r.Versions) == 1 {
			return r.Versions[0], nil
		}
		return Entry{}, fmt.Errorf("%s lists versions %s; name one", RecipeFile, strings.Join(r.versionNames(), ", "))
	}
	for _, entry := range r.Versions {
		if entry.Version == version {
			return entry, nil
		}
	}
	return Entry{}, fmt.Errorf("%s has no version %q; it lists %s", RecipeFile, version, strings.Join(r.versionNames(), ", "))
}

func (r Recipe) versionNames() []string {
	names := make([]string, len(r.Versions))
	for i, entry := range r.Versions {
		names[i] = entry.Version
	}
	return names
}

// Tag is the OCI tag an entry publishes under.
func (e Entry) Tag() string {
	return fmt.Sprintf("%s-katl.%d", e.Version, e.Revision)
}

// SourceNames lists the entry's sources in a fixed order.
func (e Entry) SourceNames() []string {
	names := make([]string, 0, len(e.Sources))
	for name := range e.Sources {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Expand substitutes ${version} and ${arch} in a URL or archive path.
func (e Entry) Expand(value, architecture string) string {
	return strings.NewReplacer("${version}", e.Version, "${arch}", architecture).Replace(value)
}

// Pinned reports the first source whose digest is not a SHA-256 in lowercase
// hex, and so must be pinned before the entry can be built.
func (e Entry) Pinned() error {
	for _, name := range e.SourceNames() {
		if !digestPattern.MatchString(e.Sources[name].SHA256) {
			return fmt.Errorf("source %s has no pinned sha256", name)
		}
	}
	return nil
}
