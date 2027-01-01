package extensionbuild

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"unicode/utf8"
)

const (
	// FingerprintAnnotation and SDKAnnotation are the record that the bundle
	// manifest carries.
	FingerprintAnnotation = "dev.katl.extension.fingerprint"
	SDKAnnotation         = "dev.katl.extension.sdk"

	fingerprintPrefix = "v1:sha256:"
)

// ComparableFingerprints reports whether two fingerprints are of one version,
// so that a difference between them means different inputs.
func ComparableFingerprints(a, b string) bool {
	return strings.HasPrefix(a, fingerprintPrefix) && strings.HasPrefix(b, fingerprintPrefix)
}

// fingerprinted is the canonical form that a v1 fingerprint hashes. A change to
// it is a new version: published tags are compared on the values it gave.
type fingerprinted struct {
	Recipe Recipe              `json:"recipe"`
	Entry  Entry               `json:"entry"`
	Files  []fingerprintedFile `json:"files"`
}

type fingerprintedFile struct {
	Path   string `json:"path"`
	Mode   string `json:"mode"`
	Link   string `json:"link,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// Fingerprint identifies the inputs of one recipe entry: the recipe without its
// versions, the entry, and every other file under the extension's directory,
// which is all that a build script can read. The SDK that builds them is not an
// input, and neither are YAML comments or other entries.
func Fingerprint(directory string, recipe Recipe, entry Entry) (string, error) {
	recipe.Versions = nil
	input := fingerprinted{Recipe: recipe, Entry: entry}
	err := walkDirectory(directory, func(name, location string, d fs.DirEntry) error {
		// The recipe counts by its parsed content, above.
		if name == RecipeFile {
			return nil
		}
		file, err := fingerprintFile(name, location, d)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		input.Files = append(input.Files, file)
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("fingerprint %s: %w", directory, err)
	}
	data, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return fingerprintPrefix + hex.EncodeToString(sum[:]), nil
}

func fingerprintFile(name, location string, d fs.DirEntry) (fingerprintedFile, error) {
	e, err := readItem(location, d)
	if err != nil {
		return fingerprintedFile{}, err
	}
	// JSON replaces other bytes, which would give two names one encoding.
	if !utf8.ValidString(name) || !utf8.ValidString(e.link) {
		return fingerprintedFile{}, errors.New("names and link targets must be UTF-8")
	}
	file := fingerprintedFile{Path: name, Mode: e.mode.String(), Link: e.link}
	if !e.mode.IsRegular() {
		return file, nil
	}
	body, err := e.open()
	if err != nil {
		return fingerprintedFile{}, err
	}
	defer body.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, body); err != nil {
		return fingerprintedFile{}, err
	}
	file.SHA256 = hex.EncodeToString(hash.Sum(nil))
	return file, nil
}
