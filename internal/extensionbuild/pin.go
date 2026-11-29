package extensionbuild

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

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

// PinFile fetches each source of the recipe entry for version and writes its
// SHA-256 into the recipe at path. It changes the digest values, and the
// entry's revision when resetRevision is set, and no other byte of the file,
// so annotations, comments, layout and the other entries stay as written.
func PinFile(ctx context.Context, client *http.Client, path, version string, resetRevision bool) ([]PinnedSource, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	digest := func(url string) (string, error) {
		return sourcefetch.Digest(ctx, client, url, maxSourceBytes)
	}
	pinned, rewritten, err := pin(data, version, resetRevision, digest)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(rewritten, data) {
		return pinned, nil
	}

	// Rename a complete file over the recipe so an interrupted pin leaves the
	// author's recipe, not half of one.
	temporary, err := os.CreateTemp(filepath.Dir(path), ".recipe-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(rewritten); err != nil {
		temporary.Close()
		return nil, err
	}
	if err := temporary.Chmod(info.Mode().Perm()); err != nil {
		temporary.Close()
		return nil, err
	}
	if err := temporary.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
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

	var edits []edit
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
			span, err := scalarSpan(data, node)
			if err != nil {
				return nil, nil, fmt.Errorf("version %s: source %s sha256: %w", version, name, err)
			}
			edits = append(edits, edit{span: span, text: sum})
		}
	}
	if resetRevision && entry.Revision != 1 {
		span, err := scalarSpan(data, nodes.revision)
		if err != nil {
			return nil, nil, fmt.Errorf("version %s: revision: %w", version, err)
		}
		edits = append(edits, edit{span: span, text: "1"})
	}
	return pinned, applyEdits(data, edits), nil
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

type edit struct {
	span [2]int
	text string
}

// scalarSpan returns the bytes of a plain or quoted single-line scalar's
// value, inside its quotes. A scalar whose source text is not exactly its
// decoded value, such as one with escapes, is refused rather than guessed at.
func scalarSpan(data []byte, node *yaml.Node) ([2]int, error) {
	if node.Kind != yaml.ScalarNode || node.Value == "" && node.Style == 0 {
		return [2]int{}, fmt.Errorf("line %d: expected a value; write one, such as \"\"", node.Line)
	}
	start, err := offset(data, node.Line, node.Column)
	if err != nil {
		return [2]int{}, err
	}
	value := []byte(node.Value)
	switch {
	case node.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0:
		quote := byte('"')
		if node.Style&yaml.SingleQuotedStyle != 0 {
			quote = '\''
		}
		end := start + 1 + len(value)
		if end >= len(data) || data[start] != quote || !bytes.Equal(data[start+1:end], value) || data[end] != quote {
			return [2]int{}, fmt.Errorf("line %d: cannot edit this quoted value in place", node.Line)
		}
		return [2]int{start + 1, end}, nil
	case node.Style == 0:
		end := start + len(value)
		if end > len(data) || !bytes.Equal(data[start:end], value) {
			return [2]int{}, fmt.Errorf("line %d: cannot edit this value in place", node.Line)
		}
		return [2]int{start, end}, nil
	default:
		return [2]int{}, fmt.Errorf("line %d: cannot edit a block or flow scalar in place", node.Line)
	}
}

// offset converts a 1-based line and character column to a byte offset.
func offset(data []byte, line, column int) (int, error) {
	position := 0
	for range line - 1 {
		next := bytes.IndexByte(data[position:], '\n')
		if next < 0 {
			return 0, fmt.Errorf("line %d is past the end of the recipe", line)
		}
		position += next + 1
	}
	for range column - 1 {
		_, width := utf8.DecodeRune(data[position:])
		position += width
	}
	return position, nil
}

func applyEdits(data []byte, edits []edit) []byte {
	slices.SortFunc(edits, func(a, b edit) int { return b.span[0] - a.span[0] })
	out := slices.Clone(data)
	for _, e := range edits {
		out = slices.Concat(out[:e.span[0]], []byte(e.text), out[e.span[1]:])
	}
	return out
}
