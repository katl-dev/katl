// Package releasebundle defines the on-disk format of a KatlOS release bundle.
package releasebundle

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const ChecksumsName = "SHA256SUMS"

// NotesName is the file regenerated from all flavours during combination.
const NotesName = "RELEASE_NOTES.md"

// ReadChecksums reads the SHA256SUMS file at path into a name-to-digest map.
func ReadChecksums(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return DecodeChecksums(data)
}

// DecodeChecksums reads SHA256SUMS content into a name-to-digest map.
func DecodeChecksums(data []byte) (map[string]string, error) {
	sums := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if len(line) < 67 || line[64:66] != "  " {
			return nil, errors.New("invalid SHA256SUMS entry")
		}
		digest, name := line[:64], line[66:]
		if _, err := hex.DecodeString(digest); err != nil {
			return nil, errors.New("invalid SHA256SUMS digest")
		}
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\r\n") || name == ChecksumsName || sums[name] != "" {
			return nil, fmt.Errorf("unsafe or duplicate SHA256SUMS filename %q", name)
		}
		sums[name] = digest
	}
	return sums, nil
}

// VerifyChecksums verifies the byte contents and returns the names of the assets.
func VerifyChecksums(dir string) ([]string, error) {
	expected, err := ReadChecksums(filepath.Join(dir, ChecksumsName))
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			return nil, fmt.Errorf("release bundle contains a nonregular file: %s", entry.Name())
		}
		if entry.Name() == ChecksumsName {
			continue
		}
		if expected[entry.Name()] == "" {
			return nil, fmt.Errorf("release file is not checksummed: %s", entry.Name())
		}
		file, err := os.Open(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		hash := sha256.New()
		_, copyErr := io.Copy(hash, file)
		closeErr := file.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			return nil, err
		}
		if hex.EncodeToString(hash.Sum(nil)) != expected[entry.Name()] {
			return nil, fmt.Errorf("checksum mismatch: %s", entry.Name())
		}
		delete(expected, entry.Name())
		names = append(names, entry.Name())
	}
	if len(expected) != 0 {
		return nil, errors.New("release bundle is missing files listed in SHA256SUMS")
	}
	if len(names) == 0 {
		return nil, errors.New("release bundle is empty")
	}
	sort.Strings(names)
	return names, nil
}
