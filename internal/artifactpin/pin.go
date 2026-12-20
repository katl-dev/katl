// Package artifactpin checks a pinned build output against the digests its
// build recorded beside it.
package artifactpin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// VerifySidecars compares digest, the SHA-256 of the pinned file at path, with
// the digests its build recorded in the .sha256 and .json files beside it. The
// sidecars were written by the build that wrote path, so a mismatch means the
// files come from different builds. A sidecar that is absent is not checked:
// not every output has both.
func VerifySidecars(path, digest string) error {
	for _, sidecar := range []struct {
		suffix string
		read   func(data []byte) (string, error)
	}{
		{".sha256", checksumDigest},
		{".json", metadataDigest},
	} {
		data, err := os.ReadFile(path + sidecar.suffix)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", path+sidecar.suffix, err)
		}
		want, err := sidecar.read(data)
		if err != nil {
			return fmt.Errorf("read %s: %w", path+sidecar.suffix, err)
		}
		if want != "" && want != digest {
			return fmt.Errorf("pinned %s has sha256 %s but %s records %s: it was pinned across two builds; rerun", filepath.Base(path), digest, filepath.Base(path)+sidecar.suffix, want)
		}
	}
	return nil
}

// checksumDigest reads the digest from the sha256sum format the build writes.
func checksumDigest(data []byte) (string, error) {
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return "", errors.New("checksum file is empty")
	}
	return fields[0], nil
}

// metadataDigest reads the top-level sha256 of an artifact's metadata. Metadata
// without the field is not checked.
func metadataDigest(data []byte) (string, error) {
	var metadata struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		return "", fmt.Errorf("decode metadata: %w", err)
	}
	return metadata.SHA256, nil
}
