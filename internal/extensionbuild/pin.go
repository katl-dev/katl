package extensionbuild

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/katl-dev/katl/internal/sourcefetch"
	"gopkg.in/yaml.v3"
)

// Architecture is the only architecture a recipe builds for. ${arch} in a
// source URL expands to it, and each source holds one digest.
const Architecture = "x86_64"

// maxSourceBytes bounds one fetched source.
const maxSourceBytes = 1 << 30

// PinnedSource is the digest pin wrote, or found, for one source.
type PinnedSource struct {
	Name    string
	URL     string
	SHA256  string
	Changed bool
}

// PinFile fetches each source of the recipe entry for version, keeps it in the
// cache under buildDirectory for Build, and writes its SHA-256 into the recipe
// at path. It changes the digest values, and the
// entry's revision when resetRevision is set, and no other byte of the file,
// so annotations, comments, layout and the other entries stay as written.
func PinFile(ctx context.Context, client *http.Client, path, version string, resetRevision bool, buildDirectory string) ([]PinnedSource, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sources := SourcesDirectory(buildDirectory)
	if err := os.MkdirAll(sources, 0o755); err != nil {
		return nil, err
	}

	digest := func(url string) (string, error) {
		return sourcefetch.Store(ctx, client, url, sources, maxSourceBytes)
	}
	pinned, rewritten, err := pin(data, version, resetRevision, digest)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(rewritten, data) {
		return pinned, nil
	}

	if err := ReplaceFile(path, rewritten); err != nil {
		return nil, err
	}
	return pinned, nil
}

func pin(data []byte, version string, resetRevision bool, digest func(url string) (string, error)) ([]PinnedSource, []byte, error) {
	recipe, err := ParseRecipe(data)
	if err != nil {
		return nil, nil, err
	}
	if version == "" {
		return nil, nil, fmt.Errorf("pin needs the version of the entry to pin; %s lists %s", RecipeFile, strings.Join(recipe.versionNames(), ", "))
	}
	entry, err := recipe.Entry(version)
	if err != nil {
		return nil, nil, err
	}
	nodes, err := locateEntry(data, version)
	if err != nil {
		return nil, nil, err
	}

	var edits []ScalarEdit
	var pinned []PinnedSource
	for _, name := range entry.SourceNames() {
		node, ok := nodes.sha256[name]
		if !ok {
			return nil, nil, fmt.Errorf("version %s: source %s has no sha256 field to update; add `sha256: \"\"` under it", version, name)
		}
		url := entry.Expand(entry.Sources[name].URL, Architecture)
		sum, err := digest(url)
		if err != nil {
			return nil, nil, err
		}
		pinned = append(pinned, PinnedSource{Name: name, URL: url, SHA256: sum, Changed: node.Value != sum})
		if node.Value != sum {
			edits = append(edits, ScalarEdit{Node: node, Value: sum, Field: fmt.Sprintf("version %s: source %s sha256", version, name)})
		}
	}
	if resetRevision && entry.Revision != 1 {
		edits = append(edits, ScalarEdit{Node: nodes.revision, Value: "1", Field: fmt.Sprintf("version %s: revision", version)})
	}
	rewritten, err := EditScalars(data, edits)
	if err != nil {
		return nil, nil, err
	}
	return pinned, rewritten, nil
}

type entryNodes struct {
	revision *yaml.Node
	sha256   map[string]*yaml.Node
}

// locateEntry finds the YAML nodes pin edits, so that their source positions
// bound the bytes it replaces.
func locateEntry(data []byte, version string) (entryNodes, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return entryNodes{}, err
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) != 1 {
		return entryNodes{}, fmt.Errorf("%s is not a YAML mapping", RecipeFile)
	}
	versions := field(document.Content[0], "versions")
	if versions == nil || versions.Kind != yaml.SequenceNode {
		return entryNodes{}, fmt.Errorf("%s has no versions list", RecipeFile)
	}
	for _, item := range versions.Content {
		if v := field(item, "version"); v == nil || v.Value != version {
			continue
		}
		nodes := entryNodes{revision: field(item, "revision"), sha256: map[string]*yaml.Node{}}
		if sources := field(item, "sources"); sources != nil {
			for i := 0; i+1 < len(sources.Content); i += 2 {
				if sha := field(sources.Content[i+1], "sha256"); sha != nil {
					nodes.sha256[sources.Content[i].Value] = sha
				}
			}
		}
		return nodes, nil
	}
	return entryNodes{}, fmt.Errorf("%s has no version %q", RecipeFile, version)
}

func field(mapping *yaml.Node, key string) *yaml.Node {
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
