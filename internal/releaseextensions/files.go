package releaseextensions

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"

	"github.com/katl-dev/katl/internal/devstorage"
)

func SHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

// CopyRegular puts a regular file at destination. A symbolic link at source and
// an existing destination are refused, so a payload is built once and never
// reads outside its inputs.
func CopyRegular(source, destination string, mode os.FileMode) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("extension input must be a regular file: %s", source)
	}
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("extension payload already exists: %s", destination)
	}
	return devstorage.CloneFile(source, destination, mode)
}
