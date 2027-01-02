package extensionbuild

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// ScalarEdit gives one scalar of an author's YAML file a new value.
type ScalarEdit struct {
	Node  *yaml.Node
	Value string
	// Field names the scalar in an error.
	Field string
}

// EditScalars returns data, which the nodes of edits were decoded from, with
// their values replaced and every other byte as written, so that comments,
// quoting and layout stay the author's.
func EditScalars(data []byte, edits []ScalarEdit) ([]byte, error) {
	type replacement struct {
		span  [2]int
		value string
	}
	replacements := make([]replacement, 0, len(edits))
	for _, e := range edits {
		span, err := scalarSpan(data, e.Node)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Field, err)
		}
		replacements = append(replacements, replacement{span: span, value: e.Value})
	}
	// Replacing from the end leaves the earlier positions valid.
	slices.SortFunc(replacements, func(a, b replacement) int { return b.span[0] - a.span[0] })
	out := slices.Clone(data)
	for _, r := range replacements {
		out = slices.Concat(out[:r.span[0]], []byte(r.value), out[r.span[1]:])
	}
	return out, nil
}

// ReplaceFile renames a complete file over path, so that an interrupted write
// leaves the old file and never half of the new one. It keeps the mode of the
// file it replaces.
func ReplaceFile(path string, data []byte) error {
	mode := fs.FileMode(0o644)
	info, err := os.Stat(path)
	switch {
	case err == nil:
		mode = info.Mode().Perm()
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}

	temporary, err := os.CreateTemp(filepath.Dir(path), ".replace-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	_, writeErr := temporary.Write(data)
	modeErr := temporary.Chmod(mode)
	if err := errors.Join(writeErr, modeErr, temporary.Close()); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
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
			return 0, fmt.Errorf("line %d is past the end of the file", line)
		}
		position += next + 1
	}
	for range column - 1 {
		_, width := utf8.DecodeRune(data[position:])
		position += width
	}
	return position, nil
}
