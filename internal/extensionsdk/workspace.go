package extensionsdk

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	// Targets holds the targets the workspace names, oldest first.
	Targets []TargetPin
}

// TargetPin names a KatlOS release that the workspace's extensions are tested
// against.
type TargetPin struct {
	// Name is oldest or newest.
	Name string
	// Version is the release or candidate, without the file's leading v.
	Version string
	// Digest is the sha256:DIGEST of the release's target facts asset, and
	// empty while only the version is written.
	Digest string
}

// Recorded refuses a target whose facts are not yet named by digest.
func (t TargetPin) Recorded() error {
	if t.Digest == "" {
		return fmt.Errorf("%s: targets.%s v%s has no digest; run `katl-extension fetch`", WorkspaceFile, t.Name, t.Version)
	}
	return nil
}

var targetNames = []string{"oldest", "newest"}

var factsDigestPattern = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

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
		SDK     *string           `yaml:"sdk"`
		Targets map[string]string `yaml:"targets"`
	}
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return WorkspaceConfig{}, fmt.Errorf("%s: %w", WorkspaceFile, err)
	}
	var config WorkspaceConfig
	for name := range file.Targets {
		if !slices.Contains(targetNames, name) {
			return WorkspaceConfig{}, fmt.Errorf("%s: targets takes oldest and newest, not %q", WorkspaceFile, name)
		}
	}
	for _, name := range targetNames {
		value, ok := file.Targets[name]
		if !ok {
			continue
		}
		version, digest, pinned := strings.Cut(value, "@")
		number, prefixed := strings.CutPrefix(version, "v")
		parsed, err := releaseversion.Parse(number)
		if !prefixed || err != nil || !parsed.IsPublished() || (pinned && !factsDigestPattern.MatchString(digest)) {
			return WorkspaceConfig{}, fmt.Errorf("%s: targets.%s %q is not vVERSION or vVERSION@sha256:DIGEST with a KatlOS release or candidate version, such as v2027.2.0",
				WorkspaceFile, name, value)
		}
		config.Targets = append(config.Targets, TargetPin{Name: name, Version: number, Digest: digest})
	}
	if file.SDK == nil {
		return config, nil
	}

	version, digest, pinned := strings.Cut(*file.SDK, "@")
	parsed, err := releaseversion.Parse(version)
	if err != nil || !parsed.IsPublished() || (pinned && !IsImage(Repository+"@"+digest)) {
		return WorkspaceConfig{}, fmt.Errorf("%s: sdk %q is not VERSION or VERSION@sha256:DIGEST with a KatlOS release or candidate version, such as 2027.2.0",
			WorkspaceFile, *file.SDK)
	}
	config.SDK = SDKPin{Version: version, Digest: digest}
	return config, nil
}

// RecordDigests writes the digest of the SDK and of each target of resolved
// into WorkspaceFile in directory wherever the file holds that version without
// one, and reports whether it did. No other byte of the file changes.
func RecordDigests(directory string, resolved WorkspaceConfig) (bool, error) {
	path := filepath.Join(directory, WorkspaceFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return false, fmt.Errorf("%s: %w", WorkspaceFile, err)
	}

	var edits []extensionbuild.ScalarEdit
	record := func(field string, node *yaml.Node, version, digest string) {
		// Only the version that was verified takes its digest: the file may
		// have changed since it was read.
		if node != nil && node.Value == version && digest != "" {
			edits = append(edits, extensionbuild.ScalarEdit{Node: node, Value: version + "@" + digest, Field: WorkspaceFile + ": " + field})
		}
	}
	if len(document.Content) == 1 {
		root := document.Content[0]
		record("sdk", mappingValue(root, "sdk"), resolved.SDK.Version, resolved.SDK.Digest)
		targets := mappingValue(root, "targets")
		for _, target := range resolved.Targets {
			record("targets."+target.Name, mappingValue(targets, target.Name), "v"+target.Version, target.Digest)
		}
	}
	if len(edits) == 0 {
		return false, nil
	}
	rewritten, err := extensionbuild.EditScalars(data, edits)
	if err != nil {
		return false, fmt.Errorf("%w; write the digest by hand or as a plain value on one line", err)
	}
	return true, extensionbuild.ReplaceFile(path, rewritten)
}

func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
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
