package devstorage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// environmentName is the file in a storage root that records the environment
// key of the worktree inputs the root was prepared for.
const environmentName = "environment"

// environmentVersion prefixes the key. Bump it when the set of inputs or the
// digest changes, so that roots recorded under the old definition no longer fit.
const environmentVersion = "v1"

// environmentInputs are the files and trees of a worktree that decide what a
// prepared root holds: the Nix inputs, the pinned builder image, the Go modules
// and the package inputs of the images (mkosi configuration with its package
// lists, the kernel locks and the packaged sources). A directory contributes
// every regular file under it, except under the mkosi configuration
// directories, where only the .conf files count.
var environmentInputs = []string{
	"flake.lock",
	"mkosi-builder.lock",
	"Containerfile.mkosi",
	"go.mod",
	"go.sum",
	"mkosi.conf",
	"mkosi.conf.d",
	"mkosi.kernel-lts",
	"mkosi.profiles",
	"kernels",
	"packages",
}

// confOnly are the inputs whose scripts and other files do not decide which
// packages a root holds.
var confOnly = []string{"mkosi.conf.d", "mkosi.profiles"}

// EnvironmentKey returns the identity of the environment that a root prepared
// from the worktree holds: a digest of the content of environmentInputs. A
// seeded root can make a build faster and cannot change its result only while
// the key of the work item's worktree equals the key the root records.
func EnvironmentKey(worktree string) (string, error) {
	var files []string
	for _, input := range environmentInputs {
		root := filepath.Join(worktree, input)
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type().IsRegular() && (!slices.Contains(confOnly, input) || strings.HasSuffix(path, ".conf")) {
				files = append(files, path)
			}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("digest environment input %s: %w", input, err)
		}
	}
	slices.Sort(files)

	digest := sha256.New()
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		name, err := filepath.Rel(worktree, path)
		if err != nil {
			return "", err
		}
		fileDigest := sha256.Sum256(data)
		fmt.Fprintf(digest, "%s %x\n", filepath.ToSlash(name), fileDigest)
	}
	return environmentVersion + ":" + hex.EncodeToString(digest.Sum(nil)), nil
}

// RecordEnvironment records key in root, replacing any earlier record. A root
// carries a record only after Prepare has filled it, so a record means the
// root holds what the key describes.
func RecordEnvironment(root, key string) error {
	path := filepath.Join(root, environmentName)
	staging, err := os.CreateTemp(root, ".environment-")
	if err != nil {
		return err
	}
	_, err = staging.WriteString(key + "\n")
	if err = errors.Join(err, staging.Close()); err == nil {
		err = os.Chmod(staging.Name(), 0o644)
	}
	if err == nil {
		err = os.Rename(staging.Name(), path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(staging.Name()))
	}
	return nil
}

// Fit says whether a root's recorded environment equals the key of a worktree.
type Fit struct {
	Matches bool
	// Reason says, for a root that does not match, what to do about it.
	Reason string
}

// Fits compares the environment recorded in root with the key of worktree. A
// root that records nothing does not fit; neither does one prepared for other
// inputs. Neither is an error, because the root is merely not used for seeding.
func Fits(root, worktree string) (Fit, error) {
	want, err := EnvironmentKey(worktree)
	if err != nil {
		return Fit{}, err
	}
	data, err := os.ReadFile(filepath.Join(root, environmentName))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Fit{Reason: fmt.Sprintf("root %s records no environment; run katl-devstorage prepare against it first", root)}, nil
	case err != nil:
		return Fit{}, err
	}
	if have := strings.TrimSpace(string(data)); have != want {
		return Fit{Reason: fmt.Sprintf("root %s was prepared for environment %s, not %s; prepare it again from this worktree", root, have, want)}, nil
	}
	return Fit{Matches: true}, nil
}
