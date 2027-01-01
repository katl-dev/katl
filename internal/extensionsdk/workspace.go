package extensionsdk

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/extensionbuild"
	"github.com/katl-dev/katl/internal/releaseversion"
	"gopkg.in/yaml.v3"
)

// WorkspaceFile states, at the workspace root, what the author commands and the
// SDK read about the workspace as a whole.
const WorkspaceFile = "katl-extensions.yaml"

// WorkspaceConfig is what WorkspaceFile states.
type WorkspaceConfig struct {
	// SDK is zero when the workspace names none.
	SDK SDKPin
}

// SDKPin names the extension SDK of a workspace.
type SDKPin struct {
	// Version is the KatlOS release or candidate that published the SDK.
	Version string
	// Digest is the image's sha256:DIGEST in Repository, and empty while only
	// the version is written.
	Digest string
}

// ReadWorkspaceConfig reads WorkspaceFile in directory. A directory without one
// is a workspace that names nothing. Keys that this version does not know are
// ignored, so that it can read the file of a newer SDK that it runs.
func ReadWorkspaceConfig(directory string) (WorkspaceConfig, error) {
	data, err := os.ReadFile(filepath.Join(directory, WorkspaceFile))
	if errors.Is(err, fs.ErrNotExist) {
		return WorkspaceConfig{}, nil
	}
	if err != nil {
		return WorkspaceConfig{}, err
	}

	var file struct {
		SDK *string `yaml:"sdk"`
	}
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return WorkspaceConfig{}, fmt.Errorf("%s: %w", WorkspaceFile, err)
	}
	if file.SDK == nil {
		return WorkspaceConfig{}, nil
	}

	version, digest, pinned := strings.Cut(*file.SDK, "@")
	parsed, err := releaseversion.Parse(version)
	if err != nil || !parsed.IsPublished() || (pinned && !IsImage(Repository+"@"+digest)) {
		return WorkspaceConfig{}, fmt.Errorf("%s: sdk %q is not VERSION or VERSION@sha256:DIGEST with a KatlOS release or candidate version, such as 2027.2.0",
			WorkspaceFile, *file.SDK)
	}
	return WorkspaceConfig{SDK: SDKPin{Version: version, Digest: digest}}, nil
}

// CreateWorkspaceConfig writes WorkspaceFile in directory with the SDK pin, and
// reports whether it did. A file that exists is the author's and is left alone.
func CreateWorkspaceConfig(directory string, pin SDKPin) (bool, error) {
	file, err := os.OpenFile(filepath.Join(directory, WorkspaceFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, writeErr := fmt.Fprintf(file, "apiVersion: %s\nkind: Workspace\nsdk: %s@%s\n", extensionbuild.APIVersion, pin.Version, pin.Digest)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return false, err
	}
	return true, nil
}
