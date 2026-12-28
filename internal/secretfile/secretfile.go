// Package secretfile owns the rules for secret files an operator keeps on a
// workstation: only the owner can read a plaintext file, a SOPS file is
// decrypted into memory, and a write is durable and atomic at mode 0600.
package secretfile

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/katl-dev/katl/internal/persistedrecord"
	"gopkg.in/yaml.v3"
)

// Read returns the plaintext of the secret YAML file at path, and whether the
// file on disk is SOPS encrypted. kind names the file in errors. A missing file
// is reported as os.ErrNotExist.
func Read(kind, path string) (data []byte, encrypted bool, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, false, fmt.Errorf("inspect %s %s: %w", kind, path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s %s must be a regular file", kind, path)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	var document struct {
		SOPS *yaml.Node `yaml:"sops"`
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, false, fmt.Errorf("read %s %s: invalid YAML", kind, path)
	}
	if document.SOPS != nil {
		// The durable file stays encrypted: reading never rewrites it.
		data, err = Decrypt(path)
		if err != nil {
			return nil, false, fmt.Errorf("decrypt %s %s: ensure sops is installed and its decryption key is available: %w", kind, path, err)
		}
		return data, true, nil
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, false, fmt.Errorf("%s %s is readable by group or others (mode %04o); run 'chmod 600 %s'", kind, path, info.Mode().Perm(), path)
	}
	return data, false, nil
}

// Create publishes a new secret file and fails with os.ErrExist rather than
// overwrite one. A crash leaves no file or the complete file at path.
func Create(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create secret file directory: %w", err)
	}
	temporary, err := os.CreateTemp(dir, ".secret-*.tmp")
	if err != nil {
		return fmt.Errorf("create secret temporary file: %w", err)
	}
	defer os.Remove(temporary.Name())
	_, writeErr := temporary.Write(data)
	if err := errors.Join(writeErr, temporary.Chmod(0o600), temporary.Close()); err != nil {
		return fmt.Errorf("write secret temporary file: %w", err)
	}
	if err := persistedrecord.SyncFile(temporary.Name()); err != nil {
		return err
	}
	// Unlike a rename, a link fails when path already exists.
	if err := os.Link(temporary.Name(), path); err != nil {
		return err
	}
	return persistedrecord.SyncDir(dir)
}

// Replace atomically replaces a secret file that the caller has read. A crash
// leaves the old or the new file.
func Replace(path string, data []byte) error {
	return persistedrecord.WriteFileAtomic(path, data, 0o600)
}

// Encrypt returns plaintext as SOPS ciphertext for a file to be stored at path,
// using the creation rules that apply in dir. The caller checks that its secret
// fields were encrypted before publishing the result.
func Encrypt(dir, path string, plaintext []byte) ([]byte, error) {
	command := exec.Command("sops", "encrypt", "--filename-override", path, "--input-type", "yaml", "--output-type", "yaml")
	command.Dir = dir
	command.Stdin = bytes.NewReader(plaintext)
	return command.Output()
}

// Decrypt returns the plaintext of the SOPS YAML file at path.
func Decrypt(path string) ([]byte, error) {
	return exec.Command("sops", "--decrypt", "--input-type", "yaml", "--output-type", "yaml", path).Output()
}
