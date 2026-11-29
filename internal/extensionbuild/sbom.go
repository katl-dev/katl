package extensionbuild

import (
	"cmp"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	digest "github.com/opencontainers/go-digest"
)

// SBOMMediaType is the artifact type of the SBOM referrer and the media type
// of its SPDX 2.3 JSON document.
const SBOMMediaType = "application/spdx+json"

const spdxNoAssertion = "NOASSERTION"

// The document's types declare their fields in output order and hold no map,
// so that equal builds encode to equal bytes.
type spdxDocument struct {
	SPDXVersion       string             `json:"spdxVersion"`
	DataLicense       string             `json:"dataLicense"`
	SPDXID            string             `json:"SPDXID"`
	Name              string             `json:"name"`
	DocumentNamespace string             `json:"documentNamespace"`
	CreationInfo      spdxCreationInfo   `json:"creationInfo"`
	Packages          []spdxPackage      `json:"packages"`
	Files             []spdxFile         `json:"files"`
	Relationships     []spdxRelationship `json:"relationships"`
}

type spdxCreationInfo struct {
	Created  string   `json:"created"`
	Creators []string `json:"creators"`
}

type spdxPackage struct {
	SPDXID           string                `json:"SPDXID"`
	Name             string                `json:"name"`
	VersionInfo      string                `json:"versionInfo"`
	DownloadLocation string                `json:"downloadLocation"`
	FilesAnalyzed    bool                  `json:"filesAnalyzed"`
	VerificationCode *spdxVerificationCode `json:"packageVerificationCode,omitempty"`
	Checksums        []spdxChecksum        `json:"checksums,omitempty"`
	LicenseConcluded string                `json:"licenseConcluded,omitempty"`
	LicenseDeclared  string                `json:"licenseDeclared,omitempty"`
	CopyrightText    string                `json:"copyrightText,omitempty"`
}

type spdxVerificationCode struct {
	Value string `json:"packageVerificationCodeValue"`
}

type spdxChecksum struct {
	Algorithm string `json:"algorithm"`
	Value     string `json:"checksumValue"`
}

type spdxFile struct {
	SPDXID    string         `json:"SPDXID"`
	FileName  string         `json:"fileName"`
	Checksums []spdxChecksum `json:"checksums"`
	Comment   string         `json:"comment,omitempty"`
}

type spdxRelationship struct {
	Element string `json:"spdxElementId"`
	Type    string `json:"relationshipType"`
	Related string `json:"relatedSpdxElement"`
}

// describe returns the SBOM of the bundle with manifest digest bundle, built
// from entry. It lists the build's inputs rather than scanning the images:
// every source of the entry, and every regular file of trees, whose images must
// have been written so that each file carries its digests. The result depends
// only on the arguments.
func describe(name string, entry Entry, trees map[string]tree, bundle string) ([]byte, error) {
	manifest, err := digest.Parse(bundle)
	if err != nil {
		return nil, fmt.Errorf("bundle manifest digest %q: %w", bundle, err)
	}
	const documentID, packageID = "SPDXRef-DOCUMENT", "SPDXRef-Package"
	document := spdxDocument{
		SPDXVersion:       "SPDX-2.3",
		DataLicense:       "CC0-1.0",
		SPDXID:            documentID,
		Name:              name + "-" + entry.Tag(),
		DocumentNamespace: "https://katl.dev/spdx/extensions/" + name + "/" + entry.Tag() + "/" + manifest.Encoded(),
		CreationInfo:      spdxCreationInfo{Created: buildTime.Format(time.RFC3339), Creators: []string{"Tool: katl-extension-builder"}},
		Packages: []spdxPackage{{
			SPDXID: packageID, Name: name, VersionInfo: entry.Version,
			DownloadLocation: spdxNoAssertion, FilesAnalyzed: true,
		}},
		Relationships: []spdxRelationship{{documentID, "DESCRIBES", packageID}},
	}

	// A source name may hold an underscore, which an SPDX identifier may not,
	// so sources are numbered.
	sources := make(map[string]string, len(entry.Sources))
	for i, source := range entry.SourceNames() {
		id := fmt.Sprintf("SPDXRef-Source-%d", i+1)
		sources[source] = id
		document.Packages = append(document.Packages, spdxPackage{
			SPDXID: id, Name: source, VersionInfo: entry.Version,
			DownloadLocation: entry.Expand(entry.Sources[source].URL, Architecture),
			Checksums:        []spdxChecksum{{"SHA256", entry.Sources[source].SHA256}},
			LicenseConcluded: spdxNoAssertion, CopyrightText: spdxNoAssertion,
			LicenseDeclared: cmp.Or(entry.Sources[source].License, spdxNoAssertion),
		})
		document.Relationships = append(document.Relationships, spdxRelationship{packageID, "GENERATED_FROM", id})
	}

	files := tree{}
	for _, image := range trees {
		for name, e := range image {
			if e.mode.IsRegular() {
				files[name] = e
			}
		}
	}
	sums := make([]string, 0, len(files))
	for i, name := range slices.Sorted(maps.Keys(files)) {
		e := files[name]
		file := spdxFile{
			SPDXID:    fmt.Sprintf("SPDXRef-File-%d", i+1),
			FileName:  "./" + name,
			Checksums: []spdxChecksum{{"SHA1", e.sha1}, {"SHA256", e.sha256}},
		}
		document.Relationships = append(document.Relationships, spdxRelationship{packageID, "CONTAINS", file.SPDXID})
		if e.source != "" {
			document.Relationships = append(document.Relationships, spdxRelationship{file.SPDXID, "GENERATED_FROM", sources[e.source]})
		} else {
			file.Comment = "from " + e.origin
		}
		document.Files = append(document.Files, file)
		sums = append(sums, e.sha1)
	}

	// SPDX defines the package verification code as the SHA-1 of the files'
	// SHA-1 digests, sorted and concatenated.
	slices.Sort(sums)
	code := sha1.Sum([]byte(strings.Join(sums, "")))
	document.Packages[0].VerificationCode = &spdxVerificationCode{Value: hex.EncodeToString(code[:])}

	data, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}
