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

// Record is everything inspection establishes about one bundle.
type Record struct {
	ArtifactKind   string         `json:"artifactKind"`
	Requires       []Requirement  `json:"requires,omitempty"`
	Claims         []Claim        `json:"claims,omitempty"`
	ReleaseRecords ReleaseRecords `json:"releaseRecords"`
	Images         []Image        `json:"images,omitempty"`
	ELFObjects     []ELFObject    `json:"elfObjects,omitempty"`
	HookedFiles    []HookedFile   `json:"hookedFiles,omitempty"`
}

// ReleaseRecords holds the extension release record of each image class. A
// class the bundle has no image for is nil.
type ReleaseRecords struct {
	Sysext  extensionrecord.Record `json:"sysext,omitempty"`
	Confext extensionrecord.Record `json:"confext,omitempty"`
}

// Image is the typed path inventory of one image. FileName is the payload's
// activation file name.
type Image struct {
	FileName string                  `json:"fileName"`
	Class    extensionrecord.Class   `json:"class"`
	Paths    pathinventory.Inventory `json:"paths"`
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
}
