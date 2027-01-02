// Package extensionfacts defines the record that inspecting an extension
// bundle establishes. The record depends only on the bundle, never on the
// target that inspects it, so a generation can persist it and later decisions
// can reuse it.
package extensionfacts

import (
	"encoding/json"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/pathinventory"
)

// Requirement is one condition a bundle places on its target.
type Requirement struct {
	Kind       string          `json:"kind"`
	Name       string          `json:"name,omitempty"`
	Comparison string          `json:"comparison"`
	Operand    json.RawMessage `json:"operand"`
}

// Claim is a name that a bundle takes exclusively on its target.
type Claim struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// ReplacesUnitClaim is the kind of the claim by which a bundle replaces a base
// unit. Its name is the unit.
const ReplacesUnitClaim = "replaces-unit"

// ABIArtifactKind is the artifact kind of a bundle built for the extension ABI.
const ABIArtifactKind = "katl.system-extension.v3"

// Record is everything inspection establishes about one bundle.
type Record struct {
	ArtifactKind string        `json:"artifactKind"`
	Requires     []Requirement `json:"requires,omitempty"`
	Claims       []Claim       `json:"claims,omitempty"`
	// Replacers maps each unit of a replaces-unit claim to the unit of the
	// bundle that replaces it.
	Replacers   map[string]string `json:"replacers,omitempty"`
	Images      []Image           `json:"images,omitempty"`
	ELFObjects  []ELFObject       `json:"elfObjects,omitempty"`
	HookedFiles []HookedFile      `json:"hookedFiles,omitempty"`
}

// ReplacedUnits returns the base units that the extension replaces.
func (r Record) ReplacedUnits() []string {
	var units []string
	for _, claim := range r.Claims {
		if claim.Kind == ReplacesUnitClaim {
			units = append(units, claim.Name)
		}
	}
	return units
}

// Image records the contents of one image under its activation file name.
type Image struct {
	FileName      string                  `json:"fileName"`
	Class         extensionrecord.Class   `json:"class"`
	ReleaseRecord extensionrecord.Record  `json:"releaseRecord"`
	Paths         pathinventory.Inventory `json:"paths"`
	// Uninventoried says why the image has neither an inventory nor a release
	// record. It is empty when Paths is the image's inventory, which may itself
	// be empty.
	Uninventoried string `json:"uninventoried,omitempty"`
}

// ELFObject summarizes one ELF file of an image. Path is slash-separated and
// relative to the image root, as in a path inventory.
type ELFObject struct {
	Image  string   `json:"image"`
	Path   string   `json:"path"`
	Shared bool     `json:"shared"`
	Needed []string `json:"needed,omitempty"`
}

// HookedFile is a file that an integration reads on the target. SHA256 is
// lowercase hex.
type HookedFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	// Content is the file itself, kept only for a containerd runtime drop-in so
	// that the effective handlers can be reported without fetching the bundle.
	Content []byte `json:"content,omitempty"`
}
